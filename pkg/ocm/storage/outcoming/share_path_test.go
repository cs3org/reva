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
	"sync"
	"testing"

	authpb "github.com/cs3org/go-cs3apis/cs3/auth/provider/v1beta1"
	gateway "github.com/cs3org/go-cs3apis/cs3/gateway/v1beta1"
	userpb "github.com/cs3org/go-cs3apis/cs3/identity/user/v1beta1"
	rpcv1beta1 "github.com/cs3org/go-cs3apis/cs3/rpc/v1beta1"
	ocmv1beta1 "github.com/cs3org/go-cs3apis/cs3/sharing/ocm/v1beta1"
	provider "github.com/cs3org/go-cs3apis/cs3/storage/provider/v1beta1"
	typesv1beta1 "github.com/cs3org/go-cs3apis/cs3/types/v1beta1"
	mockgateway "github.com/cs3org/go-cs3apis/mocks/github.com/cs3org/go-cs3apis/cs3/gateway/v1beta1"
	"github.com/cs3org/reva/v3/pkg/appctx"
	authscope "github.com/cs3org/reva/v3/pkg/auth/scope"
	"github.com/cs3org/reva/v3/pkg/errtypes"
	ocmshare "github.com/cs3org/reva/v3/pkg/ocm/share"
	"github.com/cs3org/reva/v3/pkg/permissions"
	"github.com/cs3org/reva/v3/pkg/service"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
)

// pathResolver hands the test's gateway to service.Gateway.
type pathResolver struct {
	service.Clients
	mu sync.Mutex
	gw gateway.GatewayAPIClient
}

func (r *pathResolver) Gateway(context.Context) (gateway.GatewayAPIClient, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.gw, nil
}

var (
	pathTestResolver     = &pathResolver{}
	pathTestResolverOnce sync.Once
)

func pathTestShare(id string) *ocmv1beta1.Share {
	return &ocmv1beta1.Share{
		Id:         &ocmv1beta1.ShareId{OpaqueId: id},
		Name:       "shared.txt",
		Token:      "token-" + id,
		ResourceId: &provider.ResourceId{StorageId: "stor", OpaqueId: "res-" + id},
		Creator:    &userpb.UserId{OpaqueId: "owner", Idp: "local.example"},
		AccessMethods: []*ocmv1beta1.AccessMethod{{
			Term: &ocmv1beta1.AccessMethod_WebdavOptions{
				WebdavOptions: &ocmv1beta1.WebDAVAccessMethod{Permissions: &provider.ResourcePermissions{Stat: true, Delete: true, Move: true}},
			},
		}},
	}
}

// pathEnv sets up the owner's gateway. Shares "one" and "two" both exist in the repository, which
// also answers an empty id or token with "one". Their resources are /eos/owner/res-one and
// /eos/owner/res-two. It returns the paths that were deleted on the owner's storage, and
// the moves as "source -> destination".
func pathEnv(t *testing.T, typ provider.ResourceType) (*driver, *[]string) {
	t.Helper()
	ok := &rpcv1beta1.Status{Code: rpcv1beta1.Code_CODE_OK}
	var changes []string
	gw := mockgateway.NewMockGatewayAPIClient(t)
	gw.EXPECT().GetUser(mock.Anything, mock.Anything).Return(
		&userpb.GetUserResponse{Status: ok, User: &userpb.User{Username: "owner"}}, nil).Maybe()
	gw.EXPECT().Authenticate(mock.Anything, mock.Anything).Return(
		&gateway.AuthenticateResponse{Status: ok, Token: "owner-token", User: &userpb.User{Username: "owner"}}, nil).Maybe()
	gw.EXPECT().GetOCMShare(mock.Anything, mock.Anything).RunAndReturn(
		func(_ context.Context, req *ocmv1beta1.GetOCMShareRequest, _ ...grpc.CallOption) (*ocmv1beta1.GetOCMShareResponse, error) {
			switch req.GetRef().GetId().GetOpaqueId() + req.GetRef().GetToken() {
			case "", "one", "token-one":
				return &ocmv1beta1.GetOCMShareResponse{Status: ok, Share: pathTestShare("one")}, nil
			case "two", "token-two":
				return &ocmv1beta1.GetOCMShareResponse{Status: ok, Share: pathTestShare("two")}, nil
			}
			return &ocmv1beta1.GetOCMShareResponse{Status: &rpcv1beta1.Status{Code: rpcv1beta1.Code_CODE_NOT_FOUND}}, nil
		}).Maybe()
	gw.EXPECT().Stat(mock.Anything, mock.Anything).RunAndReturn(
		func(_ context.Context, req *provider.StatRequest, _ ...grpc.CallOption) (*provider.StatResponse, error) {
			return &provider.StatResponse{Status: ok, Info: &provider.ResourceInfo{
				Type: typ, Size: 10, Path: "/eos/owner/" + req.GetRef().GetResourceId().GetOpaqueId(),
			}}, nil
		}).Maybe()
	gw.EXPECT().Delete(mock.Anything, mock.Anything).RunAndReturn(
		func(_ context.Context, req *provider.DeleteRequest, _ ...grpc.CallOption) (*provider.DeleteResponse, error) {
			changes = append(changes, req.GetRef().GetPath())
			return &provider.DeleteResponse{Status: ok}, nil
		}).Maybe()
	gw.EXPECT().Move(mock.Anything, mock.Anything).RunAndReturn(
		func(_ context.Context, req *provider.MoveRequest, _ ...grpc.CallOption) (*provider.MoveResponse, error) {
			changes = append(changes, req.GetSource().GetPath()+" -> "+req.GetDestination().GetPath())
			return &provider.MoveResponse{Status: ok}, nil
		}).Maybe()

	pathTestResolverOnce.Do(func() { service.SetGlobal(pathTestResolver) })
	pathTestResolver.mu.Lock()
	pathTestResolver.gw = gw
	pathTestResolver.mu.Unlock()

	return &driver{c: &config{}}, &changes
}

type addScope func(*ocmv1beta1.Share, authpb.Role, map[string]*authpb.Scope) (map[string]*authpb.Scope, error)

func scopedContext(t *testing.T, add addScope, shares ...*ocmv1beta1.Share) context.Context {
	t.Helper()
	var scopes map[string]*authpb.Scope
	var err error
	for _, s := range shares {
		scopes, err = add(s, authpb.Role_ROLE_EDITOR, scopes)
		require.NoError(t, err)
	}
	return appctx.ContextSetScopes(context.Background(), scopes)
}

// requireDeleted changes ref and checks which path that was on the owner's storage. An empty want
// means that the share does not have it: not found, and the owner's storage is not touched.
func requireDeleted(ctx context.Context, t *testing.T, typ provider.ResourceType, ref *provider.Reference, want string) {
	t.Helper()
	d, changes := pathEnv(t, typ)
	err := d.Delete(ctx, ref)
	if want == "" {
		require.IsType(t, errtypes.NotFound(""), err)
		require.Empty(t, *changes)
		return
	}
	require.NoError(t, err)
	require.Equal(t, []string{want}, *changes)
}

// A request reaches the shares in the scope of its token and nothing else.
func TestRequestsStayInTheScopedShare(t *testing.T) {
	// a scope from an older token names the share, the rest is read from the repository
	older := func(id string) *ocmv1beta1.Share {
		return &ocmv1beta1.Share{Id: &ocmv1beta1.ShareId{OpaqueId: id}, Token: "token-" + id}
	}
	one := scopedContext(t, authscope.AddOCMShareScope, pathTestShare("one"))
	both := scopedContext(t, authscope.AddCodeFlowOCMShareScope, pathTestShare("one"), pathTestShare("two"))
	olderTwo := scopedContext(t, authscope.AddOCMShareScope, older("two"))
	unreadable := appctx.ContextSetScopes(context.Background(), map[string]*authpb.Scope{
		"ocmshare:one": {Resource: &typesv1beta1.OpaqueEntry{Decoder: "json", Value: []byte("not json")}},
	})
	byID := func(id, p string) *provider.Reference {
		return &provider.Reference{ResourceId: &provider.ResourceId{OpaqueId: id}, Path: p}
	}

	for name, tc := range map[string]struct {
		ctx  context.Context
		ref  *provider.Reference
		want string
	}{
		"share by id":                   {one, &provider.Reference{Path: "/ocm/one/sub/a.txt"}, "/eos/owner/res-one/sub/a.txt"},
		"share by token":                {one, &provider.Reference{Path: "/ocm/token-one/a.txt"}, "/eos/owner/res-one/a.txt"},
		"no share named":                {one, &provider.Reference{Path: "/ocm"}, "/eos/owner/res-one"},
		"dot dot in the path":           {one, byID("one", "../res-other/a.txt"), ""},
		"dot dot in the opaque id":      {one, byID("one:../res-other", "a.txt"), ""},
		"other share by id":             {one, &provider.Reference{Path: "/ocm/two/a.txt"}, ""},
		"other share by token":          {one, &provider.Reference{Path: "/ocm/token-two/a.txt"}, ""},
		"other share by resource id":    {one, byID("two:sub", "a.txt"), ""},
		"two shares, none named":        {both, &provider.Reference{Path: "/ocm"}, ""},
		"older scope":                   {olderTwo, &provider.Reference{Path: "/ocm/two/a.txt"}, "/eos/owner/res-two/a.txt"},
		"older scope, share by token":   {olderTwo, &provider.Reference{Path: "/ocm/token-two/a.txt"}, "/eos/owner/res-two/a.txt"},
		"older scope, none named":       {olderTwo, &provider.Reference{Path: "/ocm"}, "/eos/owner/res-two"},
		"older scope, other share":      {olderTwo, &provider.Reference{Path: "/ocm/one/a.txt"}, ""},
		"unreadable scope":              {unreadable, &provider.Reference{Path: "/ocm/one/a.txt"}, ""},
		"unreadable scope, none named":  {unreadable, &provider.Reference{Path: "/ocm"}, ""},
		"no OCM scope, the owner's own": {context.Background(), &provider.Reference{Path: "/ocm/two/a.txt"}, "/eos/owner/res-two/a.txt"},
	} {
		t.Run(name, func(t *testing.T) {
			requireDeleted(tc.ctx, t, provider.ResourceType_RESOURCE_TYPE_CONTAINER, tc.ref, tc.want)
		})
	}
}

// The owner renamed the shared file from shared.txt to res-one. Both logins know the old name.
func TestNamesInAFileShare(t *testing.T) {
	for login, add := range map[string]addScope{
		"secret":    authscope.AddOCMShareScope,
		"code flow": authscope.AddCodeFlowOCMShareScope,
	} {
		for rel, want := range map[string]string{
			"":            "/eos/owner/res-one",
			"/shared.txt": "/eos/owner/res-one",
			"/res-one":    "/eos/owner/res-one",
			"/other.txt":  "",
		} {
			t.Run(login+" "+rel, func(t *testing.T) {
				ctx := scopedContext(t, add, pathTestShare("one"))
				requireDeleted(ctx, t, provider.ResourceType_RESOURCE_TYPE_FILE, &provider.Reference{Path: "/ocm/one" + rel}, want)
			})
		}
	}
}

func TestMoveInAShare(t *testing.T) {
	const folder, file = provider.ResourceType_RESOURCE_TYPE_CONTAINER, provider.ResourceType_RESOURCE_TYPE_FILE
	for name, tc := range map[string]struct {
		typ      provider.ResourceType
		from, to string
		err      error
	}{
		"inside the folder":       {folder, "/ocm/one/a.txt", "/ocm/one/sub/a.txt", nil},
		"to another share":        {folder, "/ocm/one/a.txt", "/ocm/two/b.txt", errtypes.PermissionDenied("")},
		"the share itself":        {folder, "/ocm/one", "/ocm/one/a.txt", errtypes.PermissionDenied("")},
		"onto the share itself":   {folder, "/ocm/one/a.txt", "/ocm/one", errtypes.PermissionDenied("")},
		"out of the share":        {folder, "/ocm/one/a.txt", "/ocm/one/../x", errtypes.NotFound("")},
		"a shared file, new name": {file, "/ocm/one/shared.txt", "/ocm/one/b.txt", errtypes.NotFound("")},
	} {
		t.Run(name, func(t *testing.T) {
			d, changes := pathEnv(t, tc.typ)
			ctx := scopedContext(t, authscope.AddOCMShareScope, pathTestShare("one"), pathTestShare("two"))

			err := d.Move(ctx, &provider.Reference{Path: tc.from}, &provider.Reference{Path: tc.to})

			if tc.err != nil {
				require.IsType(t, tc.err, err)
				require.Empty(t, *changes)
				return
			}
			require.NoError(t, err)
			require.Equal(t, []string{"/eos/owner/res-one/a.txt -> /eos/owner/res-one/sub/a.txt"}, *changes)
			// read twice, the two paths could belong to different places when the owner moves the folder in between
			pathTestResolver.gw.(*mockgateway.MockGatewayAPIClient).AssertNumberOfCalls(t, "Stat", 1)
		})
	}
}

// The rights of the web app say nothing about WebDAV.
func TestMoveNeedsTheMoveRight(t *testing.T) {
	d, changes := pathEnv(t, provider.ResourceType_RESOURCE_TYPE_CONTAINER)
	share := pathTestShare("one")
	share.AccessMethods = []*ocmv1beta1.AccessMethod{
		ocmshare.NewWebappAccessMethod(permissions.NewEditorRole().CS3ResourcePermissions(), nil),
		ocmshare.NewWebDavAccessMethod(permissions.NewViewerRole().CS3ResourcePermissions(), nil, nil),
	}

	err := d.Move(scopedContext(t, authscope.AddOCMShareScope, share), &provider.Reference{Path: "/ocm/one/a.txt"}, &provider.Reference{Path: "/ocm/one/b.txt"})

	require.IsType(t, errtypes.PermissionDenied(""), err)
	require.Empty(t, *changes)
}
