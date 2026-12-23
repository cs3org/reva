// Copyright 2018-2026 CERN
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

package authorizer_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	ocmprovider "github.com/cs3org/go-cs3apis/cs3/ocm/provider/v1beta1"
	"github.com/cs3org/reva/v3/pkg/ocm/provider"
	"github.com/cs3org/reva/v3/pkg/ocm/provider/authorizer/json"
	"github.com/cs3org/reva/v3/pkg/ocm/provider/authorizer/mentix"
)

const registry = `[
  {"domain": "a.example.org:8443", "services": [{"endpoint": {"type": {"name": "OCM"}}, "host": "192.0.2.10"}]},
  {"domain": "A.Example.org", "services": [{"endpoint": {"type": {"name": "OCM"}}, "host": "192.0.2.20"}]},
  {"domain": "https://B.Example.org:8443", "services": [{"endpoint": {"type": {"name": "OCM"}}, "host": "192.0.2.30"}]},
  {"domain": "[2001:db8::2]:8443", "services": [{"endpoint": {"type": {"name": "OCM"}}, "host": "2001:db8::2"}]}
]`

// Both authorizers pick the provider by its exact host and check only the IPs of that provider.
func TestIsProviderAllowedMatchesTheExactHost(t *testing.T) {
	ctx := context.Background()
	file := filepath.Join(t.TempDir(), "providers.json")
	if err := os.WriteFile(file, []byte(registry), 0o600); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.FileServer(http.Dir(filepath.Dir(file))))
	defer srv.Close()

	fromJSON, err := json.New(ctx, map[string]any{"providers": file, "verify_request_hostname": true})
	if err != nil {
		t.Fatal(err)
	}
	fromMentix, err := mentix.New(ctx, map[string]any{"url": srv.URL + "/providers.json", "timeout": 5, "verify_request_hostname": true})
	if err != nil {
		t.Fatal(err)
	}

	for name, a := range map[string]provider.Authorizer{"json": fromJSON, "mentix": fromMentix} {
		for _, tc := range []struct {
			domain, ip string
			allowed    bool
		}{
			{"a.example.org:8443", "192.0.2.10", true},
			{"A.EXAMPLE.org:8443", "192.0.2.10", true},
			{"https://a.example.org:8443", "192.0.2.10", true},
			{"https://A.Example.org", "192.0.2.20", true},
			{"a.example.org:443", "192.0.2.10", false},
			{"a.example.org", "192.0.2.20", true},
			{"a.example.org", "192.0.2.10", false},
			{"b.example.org:8443", "192.0.2.30", false},
			{"unknown.example.org", "192.0.2.10", false},
			{"[2001:db8::2]:8443", "2001:0DB8:0000:0000:0000:0000:0000:0002", true},
			{"[2001:db8::2]", "2001:db8::2", false},
			{"a.example.org:8443", "::ffff:192.0.2.10", true},
			{"a.example.org:8443", "", false},
		} {
			err := a.IsProviderAllowed(ctx, &ocmprovider.ProviderInfo{Domain: tc.domain, Services: []*ocmprovider.Service{{Host: tc.ip}}})
			if (err == nil) != tc.allowed {
				t.Errorf("%s: %q from %q: %v, want allowed=%v", name, tc.domain, tc.ip, err, tc.allowed)
			}
		}
		// The lookup for an outgoing share prefers the exact host. Without one it still finds a provider.
		for domain, want := range map[string]string{
			"a.example.org":              "A.Example.org",
			"https://A.example.org:8443": "a.example.org:8443",
			"b.example.org":              "https://B.Example.org:8443",
			"":                           "a.example.org:8443",
		} {
			if got, err := a.GetInfoByDomain(ctx, domain); err != nil || got.GetDomain() != want {
				t.Errorf("%s: %q: got %v, %v, want %q", name, domain, got, err, want)
			}
		}
	}

	// Two identical strings that are no address do not match.
	if provider.MatchesEndpointIP([]string{"invalid"}, "invalid") {
		t.Error("an invalid address matched")
	}
}
