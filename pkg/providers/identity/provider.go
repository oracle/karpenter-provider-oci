/*
** Karpenter Provider OCI
**
** Copyright (c) 2026 Oracle and/or its affiliates.
** Licensed under the Universal Permissive License v 1.0 as shown at https://oss.oracle.com/licenses/upl/
 */

package identity

import (
	"context"

	"github.com/oracle/karpenter-provider-oci/pkg/cache"
	"github.com/oracle/karpenter-provider-oci/pkg/oci"
	"github.com/oracle/karpenter-provider-oci/pkg/utils"
	ociidentity "github.com/oracle/oci-go-sdk/v65/identity"
	"github.com/samber/lo"
)

type Provider interface {
	GetAdMap() map[string]string
	ResolveCompartment(ctx context.Context, compartmentOcid string) (*ociidentity.Compartment, error)
	GetLogicalAdPrefix() string
	GetFaultDomains(ctx context.Context, ad string) ([]string, error)
}

type DefaultProvider struct {
	identityClient       oci.IdentityClient
	adMap                map[string]string
	clusterCompartmentId string
	logicalAdPrefix      string
	compartmentCache     *cache.GetOrLoadCache[*ociidentity.Compartment]
	faultDomainCache     *cache.GetOrLoadCache[[]string]
}

func NewProvider(ctx context.Context, clusterCompartmentId string,
	identityClient oci.IdentityClient) (*DefaultProvider, error) {
	p := &DefaultProvider{
		identityClient:       identityClient,
		clusterCompartmentId: clusterCompartmentId,
		compartmentCache:     cache.NewDefaultGetOrLoadCache[*ociidentity.Compartment](),
		faultDomainCache:     cache.NewGetOrLoadCache[[]string](cache.LongTTL, cache.DefaultCleanupInterval),
		adMap:                make(map[string]string),
	}

	err := p.fetchADList(ctx)
	if err != nil {
		return nil, err
	}

	return p, nil
}

func (p *DefaultProvider) GetAdMap() map[string]string {
	return p.adMap
}

func (p *DefaultProvider) fetchADList(ctx context.Context) error {
	if len(p.adMap) > 0 {
		return nil
	}

	// Availability Domains can be listed with a non-root compartment as per tests, so we removed the tenancy finding logic
	resp, err := p.identityClient.ListAvailabilityDomains(ctx, ociidentity.ListAvailabilityDomainsRequest{
		CompartmentId: &p.clusterCompartmentId,
	})

	if err != nil {
		return err
	}

	for _, ad := range resp.Items {
		p.adMap[*ad.Name] = *ad.Id
		p.logicalAdPrefix = utils.ExtractLogicalAdPrefix(*ad.Name)
	}

	return nil
}

func (p *DefaultProvider) ResolveCompartment(ctx context.Context,
	compartmentOcid string) (*ociidentity.Compartment, error) {
	// TODO: life cycle state check
	return p.compartmentCache.GetOrLoad(ctx, compartmentOcid,
		func(c context.Context, key string) (*ociidentity.Compartment, error) {
			resp, err := p.identityClient.GetCompartment(ctx, ociidentity.GetCompartmentRequest{
				CompartmentId: &key,
			})

			if err != nil {
				return nil, err
			}

			return &resp.Compartment, nil
		})
}

func (p *DefaultProvider) GetLogicalAdPrefix() string {
	return p.logicalAdPrefix
}

// GetFaultDomains returns the fault domain names of an availability domain, read from OCI and cached per AD.
// A failed lookup is not cached.
func (p *DefaultProvider) GetFaultDomains(ctx context.Context, ad string) ([]string, error) {
	return p.faultDomainCache.GetOrLoad(ctx, ad, func(c context.Context, key string) ([]string, error) {
		resp, err := p.identityClient.ListFaultDomains(c, ociidentity.ListFaultDomainsRequest{
			CompartmentId:      &p.clusterCompartmentId,
			AvailabilityDomain: &key,
		})
		if err != nil {
			return nil, err
		}

		return lo.FilterMap(resp.Items, func(fd ociidentity.FaultDomain, _ int) (string, bool) {
			return lo.FromPtr(fd.Name), fd.Name != nil
		}), nil
	})
}
