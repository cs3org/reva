// Copyright 2018-2026 CERN
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//	http://www.apache.org/licenses/LICENSE-2.0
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
package outcoming

import (
	"context"
	"testing"

	authpb "github.com/cs3org/go-cs3apis/cs3/auth/provider/v1beta1"
	gateway "github.com/cs3org/go-cs3apis/cs3/gateway/v1beta1"
	userpb "github.com/cs3org/go-cs3apis/cs3/identity/user/v1beta1"
	rpcv1beta1 "github.com/cs3org/go-cs3apis/cs3/rpc/v1beta1"
	ocmv1beta1 "github.com/cs3org/go-cs3apis/cs3/sharing/ocm/v1beta1"
	provider "github.com/cs3org/go-cs3apis/cs3/storage/provider/v1beta1"
	types "github.com/cs3org/go-cs3apis/cs3/types/v1beta1"
	mockgateway "github.com/cs3org/go-cs3apis/mocks/github.com/cs3org/go-cs3apis/cs3/gateway/v1beta1"
	"github.com/cs3org/reva/v3/pkg/appctx"
	authscope "github.com/cs3org/reva/v3/pkg/auth/scope"
	"github.com/cs3org/reva/v3/pkg/errtypes"
	"github.com/cs3org/reva/v3/pkg/service"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
)

// rootEnv sets up a driver for a request that does not name a share, as a client that mounts the
// DAV root sends it. The token scope holds the given shares. The owner's repository answers every
// lookup, an empty id or token included, with share "one": any lookup that reaches it would be served.
// lookups counts the lookups.
func rootEnv(t *testing.T, shares ...*ocmv1beta1.Share) (context.Context, *driver, *int) {
	t.Helper()
	ctx := context.Background()
	if len(shares) > 0 {
		scopes := map[string]*authpb.Scope{}
		for _, s := range shares {
			var err error
			scopes, err = authscope.AddOCMShareScope(s, authpb.Role_ROLE_EDITOR, scopes)
			require.NoError(t, err)
		}
		ctx = appctx.ContextSetScopes(ctx, scopes)
	}

	ok := &rpcv1beta1.Status{Code: rpcv1beta1.Code_CODE_OK}
	lookups := new(int)
	gw := mockgateway.NewMockGatewayAPIClient(t)
	gw.EXPECT().GetUser(mock.Anything, mock.Anything).Return(
		&userpb.GetUserResponse{Status: ok, User: &userpb.User{Id: &userpb.UserId{OpaqueId: "owner"}, Username: "owner"}}, nil).Maybe()
	gw.EXPECT().Authenticate(mock.Anything, mock.Anything).Return(
		&gateway.AuthenticateResponse{Status: ok, Token: "owner-token", User: &userpb.User{Username: "owner"}}, nil).Maybe()
	gw.EXPECT().GetOCMShare(mock.Anything, mock.Anything).RunAndReturn(
		func(context.Context, *ocmv1beta1.GetOCMShareRequest, ...grpc.CallOption) (*ocmv1beta1.GetOCMShareResponse, error) {
			*lookups++
			return &ocmv1beta1.GetOCMShareResponse{Status: ok, Share: pathTestShare("one")}, nil
		}).Maybe()
	gw.EXPECT().Stat(mock.Anything, mock.Anything).RunAndReturn(
		func(_ context.Context, req *provider.StatRequest, _ ...grpc.CallOption) (*provider.StatResponse, error) {
			ref := req.GetRef()
			return &provider.StatResponse{Status: ok, Info: &provider.ResourceInfo{
				Id: ref.GetResourceId(), Type: provider.ResourceType_RESOURCE_TYPE_CONTAINER, Path: "/eos/owner/" + ref.GetResourceId().GetOpaqueId(),
			}}, nil
		}).Maybe()

	pathTestResolverOnce.Do(func() { service.SetGlobal(pathTestResolver) })
	pathTestResolver.mu.Lock()
	pathTestResolver.gw = gw
	pathTestResolver.mu.Unlock()

	return ctx, &driver{c: &config{}}, lookups
}

// requireNotFound checks for what the driver answers for a share that is not the caller's, however
// the operation wraps it.
func requireNotFound(t *testing.T, err error) {
	t.Helper()
	var notFound errtypes.IsNotFound
	require.ErrorAs(t, err, &notFound, "got: %v", err)
}

// incompleteShare is a share the scope cannot serve from: it has no creator or access methods.
func incompleteShare(id string) *ocmv1beta1.Share {
	return &ocmv1beta1.Share{
		Id:         &ocmv1beta1.ShareId{OpaqueId: id},
		Token:      "token-" + id,
		ResourceId: &provider.ResourceId{StorageId: "stor", OpaqueId: "res-" + id},
	}
}

// A caller whose scope holds shares reaches those shares. A request that names none of them, and
// does not point at exactly one, is not looked up in the repository under an empty id.
func TestARootRequestOfAScopedCallerIsNotLookedUpByAnEmptyId(t *testing.T) {
	refs := map[string]*provider.Reference{
		"mount root":    {Path: "/ocm"},
		"mount root /":  {Path: "/ocm/"},
		"no share name": {Path: "/"},
	}
	cases := map[string][]*ocmv1beta1.Share{
		"two shares":            {pathTestShare("one"), pathTestShare("two")},
		"two incomplete shares": {incompleteShare("one"), incompleteShare("two")},
	}
	for caseName, shares := range cases {
		for refName, ref := range refs {
			t.Run(caseName+" "+refName, func(t *testing.T) {
				ctx, d, lookups := rootEnv(t, shares...)

				_, err := d.GetMD(ctx, ref, nil)

				requireNotFound(t, err)
				require.Zero(t, *lookups, "the repository was asked")
			})
		}
	}
}

// An OCM scope that cannot be read serves nothing, a request without a share name included.
func TestARootRequestWithAnUnreadableOCMScopeIsRefused(t *testing.T) {
	ctx, d, lookups := rootEnv(t)
	ctx = appctx.ContextSetScopes(ctx, map[string]*authpb.Scope{
		"ocmshare:one": {Resource: &types.OpaqueEntry{Decoder: "json", Value: []byte("not json")}},
	})

	_, err := d.GetMD(ctx, &provider.Reference{Path: "/ocm"}, nil)

	requireNotFound(t, err)
	require.Zero(t, *lookups)
}

// What keeps working: one share in the scope is the share of a root request, from the scope or, for an
// older scope that does not carry the share, from the repository by its id; and a caller without an
// OCM scope still goes to the repository.
func TestARootRequestStillFindsTheShareItShould(t *testing.T) {
	t.Run("one complete share, from the scope", func(t *testing.T) {
		ctx, d, lookups := rootEnv(t, pathTestShare("one"))

		_, err := d.GetMD(ctx, &provider.Reference{Path: "/ocm"}, nil)

		require.NoError(t, err)
		require.Zero(t, *lookups)
	})
	t.Run("one complete share next to an incomplete one, from the scope", func(t *testing.T) {
		ctx, d, lookups := rootEnv(t, pathTestShare("one"), incompleteShare("two"))

		_, err := d.GetMD(ctx, &provider.Reference{Path: "/ocm"}, nil)

		require.NoError(t, err)
		require.Zero(t, *lookups)
	})
	t.Run("one incomplete share, from the repository by its id", func(t *testing.T) {
		ctx, d, lookups := rootEnv(t, incompleteShare("one"))

		_, err := d.GetMD(ctx, &provider.Reference{Path: "/ocm"}, nil)

		require.NoError(t, err)
		require.Equal(t, 1, *lookups)
	})
	t.Run("no OCM scope", func(t *testing.T) {
		ctx, d, lookups := rootEnv(t)

		_, err := d.GetMD(ctx, &provider.Reference{Path: "/ocm"}, nil)

		require.NoError(t, err)
		require.NotZero(t, *lookups)
	})
}
