/*
** Karpenter Provider OCI
**
** Copyright (c) 2026 Oracle and/or its affiliates.
** Licensed under the Universal Permissive License v 1.0 as shown at https://oss.oracle.com/licenses/upl/
 */

package placement

import (
	"context"
	"errors"
	"fmt"
	"sync"

	ociv1beta1 "github.com/oracle/karpenter-provider-oci/pkg/apis/v1beta1"
	"github.com/oracle/karpenter-provider-oci/pkg/oci"
	"github.com/oracle/karpenter-provider-oci/pkg/providers/capacityreservation"
	"github.com/oracle/karpenter-provider-oci/pkg/providers/clusterplacementgroup"
	"github.com/oracle/karpenter-provider-oci/pkg/providers/computecluster"
	"github.com/oracle/karpenter-provider-oci/pkg/providers/identity"
	"github.com/oracle/karpenter-provider-oci/pkg/providers/instancetype"
	"github.com/oracle/karpenter-provider-oci/pkg/utils"
	ocicore "github.com/oracle/oci-go-sdk/v65/core"
	"github.com/samber/lo"
	v1 "k8s.io/api/core/v1"
	corev1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	"sigs.k8s.io/karpenter/pkg/cloudprovider"
	"sigs.k8s.io/karpenter/pkg/scheduling"
)

type Provider interface {
	PlaceInstance(ctx context.Context,
		claim *corev1.NodeClaim, nodeClass *ociv1beta1.OCINodeClass,
		instanceType *instancetype.OciInstanceType,
		placeFunc func(*Proposal) error) error
	InstanceFound(nodePool string, instance *ocicore.Instance)
	InstanceForget(nodePool string, instanceId string)
}

type DefaultProvider struct {
	mutex                         sync.Mutex
	instancesByNodePool           map[string]*adFdSummary
	capacityReservationProvider   capacityreservation.Provider
	clusterPlacementGroupProvider clusterplacementgroup.Provider
	computeClusterProvider        computecluster.Provider
	identityProvider              identity.Provider
}

func NewProvider(ctx context.Context,
	capacityReservationProvider capacityreservation.Provider,
	computeClusterProvider computecluster.Provider,
	clusterPlacementGroupProvider clusterplacementgroup.Provider,
	identityProvider identity.Provider) (*DefaultProvider, error) {
	return &DefaultProvider{
		instancesByNodePool:           make(map[string]*adFdSummary),
		capacityReservationProvider:   capacityReservationProvider,
		computeClusterProvider:        computeClusterProvider,
		clusterPlacementGroupProvider: clusterPlacementGroupProvider,
		identityProvider:              identityProvider,
	}, nil
}

func (p *DefaultProvider) InstanceFound(nodePool string, instance *ocicore.Instance) {
	p.findAdSummaryForNodePool(nodePool).update(instance)
}

func (p *DefaultProvider) InstanceForget(nodePool string, instanceId string) {
	p.findAdSummaryForNodePool(nodePool).forget(instanceId)
}

func (p *DefaultProvider) findAdSummaryForNodePool(nodePool string) *adFdSummary {
	p.mutex.Lock()
	defer p.mutex.Unlock()
	v, ok := p.instancesByNodePool[nodePool]
	if !ok {
		v = newAdFdSummary()
		p.instancesByNodePool[nodePool] = v
	}

	return v
}

func (p *DefaultProvider) PlaceInstance(ctx context.Context,
	claim *corev1.NodeClaim, nodeClass *ociv1beta1.OCINodeClass,
	instanceType *instancetype.OciInstanceType,
	placeFunc func(*Proposal) error) error {
	claimRequirements := scheduling.NewNodeSelectorRequirementsWithMinValues(claim.Spec.Requirements...)
	eligibleOfferings := instanceType.Offerings.Available().Compatible(claimRequirements)

	if len(eligibleOfferings) == 0 {
		return errors.New("no compatible offering")
	}

	placementDecorateFunc, err := p.placementDecorateFunc(ctx, nodeClass, instanceType)
	if err != nil {
		return err
	}

	fdsByAd, err := p.allowedFaultDomainsByAd(ctx, claimRequirements, eligibleOfferings)
	if err != nil {
		return err
	}

	proposals := lo.FlatMap(eligibleOfferings, func(item *cloudprovider.Offering, _ int) []Proposal {
		ad := utils.ZoneLabelValueToAd(item.Zone(), p.identityProvider.GetLogicalAdPrefix())
		proposal := Proposal{
			tempIdentifier: claim.Name,
			Ad:             ad,
		}

		if item.Requirements.Has(ociv1beta1.ReservationIDLabel) &&
			item.Requirements.Get(ociv1beta1.ReservationIDLabel).Operator() == v1.NodeSelectorOpIn {
			capResId := item.ReservationID()
			proposal.CapacityReservationId = &capResId

			// an offering can have fd placement requirement if it is from fd capacity reservation.
			if item.Requirements.Has(ociv1beta1.OciFaultDomain) {
				fd := item.Requirements.Get(ociv1beta1.OciFaultDomain).Any()
				proposal.Fd = &fd
			}
		}

		// the nodeclaim restricts fault domains: propose each allowed one so placement spreads across them, unless
		// a capacity reservation already pinned the fd (offering compatibility guarantees that fd is allowed).
		if allowedFds, restricted := fdsByAd[ad]; restricted && proposal.Fd == nil {
			return lo.FlatMap(allowedFds, func(fd string, _ int) []Proposal {
				pr := proposal
				pr.Fd = &fd
				return placementDecorateFunc(pr)
			})
		}

		return placementDecorateFunc(proposal)
	})

	if len(proposals) == 0 {
		return errors.New("no placement satisfies the nodeclaim requirements")
	}

	nodePool := claim.Labels[corev1.NodePoolLabelKey]

	// this is a loop to dynamically sort proposals everytime before placing instance.
	// if instance is placed, then update placement summary and return instance;
	// otherwise continue to try next proposals until run out of proposals then last error is returned.
	s := p.findAdSummaryForNodePool(nodePool)
	for {
		pr := s.Propose(proposals, instanceType.Shape, instanceType.Ocpu, instanceType.MemoryInGbs)

		func() {
			defer func() {
				// forget the temp proposal immediately, there is a slight race condition window
				// that an instance is placed but not tracked in placement view (instanceFound)
				s.forget(pr.tempIdentifier)
			}()

			err = placeFunc(pr)
		}()

		if err != nil {
			// drop the failed proposal (Propose put it first). Another fault domain of the same placement only
			// helps when the failure was a lack of host capacity, so for any other error drop those too.
			remaining := proposals[1:]
			if !oci.IsNoCapacityError(err) {
				remaining = lo.Reject(remaining, func(o Proposal, _ int) bool { return samePlacementExceptFd(o, *pr) })
			}

			if len(remaining) == 0 {
				return err
			}
			proposals = remaining
			continue
		}

		return nil
	}
}

func (p *DefaultProvider) placementDecorateFunc(ctx context.Context,
	nodeClass *ociv1beta1.OCINodeClass,
	instanceType *instancetype.OciInstanceType) (func(Proposal) []Proposal, error) {
	var computeCluster *computecluster.ResolveResult
	var clusterPlacementGroupMap map[string][]clusterplacementgroup.ResolveResult
	var err error

	if nodeClass.Spec.ComputeClusterConfig != nil {
		computeCluster, err = p.computeClusterProvider.ResolveComputeCluster(ctx,
			nodeClass.Spec.ComputeClusterConfig)
		if err != nil {
			return nil, err
		}
	}

	if len(nodeClass.Spec.ClusterPlacementGroupConfigs) > 0 {
		var cpgs []clusterplacementgroup.ResolveResult
		cpgs, err = p.clusterPlacementGroupProvider.ResolveClusterPlacementGroups(ctx,
			nodeClass.Spec.ClusterPlacementGroupConfigs)
		if err != nil {
			return nil, err
		}

		clusterPlacementGroupMap = lo.GroupBy(cpgs, func(item clusterplacementgroup.ResolveResult) string {
			return item.Ad
		})
	}

	// placement decorate is exclusive, only accept one of capacity reservation, compute cluster
	// or cluster placement group, considerations are:
	// 1.If capacity reservation is required within a cpg, then the CPG should be specified in the capacity reservation.
	// 2.ComputeCluster maps to an HPC island which is ad-local, so that rules out any out of ad offering. Since customer
	// already get dedicated hpc island, then capacity reservation or cpg does not make sense.
	// 3.CPG is also an ad-local resource, so it rules out any out of ad offering.
	// 4.we still pass around FD in computeCluster case, which ideally customer should be recommended to not care about
	// FD placement in public doc.
	return func(pr Proposal) []Proposal {
		// no special placement requested
		if computeCluster == nil && clusterPlacementGroupMap == nil && pr.CapacityReservationId == nil {
			return []Proposal{pr}
		}

		// propose against a capacity reservation, cap res must be evaluated dynamically
		if pr.CapacityReservationId != nil {
			if nodeClass.Spec.CapacityReservationConfigs != nil {
				var capRes []capacityreservation.ResolveResult
				capRes, err = p.capacityReservationProvider.ResolveCapacityReservations(ctx,
					nodeClass.Spec.CapacityReservationConfigs)

				if rr, ok := lo.Find(capRes, func(item capacityreservation.ResolveResult) bool {
					return capacityreservation.OcidToLabelValue(item.Ocid) == *pr.CapacityReservationId
				}); ok {
					fdAvailMap := rr.AvailabilityForShape(instanceType.Shape,
						instanceType.Ocpu, instanceType.MemoryInGbs, instanceType.SupportShapeConfig)

					// find fd availability, be noticed pr.Fd can be nil, which represent AD level
					if fdAvail, fdOk := fdAvailMap[lo.FromPtr(pr.Fd)]; fdOk {
						if fdAvail.Total > fdAvail.Used {
							// replace it with real capacity reservation id
							pr.CapacityReservationId = &rr.Ocid
							return []Proposal{pr}
						}
					}
				}
			}

			return nil
		}

		// has computeCluster, disable out of ad proposal
		if computeCluster != nil {
			if pr.Ad != computeCluster.Ad {
				return nil
			}

			pr.ComputeClusterId = &computeCluster.Ocid
			return []Proposal{pr}
		} else if clusterPlacementGroupMap != nil { // has cpgs, disable out of ad proposal
			cpgsInAd, ok := clusterPlacementGroupMap[pr.Ad]
			if !ok {
				return nil
			}

			return lo.Map(cpgsInAd, func(item clusterplacementgroup.ResolveResult, _ int) Proposal {
				return Proposal{
					Ad:                      pr.Ad,
					Fd:                      pr.Fd,
					ClusterPlacementGroupId: &item.Ocid,
					tempIdentifier:          pr.tempIdentifier,
				}
			})
		}

		return nil
	}, nil
}

// allowedFaultDomainsByAd returns, for each availability domain of the offerings, the fault domains the requirements
// allow. A nil map means there is no fault domain requirement: no fault domain is proposed and OCI chooses one.
func (p *DefaultProvider) allowedFaultDomainsByAd(ctx context.Context, requirements scheduling.Requirements,
	offerings cloudprovider.Offerings) (map[string][]string, error) {
	if !requirements.Has(ociv1beta1.OciFaultDomain) {
		return nil, nil
	}

	req := requirements.Get(ociv1beta1.OciFaultDomain)
	out := make(map[string][]string)
	for _, offering := range offerings {
		ad := utils.ZoneLabelValueToAd(offering.Zone(), p.identityProvider.GetLogicalAdPrefix())
		if _, done := out[ad]; done {
			continue
		}

		// In names the fault domains itself, so it needs no lookup.
		if req.Operator() == v1.NodeSelectorOpIn {
			out[ad] = req.Values()
			continue
		}

		// NotIn, Exists and DoesNotExist are relative to the fault domains that exist, so read them from OCI.
		fds, err := p.identityProvider.GetFaultDomains(ctx, ad)
		if err != nil {
			return nil, fmt.Errorf("listing fault domains of %s: %w", ad, err)
		}
		out[ad] = lo.Filter(fds, func(fd string, _ int) bool { return req.Has(fd) })
	}

	return out, nil
}

func samePlacementExceptFd(a, b Proposal) bool {
	return a.Ad == b.Ad &&
		lo.FromPtr(a.CapacityReservationId) == lo.FromPtr(b.CapacityReservationId) &&
		lo.FromPtr(a.ClusterPlacementGroupId) == lo.FromPtr(b.ClusterPlacementGroupId) &&
		lo.FromPtr(a.ComputeClusterId) == lo.FromPtr(b.ComputeClusterId)
}
