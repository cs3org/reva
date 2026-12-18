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

package ocmsharecode

import (
	"path/filepath"
	"testing"

	userpb "github.com/cs3org/go-cs3apis/cs3/identity/user/v1beta1"
	rpc "github.com/cs3org/go-cs3apis/cs3/rpc/v1beta1"
	ocm "github.com/cs3org/go-cs3apis/cs3/sharing/ocm/v1beta1"
	typespb "github.com/cs3org/go-cs3apis/cs3/types/v1beta1"
	"github.com/cs3org/reva/v3/pkg/auth/manager/ocmshares"
	"github.com/cs3org/reva/v3/pkg/ocm/share"
	jsonrepo "github.com/cs3org/reva/v3/pkg/ocm/share/repository/json"
	sqlrepo "github.com/cs3org/reva/v3/pkg/share/manager/sql"
	"github.com/stretchr/testify/require"
)

// The issued-ID lookup uses the stored provider spelling even when the code
// exchange matched a different spelling of the same host.
func TestStoredGranteeCanReadIssuedShare(t *testing.T) {
	for _, backend := range []string{"json", "sqlite"} {
		for _, flow := range []string{"code", "direct"} {
			t.Run(backend+"/"+flow, func(t *testing.T) {
				ctx := t.Context()
				var repo share.Repository
				var err error
				if backend == "json" {
					repo, err = jsonrepo.New(ctx, map[string]any{"file": filepath.Join(t.TempDir(), "shares.json")})
				} else {
					repo, err = sqlrepo.NewOCMShareManager(ctx, map[string]any{"db_engine": "sqlite", "db_name": filepath.Join(t.TempDir(), "shares.sqlite")})
				}
				require.NoError(t, err)
				if closer, ok := repo.(interface{ Close() error }); ok {
					t.Cleanup(func() { require.NoError(t, closer.Close()) })
				}

				grant := testShare("123", "test-share")
				grant.Owner.OpaqueId = "owner"
				grant.Ctime, grant.Mtime = &typespb.Timestamp{Seconds: 1}, &typespb.Timestamp{Seconds: 1}
				grant.RecipientType = ocm.RecipientType_RECIPIENT_TYPE_USER
				grantee := grant.GetGrantee().GetUserId()
				grantee.Idp = "Receiver.Example"
				if backend == "json" {
					grantee.TenantId = "tenant"
				}
				if flow == "direct" {
					grantee.Idp += ":8443"
					grant.AccessMethods[0].GetWebdavOptions().Requirements = nil
				}
				_, err = repo.StoreShare(ctx, grant)
				require.NoError(t, err)
				stored, err := repo.GetShare(ctx, nil, &ocm.ShareReference{Spec: &ocm.ShareReference_Token{Token: grant.Token}})
				require.NoError(t, err)
				stampGateway(&mockGW{share: stored, shareErr: rpc.Code_CODE_OK})
				var principal *userpb.User
				if flow == "direct" {
					mgr, err := ocmshares.New(ctx, nil)
					require.NoError(t, err)
					principal, _, err = mgr.Authenticate(ctx, grant.Id.OpaqueId, grant.Token)
					require.NoError(t, err)
				} else {
					mgr, err := New(ctx, nil)
					require.NoError(t, err)
					principal, _, err = mgr.Authenticate(ctx, "receiver.example", grant.Token)
					require.NoError(t, err)
				}

				got, err := repo.GetShare(ctx, principal, &ocm.ShareReference{Spec: &ocm.ShareReference_Id{Id: grant.Id}})
				require.NoError(t, err)
				require.Equal(t, grant.Id.OpaqueId, got.GetId().GetOpaqueId())
				require.Equal(t, grantee.Idp, principal.GetId().GetIdp())
				require.Equal(t, grantee.OpaqueId, principal.GetId().GetOpaqueId())
				require.Equal(t, grantee.TenantId, principal.GetId().GetTenantId())
				require.Equal(t, userpb.UserType_USER_TYPE_FEDERATED, principal.GetId().GetType())
			})
		}
	}
}
