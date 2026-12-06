// Copyright 2018-2024 CERN
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.
//
// In applying this license, CERN does not waive the privileges and immunities
// granted to it by virtue of its status as an Intergovernmental Organization
// or submit itself to any jurisdiction.

package provider

import (
	"context"
	"net/netip"
	"strings"

	ocmprovider "github.com/cs3org/go-cs3apis/cs3/ocm/provider/v1beta1"
	"github.com/cs3org/reva/v3/pkg/ocm/providerdomain"
)

// MatchProvider returns the registered provider whose identity is exactly
// domain, and the identity it compared. A valid OCM host keeps its complete
// canonical spelling, so ports, brackets and an empty port never merge; any
// other domain of an older caller keeps its literal registered comparison
// after normalize.
func MatchProvider(providers []*ocmprovider.ProviderInfo, domain string, normalize func(string) (string, error)) (*ocmprovider.ProviderInfo, string, error) {
	identity, err := providerdomain.CanonicalOCMHost(domain)
	if err != nil {
		if identity, err = normalize(domain); err != nil {
			return nil, "", err
		}
		for _, p := range providers {
			if p != nil && p.Domain == identity {
				return p, identity, nil
			}
		}
		return nil, identity, nil
	}
	// Registries can hold a zone-free IPv6 address without brackets. It is only
	// the same host with no port, and a direct canonical record has precedence.
	var alias *ocmprovider.ProviderInfo
	for _, p := range providers {
		if p == nil {
			continue
		}
		if registered, err := providerdomain.CanonicalOCMHost(p.Domain); err == nil {
			if registered == identity {
				return p, identity, nil
			}
		} else if ip, err := netip.ParseAddr(p.Domain); alias == nil && err == nil && ip.Is6() && ip.Zone() == "" &&
			"["+strings.ToLower(p.Domain)+"]" == identity {
			alias = p
		}
	}
	return alias, identity, nil
}

// Authorizer provides provisions to verify and add sync'n'share system providers.
type Authorizer interface {
	// GetInfoByDomain returns the information of the provider identified by a specific domain.
	GetInfoByDomain(ctx context.Context, domain string) (*ocmprovider.ProviderInfo, error)

	// IsProviderAllowed checks if a given system provider is integrated into the OCM or not.
	IsProviderAllowed(ctx context.Context, provider *ocmprovider.ProviderInfo) error

	// ListAllProviders returns the information of all the providers registered in the mesh.
	ListAllProviders(ctx context.Context) ([]*ocmprovider.ProviderInfo, error)
}
