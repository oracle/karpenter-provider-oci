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
	"testing"

	ociv1beta1 "github.com/oracle/karpenter-provider-oci/pkg/apis/v1beta1"
	"github.com/oracle/karpenter-provider-oci/pkg/fakes"
	"github.com/oracle/karpenter-provider-oci/pkg/oci"
	"github.com/oracle/karpenter-provider-oci/pkg/providers/capacityreservation"
	"github.com/oracle/karpenter-provider-oci/pkg/providers/identity"
	"github.com/oracle/karpenter-provider-oci/pkg/providers/instancetype"
	ocicore "github.com/oracle/oci-go-sdk/v65/core"
	ociidentity "github.com/oracle/oci-go-sdk/v65/identity"
	"github.com/samber/lo"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	corev1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	"sigs.k8s.io/karpenter/pkg/cloudprovider"
	"sigs.k8s.io/karpenter/pkg/scheduling"
)

const (
	fdTestShape = "VM.Standard2.1"
	ad1Fd1      = "PHX:AD-1/FAULT-DOMAIN-1"
	ad1Fd2      = "PHX:AD-1/FAULT-DOMAIN-2"
	ad1Fd3      = "PHX:AD-1/FAULT-DOMAIN-3"
)

type fdFixture struct {
	t        *testing.T
	identity *fakes.FakeIdentity
	provider *DefaultProvider
}

func newFdFixture(t *testing.T, capRes capacityreservation.Provider) *fdFixture {
	fakeIdentity := fakes.NewFakeIdentity()
	identityProvider, err := identity.NewProvider(context.Background(), "ocid1.compartment.oc1..cluster123", fakeIdentity)
	require.NoError(t, err)

	return &fdFixture{t: t, identity: fakeIdentity, provider: &DefaultProvider{
		instancesByNodePool:         make(map[string]*adFdSummary),
		capacityReservationProvider: capRes,
		identityProvider:            identityProvider,
	}}
}

func onDemandOffering(zone string) *cloudprovider.Offering {
	return &cloudprovider.Offering{Requirements: scheduling.NewRequirements(
		scheduling.NewRequirement(corev1.CapacityTypeLabelKey, v1.NodeSelectorOpIn, corev1.CapacityTypeOnDemand),
		scheduling.NewRequirement(v1.LabelTopologyZone, v1.NodeSelectorOpIn, zone),
		scheduling.NewRequirement(cloudprovider.ReservationIDLabel, v1.NodeSelectorOpDoesNotExist),
	), Price: 0.1, Available: true}
}

func instanceTypeWith(offerings ...*cloudprovider.Offering) *instancetype.OciInstanceType {
	return &instancetype.OciInstanceType{Shape: fdTestShape,
		InstanceType: cloudprovider.InstanceType{Offerings: offerings}}
}

func fdRequirement(op v1.NodeSelectorOperator, values ...string) corev1.NodeSelectorRequirementWithMinValues {
	return corev1.NodeSelectorRequirementWithMinValues{Key: ociv1beta1.OciFaultDomain, Operator: op, Values: values}
}

func nodeClaimWith(name string, reqs ...corev1.NodeSelectorRequirementWithMinValues) *corev1.NodeClaim {
	return &corev1.NodeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{corev1.NodePoolLabelKey: "np"}},
		Spec:       corev1.NodeClaimSpec{Requirements: reqs},
	}
}

// launch places one nodeclaim and records the launched instance as the cloud provider does. It returns every
// proposal handed to placeFunc, the last one being the successful launch when err is nil.
func (f *fdFixture) launch(claim *corev1.NodeClaim, it *instancetype.OciInstanceType,
	nodeClass *ociv1beta1.OCINodeClass, fail func(*Proposal) error) ([]Proposal, error) {
	var tried []Proposal
	err := f.provider.PlaceInstance(context.Background(), claim, nodeClass, it, func(pr *Proposal) error {
		tried = append(tried, *pr)
		if fail != nil {
			if err := fail(pr); err != nil {
				return err
			}
		}
		f.provider.InstanceFound("np", &ocicore.Instance{Id: lo.ToPtr("i-" + claim.Name),
			AvailabilityDomain: lo.ToPtr(pr.Ad), FaultDomain: lo.ToPtr(lo.FromPtr(pr.Fd)), Shape: lo.ToPtr(fdTestShape)})
		return nil
	})
	return tried, err
}

// launchMany launches n nodeclaims with the same requirements and counts the fault domains they landed in.
func (f *fdFixture) launchMany(n int, it *instancetype.OciInstanceType,
	reqs ...corev1.NodeSelectorRequirementWithMinValues) map[string]int {
	landed := map[string]int{}
	for i := 0; i < n; i++ {
		tried, err := f.launch(nodeClaimWith(fmt.Sprint("claim-", i), reqs...), it, &ociv1beta1.OCINodeClass{}, nil)
		require.NoError(f.t, err)
		last := tried[len(tried)-1]
		landed[last.Ad+"/"+lo.FromPtr(last.Fd)]++
	}
	return landed
}

func TestPlaceInstance_FaultDomain_InSpreadsEvenly(t *testing.T) {
	f := newFdFixture(t, nil)
	landed := f.launchMany(6, instanceTypeWith(onDemandOffering("AD-1")),
		fdRequirement(v1.NodeSelectorOpIn, "FAULT-DOMAIN-1", "FAULT-DOMAIN-2", "FAULT-DOMAIN-3"))

	assert.Equal(t, map[string]int{ad1Fd1: 2, ad1Fd2: 2, ad1Fd3: 2}, landed)
	assert.Zero(t, f.identity.ListFaultDomainsCount.Get(), "In must not depend on listing fault domains")
}

func TestPlaceInstance_FaultDomain_InWithSingleValue(t *testing.T) {
	f := newFdFixture(t, nil)
	landed := f.launchMany(3, instanceTypeWith(onDemandOffering("AD-1")),
		fdRequirement(v1.NodeSelectorOpIn, "FAULT-DOMAIN-2"))

	assert.Equal(t, map[string]int{ad1Fd2: 3}, landed)
}

func TestPlaceInstance_FaultDomain_NotInUsesFaultDomainsListedByOCI(t *testing.T) {
	f := newFdFixture(t, nil)
	// more fault domains than OCI has today, to show nothing assumes three
	f.identity.OnListFaultDomains = func(_ context.Context, req ociidentity.ListFaultDomainsRequest) (
		ociidentity.ListFaultDomainsResponse, error) {
		return fakes.FaultDomainsResponse(*req.AvailabilityDomain,
			"FAULT-DOMAIN-1", "FAULT-DOMAIN-2", "FAULT-DOMAIN-3", "FAULT-DOMAIN-4", "FAULT-DOMAIN-5"), nil
	}

	landed := f.launchMany(8, instanceTypeWith(onDemandOffering("AD-1")),
		fdRequirement(v1.NodeSelectorOpNotIn, "FAULT-DOMAIN-1"))

	assert.Equal(t, map[string]int{ad1Fd2: 2, ad1Fd3: 2,
		"PHX:AD-1/FAULT-DOMAIN-4": 2, "PHX:AD-1/FAULT-DOMAIN-5": 2}, landed)
	assert.Equal(t, 1, f.identity.ListFaultDomainsCount.Get(), "fault domains are cached per AD")
}

func TestPlaceInstance_FaultDomain_ListedPerAvailabilityDomain(t *testing.T) {
	f := newFdFixture(t, nil)
	f.identity.OnListFaultDomains = func(_ context.Context, req ociidentity.ListFaultDomainsRequest) (
		ociidentity.ListFaultDomainsResponse, error) {
		if *req.AvailabilityDomain == "PHX:AD-2" {
			return fakes.FaultDomainsResponse(*req.AvailabilityDomain, "FAULT-DOMAIN-1", "FAULT-DOMAIN-2"), nil
		}
		return fakes.FaultDomainsResponse(*req.AvailabilityDomain, "FAULT-DOMAIN-1", "FAULT-DOMAIN-2", "FAULT-DOMAIN-3"), nil
	}

	landed := f.launchMany(3, instanceTypeWith(onDemandOffering("AD-1"), onDemandOffering("AD-2")),
		fdRequirement(v1.NodeSelectorOpNotIn, "FAULT-DOMAIN-1"))

	assert.Equal(t, map[string]int{ad1Fd2: 1, ad1Fd3: 1, "PHX:AD-2/FAULT-DOMAIN-2": 1}, landed)
}

func TestPlaceInstance_FaultDomain_InAndNotInAreCombined(t *testing.T) {
	f := newFdFixture(t, nil)
	landed := f.launchMany(2, instanceTypeWith(onDemandOffering("AD-1")),
		fdRequirement(v1.NodeSelectorOpIn, "FAULT-DOMAIN-1", "FAULT-DOMAIN-2"),
		fdRequirement(v1.NodeSelectorOpNotIn, "FAULT-DOMAIN-1"))

	assert.Equal(t, map[string]int{ad1Fd2: 2}, landed)
}

func TestPlaceInstance_FaultDomain_ExistsSpreadsOverAll(t *testing.T) {
	f := newFdFixture(t, nil)
	landed := f.launchMany(3, instanceTypeWith(onDemandOffering("AD-1")), fdRequirement(v1.NodeSelectorOpExists))

	assert.Equal(t, map[string]int{ad1Fd1: 1, ad1Fd2: 1, ad1Fd3: 1}, landed)
}

func TestPlaceInstance_FaultDomain_NoRequirementLetsOCIChoose(t *testing.T) {
	f := newFdFixture(t, nil)
	tried, err := f.launch(nodeClaimWith("c"), instanceTypeWith(onDemandOffering("AD-1")), &ociv1beta1.OCINodeClass{}, nil)

	require.NoError(t, err)
	require.Len(t, tried, 1)
	assert.Nil(t, tried[0].Fd)
	assert.Zero(t, f.identity.ListFaultDomainsCount.Get())
}

func TestPlaceInstance_FaultDomain_NothingAllowedIsAnError(t *testing.T) {
	for name, req := range map[string]corev1.NodeSelectorRequirementWithMinValues{
		"DoesNotExist":     fdRequirement(v1.NodeSelectorOpDoesNotExist),
		"NotIn everything": fdRequirement(v1.NodeSelectorOpNotIn, "FAULT-DOMAIN-1", "FAULT-DOMAIN-2", "FAULT-DOMAIN-3"),
	} {
		t.Run(name, func(t *testing.T) {
			f := newFdFixture(t, nil)
			tried, err := f.launch(nodeClaimWith("c", req), instanceTypeWith(onDemandOffering("AD-1")),
				&ociv1beta1.OCINodeClass{}, nil)

			assert.Error(t, err)
			assert.Empty(t, tried, "nothing may be launched")
		})
	}
}

func TestPlaceInstance_FaultDomain_ListFailureLaunchesNothing(t *testing.T) {
	f := newFdFixture(t, nil)
	f.identity.OnListFaultDomains = func(context.Context, ociidentity.ListFaultDomainsRequest) (
		ociidentity.ListFaultDomainsResponse, error) {
		return ociidentity.ListFaultDomainsResponse{}, errors.New("identity unavailable")
	}

	tried, err := f.launch(nodeClaimWith("c", fdRequirement(v1.NodeSelectorOpNotIn, "FAULT-DOMAIN-1")),
		instanceTypeWith(onDemandOffering("AD-1")), &ociv1beta1.OCINodeClass{}, nil)

	assert.ErrorContains(t, err, "identity unavailable")
	assert.Empty(t, tried, "a NotIn must never be guessed at")
}

func TestPlaceInstance_FaultDomain_CapacityErrorTriesAnotherFaultDomain(t *testing.T) {
	f := newFdFixture(t, nil)
	tried, err := f.launch(nodeClaimWith("c", fdRequirement(v1.NodeSelectorOpIn, "FAULT-DOMAIN-1", "FAULT-DOMAIN-2")),
		instanceTypeWith(onDemandOffering("AD-1")), &ociv1beta1.OCINodeClass{},
		func(pr *Proposal) error {
			if *pr.Fd == "FAULT-DOMAIN-1" {
				return oci.NoCapacityError{}
			}
			return nil
		})

	require.NoError(t, err)
	assert.Equal(t, "FAULT-DOMAIN-2", *tried[len(tried)-1].Fd)
}

func TestPlaceInstance_FaultDomain_OtherErrorSkipsSiblingFaultDomains(t *testing.T) {
	f := newFdFixture(t, nil)
	quota := errors.New("QuotaExceeded")
	tried, err := f.launch(
		nodeClaimWith("c", fdRequirement(v1.NodeSelectorOpIn, "FAULT-DOMAIN-1", "FAULT-DOMAIN-2", "FAULT-DOMAIN-3")),
		instanceTypeWith(onDemandOffering("AD-1"), onDemandOffering("AD-2")), &ociv1beta1.OCINodeClass{},
		func(*Proposal) error { return quota })

	assert.ErrorIs(t, err, quota)
	// one attempt per AD, as before fault domains were expanded, not one per fault domain
	assert.Len(t, tried, 2)
	assert.ElementsMatch(t, []string{"PHX:AD-1", "PHX:AD-2"},
		lo.Map(tried, func(p Proposal, _ int) string { return p.Ad }))
}

func TestPlaceInstance_FaultDomain_TieBreakIsUniformAcrossADsAndFDs(t *testing.T) {
	const runs = 6000
	it := instanceTypeWith(onDemandOffering("AD-1"), onDemandOffering("AD-2"))
	first := map[string]int{}
	for i := 0; i < runs; i++ {
		// fresh provider each run: every AD/FD is tied at zero
		tried, err := newFdFixture(t, nil).launch(
			nodeClaimWith("c", fdRequirement(v1.NodeSelectorOpIn, "FAULT-DOMAIN-1", "FAULT-DOMAIN-2", "FAULT-DOMAIN-3")),
			it, &ociv1beta1.OCINodeClass{}, nil)
		require.NoError(t, err)
		first[tried[0].Ad+"/"+*tried[0].Fd]++
	}

	require.Len(t, first, 6)
	for k, n := range first {
		// expected 1000 each; the standard deviation is about 29, so +-200 does not flake
		assert.InDelta(t, runs/6, n, 200, k)
	}
}

type fakeCapacityReservations struct {
	results []capacityreservation.ResolveResult
}

func (f fakeCapacityReservations) ResolveCapacityReservations(context.Context,
	[]*ociv1beta1.CapacityReservationConfig) ([]capacityreservation.ResolveResult, error) {
	return f.results, nil
}
func (fakeCapacityReservations) MarkCapacityReservationUsed(*ocicore.Instance)         {}
func (fakeCapacityReservations) MarkCapacityReservationReleased(*ocicore.Instance)     {}
func (fakeCapacityReservations) SyncCapacityReservation(context.Context, string) error { return nil }

func TestPlaceInstance_FaultDomain_ReservationKeepsItsFaultDomain(t *testing.T) {
	ocid := "ocid1.capacityreservation.oc1..abc"
	f := newFdFixture(t, fakeCapacityReservations{results: []capacityreservation.ResolveResult{{
		Ocid: ocid, Ad: "PHX:AD-1",
		ShapeAvailabilities: []capacityreservation.ShapeAvailability{
			{Shape: fdTestShape, FaultDomain: lo.ToPtr("FAULT-DOMAIN-2"), Total: 5},
		},
	}}})
	reserved := &cloudprovider.Offering{Requirements: scheduling.NewRequirements(
		scheduling.NewRequirement(corev1.CapacityTypeLabelKey, v1.NodeSelectorOpIn, corev1.CapacityTypeReserved),
		scheduling.NewRequirement(v1.LabelTopologyZone, v1.NodeSelectorOpIn, "AD-1"),
		scheduling.NewRequirement(ociv1beta1.ReservationIDLabel, v1.NodeSelectorOpIn,
			capacityreservation.OcidToLabelValue(ocid)),
		scheduling.NewRequirement(ociv1beta1.OciFaultDomain, v1.NodeSelectorOpIn, "FAULT-DOMAIN-2"),
	), Price: 0.01, Available: true}
	nodeClass := &ociv1beta1.OCINodeClass{Spec: ociv1beta1.OCINodeClassSpec{
		CapacityReservationConfigs: []*ociv1beta1.CapacityReservationConfig{{}}}}

	tried, err := f.launch(nodeClaimWith("c", fdRequirement(v1.NodeSelectorOpIn, "FAULT-DOMAIN-1", "FAULT-DOMAIN-2")),
		instanceTypeWith(reserved), nodeClass, nil)

	require.NoError(t, err)
	require.Len(t, tried, 1)
	assert.Equal(t, "FAULT-DOMAIN-2", *tried[0].Fd)
	assert.Equal(t, ocid, *tried[0].CapacityReservationId)
}
