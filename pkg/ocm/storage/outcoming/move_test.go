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
	mockgateway "github.com/cs3org/go-cs3apis/mocks/github.com/cs3org/go-cs3apis/cs3/gateway/v1beta1"
	"github.com/cs3org/reva/v3/pkg/appctx"
	authscope "github.com/cs3org/reva/v3/pkg/auth/scope"
	"github.com/cs3org/reva/v3/pkg/errtypes"
	"github.com/cs3org/reva/v3/pkg/service"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
)

func moveTestShare(id string) *ocmv1beta1.Share {
	return &ocmv1beta1.Share{
		Id:         &ocmv1beta1.ShareId{OpaqueId: id},
		Token:      "token-" + id,
		ResourceId: &provider.ResourceId{StorageId: "stor", OpaqueId: "res-" + id},
		Creator:    &userpb.UserId{OpaqueId: "owner", Idp: "local.example"},
		AccessMethods: []*ocmv1beta1.AccessMethod{{
			Term: &ocmv1beta1.AccessMethod_WebdavOptions{
				WebdavOptions: &ocmv1beta1.WebDAVAccessMethod{Permissions: &provider.ResourcePermissions{Stat: true}},
			},
		}},
	}
}

// moveEnv sets up the owner's gateway for a driver that holds the given shares in
// the token scope. Every share resource is a folder, or a file when files says so.
func moveEnv(t *testing.T, files bool, shares ...string) (context.Context, *driver, *[]*provider.MoveRequest) {
	t.Helper()
	return moveEnvRoots(t, files, func(call int, id string) string { return "/eos/owner/" + id }, shares...)
}

// moveEnvRoots is moveEnv where the owner's storage names the share root through root: call counts
// the times the root was read, so a test can have the owner relocate the folder in between.
func moveEnvRoots(t *testing.T, files bool, root func(call int, id string) string, shares ...string) (context.Context, *driver, *[]*provider.MoveRequest) {
	t.Helper()
	scopes := map[string]*authpb.Scope{}
	for _, id := range shares {
		var err error
		scopes, err = authscope.AddOCMShareScope(moveTestShare(id), authpb.Role_ROLE_EDITOR, scopes)
		require.NoError(t, err)
	}

	ok := &rpcv1beta1.Status{Code: rpcv1beta1.Code_CODE_OK}
	typ := provider.ResourceType_RESOURCE_TYPE_CONTAINER
	if files {
		typ = provider.ResourceType_RESOURCE_TYPE_FILE
	}
	var moves []*provider.MoveRequest
	reads := map[string]int{}
	gw := mockgateway.NewMockGatewayAPIClient(t)
	gw.EXPECT().GetUser(mock.Anything, mock.Anything).Return(
		&userpb.GetUserResponse{Status: ok, User: &userpb.User{Id: &userpb.UserId{OpaqueId: "owner"}, Username: "owner"}}, nil).Maybe()
	gw.EXPECT().Authenticate(mock.Anything, mock.MatchedBy(func(r *gateway.AuthenticateRequest) bool {
		return r.GetType() == "machine" && r.GetClientId() == "owner"
	})).Return(&gateway.AuthenticateResponse{Status: ok, Token: "owner-token", User: &userpb.User{Username: "owner"}}, nil).Maybe()
	gw.EXPECT().Stat(mock.Anything, mock.Anything).RunAndReturn(
		func(_ context.Context, req *provider.StatRequest, _ ...grpc.CallOption) (*provider.StatResponse, error) {
			id := req.GetRef().GetResourceId().GetOpaqueId()
			reads[id]++
			return &provider.StatResponse{Status: ok, Info: &provider.ResourceInfo{
				Id: req.GetRef().GetResourceId(), Type: typ, Path: root(reads[id], id),
			}}, nil
		}).Maybe()
	gw.EXPECT().Move(mock.Anything, mock.Anything).RunAndReturn(
		func(_ context.Context, req *provider.MoveRequest, _ ...grpc.CallOption) (*provider.MoveResponse, error) {
			moves = append(moves, req)
			return &provider.MoveResponse{Status: ok}, nil
		}).Maybe()

	// one resolver per package, shared with the share path tests: the first one installed wins
	pathTestResolverOnce.Do(func() { service.SetGlobal(pathTestResolver) })
	pathTestResolver.mu.Lock()
	pathTestResolver.gw = gw
	pathTestResolver.mu.Unlock()

	return appctx.ContextSetScopes(context.Background(), scopes), &driver{c: &config{}}, &moves
}

func TestMoveInsideFolderShare(t *testing.T) {
	ctx, d, moves := moveEnv(t, false, "one")

	err := d.Move(ctx, &provider.Reference{Path: "/ocm/one/a.txt"}, &provider.Reference{Path: "/ocm/one/sub/a.txt"})

	require.NoError(t, err)
	require.Len(t, *moves, 1)
	require.Equal(t, "/eos/owner/res-one/a.txt", (*moves)[0].GetSource().GetPath())
	require.Equal(t, "/eos/owner/res-one/sub/a.txt", (*moves)[0].GetDestination().GetPath())
}

func TestMoveAcrossSharesIsRefused(t *testing.T) {
	ctx, d, moves := moveEnv(t, false, "one", "two")

	err := d.Move(ctx, &provider.Reference{Path: "/ocm/one/a.txt"}, &provider.Reference{Path: "/ocm/two/a.txt"})

	require.IsType(t, errtypes.PermissionDenied(""), err)
	require.Empty(t, *moves)
}

func TestMoveOfTheShareRootIsRefused(t *testing.T) {
	for name, refs := range map[string][2]string{
		"source":      {"/ocm/one", "/ocm/one/a.txt"},
		"destination": {"/ocm/one/a.txt", "/ocm/one"},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, d, moves := moveEnv(t, false, "one")

			err := d.Move(ctx, &provider.Reference{Path: refs[0]}, &provider.Reference{Path: refs[1]})

			require.IsType(t, errtypes.PermissionDenied(""), err)
			require.Empty(t, *moves)
		})
	}
}

// A share of one file has nothing to move: every name below it is the file itself.
func TestMoveInsideFileShareIsRefused(t *testing.T) {
	ctx, d, moves := moveEnv(t, true, "one")

	err := d.Move(ctx, &provider.Reference{Path: "/ocm/one/a.txt"}, &provider.Reference{Path: "/ocm/one/b.txt"})

	require.IsType(t, errtypes.PermissionDenied(""), err)
	require.Empty(t, *moves)
}

// Both ends of a move are taken from one reading of the share root. When the owner relocates the
// shared folder while the request is being resolved, the source and the destination still belong
// to the same place.
func TestMoveReadsTheShareRootOnce(t *testing.T) {
	ctx, d, moves := moveEnvRoots(t, false, func(call int, id string) string {
		if call == 1 {
			return "/eos/owner/" + id
		}
		return "/eos/elsewhere/" + id
	}, "one")

	err := d.Move(ctx, &provider.Reference{Path: "/ocm/one/a.txt"}, &provider.Reference{Path: "/ocm/one/sub/a.txt"})

	require.NoError(t, err)
	require.Len(t, *moves, 1)
	require.Equal(t, "/eos/owner/res-one/a.txt", (*moves)[0].GetSource().GetPath())
	require.Equal(t, "/eos/owner/res-one/sub/a.txt", (*moves)[0].GetDestination().GetPath())
}

// A name that climbs out of the share is not a name inside it, on either end of the move.
func TestMoveDoesNotLeaveTheShare(t *testing.T) {
	for name, refs := range map[string][2]string{
		"source":                 {"/ocm/one/../x", "/ocm/one/b.txt"},
		"destination":            {"/ocm/one/a.txt", "/ocm/one/../x"},
		"destination below":      {"/ocm/one/a.txt", "/ocm/one/sub/../../x"},
		"destination far above":  {"/ocm/one/a.txt", "/ocm/one/../../../x"},
		"source by resource id":  {"", "/ocm/one/b.txt"},
		"destination by id path": {"/ocm/one/a.txt", ""},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, d, moves := moveEnv(t, false, "one")
			ref := func(p string) *provider.Reference {
				if p == "" {
					return &provider.Reference{ResourceId: &provider.ResourceId{StorageId: "stor", OpaqueId: "one:../../x"}}
				}
				return &provider.Reference{Path: p}
			}

			err := d.Move(ctx, ref(refs[0]), ref(refs[1]))

			require.IsType(t, errtypes.NotFound(""), err)
			require.Empty(t, *moves)
		})
	}
}
