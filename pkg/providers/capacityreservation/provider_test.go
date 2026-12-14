/*
** Karpenter Provider OCI
**
** Copyright (c) 2026 Oracle and/or its affiliates.
** Licensed under the Universal Permissive License v 1.0 as shown at https://oss.oracle.com/licenses/upl/
 */

package capacityreservation

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/oracle/karpenter-provider-oci/pkg/apis/v1beta1"
	"github.com/oracle/karpenter-provider-oci/pkg/cache"
	"github.com/oracle/karpenter-provider-oci/pkg/fakes"
	"github.com/oracle/karpenter-provider-oci/pkg/oci"
	ocicore "github.com/oracle/oci-go-sdk/v65/core"
	"github.com/samber/lo"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var compartmentID = "test-compartment"

func fakeProviderWithCompute(fc oci.ComputeClient) *DefaultProvider {
	return &DefaultProvider{
		computeClient:        fc,
		clusterCompartmentId: compartmentID,
		capResCache:          cache.NewDefaultGetOrLoadCache[*CapResWithLoadTime](),
		capResSelectorCache:  cache.NewDefaultGetOrLoadCache[[]*CapResWithLoadTime](),
		usageMap:             make(map[string]*Usage),
		lastSync:             make(map[string]time.Time),
	}
}

func TestProvider_ResolveCapacityReservations(t *testing.T) {
	ctx := context.Background()
	t.Run("resolve by id, happy", func(t *testing.T) {
		id := "ocid1.res.oc1..x"
		fc := &fakes.FakeCompute{}
		// Provide canned get response for GetComputeCapacityReservation
		fc.OnGetComputeCapacityReservation = func(ctx context.Context,
			req ocicore.GetComputeCapacityReservationRequest) (ocicore.GetComputeCapacityReservationResponse, error) {
			return ocicore.GetComputeCapacityReservationResponse{
				ComputeCapacityReservation: ocicore.ComputeCapacityReservation{
					Id:                 &id,
					DisplayName:        lo.ToPtr("cname"),
					AvailabilityDomain: lo.ToPtr("ad1"),
					CompartmentId:      lo.ToPtr("compid"),
				}}, nil
		}
		provider := fakeProviderWithCompute(fc)
		cfgs := []*v1beta1.CapacityReservationConfig{{CapacityReservationId: &id}}
		res, err := provider.ResolveCapacityReservations(ctx, cfgs)
		require.NoError(t, err)
		assert.Len(t, res, 1)
		assert.Equal(t, id, res[0].Ocid)
	})

	t.Run("error if both id & selector are set", func(t *testing.T) {
		id := "foo"
		selector := &v1beta1.OciResourceSelectorTerm{}
		provider := fakeProviderWithCompute(nil)
		cfgs := []*v1beta1.CapacityReservationConfig{{CapacityReservationId: &id, CapacityReservationFilter: selector}}
		_, err := provider.ResolveCapacityReservations(ctx, cfgs)
		assert.Equal(t, InvalidCapacityReservationConfigError, err)
	})

	t.Run("error from getCapacityReservation", func(t *testing.T) {
		id := "bar"
		fc := &fakes.FakeCompute{}
		fc.OnGetComputeCapacityReservation = func(ctx context.Context,
			req ocicore.GetComputeCapacityReservationRequest) (ocicore.GetComputeCapacityReservationResponse, error) {
			return ocicore.GetComputeCapacityReservationResponse{}, errors.New("fail get")
		}
		provider := fakeProviderWithCompute(fc)
		cfgs := []*v1beta1.CapacityReservationConfig{{CapacityReservationId: &id}}
		_, err := provider.ResolveCapacityReservations(ctx, cfgs)
		assert.ErrorContains(t, err, "fail get")
	})

	t.Run("usage adjustment and reconciliation branch", func(t *testing.T) {
		id := "ocid1.res.oc1..y"
		name := "c1"
		fc := &fakes.FakeCompute{}
		fc.OnGetComputeCapacityReservation = func(ctx context.Context,
			req ocicore.GetComputeCapacityReservationRequest) (ocicore.GetComputeCapacityReservationResponse, error) {
			return ocicore.GetComputeCapacityReservationResponse{
				ComputeCapacityReservation: ocicore.ComputeCapacityReservation{
					Id: &id, DisplayName: &name, AvailabilityDomain: lo.ToPtr("ad1"),
					CompartmentId: lo.ToPtr("compid"),
				},
			}, nil
		}
		provider := fakeProviderWithCompute(fc)
		cfgs := []*v1beta1.CapacityReservationConfig{{CapacityReservationId: &id}}
		provider.usageMap[id] = &Usage{lastCommit: time.Now().Add(10 * time.Second)}
		_, _ = provider.ResolveCapacityReservations(ctx, cfgs)
	})
}

func TestProvider_MarkCapacityReservationUsedAndReleased(t *testing.T) {
	t.Run("with capacity reservation id", func(t *testing.T) {
		id := "crid"
		instance := &ocicore.Instance{CapacityReservationId: &id, FaultDomain: lo.ToPtr("fd1"),
			Shape: lo.ToPtr("VM.Standard1.1")}
		provider := fakeProviderWithCompute(&fakes.FakeCompute{})
		provider.MarkCapacityReservationUsed(instance)
		provider.MarkCapacityReservationReleased(instance)
		assert.NotNil(t, provider.usageMap[id])
		assert.True(t, provider.usageMap[id].lastCommit.Before(time.Now().Add(1*time.Second)))
	})

	t.Run("nil capacity reservation id", func(t *testing.T) {
		instance := &ocicore.Instance{CapacityReservationId: nil, FaultDomain: lo.ToPtr("fd1"),
			Shape: lo.ToPtr("VM.Standard1.1")}
		provider := fakeProviderWithCompute(&fakes.FakeCompute{})
		provider.MarkCapacityReservationUsed(instance)
		provider.MarkCapacityReservationReleased(instance)
		// Should not create usage map entry
		assert.Len(t, provider.usageMap, 0)
	})
}

func TestProvider_getOrCreateUsage_and_getUsage(t *testing.T) {
	provider := fakeProviderWithCompute(nil)
	id := "crid2"
	usage := provider.getOrCreateUsage(id)
	assert.Equal(t, usage, provider.getUsage(id))
}

func TestProvider_SyncCapacityReservation(t *testing.T) {
	id := "ocid1.res"
	fc := &fakes.FakeCompute{}
	fc.OnGetComputeCapacityReservation = func(ctx context.Context, req ocicore.GetComputeCapacityReservationRequest) (
		ocicore.GetComputeCapacityReservationResponse, error) {
		return ocicore.GetComputeCapacityReservationResponse{
			ComputeCapacityReservation: ocicore.ComputeCapacityReservation{Id: &id},
		}, nil
	}
	provider := fakeProviderWithCompute(fc)
	_ = provider.getOrCreateUsage(id)
	err := provider.SyncCapacityReservation(context.TODO(), id)
	assert.NoError(t, err)
}

func TestProvider_SyncCapacityReservation_error(t *testing.T) {
	id := "bad-id"
	fc := &fakes.FakeCompute{}
	fc.OnGetComputeCapacityReservation = func(ctx context.Context, req ocicore.GetComputeCapacityReservationRequest) (
		ocicore.GetComputeCapacityReservationResponse, error) {
		return ocicore.GetComputeCapacityReservationResponse{}, errors.New("fail sync")
	}
	provider := fakeProviderWithCompute(fc)
	err := provider.SyncCapacityReservation(context.TODO(), id)
	assert.ErrorContains(t, err, "fail sync")
}

func TestProvider_NewProvider(t *testing.T) {
	fc := &fakes.FakeCompute{}
	compartmentId := compartmentID
	provider := NewProvider(context.Background(), fc, compartmentId)
	assert.NotNil(t, provider)
	assert.Equal(t, fc, provider.computeClient)
	assert.Equal(t, compartmentId, provider.clusterCompartmentId)
	assert.NotNil(t, provider.capResCache)
	assert.NotNil(t, provider.capResSelectorCache)
	assert.NotNil(t, provider.usageMap)
}

func TestProvider_filterCapacityReservations(t *testing.T) {
	t.Run("basic selector", func(t *testing.T) {
		fc := &fakes.FakeCompute{}
		provider := fakeProviderWithCompute(fc)

		id := "test-id"
		name := "test-name"
		ad := "test-ad"
		comp := compartmentID

		fc.OnListComputeCapacityReservations = func(ctx context.Context,
			req ocicore.ListComputeCapacityReservationsRequest) (
			ocicore.ListComputeCapacityReservationsResponse, error) {
			return ocicore.ListComputeCapacityReservationsResponse{
				Items: []ocicore.ComputeCapacityReservationSummary{
					{
						Id: &id, DisplayName: &name, AvailabilityDomain: &ad, CompartmentId: &comp,
						LifecycleState: ocicore.ComputeCapacityReservationLifecycleStateActive,
					},
				},
			}, nil
		}
		fc.OnGetComputeCapacityReservation = func(ctx context.Context,
			req ocicore.GetComputeCapacityReservationRequest) (ocicore.GetComputeCapacityReservationResponse, error) {
			return ocicore.GetComputeCapacityReservationResponse{
				ComputeCapacityReservation: ocicore.ComputeCapacityReservation{
					Id: &id, DisplayName: &name, AvailabilityDomain: &ad, CompartmentId: &comp,
				},
			}, nil
		}

		selector := &v1beta1.OciResourceSelectorTerm{CompartmentId: &comp}
		results, err := provider.filterCapacityReservations(context.Background(), selector)
		assert.NoError(t, err)
		assert.Len(t, results, 1)
		assert.Equal(t, id, *results[0].Id)
	})

	t.Run("selector with display name", func(t *testing.T) {
		fc := &fakes.FakeCompute{}
		provider := fakeProviderWithCompute(fc)

		id := "test-id2"
		name := "test-name"
		ad := "test-ad"
		comp := "test-comp"

		fc.OnListComputeCapacityReservations = func(ctx context.Context,
			req ocicore.ListComputeCapacityReservationsRequest) (
			ocicore.ListComputeCapacityReservationsResponse, error) {
			// Verify that DisplayName is set in the request
			if req.DisplayName != nil && *req.DisplayName == name {
				return ocicore.ListComputeCapacityReservationsResponse{
					Items: []ocicore.ComputeCapacityReservationSummary{
						{
							Id: &id, DisplayName: &name, AvailabilityDomain: &ad, CompartmentId: &comp,
							LifecycleState: ocicore.ComputeCapacityReservationLifecycleStateActive,
						},
					},
				}, nil
			}
			return ocicore.ListComputeCapacityReservationsResponse{}, nil
		}
		fc.OnGetComputeCapacityReservation = func(ctx context.Context,
			req ocicore.GetComputeCapacityReservationRequest) (ocicore.GetComputeCapacityReservationResponse, error) {
			return ocicore.GetComputeCapacityReservationResponse{
				ComputeCapacityReservation: ocicore.ComputeCapacityReservation{
					Id: &id, DisplayName: &name, AvailabilityDomain: &ad, CompartmentId: &comp,
				},
			}, nil
		}

		selector := &v1beta1.OciResourceSelectorTerm{CompartmentId: &comp, DisplayName: &name}
		results, err := provider.filterCapacityReservations(context.Background(), selector)
		assert.NoError(t, err)
		assert.Len(t, results, 1)
		assert.Equal(t, id, *results[0].Id)
	})
}

func TestProvider_listAndFilterCapacityReservations(t *testing.T) {

	id := "idtest"
	comp := "comp"
	ad := "ad"
	name := "n"
	fc := &fakes.FakeCompute{}
	fc.OnListComputeCapacityReservations = func(ctx context.Context,
		req ocicore.ListComputeCapacityReservationsRequest) (ocicore.ListComputeCapacityReservationsResponse, error) {
		return ocicore.ListComputeCapacityReservationsResponse{
			Items: []ocicore.ComputeCapacityReservationSummary{
				{
					Id: &id, DisplayName: &name, AvailabilityDomain: &ad, CompartmentId: &comp,
					LifecycleState: ocicore.ComputeCapacityReservationLifecycleStateActive,
				},
			},
		}, nil
	}
	fc.OnGetComputeCapacityReservation = func(ctx context.Context, req ocicore.GetComputeCapacityReservationRequest) (
		ocicore.GetComputeCapacityReservationResponse, error) {
		return ocicore.GetComputeCapacityReservationResponse{
			ComputeCapacityReservation: ocicore.ComputeCapacityReservation{Id: &id, DisplayName: &name,
				AvailabilityDomain: &ad, CompartmentId: &comp},
		}, nil
	}
	provider := fakeProviderWithCompute(fc)
	items, err := provider.listAndFilterCapacityReservations(context.TODO(),
		ocicore.ListComputeCapacityReservationsRequest{}, nil)
	assert.NoError(t, err)
	assert.Len(t, items, 1)
	assert.Equal(t, id, *items[0].Id)

	fc2 := &fakes.FakeCompute{}
	fc2.OnListComputeCapacityReservations = func(ctx context.Context,
		req ocicore.ListComputeCapacityReservationsRequest) (ocicore.ListComputeCapacityReservationsResponse, error) {
		return ocicore.ListComputeCapacityReservationsResponse{}, errors.New("fail list")
	}
	provider2 := fakeProviderWithCompute(fc2)
	_, err = provider2.listAndFilterCapacityReservations(context.TODO(),
		ocicore.ListComputeCapacityReservationsRequest{}, nil)
	assert.ErrorContains(t, err, "fail list")
}

func TestProvider_listAndFilterCapacityReservations_pagination(t *testing.T) {
	fc := &fakes.FakeCompute{}
	provider := fakeProviderWithCompute(fc)

	// Set up two pages
	id1 := "id1"
	id2 := "id2"
	comp := "comp"
	ad := "ad"
	name := "n"

	fc.CapacityResPages = [][]ocicore.ComputeCapacityReservationSummary{
		{
			{Id: &id1, DisplayName: &name, AvailabilityDomain: &ad, CompartmentId: &comp,
				LifecycleState: ocicore.ComputeCapacityReservationLifecycleStateActive},
		},
		{
			{Id: &id2, DisplayName: &name, AvailabilityDomain: &ad, CompartmentId: &comp,
				LifecycleState: ocicore.ComputeCapacityReservationLifecycleStateActive},
		},
	}

	fc.OnGetComputeCapacityReservation = func(ctx context.Context, req ocicore.GetComputeCapacityReservationRequest) (
		ocicore.GetComputeCapacityReservationResponse, error) {
		var id string
		if req.CapacityReservationId != nil {
			id = *req.CapacityReservationId
		}
		return ocicore.GetComputeCapacityReservationResponse{
			ComputeCapacityReservation: ocicore.ComputeCapacityReservation{Id: &id, DisplayName: &name,
				AvailabilityDomain: &ad, CompartmentId: &comp},
		}, nil
	}

	items, err := provider.listAndFilterCapacityReservations(context.TODO(),
		ocicore.ListComputeCapacityReservationsRequest{}, nil)
	assert.NoError(t, err)
	assert.Len(t, items, 2)
	assert.Equal(t, id1, *items[0].Id)
	assert.Equal(t, id2, *items[1].Id)
}

// fakeReservationStore serves single-slot reservations tagged for one filter and lets a test change
// their used counts behind the provider's back, as another cluster would.
type fakeReservationStore struct {
	mutex          sync.Mutex
	reservationIDs []string
	usedCount      map[string]int64
	getCount       map[string]int
}

const (
	fullReservationID    = "ocid1.capacityreservation.oc1..full"
	siblingReservationID = "ocid1.capacityreservation.oc1..sibling"
	reservedShape        = "VM.Standard.E5.Flex"
)

var (
	reservedOcpus       = lo.ToPtr(float32(1))
	reservedMemoryInGbs = lo.ToPtr(float32(8))
	reservationFilter   = []*v1beta1.CapacityReservationConfig{{
		CapacityReservationFilter: &v1beta1.OciResourceSelectorTerm{FreeformTags: map[string]string{"kpo-test": "true"}},
	}}
)

func fakeStoreWithReservations(reservationIDs ...string) *fakeReservationStore {
	return &fakeReservationStore{
		reservationIDs: reservationIDs,
		usedCount:      lo.SliceToMap(reservationIDs, func(id string) (string, int64) { return id, 0 }),
		getCount:       map[string]int{},
	}
}

func (s *fakeReservationStore) setUsed(id string, used int64) {
	s.mutex.Lock()
	defer s.mutex.Unlock()
	s.usedCount[id] = used
}

func (s *fakeReservationStore) gets(id string) int {
	s.mutex.Lock()
	defer s.mutex.Unlock()
	return s.getCount[id]
}

func (s *fakeReservationStore) reservation(id string) ocicore.ComputeCapacityReservation {
	return ocicore.ComputeCapacityReservation{
		Id:                 lo.ToPtr(id),
		DisplayName:        lo.ToPtr(id),
		AvailabilityDomain: lo.ToPtr("tenancy:PHX-AD-1"),
		CompartmentId:      lo.ToPtr(compartmentID),
		FreeformTags:       map[string]string{"kpo-test": "true"},
		LifecycleState:     ocicore.ComputeCapacityReservationLifecycleStateActive,
		InstanceReservationConfigs: []ocicore.InstanceReservationConfig{{
			InstanceShape: lo.ToPtr(reservedShape),
			InstanceShapeConfig: &ocicore.InstanceReservationShapeConfigDetails{
				Ocpus: reservedOcpus, MemoryInGBs: reservedMemoryInGbs},
			ReservedCount: lo.ToPtr(int64(1)),
			UsedCount:     lo.ToPtr(s.usedCount[id]),
		}},
	}
}

func (s *fakeReservationStore) compute() *fakes.FakeCompute {
	return &fakes.FakeCompute{
		OnGetComputeCapacityReservation: func(_ context.Context,
			req ocicore.GetComputeCapacityReservationRequest) (ocicore.GetComputeCapacityReservationResponse, error) {
			s.mutex.Lock()
			defer s.mutex.Unlock()
			s.getCount[*req.CapacityReservationId]++
			return ocicore.GetComputeCapacityReservationResponse{
				ComputeCapacityReservation: s.reservation(*req.CapacityReservationId)}, nil
		},
		OnListComputeCapacityReservations: func(_ context.Context,
			_ ocicore.ListComputeCapacityReservationsRequest) (ocicore.ListComputeCapacityReservationsResponse, error) {
			s.mutex.Lock()
			defer s.mutex.Unlock()
			items := lo.Map(s.reservationIDs,
				func(id string, _ int) ocicore.ComputeCapacityReservationSummary {
					r := s.reservation(id)
					return ocicore.ComputeCapacityReservationSummary{Id: r.Id, DisplayName: r.DisplayName,
						AvailabilityDomain: r.AvailabilityDomain, CompartmentId: r.CompartmentId,
						FreeformTags: r.FreeformTags, LifecycleState: r.LifecycleState}
				})
			return ocicore.ListComputeCapacityReservationsResponse{Items: items}, nil
		},
	}
}

func freeSlotsByReservation(t *testing.T, provider *DefaultProvider) map[string]int64 {
	t.Helper()
	resolved, err := provider.ResolveCapacityReservations(context.Background(), reservationFilter)
	require.NoError(t, err)
	return lo.SliceToMap(resolved, func(rr ResolveResult) (string, int64) {
		avail := rr.AvailabilityForShape(reservedShape, reservedOcpus, reservedMemoryInGbs, true)[""]
		return rr.Ocid, avail.Total - avail.Used
	})
}

func TestProvider_SyncCapacityReservation_ReloadsFilterResults(t *testing.T) {
	store := fakeStoreWithReservations(fullReservationID, siblingReservationID)
	provider := fakeProviderWithCompute(store.compute())
	require.Equal(t, map[string]int64{fullReservationID: 1, siblingReservationID: 1},
		freeSlotsByReservation(t, provider))

	// this provider launches into the sibling reservation and tracks it locally
	store.setUsed(siblingReservationID, 1)
	provider.MarkCapacityReservationUsed(&ocicore.Instance{
		CapacityReservationId: lo.ToPtr(siblingReservationID),
		Shape:                 lo.ToPtr(reservedShape),
		FaultDomain:           lo.ToPtr("FAULT-DOMAIN-1"),
		ShapeConfig:           &ocicore.InstanceShapeConfig{Ocpus: reservedOcpus, MemoryInGBs: reservedMemoryInGbs},
	})
	// another cluster takes the last slot of the other reservation
	store.setUsed(fullReservationID, 1)

	require.NoError(t, provider.SyncCapacityReservation(context.Background(), fullReservationID))

	assert.Equal(t, map[string]int64{fullReservationID: 0, siblingReservationID: 0},
		freeSlotsByReservation(t, provider))
}

func TestProvider_SyncCapacityReservation_ReloadsOncePerInterval(t *testing.T) {
	store := fakeStoreWithReservations(fullReservationID)
	provider := fakeProviderWithCompute(store.compute())
	freeSlotsByReservation(t, provider)
	getsAfterLoad := store.gets(fullReservationID)

	for range 5 {
		require.NoError(t, provider.SyncCapacityReservation(context.Background(), fullReservationID))
		freeSlotsByReservation(t, provider)
	}

	assert.Equal(t, getsAfterLoad+1, store.gets(fullReservationID))
}

func TestProvider_SyncCapacityReservation_EveryCallerSeesTheReload(t *testing.T) {
	const callers = 32
	for round := range 50 {
		store := fakeStoreWithReservations(fullReservationID)
		provider := fakeProviderWithCompute(store.compute())
		freeSlotsByReservation(t, provider)
		store.setUsed(fullReservationID, 1)

		var wg sync.WaitGroup
		stale := make(chan int64, callers)
		for range callers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if err := provider.SyncCapacityReservation(context.Background(), fullReservationID); err != nil {
					t.Error(err)
					return
				}
				resolved, err := provider.ResolveCapacityReservations(context.Background(), reservationFilter)
				if err != nil {
					t.Error(err)
					return
				}
				for _, rr := range resolved {
					avail := rr.AvailabilityForShape(reservedShape, reservedOcpus, reservedMemoryInGbs, true)[""]
					if rr.Ocid == fullReservationID && avail.Total > avail.Used {
						stale <- avail.Total - avail.Used
					}
				}
			}()
		}
		wg.Wait()
		close(stale)
		require.Empty(t, stale, "round %d: a caller saw the full reservation with free slots after its sync returned", round)
	}
}
