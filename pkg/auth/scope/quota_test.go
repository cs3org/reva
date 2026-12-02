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

package scope

import (
	"context"
	"testing"

	gateway "github.com/cs3org/go-cs3apis/cs3/gateway/v1beta1"
	provider "github.com/cs3org/go-cs3apis/cs3/storage/provider/v1beta1"
	registry "github.com/cs3org/go-cs3apis/cs3/storage/registry/v1beta1"
	"github.com/cs3org/reva/v3/pkg/admin/adminpb"
)

// TestQuotaScope asserts that a quota token reads quota and does nothing else.
func TestQuotaScope(t *testing.T) {
	quotaToken, err := AddQuotaScope(nil)
	if err != nil {
		t.Fatalf("AddQuotaScope: %v", err)
	}

	cases := []struct {
		name string
		req  any
		want bool
	}{
		{"gateway quota", &gateway.GetQuotaRequest{}, true},
		{"storage provider lookup", &registry.GetStorageProvidersRequest{}, true},
		{"storage quota", &provider.GetQuotaRequest{}, true},
		{"stat", &provider.StatRequest{}, false},
		{"admin request", &adminpb.ListServicesRequest{}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := VerifyScope(context.Background(), quotaToken, tc.req)
			if err != nil {
				t.Fatalf("VerifyScope: %v", err)
			}
			if got != tc.want {
				t.Fatalf("VerifyScope = %v, want %v", got, tc.want)
			}
		})
	}
}
