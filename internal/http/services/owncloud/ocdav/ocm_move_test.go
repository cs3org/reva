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

package ocdav

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path"
	"sort"
	"strings"
	"sync"
	"testing"

	authpb "github.com/cs3org/go-cs3apis/cs3/auth/provider/v1beta1"
	gatewayv1beta1 "github.com/cs3org/go-cs3apis/cs3/gateway/v1beta1"
	userv1beta1 "github.com/cs3org/go-cs3apis/cs3/identity/user/v1beta1"
	rpc "github.com/cs3org/go-cs3apis/cs3/rpc/v1beta1"
	ocm "github.com/cs3org/go-cs3apis/cs3/sharing/ocm/v1beta1"
	providerv1beta1 "github.com/cs3org/go-cs3apis/cs3/storage/provider/v1beta1"
	mockgateway "github.com/cs3org/go-cs3apis/mocks/github.com/cs3org/go-cs3apis/cs3/gateway/v1beta1"
	"github.com/cs3org/reva/v3/pkg/auth/scope"
	ocmshare "github.com/cs3org/reva/v3/pkg/ocm/share"
	"github.com/cs3org/reva/v3/pkg/permissions"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
)

const (
	ocmTestShareID = "share-one"
	ocmTestSecret  = "legacy-secret"
	// three base64url segments: the route takes it for an exchanged token
	ocmTestJWT = "e30.e30.e30"
)

// ocmMode is one way a remote server can address and authenticate an OCM share.
type ocmMode struct {
	name string
	// url builds the path a client uses for a resource inside the share
	url    func(rel string) string
	auth   func(r *http.Request)
	scopes func(t *testing.T, share *ocm.Share) map[string]*authpb.Scope
	// prefix is where the share lives below the OCM namespace
	prefix string
}

func ocmModes() []ocmMode {
	secretScopes := func(t *testing.T, share *ocm.Share) map[string]*authpb.Scope {
		share.Token = ocmTestSecret
		s, err := scope.AddOCMShareScope(share, authpb.Role_ROLE_EDITOR, nil)
		require.NoError(t, err)
		return s
	}
	return []ocmMode{
		{
			// Nextcloud and ownCloud 10: the secret is the Basic username, the URL has no share
			name:   "legacy basic secret",
			url:    func(rel string) string { return "/dav/ocm/" + rel },
			auth:   func(r *http.Request) { r.SetBasicAuth(ocmTestSecret, "") },
			scopes: secretScopes,
			prefix: "/ocm/" + ocmTestSecret,
		},
		{
			name:   "bearer secret",
			url:    func(rel string) string { return "/dav/ocm/" + ocmTestShareID + "/" + rel },
			auth:   func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+ocmTestSecret) },
			scopes: secretScopes,
			prefix: "/ocm/" + ocmTestSecret,
		},
		{
			name: "exchanged token",
			url:  func(rel string) string { return "/dav/ocm/" + ocmTestShareID + "/" + rel },
			auth: func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+ocmTestJWT) },
			scopes: func(t *testing.T, share *ocm.Share) map[string]*authpb.Scope {
				s, err := scope.AddCodeFlowOCMShareScope(share, authpb.Role_ROLE_EDITOR, nil)
				require.NoError(t, err)
				return s
			},
			prefix: "/ocm/" + ocmTestShareID,
		},
	}
}

// ocmOwnerGateway stands in for the owner's gateway. Like the gateway it applies
// the scope of the token to every request, so a path outside the share is refused.
type ocmOwnerGateway struct {
	mu    sync.Mutex
	infos map[string]*providerv1beta1.ResourceInfo
	moves []*providerv1beta1.MoveRequest
	stats []string
	// deletes and creates are what reached the owner; a path in failCreate is refused by the owner's storage
	deletes    []string
	creates    []string
	failCreate map[string]bool
	downloads  int
}

func newOCMOwnerGateway(t *testing.T, mode ocmMode) *ocmOwnerGateway {
	t.Helper()
	user := &userv1beta1.User{Id: &userv1beta1.UserId{
		OpaqueId: "guest", Idp: "remote.example", Type: userv1beta1.UserType_USER_TYPE_FEDERATED,
	}}
	share := &ocm.Share{
		Id:         &ocm.ShareId{OpaqueId: ocmTestShareID},
		ResourceId: &providerv1beta1.ResourceId{StorageId: "stor", OpaqueId: "res"},
		Creator:    &userv1beta1.UserId{OpaqueId: "owner", Idp: "local.example"},
		// an Editor share: the methods and rights are what the scope reads on a branch that checks them
		AccessMethods: []*ocm.AccessMethod{ocmshare.NewWebDavAccessMethod(permissions.NewEditorRole().CS3ResourcePermissions(), nil, nil)},
	}
	scopes := mode.scopes(t, share)

	owner := &ocmOwnerGateway{infos: map[string]*providerv1beta1.ResourceInfo{}, failCreate: map[string]bool{}}
	info := func(p string, typ providerv1beta1.ResourceType) {
		owner.infos[p] = &providerv1beta1.ResourceInfo{
			Id:       &providerv1beta1.ResourceId{StorageId: "stor", OpaqueId: p},
			Path:     p,
			Type:     typ,
			Etag:     "etag",
			MimeType: "text/plain",
		}
	}
	// the owner's storage knows the share under its id and under its secret
	info("/ocm/"+ocmTestShareID, providerv1beta1.ResourceType_RESOURCE_TYPE_CONTAINER)
	info("/ocm/"+ocmTestSecret, providerv1beta1.ResourceType_RESOURCE_TYPE_CONTAINER)
	info(mode.prefix+"/made.txt", providerv1beta1.ResourceType_RESOURCE_TYPE_FILE)
	info(mode.prefix+"/exists.txt", providerv1beta1.ResourceType_RESOURCE_TYPE_FILE)
	info(mode.prefix+"/dir", providerv1beta1.ResourceType_RESOURCE_TYPE_CONTAINER)
	info(mode.prefix+"/dir/sub", providerv1beta1.ResourceType_RESOURCE_TYPE_CONTAINER)
	info(mode.prefix+"/dir/z.txt", providerv1beta1.ResourceType_RESOURCE_TYPE_FILE)

	ok := &rpc.Status{Code: rpc.Code_CODE_OK}
	denied := &rpc.Status{Code: rpc.Code_CODE_PERMISSION_DENIED}
	gw := mockgateway.NewMockGatewayAPIClient(t)
	stampGateway(gw)
	gw.EXPECT().Authenticate(mock.Anything, mock.Anything).Return(
		&gatewayv1beta1.AuthenticateResponse{Status: ok, User: user, Token: "access-token"}, nil).Maybe()
	// a legacy request does not carry the share, the route looks it up by secret
	gw.EXPECT().GetOCMShareByToken(mock.Anything, mock.Anything).Return(
		&ocm.GetOCMShareByTokenResponse{Status: ok, Share: share}, nil).Maybe()
	gw.EXPECT().Stat(mock.Anything, mock.Anything).RunAndReturn(
		func(ctx context.Context, req *providerv1beta1.StatRequest, _ ...grpc.CallOption) (*providerv1beta1.StatResponse, error) {
			if allowed, err := scope.VerifyScope(ctx, scopes, req); err != nil || !allowed {
				return &providerv1beta1.StatResponse{Status: denied}, err
			}
			owner.mu.Lock()
			defer owner.mu.Unlock()
			owner.stats = append(owner.stats, req.GetRef().GetPath())
			if i, found := owner.infos[req.GetRef().GetPath()]; found {
				return &providerv1beta1.StatResponse{Status: ok, Info: i}, nil
			}
			return &providerv1beta1.StatResponse{Status: &rpc.Status{Code: rpc.Code_CODE_NOT_FOUND}}, nil
		}).Maybe()
	gw.EXPECT().Move(mock.Anything, mock.Anything).RunAndReturn(
		func(ctx context.Context, req *providerv1beta1.MoveRequest, _ ...grpc.CallOption) (*providerv1beta1.MoveResponse, error) {
			if allowed, err := scope.VerifyScope(ctx, scopes, req); err != nil || !allowed {
				return &providerv1beta1.MoveResponse{Status: denied}, err
			}
			owner.mu.Lock()
			defer owner.mu.Unlock()
			owner.moves = append(owner.moves, req)
			if i, found := owner.infos[req.GetSource().GetPath()]; found {
				delete(owner.infos, req.GetSource().GetPath())
				i.Path = req.GetDestination().GetPath()
				owner.infos[i.Path] = i
			}
			return &providerv1beta1.MoveResponse{Status: ok}, nil
		}).Maybe()
	gw.EXPECT().Delete(mock.Anything, mock.Anything).RunAndReturn(
		func(ctx context.Context, req *providerv1beta1.DeleteRequest, _ ...grpc.CallOption) (*providerv1beta1.DeleteResponse, error) {
			if allowed, err := scope.VerifyScope(ctx, scopes, req); err != nil || !allowed {
				return &providerv1beta1.DeleteResponse{Status: denied}, err
			}
			owner.mu.Lock()
			defer owner.mu.Unlock()
			owner.deletes = append(owner.deletes, req.GetRef().GetPath())
			delete(owner.infos, req.GetRef().GetPath())
			return &providerv1beta1.DeleteResponse{Status: ok}, nil
		}).Maybe()
	gw.EXPECT().CreateContainer(mock.Anything, mock.Anything).RunAndReturn(
		func(ctx context.Context, req *providerv1beta1.CreateContainerRequest, _ ...grpc.CallOption) (*providerv1beta1.CreateContainerResponse, error) {
			if allowed, err := scope.VerifyScope(ctx, scopes, req); err != nil || !allowed {
				return &providerv1beta1.CreateContainerResponse{Status: denied}, err
			}
			owner.mu.Lock()
			defer owner.mu.Unlock()
			owner.creates = append(owner.creates, req.GetRef().GetPath())
			if owner.failCreate[req.GetRef().GetPath()] {
				return &providerv1beta1.CreateContainerResponse{Status: &rpc.Status{Code: rpc.Code_CODE_INTERNAL}}, nil
			}
			info(req.GetRef().GetPath(), providerv1beta1.ResourceType_RESOURCE_TYPE_CONTAINER)
			return &providerv1beta1.CreateContainerResponse{Status: ok}, nil
		}).Maybe()
	gw.EXPECT().ListContainer(mock.Anything, mock.Anything).RunAndReturn(
		func(ctx context.Context, req *providerv1beta1.ListContainerRequest, _ ...grpc.CallOption) (*providerv1beta1.ListContainerResponse, error) {
			if allowed, err := scope.VerifyScope(ctx, scopes, req); err != nil || !allowed {
				return &providerv1beta1.ListContainerResponse{Status: denied}, err
			}
			owner.mu.Lock()
			defer owner.mu.Unlock()
			var children []*providerv1beta1.ResourceInfo
			for p, i := range owner.infos {
				if path.Dir(p) == req.GetRef().GetPath() {
					children = append(children, i)
				}
			}
			sort.Slice(children, func(a, b int) bool { return children[a].Path < children[b].Path })
			return &providerv1beta1.ListContainerResponse{Status: ok, Infos: children}, nil
		}).Maybe()
	// the copy itself is out of reach of this test: it stops at the download
	gw.EXPECT().InitiateFileDownload(mock.Anything, mock.Anything).RunAndReturn(
		func(context.Context, *providerv1beta1.InitiateFileDownloadRequest, ...grpc.CallOption) (*gatewayv1beta1.InitiateFileDownloadResponse, error) {
			owner.mu.Lock()
			defer owner.mu.Unlock()
			owner.downloads++
			return &gatewayv1beta1.InitiateFileDownloadResponse{Status: &rpc.Status{Code: rpc.Code_CODE_INTERNAL}}, nil
		}).Maybe()
	return owner
}

func serveOCMRequest(t *testing.T, mode ocmMode, method, rel, destination string) *httptest.ResponseRecorder {
	t.Helper()
	return serveOCMRequestWith(t, mode, method, rel, destination, nil)
}

func serveOCMRequestWith(t *testing.T, mode ocmMode, method, rel, destination string, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	handler := &DavHandler{}
	require.NoError(t, handler.init(&Config{GatewaySvc: "unused", OCMNamespace: "/ocm"}))
	r := httptest.NewRequest(method, mode.url(rel), nil)
	r.Header.Set(HeaderDestination, destination)
	for k, v := range headers {
		r.Header.Set(k, v)
	}
	mode.auth(r)
	rec := httptest.NewRecorder()
	davRouter(t, &svc{c: &Config{GatewaySvc: "unused"}, davHandler: handler}).ServeHTTP(rec, r)
	return rec
}

// TestOCMMoveStaysInsideShare moves a file inside a folder share. The source and
// the destination have to reach the owner under the same share, whatever way the
// remote server addressed the share: before, the destination of a legacy request
// lost the share and the owner refused it.
func TestOCMMoveStaysInsideShare(t *testing.T) {
	for _, mode := range ocmModes() {
		t.Run(mode.name, func(t *testing.T) {
			owner := newOCMOwnerGateway(t, mode)

			rec := serveOCMRequest(t, mode, MethodMove, "made.txt", "https://remote.example"+mode.url("renamed.txt"))

			require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
			require.Len(t, owner.moves, 1)
			require.Equal(t, mode.prefix+"/made.txt", owner.moves[0].GetSource().GetPath())
			require.Equal(t, mode.prefix+"/renamed.txt", owner.moves[0].GetDestination().GetPath())
		})
	}
}

// TestOCMCopyDestinationStaysInsideShare checks the destination of a COPY, which
// is built the same way as the one of a MOVE. The copy stops at the download.
func TestOCMCopyDestinationStaysInsideShare(t *testing.T) {
	for _, mode := range ocmModes() {
		t.Run(mode.name, func(t *testing.T) {
			owner := newOCMOwnerGateway(t, mode)

			rec := serveOCMRequest(t, mode, MethodCopy, "made.txt", "https://remote.example"+mode.url("copy.txt"))

			require.NotEqual(t, http.StatusForbidden, rec.Code, rec.Body.String())
			require.Contains(t, owner.stats, mode.prefix+"/copy.txt", "the owner was never asked about the destination")
		})
	}
}

// TestOCMMoveRefusesDestinationOutsideShare sends destinations that are not in
// the share: another share, another part of the server. The answer is 403 and
// the owner is never asked to move anything.
func TestOCMMoveRefusesDestinationOutsideShare(t *testing.T) {
	for _, mode := range ocmModes() {
		for name, destination := range map[string]string{
			"another endpoint": "https://remote.example/dav/files/guest/stolen.txt",
			"another share":    "https://remote.example/dav/ocm/share-two/stolen.txt",
		} {
			if mode.name == "legacy basic secret" && name == "another share" {
				// the secret is the share: the URL has no share to compare
				continue
			}
			t.Run(mode.name+"/"+name, func(t *testing.T) {
				owner := newOCMOwnerGateway(t, mode)

				rec := serveOCMRequest(t, mode, MethodMove, "made.txt", destination)

				require.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
				require.Empty(t, owner.moves)
			})
		}
	}
}

// TestOCMMoveDotDotStaysInsideShare checks that a destination with dot-dot
// segments cannot climb out of the share.
func TestOCMMoveDotDotStaysInsideShare(t *testing.T) {
	for _, mode := range ocmModes() {
		t.Run(mode.name, func(t *testing.T) {
			owner := newOCMOwnerGateway(t, mode)

			serveOCMRequest(t, mode, MethodMove, "made.txt", "https://remote.example"+path.Dir(mode.url("x"))+"/../../../other/x.txt")

			for _, m := range owner.moves {
				require.True(t, strings.HasPrefix(m.GetDestination().GetPath(), mode.prefix+"/"), "destination %q left the share", m.GetDestination().GetPath())
			}
		})
	}
}

// A MOVE or COPY onto an existing destination does not delete the destination first: the owner
// could still refuse the move, and the old file would be gone. Replacing needs the owner's storage
// to do it in one step, which a share cannot ask for, so the request is refused with 412.
func TestOCMMoveAndCopyDoNotDeleteAnExistingDestination(t *testing.T) {
	for _, mode := range ocmModes() {
		for _, method := range []string{"MOVE", "COPY"} {
			for name, headers := range map[string]map[string]string{"default overwrite": nil, "overwrite T": {HeaderOverwrite: "T"}, "overwrite F": {HeaderOverwrite: "F"}} {
				t.Run(mode.name+" "+method+" "+name, func(t *testing.T) {
					owner := newOCMOwnerGateway(t, mode)

					rec := serveOCMRequestWith(t, mode, method, "made.txt", "http://remote.example"+mode.url("exists.txt"), headers)

					require.Equal(t, http.StatusPreconditionFailed, rec.Code)
					require.Empty(t, owner.deletes)
					require.Empty(t, owner.moves)
					require.Contains(t, owner.infos, mode.prefix+"/exists.txt")
				})
			}
		}
	}
}

// When the owner's storage refuses to create the folder, the copy fails and says so. It did answer
// 201 and went on with the children.
func TestOCMFolderCopyFailsWhenTheOwnerRefusesAFolder(t *testing.T) {
	for _, mode := range ocmModes() {
		t.Run(mode.name+" top folder", func(t *testing.T) {
			owner := newOCMOwnerGateway(t, mode)
			owner.failCreate[mode.prefix+"/dir-copy"] = true

			rec := serveOCMRequest(t, mode, "COPY", "dir", "http://remote.example"+mode.url("dir-copy"))

			require.GreaterOrEqual(t, rec.Code, 400, "the copy did not happen: %d", rec.Code)
			require.Equal(t, []string{mode.prefix + "/dir-copy"}, owner.creates, "no child is tried after a failed folder")
		})
		t.Run(mode.name+" folder below", func(t *testing.T) {
			owner := newOCMOwnerGateway(t, mode)
			owner.failCreate[mode.prefix+"/dir-copy/sub"] = true

			rec := serveOCMRequest(t, mode, "COPY", "dir", "http://remote.example"+mode.url("dir-copy"))

			require.GreaterOrEqual(t, rec.Code, 400, "the copy did not complete: %d", rec.Code)
			require.Zero(t, owner.downloads, "the other children are not copied after the failure")
		})
	}
}
