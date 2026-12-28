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
	"testing"

	ociv1beta1 "github.com/oracle/karpenter-provider-oci/pkg/apis/v1beta1"
	"github.com/oracle/karpenter-provider-oci/pkg/fakes"
	"github.com/oracle/karpenter-provider-oci/pkg/providers/capacityreservation"
	"github.com/oracle/karpenter-provider-oci/pkg/providers/identity"
	"github.com/oracle/karpenter-provider-oci/pkg/providers/instancetype"
	ocicore "github.com/oracle/oci-go-sdk/v65/core"
	"github.com/samber/lo"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	v1 "k8s.io/api/core/v1"
	corev1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	"sigs.k8s.io/karpenter/pkg/cloudprovider"
	"sigs.k8s.io/karpenter/pkg/scheduling"
)

const testAd = "PHX:ad-1"

func newFaultDomainTestProvider(t *testing.T, fakeCompute *fakes.FakeCompute) *DefaultProvider {
	t.Helper()
	ctx := context.Background()
	identityProvider, err := identity.NewProvider(ctx, "ocid1.compartment.oc1..cluster123", fakes.NewFakeIdentity())
	require.NoError(t, err)

	return &DefaultProvider{
		instancesByNodePool:         make(map[string]*adFdSummary),
		capacityReservationProvider: capacityreservation.NewProvider(ctx, fakeCompute, "ocid1.compartment.oc1..cluster123"),
		identityProvider:            identityProvider,
	}
}

func faultDomainRequirement(op v1.NodeSelectorOperator, values ...string) corev1.NodeSelectorRequirementWithMinValues {
	return corev1.NodeSelectorRequirementWithMinValues{
		Key:      ociv1beta1.OciFaultDomain,
		Operator: op,
		Values:   values,
	}
}

func defaultInstanceType(offerings ...*cloudprovider.Offering) *instancetype.OciInstanceType {
	return newInstanceType("VM.Standard.E6.Flex", lo.ToPtr(float32(2.0)), lo.ToPtr(float32(16.0)), offerings)
}

// placeAndRecord runs PlaceInstance with a placeFunc that fails for the fault domains in failFds and
// records the fault domain of every attempt, in order.
func placeAndRecord(t *testing.T, provider *DefaultProvider, claim *corev1.NodeClaim,
	it *instancetype.OciInstanceType, failFds ...string) ([]string, *Proposal, error) {
	t.Helper()
	var attempts []string
	var placed *Proposal

	err := provider.PlaceInstance(context.Background(), claim, &ociv1beta1.OCINodeClass{}, it,
		func(proposal *Proposal) error {
			fd := lo.FromPtr(proposal.Fd)
			attempts = append(attempts, fd)
			if lo.Contains(failFds, fd) {
				return errors.New("Out of host capacity in " + fd)
			}
			placed = proposal
			return nil
		})

	return attempts, placed, err
}

func TestPlaceInstance_FaultDomainIn_PrefersLeastUsedFaultDomain(t *testing.T) {
	provider := newFaultDomainTestProvider(t, &fakes.FakeCompute{})
	summary := provider.findAdSummaryForNodePool("nodepool1")
	summary.updateBy("i-1", testAd, "FAULT-DOMAIN-1", "VM.Standard.E6.Flex", nil, nil, nil)
	summary.updateBy("i-2", testAd, "FAULT-DOMAIN-1", "VM.Standard.E6.Flex", nil, nil, nil)
	summary.updateBy("i-3", testAd, "FAULT-DOMAIN-3", "VM.Standard.E6.Flex", nil, nil, nil)

	claim := newNodeClaim("nodepool1", faultDomainRequirement(v1.NodeSelectorOpIn,
		"FAULT-DOMAIN-1", "FAULT-DOMAIN-2", "FAULT-DOMAIN-3"))

	attempts, placed, err := placeAndRecord(t, provider, claim, defaultInstanceType(newOffering("ad-1")))

	require.NoError(t, err)
	assert.Equal(t, []string{"FAULT-DOMAIN-2"}, attempts)
	assert.Equal(t, testAd, placed.Ad)
}

func TestPlaceInstance_FaultDomainIn_BalancesWithinTheNodePoolOnly(t *testing.T) {
	provider := newFaultDomainTestProvider(t, &fakes.FakeCompute{})
	other := provider.findAdSummaryForNodePool("nodepool1")
	for _, id := range []string{"i-1", "i-2", "i-3"} {
		other.updateBy(id, testAd, "FAULT-DOMAIN-2", "VM.Standard.E6.Flex", nil, nil, nil)
	}
	own := provider.findAdSummaryForNodePool("nodepool2")
	own.updateBy("i-4", testAd, "FAULT-DOMAIN-1", "VM.Standard.E6.Flex", nil, nil, nil)
	own.updateBy("i-5", testAd, "FAULT-DOMAIN-3", "VM.Standard.E6.Flex", nil, nil, nil)

	claim := newNodeClaim("nodepool2", faultDomainRequirement(v1.NodeSelectorOpIn,
		"FAULT-DOMAIN-1", "FAULT-DOMAIN-2", "FAULT-DOMAIN-3"))

	attempts, _, err := placeAndRecord(t, provider, claim, defaultInstanceType(newOffering("ad-1")))

	require.NoError(t, err)
	assert.Equal(t, []string{"FAULT-DOMAIN-2"}, attempts)
}

func TestPlaceInstance_FaultDomainIn_FallsBackToOtherFaultDomainsOnFailure(t *testing.T) {
	provider := newFaultDomainTestProvider(t, &fakes.FakeCompute{})
	claim := newNodeClaim("nodepool1", faultDomainRequirement(v1.NodeSelectorOpIn,
		"FAULT-DOMAIN-1", "FAULT-DOMAIN-2", "FAULT-DOMAIN-3"))

	attempts, placed, err := placeAndRecord(t, provider, claim, defaultInstanceType(newOffering("ad-1")),
		"FAULT-DOMAIN-1", "FAULT-DOMAIN-2")

	require.NoError(t, err)
	assert.ElementsMatch(t, []string{"FAULT-DOMAIN-1", "FAULT-DOMAIN-2", "FAULT-DOMAIN-3"}, attempts)
	assert.Equal(t, "FAULT-DOMAIN-3", lo.FromPtr(placed.Fd))
}

func TestPlaceInstance_FaultDomainIn_ReturnsErrorWhenEveryFaultDomainFails(t *testing.T) {
	provider := newFaultDomainTestProvider(t, &fakes.FakeCompute{})
	claim := newNodeClaim("nodepool1", faultDomainRequirement(v1.NodeSelectorOpIn,
		"FAULT-DOMAIN-1", "FAULT-DOMAIN-2", "FAULT-DOMAIN-3"))

	attempts, placed, err := placeAndRecord(t, provider, claim, defaultInstanceType(newOffering("ad-1")),
		"FAULT-DOMAIN-1", "FAULT-DOMAIN-2", "FAULT-DOMAIN-3")

	require.Error(t, err)
	assert.Contains(t, err.Error(), "Out of host capacity")
	assert.Nil(t, placed)
	assert.ElementsMatch(t, []string{"FAULT-DOMAIN-1", "FAULT-DOMAIN-2", "FAULT-DOMAIN-3"}, attempts)
}

func TestPlaceInstance_FaultDomainIn_OnlyTriesAllowedFaultDomains(t *testing.T) {
	provider := newFaultDomainTestProvider(t, &fakes.FakeCompute{})
	claim := newNodeClaim("nodepool1", faultDomainRequirement(v1.NodeSelectorOpIn,
		"FAULT-DOMAIN-2", "FAULT-DOMAIN-3"))

	attempts, _, err := placeAndRecord(t, provider, claim, defaultInstanceType(newOffering("ad-1")),
		"FAULT-DOMAIN-1", "FAULT-DOMAIN-2", "FAULT-DOMAIN-3")

	require.Error(t, err)
	assert.ElementsMatch(t, []string{"FAULT-DOMAIN-2", "FAULT-DOMAIN-3"}, attempts)
}

func TestPlaceInstance_FaultDomainIn_SpreadsSequentialLaunchesAcrossFaultDomains(t *testing.T) {
	provider := newFaultDomainTestProvider(t, &fakes.FakeCompute{})
	claim := newNodeClaim("nodepool1", faultDomainRequirement(v1.NodeSelectorOpIn,
		"FAULT-DOMAIN-1", "FAULT-DOMAIN-2", "FAULT-DOMAIN-3"))
	it := defaultInstanceType(newOffering("ad-1"))

	perFd := map[string]int{}
	for i := range 6 {
		_, placed, err := placeAndRecord(t, provider, claim, it)
		require.NoError(t, err)
		fd := lo.FromPtr(placed.Fd)
		perFd[fd]++
		// mirror the cloud provider, which records every launched instance
		provider.InstanceFound("nodepool1", &ocicore.Instance{
			Id:                 lo.ToPtr("instance-" + string(rune('a'+i))),
			AvailabilityDomain: lo.ToPtr(placed.Ad),
			FaultDomain:        lo.ToPtr(fd),
			Shape:              lo.ToPtr("VM.Standard.E6.Flex"),
		})
	}

	assert.Equal(t, map[string]int{"FAULT-DOMAIN-1": 2, "FAULT-DOMAIN-2": 2, "FAULT-DOMAIN-3": 2}, perFd)
}

func TestPlaceInstance_FaultDomainIn_SpreadsAcrossAdsBeforeReusingAnAd(t *testing.T) {
	provider := newFaultDomainTestProvider(t, &fakes.FakeCompute{})
	claim := newNodeClaim("nodepool1", faultDomainRequirement(v1.NodeSelectorOpIn,
		"FAULT-DOMAIN-1", "FAULT-DOMAIN-2", "FAULT-DOMAIN-3"))
	it := defaultInstanceType(newOffering("ad-1"), newOffering("ad-2"), newOffering("ad-3"))

	perAd := map[string]int{}
	perAdFd := map[string]int{}
	for i := range 9 {
		_, placed, err := placeAndRecord(t, provider, claim, it)
		require.NoError(t, err)
		fd := lo.FromPtr(placed.Fd)
		perAd[placed.Ad]++
		perAdFd[placed.Ad+"/"+fd]++
		provider.InstanceFound("nodepool1", &ocicore.Instance{
			Id:                 lo.ToPtr("instance-" + string(rune('a'+i))),
			AvailabilityDomain: lo.ToPtr(placed.Ad),
			FaultDomain:        lo.ToPtr(fd),
			Shape:              lo.ToPtr("VM.Standard.E6.Flex"),
		})

		if (i+1)%3 == 0 {
			perRound := (i + 1) / 3
			assert.Equal(t, map[string]int{
				"PHX:ad-1": perRound, "PHX:ad-2": perRound, "PHX:ad-3": perRound,
			}, perAd)
		}
	}

	assert.Len(t, perAdFd, 9)
}

func TestPlaceInstance_FaultDomainIn_CoversEveryAdAndFaultDomainPair(t *testing.T) {
	provider := newFaultDomainTestProvider(t, &fakes.FakeCompute{})
	claim := newNodeClaim("nodepool1", faultDomainRequirement(v1.NodeSelectorOpIn,
		"FAULT-DOMAIN-1", "FAULT-DOMAIN-2"))
	var attempts []string

	err := provider.PlaceInstance(context.Background(), claim, &ociv1beta1.OCINodeClass{},
		defaultInstanceType(newOffering("ad-1"), newOffering("ad-2")),
		func(proposal *Proposal) error {
			attempts = append(attempts, proposal.Ad+"/"+lo.FromPtr(proposal.Fd))
			return errors.New("Out of host capacity")
		})

	require.Error(t, err)
	assert.ElementsMatch(t, []string{
		"PHX:ad-1/FAULT-DOMAIN-1", "PHX:ad-1/FAULT-DOMAIN-2",
		"PHX:ad-2/FAULT-DOMAIN-1", "PHX:ad-2/FAULT-DOMAIN-2",
	}, attempts)
}

func TestPlaceInstance_FaultDomainNotIn_NeverUsesExcludedFaultDomain(t *testing.T) {
	provider := newFaultDomainTestProvider(t, &fakes.FakeCompute{})
	claim := newNodeClaim("nodepool1", faultDomainRequirement(v1.NodeSelectorOpNotIn, "FAULT-DOMAIN-1"))

	attempts, _, err := placeAndRecord(t, provider, claim, defaultInstanceType(newOffering("ad-1")),
		"FAULT-DOMAIN-1", "FAULT-DOMAIN-2", "FAULT-DOMAIN-3")

	require.Error(t, err)
	assert.ElementsMatch(t, []string{"FAULT-DOMAIN-2", "FAULT-DOMAIN-3"}, attempts)
}

func TestPlaceInstance_FaultDomainExists_TriesEveryFaultDomain(t *testing.T) {
	provider := newFaultDomainTestProvider(t, &fakes.FakeCompute{})
	claim := newNodeClaim("nodepool1", faultDomainRequirement(v1.NodeSelectorOpExists))

	var attempts []string
	var err error
	assert.NotPanics(t, func() {
		attempts, _, err = placeAndRecord(t, provider, claim, defaultInstanceType(newOffering("ad-1")),
			"FAULT-DOMAIN-1", "FAULT-DOMAIN-2", "FAULT-DOMAIN-3")
	})

	require.Error(t, err)
	assert.ElementsMatch(t, []string{"FAULT-DOMAIN-1", "FAULT-DOMAIN-2", "FAULT-DOMAIN-3"}, attempts)
}

func TestPlaceInstance_FaultDomainDoesNotExist_FailsWithoutLaunching(t *testing.T) {
	provider := newFaultDomainTestProvider(t, &fakes.FakeCompute{})
	claim := newNodeClaim("nodepool1", faultDomainRequirement(v1.NodeSelectorOpDoesNotExist))

	var attempts []string
	var err error
	assert.NotPanics(t, func() {
		attempts, _, err = placeAndRecord(t, provider, claim, defaultInstanceType(newOffering("ad-1")))
	})

	require.Error(t, err)
	assert.Empty(t, attempts)
}

func TestPlaceInstance_NoFaultDomainRequirement_LeavesFaultDomainToOCI(t *testing.T) {
	provider := newFaultDomainTestProvider(t, &fakes.FakeCompute{})
	claim := newNodeClaim("nodepool1")

	attempts, placed, err := placeAndRecord(t, provider, claim, defaultInstanceType(newOffering("ad-1")))

	require.NoError(t, err)
	assert.Equal(t, []string{""}, attempts)
	assert.Nil(t, placed.Fd)
}

func TestPlaceInstance_ReservationFaultDomainIsNotOverridden(t *testing.T) {
	const reservationOcid = "ocid1.capacityreservation.oc1.phx.res1"
	fakeCompute := &fakes.FakeCompute{
		OnGetComputeCapacityReservation: func(_ context.Context, _ ocicore.GetComputeCapacityReservationRequest) (
			ocicore.GetComputeCapacityReservationResponse, error) {
			return ocicore.GetComputeCapacityReservationResponse{
				ComputeCapacityReservation: ocicore.ComputeCapacityReservation{
					Id:                 lo.ToPtr(reservationOcid),
					DisplayName:        lo.ToPtr("res1"),
					CompartmentId:      lo.ToPtr("ocid1.compartment.oc1..cluster123"),
					AvailabilityDomain: lo.ToPtr(testAd),
					InstanceReservationConfigs: []ocicore.InstanceReservationConfig{{
						InstanceShape: lo.ToPtr("VM.Standard.E6.Flex"),
						InstanceShapeConfig: &ocicore.InstanceReservationShapeConfigDetails{
							Ocpus:       lo.ToPtr(float32(2.0)),
							MemoryInGBs: lo.ToPtr(float32(16.0)),
						},
						FaultDomain:   lo.ToPtr("FAULT-DOMAIN-2"),
						ReservedCount: int64Ptr(10),
						UsedCount:     int64Ptr(0),
					}},
				},
			}, nil
		},
	}
	provider := newFaultDomainTestProvider(t, fakeCompute)
	nodeClass := &ociv1beta1.OCINodeClass{
		Spec: ociv1beta1.OCINodeClassSpec{
			CapacityReservationConfigs: []*ociv1beta1.CapacityReservationConfig{
				{CapacityReservationId: lo.ToPtr(reservationOcid)},
			},
		},
	}
	reservedOffering := &cloudprovider.Offering{
		Requirements: scheduling.NewRequirements(
			scheduling.NewRequirement(corev1.CapacityTypeLabelKey, v1.NodeSelectorOpIn, corev1.CapacityTypeReserved),
			scheduling.NewRequirement(v1.LabelTopologyZone, v1.NodeSelectorOpIn, "ad-1"),
			scheduling.NewRequirement(cloudprovider.ReservationIDLabel, v1.NodeSelectorOpIn,
				capacityreservation.OcidToLabelValue(reservationOcid)),
			scheduling.NewRequirement(ociv1beta1.OciFaultDomain, v1.NodeSelectorOpIn, "FAULT-DOMAIN-2"),
		),
		Price:     0.01,
		Available: true,
	}
	claim := newNodeClaim("nodepool1", faultDomainRequirement(v1.NodeSelectorOpIn,
		"FAULT-DOMAIN-1", "FAULT-DOMAIN-2", "FAULT-DOMAIN-3"))

	var placed *Proposal
	var err error
	assert.NotPanics(t, func() {
		err = provider.PlaceInstance(context.Background(), claim, nodeClass, defaultInstanceType(reservedOffering),
			func(proposal *Proposal) error {
				placed = proposal
				return nil
			})
	})

	require.NoError(t, err)
	require.NotNil(t, placed)
	assert.Equal(t, "FAULT-DOMAIN-2", lo.FromPtr(placed.Fd))
	assert.Equal(t, reservationOcid, lo.FromPtr(placed.CapacityReservationId))
}

func TestPlaceInstance_NoSurvivingProposal_ReturnsError(t *testing.T) {
	const reservationOcid = "ocid1.capacityreservation.oc1.phx.res1"
	fakeCompute := &fakes.FakeCompute{
		OnGetComputeCapacityReservation: func(_ context.Context, _ ocicore.GetComputeCapacityReservationRequest) (
			ocicore.GetComputeCapacityReservationResponse, error) {
			return ocicore.GetComputeCapacityReservationResponse{
				ComputeCapacityReservation: ocicore.ComputeCapacityReservation{
					Id:                 lo.ToPtr(reservationOcid),
					DisplayName:        lo.ToPtr("res1"),
					CompartmentId:      lo.ToPtr("ocid1.compartment.oc1..cluster123"),
					AvailabilityDomain: lo.ToPtr(testAd),
					InstanceReservationConfigs: []ocicore.InstanceReservationConfig{{
						InstanceShape: lo.ToPtr("VM.Standard.E6.Flex"),
						InstanceShapeConfig: &ocicore.InstanceReservationShapeConfigDetails{
							Ocpus:       lo.ToPtr(float32(2.0)),
							MemoryInGBs: lo.ToPtr(float32(16.0)),
						},
						ReservedCount: int64Ptr(1),
						UsedCount:     int64Ptr(1),
					}},
				},
			}, nil
		},
	}
	provider := newFaultDomainTestProvider(t, fakeCompute)
	nodeClass := &ociv1beta1.OCINodeClass{
		Spec: ociv1beta1.OCINodeClassSpec{
			CapacityReservationConfigs: []*ociv1beta1.CapacityReservationConfig{
				{CapacityReservationId: lo.ToPtr(reservationOcid)},
			},
		},
	}
	fullReservation := &cloudprovider.Offering{
		Requirements: scheduling.NewRequirements(
			scheduling.NewRequirement(corev1.CapacityTypeLabelKey, v1.NodeSelectorOpIn, corev1.CapacityTypeReserved),
			scheduling.NewRequirement(v1.LabelTopologyZone, v1.NodeSelectorOpIn, "ad-1"),
			scheduling.NewRequirement(cloudprovider.ReservationIDLabel, v1.NodeSelectorOpIn,
				capacityreservation.OcidToLabelValue(reservationOcid)),
		),
		Price:     0.01,
		Available: true,
	}

	var err error
	assert.NotPanics(t, func() {
		err = provider.PlaceInstance(context.Background(), newNodeClaim("nodepool1"), nodeClass,
			defaultInstanceType(fullReservation),
			func(_ *Proposal) error {
				t.Fatal("placeFunc must not be called without a proposal")
				return nil
			})
	})

	require.Error(t, err)
}
