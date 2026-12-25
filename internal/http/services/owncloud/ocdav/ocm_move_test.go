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
	"testing"

	authpb "github.com/cs3org/go-cs3apis/cs3/auth/provider/v1beta1"
	gatewayv1beta1 "github.com/cs3org/go-cs3apis/cs3/gateway/v1beta1"
	userv1beta1 "github.com/cs3org/go-cs3apis/cs3/identity/user/v1beta1"
	rpc "github.com/cs3org/go-cs3apis/cs3/rpc/v1beta1"
	ocm "github.com/cs3org/go-cs3apis/cs3/sharing/ocm/v1beta1"
	providerv1beta1 "github.com/cs3org/go-cs3apis/cs3/storage/provider/v1beta1"
	typesv1beta1 "github.com/cs3org/go-cs3apis/cs3/types/v1beta1"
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
	// root is what the request for the bare root becomes
	root string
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
			root:   "/ocm/" + ocmTestShareID,
		},
		{
			name:   "bearer secret",
			url:    func(rel string) string { return "/dav/ocm/" + ocmTestShareID + "/" + rel },
			auth:   func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+ocmTestSecret) },
			scopes: secretScopes,
			root:   "/ocm/" + ocmTestShareID,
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
			root: "/ocm",
		},
	}
}

const ocmTestRoot = "/ocm/" + ocmTestShareID

// ocmOwner is what reached the owner's gateway.
type ocmOwner struct {
	stats, deletes, moves []string
	// lookup is the answer when the route asks for the share of a secret
	lookup rpc.Code
}

// newOCMOwner stands in for the owner's gateway. Like the gateway it applies the scope of the token
// to every request, so a path outside the share is refused.
func newOCMOwner(t *testing.T, mode ocmMode) *ocmOwner {
	t.Helper()
	share := &ocm.Share{
		Id:            &ocm.ShareId{OpaqueId: ocmTestShareID},
		ResourceId:    &providerv1beta1.ResourceId{StorageId: "stor", OpaqueId: "res"},
		AccessMethods: []*ocm.AccessMethod{ocmshare.NewWebDavAccessMethod(permissions.NewEditorRole().CS3ResourcePermissions(), nil, nil)},
	}
	scopes := mode.scopes(t, share)
	owner := &ocmOwner{lookup: rpc.Code_CODE_OK}
	known := map[string]bool{mode.root: true, ocmTestRoot: true, ocmTestRoot + "/made.txt": true, ocmTestRoot + "/exists.txt": true}
	ok := &rpc.Status{Code: rpc.Code_CODE_OK}
	verify := func(ctx context.Context, req any) *rpc.Status {
		if allowed, err := scope.VerifyScope(ctx, scopes, req); err != nil || !allowed {
			return &rpc.Status{Code: rpc.Code_CODE_PERMISSION_DENIED}
		}
		return ok
	}

	gw := mockgateway.NewMockGatewayAPIClient(t)
	stampGateway(gw)
	gw.EXPECT().Authenticate(mock.Anything, mock.Anything).Return(&gatewayv1beta1.AuthenticateResponse{Status: ok, Token: "access-token", User: &userv1beta1.User{
		Id: &userv1beta1.UserId{OpaqueId: "guest", Idp: "remote.example", Type: userv1beta1.UserType_USER_TYPE_FEDERATED},
	}}, nil).Maybe()
	// a legacy request and one for the bare root do not carry the share
	gw.EXPECT().GetOCMShareByToken(mock.Anything, mock.Anything).RunAndReturn(
		func(context.Context, *ocm.GetOCMShareByTokenRequest, ...grpc.CallOption) (*ocm.GetOCMShareByTokenResponse, error) {
			return &ocm.GetOCMShareByTokenResponse{Status: &rpc.Status{Code: owner.lookup}, Share: share}, nil
		}).Maybe()
	gw.EXPECT().Stat(mock.Anything, mock.Anything).RunAndReturn(
		func(ctx context.Context, req *providerv1beta1.StatRequest, _ ...grpc.CallOption) (*providerv1beta1.StatResponse, error) {
			p := req.GetRef().GetPath()
			owner.stats = append(owner.stats, p)
			st := verify(ctx, req)
			if st == ok && !known[p] {
				st = &rpc.Status{Code: rpc.Code_CODE_NOT_FOUND}
			}
			return &providerv1beta1.StatResponse{Status: st, Info: &providerv1beta1.ResourceInfo{
				Id: &providerv1beta1.ResourceId{StorageId: "stor", OpaqueId: p}, Path: p, Mtime: &typesv1beta1.Timestamp{},
			}}, nil
		}).Maybe()
	gw.EXPECT().Move(mock.Anything, mock.Anything).RunAndReturn(
		func(ctx context.Context, req *providerv1beta1.MoveRequest, _ ...grpc.CallOption) (*providerv1beta1.MoveResponse, error) {
			known[req.GetDestination().GetPath()] = true
			owner.moves = append(owner.moves, req.GetSource().GetPath()+" -> "+req.GetDestination().GetPath())
			return &providerv1beta1.MoveResponse{Status: verify(ctx, req)}, nil
		}).Maybe()
	gw.EXPECT().Delete(mock.Anything, mock.Anything).RunAndReturn(
		func(_ context.Context, req *providerv1beta1.DeleteRequest, _ ...grpc.CallOption) (*providerv1beta1.DeleteResponse, error) {
			owner.deletes = append(owner.deletes, req.GetRef().GetPath())
			return &providerv1beta1.DeleteResponse{Status: ok}, nil
		}).Maybe()
	return owner
}

func serveOCMRequest(t *testing.T, mode ocmMode, method, rel string, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	handler := &DavHandler{}
	require.NoError(t, handler.init(&Config{GatewaySvc: "unused", OCMNamespace: "/ocm"}))
	r := httptest.NewRequest(method, mode.url(rel), nil)
	for k, v := range headers {
		r.Header.Set(k, v)
	}
	mode.auth(r)
	rec := httptest.NewRecorder()
	davRouter(t, &svc{c: &Config{GatewaySvc: "unused"}, davHandler: handler}).ServeHTTP(rec, r)
	return rec
}

// The destination of a MOVE or COPY has to reach the owner under the same share as the source,
// whatever way the remote server addressed the share.
func TestOCMMoveAndCopyDestination(t *testing.T) {
	const host = "https://remote.example"
	for _, mode := range ocmModes() {
		// a Basic URL doesn't name the share, so dot-dot segments end at the share root. In the other
		// URLs they replace the share, and that is refused.
		dotDot, dotDotMoved := http.StatusForbidden, ""
		if mode.name == "legacy basic secret" {
			dotDot, dotDotMoved = http.StatusCreated, ocmTestRoot+"/x.txt"
		}
		for name, tc := range map[string]struct {
			method, destination string
			status              int
			moved               string
		}{
			"rename":                   {MethodMove, mode.url("renamed.txt"), http.StatusCreated, ocmTestRoot + "/renamed.txt"},
			"dot dot":                  {MethodMove, mode.url("../../../x.txt"), dotDot, dotDotMoved},
			"move to another endpoint": {MethodMove, "/dav/files/guest/x.txt", http.StatusForbidden, ""},
			"copy to another endpoint": {MethodCopy, "/dav/files/guest/x.txt", http.StatusForbidden, ""},
			// deleting it first would lose the file if the owner then refuses the move
			"move onto a file": {MethodMove, mode.url("exists.txt"), http.StatusPreconditionFailed, ""},
			"copy onto a file": {MethodCopy, mode.url("exists.txt"), http.StatusPreconditionFailed, ""},
		} {
			t.Run(mode.name+"/"+name, func(t *testing.T) {
				owner := newOCMOwner(t, mode)

				rec := serveOCMRequest(t, mode, tc.method, "made.txt", map[string]string{HeaderDestination: host + tc.destination})

				require.Equal(t, tc.status, rec.Code, rec.Body.String())
				require.Empty(t, owner.deletes)
				if tc.moved == "" {
					require.Empty(t, owner.moves)
					return
				}
				require.Equal(t, []string{ocmTestRoot + "/made.txt -> " + tc.moved}, owner.moves)
			})
		}
	}
}

// A request for the bare root names no share. The owner finds it from the token.
func TestOCMBareRoot(t *testing.T) {
	for _, mode := range ocmModes() {
		t.Run(mode.name, func(t *testing.T) {
			owner := newOCMOwner(t, mode)
			mode.url = func(string) string { return "/dav/ocm/" }

			rec := serveOCMRequest(t, mode, http.MethodHead, "", nil)

			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			require.Equal(t, []string{mode.root}, owner.stats)
		})
	}
}

// Without the share ID the request stops, the secret does not take its place.
func TestOCMFailedShareLookup(t *testing.T) {
	mode := ocmModes()[0]
	owner := newOCMOwner(t, mode)
	owner.lookup = rpc.Code_CODE_INTERNAL

	rec := serveOCMRequest(t, mode, http.MethodHead, "made.txt", nil)

	require.Equal(t, http.StatusInternalServerError, rec.Code)
	require.Empty(t, owner.stats)
}
