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

	authpb "github.com/cs3org/go-cs3apis/cs3/auth/provider/v1beta1"
	gateway "github.com/cs3org/go-cs3apis/cs3/gateway/v1beta1"
	provider "github.com/cs3org/go-cs3apis/cs3/storage/provider/v1beta1"
	registry "github.com/cs3org/go-cs3apis/cs3/storage/registry/v1beta1"
	types "github.com/cs3org/go-cs3apis/cs3/types/v1beta1"
	"github.com/rs/zerolog"
)

// quotaScope authorizes a quota read and nothing else. The gateway looks up
// the storage provider with the same token, so that lookup is allowed too.
func quotaScope(_ context.Context, _ *authpb.Scope, resource any, _ *zerolog.Logger) (bool, error) {
	switch resource.(type) {
	case *gateway.GetQuotaRequest, *registry.GetStorageProvidersRequest, *provider.GetQuotaRequest:
		return true, nil
	}
	return false, nil
}

// AddQuotaScope adds the scope to read the quota of any resource. A service
// adds it to its admin token, so that the admin scope stays limited to the
// Admin API.
func AddQuotaScope(scopes map[string]*authpb.Scope) (map[string]*authpb.Scope, error) {
	if scopes == nil {
		scopes = make(map[string]*authpb.Scope)
	}
	scopes["quota"] = &authpb.Scope{
		Resource: &types.OpaqueEntry{
			Decoder: "json",
			Value:   []byte(`{"quota":true}`),
		},
		Role: authpb.Role_ROLE_VIEWER,
	}
	return scopes, nil
}
