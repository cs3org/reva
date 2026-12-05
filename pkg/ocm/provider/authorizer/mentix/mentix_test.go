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

package mentix

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"

	ocmprovider "github.com/cs3org/go-cs3apis/cs3/ocm/provider/v1beta1"
)

type policyCase struct {
	Domain, IP     string
	Verified, Open bool
}

// Registered providers match by their exact complete host, and the IP check
// uses the record that matched, never another spelling of the same name.
func TestIsProviderAllowedMatchesTheExactHost(t *testing.T) {
	var cases []policyCase
	raw, err := os.ReadFile("../testdata/policy-cases.json")
	if err != nil || json.Unmarshal(raw, &cases) != nil || len(cases) == 0 {
		t.Fatalf("cases: %v", err)
	}
	providers, err := os.ReadFile("../testdata/providers.json")
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(providers)
	}))
	defer srv.Close()
	for _, verify := range []bool{true, false} {
		a, err := New(context.Background(), map[string]any{
			"url":                     srv.URL,
			"timeout":                 5,
			"verify_request_hostname": verify,
		})
		if err != nil {
			t.Fatal(err)
		}
		for _, tc := range cases {
			err := a.IsProviderAllowed(context.Background(), &ocmprovider.ProviderInfo{
				Domain:   tc.Domain,
				Services: []*ocmprovider.Service{{Host: tc.IP}},
			})
			want := tc.Open
			if verify {
				want = tc.Verified
			}
			if (err == nil) != want {
				t.Errorf("verify=%v %q from %s: %v, want allowed=%v", verify, tc.Domain, tc.IP, err, want)
			}
		}
	}
}
