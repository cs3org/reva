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

// pathEnv sets up the owner's gateway for a driver that holds one share, "one", in the token scope. The
// shared resource is /eos/owner/res-one, a folder or a file, with a sibling folder next to it that no
// share covers. It records what reaches the owner's storage.
func pathEnv(t *testing.T, file bool) (context.Context, *driver, *[]string, *[]string) {
	t.Helper()
	return pathEnvScoped(t, file, pathTestShare("one"))
}

// pathTestShare is a complete share: the scope can carry it as it is.
func pathTestShare(id string) *ocmv1beta1.Share {
	return &ocmv1beta1.Share{
		Id:         &ocmv1beta1.ShareId{OpaqueId: id},
		Token:      "token-" + id,
		ResourceId: &provider.ResourceId{StorageId: "stor", OpaqueId: "res-" + id},
		Creator:    &userpb.UserId{OpaqueId: "owner", Idp: "local.example"},
		AccessMethods: []*ocmv1beta1.AccessMethod{{
			Term: &ocmv1beta1.AccessMethod_WebdavOptions{
				WebdavOptions: &ocmv1beta1.WebDAVAccessMethod{Permissions: &provider.ResourcePermissions{Stat: true, Delete: true}},
			},
		}},
	}
}

// pathEnvScoped is pathEnv with the given share in the token scope, or no scope at all when it is nil. Shares "one"
// and "two" both exist in the owner's repository, so a request can name either.
func pathEnvScoped(t *testing.T, file bool, scoped *ocmv1beta1.Share) (context.Context, *driver, *[]string, *[]string) {
	t.Helper()
	ctx := context.Background()
	if scoped != nil {
		scopes, err := authscope.AddOCMShareScope(scoped, authpb.Role_ROLE_EDITOR, map[string]*authpb.Scope{})
		require.NoError(t, err)
		ctx = appctx.ContextSetScopes(ctx, scopes)
	}

	ok := &rpcv1beta1.Status{Code: rpcv1beta1.Code_CODE_OK}
	typ := provider.ResourceType_RESOURCE_TYPE_CONTAINER
	if file {
		typ = provider.ResourceType_RESOURCE_TYPE_FILE
	}
	var stats, deletes []string
	gw := mockgateway.NewMockGatewayAPIClient(t)
	gw.EXPECT().GetUser(mock.Anything, mock.Anything).Return(
		&userpb.GetUserResponse{Status: ok, User: &userpb.User{Id: &userpb.UserId{OpaqueId: "owner"}, Username: "owner"}}, nil).Maybe()
	gw.EXPECT().Authenticate(mock.Anything, mock.Anything).Return(
		&gateway.AuthenticateResponse{Status: ok, Token: "owner-token", User: &userpb.User{Username: "owner"}}, nil).Maybe()
	gw.EXPECT().GetOCMShare(mock.Anything, mock.Anything).RunAndReturn(
		func(_ context.Context, req *ocmv1beta1.GetOCMShareRequest, _ ...grpc.CallOption) (*ocmv1beta1.GetOCMShareResponse, error) {
			for _, id := range []string{"one", "two"} {
				if req.GetRef().GetId().GetOpaqueId() == id || req.GetRef().GetToken() == "token-"+id {
					return &ocmv1beta1.GetOCMShareResponse{Status: ok, Share: pathTestShare(id)}, nil
				}
			}
			return &ocmv1beta1.GetOCMShareResponse{Status: &rpcv1beta1.Status{Code: rpcv1beta1.Code_CODE_NOT_FOUND}}, nil
		}).Maybe()
	gw.EXPECT().Stat(mock.Anything, mock.Anything).RunAndReturn(
		func(_ context.Context, req *provider.StatRequest, _ ...grpc.CallOption) (*provider.StatResponse, error) {
			ref := req.GetRef()
			if ref.GetResourceId() != nil {
				return &provider.StatResponse{Status: ok, Info: &provider.ResourceInfo{
					Id: ref.GetResourceId(), Type: typ, Path: "/eos/owner/" + ref.GetResourceId().GetOpaqueId(),
				}}, nil
			}
			stats = append(stats, ref.GetPath())
			return &provider.StatResponse{Status: ok, Info: &provider.ResourceInfo{Type: typ, Path: ref.GetPath()}}, nil
		}).Maybe()
	gw.EXPECT().Delete(mock.Anything, mock.Anything).RunAndReturn(
		func(_ context.Context, req *provider.DeleteRequest, _ ...grpc.CallOption) (*provider.DeleteResponse, error) {
			deletes = append(deletes, req.GetRef().GetPath())
			return &provider.DeleteResponse{Status: ok}, nil
		}).Maybe()

	pathTestResolverOnce.Do(func() { service.SetGlobal(pathTestResolver) })
	pathTestResolver.mu.Lock()
	pathTestResolver.gw = gw
	pathTestResolver.mu.Unlock()

	return ctx, &driver{c: &config{}}, &stats, &deletes
}

// A relative path that would leave the shared folder is refused, whichever way it reaches the driver.
func TestSharePathsStayInsideTheShare(t *testing.T) {
	refs := map[string]*provider.Reference{
		"dot dot in the path":          {ResourceId: &provider.ResourceId{OpaqueId: "one"}, Path: "../res-other/secret.txt"},
		"dot dot in the opaque id":     {ResourceId: &provider.ResourceId{OpaqueId: "one:../res-other"}, Path: "secret.txt"},
		"dot dot up to the share root": {ResourceId: &provider.ResourceId{OpaqueId: "one:sub"}, Path: "../../res-other/secret.txt"},
		"only dot dot":                 {ResourceId: &provider.ResourceId{OpaqueId: "one"}, Path: ".."},
		"dot dot after a name":         {ResourceId: &provider.ResourceId{OpaqueId: "one"}, Path: "sub/../../secret.txt"},
	}
	for name, ref := range refs {
		t.Run("delete "+name, func(t *testing.T) {
			ctx, d, _, deletes := pathEnv(t, false)

			err := d.Delete(ctx, ref)

			require.IsType(t, errtypes.NotFound(""), err)
			require.Empty(t, *deletes)
		})
		t.Run("stat "+name, func(t *testing.T) {
			ctx, d, stats, _ := pathEnv(t, false)

			_, err := d.GetMD(ctx, ref, nil)

			require.IsType(t, errtypes.NotFound(""), err)
			require.Empty(t, *stats)
		})
	}
}

func TestSharePathsStayInsideAFileShare(t *testing.T) {
	ctx, d, stats, _ := pathEnv(t, true)

	_, err := d.GetMD(ctx, &provider.Reference{ResourceId: &provider.ResourceId{OpaqueId: "one"}, Path: "../res-other"}, nil)

	require.IsType(t, errtypes.NotFound(""), err)
	require.Empty(t, *stats)
}

// Names that merely look like the parent folder, and paths that dip below a name and come back, stay in the share.
func TestSharePathsKeepLegitimateNames(t *testing.T) {
	for rel, want := range map[string]string{
		"a..b":       "/eos/owner/res-one/a..b",
		"..a":        "/eos/owner/res-one/..a",
		"a..":        "/eos/owner/res-one/a..",
		"...":        "/eos/owner/res-one/...",
		".hidden":    "/eos/owner/res-one/.hidden",
		"sub/a.txt":  "/eos/owner/res-one/sub/a.txt",
		"sub/../a":   "/eos/owner/res-one/a",
		"./sub/./a":  "/eos/owner/res-one/sub/a",
		"sub/a/../.": "/eos/owner/res-one/sub",
	} {
		t.Run(rel, func(t *testing.T) {
			ctx, d, _, deletes := pathEnv(t, false)

			err := d.Delete(ctx, &provider.Reference{ResourceId: &provider.ResourceId{OpaqueId: "one"}, Path: rel})

			require.NoError(t, err)
			require.Equal(t, []string{want}, *deletes)
		})
	}
}

// The share root, and paths below it, keep working for a path reference the way the DAV route sends them.
func TestSharePathsFromTheDAVRoute(t *testing.T) {
	ctx, d, _, deletes := pathEnv(t, false)

	require.NoError(t, d.Delete(ctx, &provider.Reference{Path: "/ocm/one/sub/a.txt"}))
	require.Equal(t, []string{"/eos/owner/res-one/sub/a.txt"}, *deletes)
}

// A request is served for the share the caller is scoped to, not for another share that exists.
func TestRequestsStayWithTheScopedShare(t *testing.T) {
	refs := map[string]*provider.Reference{
		"other share by id in the path":    {Path: "/ocm/two/a.txt"},
		"other share by token in the path": {Path: "/ocm/token-two/a.txt"},
		"other share after a dot dot":      {Path: "/ocm/one/../two/a.txt"},
		"other share by id in the opaque":  {ResourceId: &provider.ResourceId{OpaqueId: "two:sub"}, Path: "a.txt"},
		"other share by token in opaque":   {ResourceId: &provider.ResourceId{OpaqueId: "token-two"}, Path: "a.txt"},
	}
	for name, ref := range refs {
		t.Run(name, func(t *testing.T) {
			ctx, d, _, deletes := pathEnv(t, false)

			err := d.Delete(ctx, ref)

			require.IsType(t, errtypes.NotFound(""), err)
			require.Empty(t, *deletes)
		})
	}
}

// The share's own id and token keep working, and so does the repository lookup where there is nothing to bind to.
func TestSharesStillResolveWhereTheyShould(t *testing.T) {
	t.Run("the scoped share by id and by token", func(t *testing.T) {
		for _, p := range []string{"/ocm/one/a.txt", "/ocm/token-one/a.txt"} {
			ctx, d, _, deletes := pathEnv(t, false)

			require.NoError(t, d.Delete(ctx, &provider.Reference{Path: p}))
			require.Equal(t, []string{"/eos/owner/res-one/a.txt"}, *deletes)
		}
	})
	t.Run("no OCM scope: the repository decides, as for the owner's own services", func(t *testing.T) {
		ctx, d, _, deletes := pathEnvScoped(t, false, nil)

		require.NoError(t, d.Delete(ctx, &provider.Reference{Path: "/ocm/two/a.txt"}))
		require.Equal(t, []string{"/eos/owner/res-two/a.txt"}, *deletes)
	})
	t.Run("an older scope that lacks the share's details: the scoped share is read from the repository", func(t *testing.T) {
		incomplete := &ocmv1beta1.Share{Id: &ocmv1beta1.ShareId{OpaqueId: "one"}, Token: "token-one"}
		ctx, d, _, deletes := pathEnvScoped(t, false, incomplete)

		require.NoError(t, d.Delete(ctx, &provider.Reference{Path: "/ocm/one/a.txt"}))
		require.Equal(t, []string{"/eos/owner/res-one/a.txt"}, *deletes)
	})
	t.Run("an older scope that lacks the share's details does not open the other shares", func(t *testing.T) {
		incomplete := &ocmv1beta1.Share{Id: &ocmv1beta1.ShareId{OpaqueId: "one"}, Token: "token-one"}
		ctx, d, _, deletes := pathEnvScoped(t, false, incomplete)

		err := d.Delete(ctx, &provider.Reference{Path: "/ocm/two/a.txt"})

		require.IsType(t, errtypes.NotFound(""), err)
		require.Empty(t, *deletes)
	})
}

// A scope that holds an OCM share but cannot be read is not the same as no scope: nothing is served for it.
func TestAnUnreadableOCMScopeServesNothing(t *testing.T) {
	_, d, _, deletes := pathEnvScoped(t, false, nil)
	broken := map[string]*authpb.Scope{
		"ocmshare:one": {Resource: &types.OpaqueEntry{Decoder: "json", Value: []byte("not json")}},
	}
	ctx := appctx.ContextSetScopes(context.Background(), broken)

	err := d.Delete(ctx, &provider.Reference{Path: "/ocm/one/a.txt"})

	require.IsType(t, errtypes.NotFound(""), err)
	require.Empty(t, *deletes)
}
