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
	"net"
	"net/url"
	"slices"
	"strings"

	ocmprovider "github.com/cs3org/go-cs3apis/cs3/ocm/provider/v1beta1"
	"github.com/cs3org/reva/v3/pkg/ocm/providerdomain"
)

func normalizeDomain(d string) (string, error) {
	var urlString string
	if strings.Contains(d, "://") {
		urlString = d
	} else {
		urlString = "https://" + d
	}

	u, err := url.Parse(urlString)
	if err != nil {
		return "", err
	}

	if u.Port() != "" {
		return u.Hostname() + ":" + u.Port(), nil
	}
	return u.Hostname(), nil
}

// MatchProvider returns the registered provider with exactly the host of domain,
// and that host. Ports and IPv6 brackets are part of the host. A domain that is
// not a valid OCM host, such as a URL, is compared without its scheme and path.
func MatchProvider(providers []*ocmprovider.ProviderInfo, domain string) (*ocmprovider.ProviderInfo, string, error) {
	host, err := providerdomain.CanonicalOCMHost(domain)
	if err != nil {
		if host, err = normalizeDomain(domain); err != nil {
			return nil, "", err
		}
		host = strings.ToLower(host)
	}
	for _, p := range providers {
		registered, err := providerdomain.CanonicalOCMHost(p.Domain)
		if err != nil {
			registered = p.Domain
		}
		if registered == host {
			return p, host, nil
		}
	}
	return nil, host, nil
}

// MatchesEndpointIP compares by value, so that every spelling of an address matches.
// An invalid address never matches, even if the strings are identical.
func MatchesEndpointIP(addresses []string, peer string) bool {
	ip := net.ParseIP(peer)
	return ip != nil && slices.ContainsFunc(addresses, func(a string) bool { return ip.Equal(net.ParseIP(a)) })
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
