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

package ocmexchangedtoken

import (
	"bytes"
	"context"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"

	authpb "github.com/cs3org/go-cs3apis/cs3/auth/provider/v1beta1"
	gateway "github.com/cs3org/go-cs3apis/cs3/gateway/v1beta1"
	userpb "github.com/cs3org/go-cs3apis/cs3/identity/user/v1beta1"
	rpc "github.com/cs3org/go-cs3apis/cs3/rpc/v1beta1"
	ocmv1beta1 "github.com/cs3org/go-cs3apis/cs3/sharing/ocm/v1beta1"
	provider "github.com/cs3org/go-cs3apis/cs3/storage/provider/v1beta1"
	types "github.com/cs3org/go-cs3apis/cs3/types/v1beta1"
	"github.com/cs3org/reva/v3/pkg/appctx"
	"github.com/cs3org/reva/v3/pkg/auth/scope"
	"github.com/cs3org/reva/v3/pkg/errtypes"
	ocmshare "github.com/cs3org/reva/v3/pkg/ocm/share"
	"github.com/cs3org/reva/v3/pkg/permissions"
	"github.com/cs3org/reva/v3/pkg/service"
	"github.com/rs/zerolog"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
)

// shareGateway holds the shares as the owner left them.
type shareGateway struct {
	service.Clients
	gateway.GatewayAPIClient
	mu     sync.Mutex
	shares map[string]*ocmv1beta1.Share
	tokens []string
}

// testGateway also is the client registry, because service.SetGlobal keeps the first one.
var testGateway = &shareGateway{}

func (g *shareGateway) Gateway(context.Context) (gateway.GatewayAPIClient, error) { return g, nil }

func (g *shareGateway) GetOCMShare(ctx context.Context, req *ocmv1beta1.GetOCMShareRequest, _ ...grpc.CallOption) (*ocmv1beta1.GetOCMShareResponse, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	md, _ := metadata.FromOutgoingContext(ctx)
	g.tokens = append(g.tokens, md.Get(appctx.TokenHeader)...)
	s, ok := g.shares[req.GetRef().GetId().GetOpaqueId()]
	if !ok {
		return &ocmv1beta1.GetOCMShareResponse{Status: &rpc.Status{Code: rpc.Code_CODE_NOT_FOUND}}, nil
	}
	return &ocmv1beta1.GetOCMShareResponse{Status: &rpc.Status{Code: rpc.Code_CODE_OK}, Share: s}, nil
}

// setShare makes live the only share under the ID share-abc. Without one it's gone.
func setShare(live *ocmv1beta1.Share) {
	testGateway.mu.Lock()
	defer testGateway.mu.Unlock()
	testGateway.tokens = nil
	testGateway.shares = map[string]*ocmv1beta1.Share{}
	if live != nil {
		testGateway.shares["share-abc"] = live
	}
}

func TestMain(m *testing.M) {
	service.SetGlobal(testGateway)
	setShare(testShare(permissions.NewViewerRole()))
	os.Exit(m.Run())
}

func holder() *userpb.UserId {
	return &userpb.UserId{OpaqueId: "remote-user", Idp: "remote.example.com", Type: userpb.UserType_USER_TYPE_FEDERATED}
}

func testShare(role *permissions.Role) *ocmv1beta1.Share {
	return &ocmv1beta1.Share{
		Id:         &ocmv1beta1.ShareId{OpaqueId: "share-abc"},
		ResourceId: &provider.ResourceId{StorageId: "stor", OpaqueId: "res"},
		Grantee: &provider.Grantee{
			Type: provider.GranteeType_GRANTEE_TYPE_USER,
			Id:   &provider.Grantee_UserId{UserId: holder()},
		},
		AccessMethods: []*ocmv1beta1.AccessMethod{ocmshare.NewWebDavAccessMethod(role.CS3ResourcePermissions(), nil, nil)},
	}
}

// Every token was issued for an Editor on share-abc, and the owner has changed it to Viewer since.
func TestAuthenticateReadsCurrentShare(t *testing.T) {
	t.Cleanup(func() { setShare(testShare(permissions.NewViewerRole())) })
	for _, tc := range []struct {
		name     string
		root     bool
		scopeKey string
		launchID string
		change   func(*ocmv1beta1.Share)
		gone     bool
		refuse   bool
	}{
		{name: "named share"},
		{name: "root", root: true},

		{name: "removed share", gone: true, refuse: true},
		{name: "scope key of another share", scopeKey: "ocmshare:share-other", refuse: true},
		{name: "launch of another share", launchID: "share-other", refuse: true},
		{name: "answer with another share", refuse: true, change: func(s *ocmv1beta1.Share) { s.Id.OpaqueId = "share-other" }},
		{name: "other resource", refuse: true, change: func(s *ocmv1beta1.Share) { s.ResourceId.OpaqueId = "other-res" }},
		{name: "same id at another provider", refuse: true, change: func(s *ocmv1beta1.Share) {
			s.Grantee.GetUserId().Idp = "other.example.com"
		}},
		// The stores also give the share to its owner, so a successful read doesn't prove the recipient.
		{name: "token user is the owner", refuse: true, change: func(s *ocmv1beta1.Share) {
			s.Owner = &userpb.UserId{OpaqueId: "remote-user"}
			s.Grantee.GetUserId().OpaqueId = "someone-else"
		}},
		{name: "no grantee", refuse: true, change: func(s *ocmv1beta1.Share) { s.Grantee = nil }},
		{name: "expired", refuse: true, change: func(s *ocmv1beta1.Share) { s.Expiration = &types.Timestamp{Seconds: 1} }},
		{name: "no methods", refuse: true, change: func(s *ocmv1beta1.Share) { s.AccessMethods = nil }},
		{name: "malformed second method", refuse: true, change: func(s *ocmv1beta1.Share) {
			s.AccessMethods = append(s.AccessMethods, ocmshare.NewWebappAccessMethod(nil, nil))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mgr := testJWTManager()
			scopes, err := scope.AddCodeFlowOCMShareScope(testShare(permissions.NewEditorRole()), authpb.Role_ROLE_EDITOR, nil)
			if err != nil {
				t.Fatal(err)
			}
			if tc.scopeKey != "" {
				scopes = map[string]*authpb.Scope{tc.scopeKey: scopes["ocmshare:share-abc"]}
			}
			u := &userpb.User{Id: holder(), Opaque: &types.Opaque{Map: map[string]*types.OpaqueEntry{
				"ocm-share-role": {Decoder: "plain", Value: []byte("editor")},
			}}}
			if tc.launchID != "" {
				u.Opaque.Map["ocm-share-id"] = &types.OpaqueEntry{Decoder: "plain", Value: []byte(tc.launchID)}
			}
			tok, err := mgr.tokenmgr.MintToken(context.Background(), u, scopes)
			if err != nil {
				t.Fatal(err)
			}
			live := testShare(permissions.NewViewerRole())
			if tc.change != nil {
				tc.change(live)
			}
			if tc.gone {
				live = nil
			}
			setShare(live)
			target := "share-abc"
			if tc.root {
				target = ""
			}

			var logs bytes.Buffer
			logger := zerolog.New(&logs)
			user, got, err := mgr.Authenticate(appctx.WithLogger(t.Context(), &logger), target, tok)
			if strings.Contains(logs.String(), tok) {
				t.Errorf("the log has the token: %s", logs.String())
			}
			if tc.refuse {
				if tc.gone && !strings.Contains(logs.String(), `"error":"error: invalid credentials: ocm share share-abc no longer exists","ocmshare":"share-abc","server":"remote.example.com"`) {
					t.Errorf("the log misses the reason, the share or the server: %s", logs.String())
				}
				if _, ok := err.(errtypes.InvalidCredentials); !ok || user != nil || got != nil {
					t.Fatalf("got user %v, scopes %v and error %T, want InvalidCredentials only", user, got, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if role := string(user.GetOpaque().GetMap()["ocm-share-role"].GetValue()); role != "viewer" {
				t.Errorf("user role is %q, want viewer", role)
			}
			shares, _ := scope.GetOCMSharesFromScopes(got)
			if len(shares) != 1 || got["ocmshare:share-abc"].GetRole() != authpb.Role_ROLE_VIEWER ||
				shares[0].GetAccessMethods()[0].GetWebdavOptions().GetPermissions().GetInitiateFileUpload() {
				t.Errorf("scopes are %v, want one with the current viewer rights", got)
			}
			if len(testGateway.tokens) != 1 || testGateway.tokens[0] != tok {
				t.Errorf("got %d reads, want one with the bearer token", len(testGateway.tokens))
			}
		})
	}
}

func TestAuthenticateUsesMethodInUse(t *testing.T) {
	t.Cleanup(func() { setShare(testShare(permissions.NewViewerRole())) })
	viewer := permissions.NewViewerRole().CS3ResourcePermissions()
	fileEditor := permissions.NewFileEditorRole().CS3ResourcePermissions()
	// The SQL store reads the Webapp row of a File Editor and of an Editor back like this.
	appWrite := &provider.ResourcePermissions{GetPath: true, ListContainer: true, Stat: true, InitiateFileDownload: true, InitiateFileUpload: true}
	appView := &provider.ResourcePermissions{GetPath: true, ListContainer: true, Stat: true}
	createUpdate := permissions.NewFileEditorRole().CS3ResourcePermissions()
	createUpdate.CreateContainer = true
	editor := permissions.NewEditorRole().CS3ResourcePermissions()
	uploader := permissions.NewUploaderRole().CS3ResourcePermissions()

	for _, tc := range []struct {
		name     string
		dav, app *provider.ResourcePermissions
		clientID string
		role     string
		allowed  string
	}{
		{"app only", nil, appWrite, ocmshare.WebappClientID, "editor", "upload"},
		{"app only with all rights", nil, editor, ocmshare.WebappClientID, "editor", "upload"},
		{"app with a WebDAV editor", editor, appWrite, ocmshare.WebappClientID, "editor", "upload mkdir delete move"},
		{"app with read, create and update", createUpdate, appWrite, ocmshare.WebappClientID, "editor", "upload mkdir"},
		{"app with a WebDAV viewer", viewer, appWrite, ocmshare.WebappClientID, "editor", "upload"},
		{"app with a file editor", fileEditor, editor, ocmshare.WebappClientID, "editor", "upload"},
		{"app view with a WebDAV editor", editor, appView, ocmshare.WebappClientID, "viewer", ""},
		{"WebDAV viewer with an app editor", viewer, appWrite, "share-abc", "viewer", ""},
		{"WebDAV root with an app editor", viewer, appWrite, "", "viewer", ""},
		{"app with a WebDAV uploader", uploader, uploader, ocmshare.WebappClientID, "", ""},
		{"app view with a WebDAV uploader", uploader, appView, ocmshare.WebappClientID, "", ""},
		{"app isn't offered", editor, nil, ocmshare.WebappClientID, "", ""},
		{"WebDAV isn't offered", nil, appWrite, "share-abc", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			live := testShare(permissions.NewViewerRole())
			live.AccessMethods = nil
			if tc.app != nil {
				live.AccessMethods = append(live.AccessMethods, ocmshare.NewWebappAccessMethod(tc.app, nil))
				live.AccessMethods[0].GetWebappOptions().AppNames = []string{"Collabora"}
			}
			if tc.dav != nil {
				live.AccessMethods = append(live.AccessMethods, ocmshare.NewWebDavAccessMethod(tc.dav, nil, nil))
			}
			setShare(live)
			mgr := testJWTManager()
			user, scopes, err := mgr.Authenticate(t.Context(), tc.clientID, mintTestToken(mgr, "share-abc"))
			if tc.role == "" {
				_, notFound := err.(errtypes.NotFound)
				_, refused := err.(errtypes.InvalidCredentials)
				// The launch page tells a missing offer from a bad token.
				if app := tc.clientID == ocmshare.WebappClientID; notFound != app || refused == app || scopes != nil {
					t.Errorf("got scopes %v and error %T", scopes, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if role := string(user.GetOpaque().GetMap()["ocm-share-role"].GetValue()); role != tc.role {
				t.Errorf("user role is %q, want %q", role, tc.role)
			}
			shares, _ := scope.GetOCMSharesFromScopes(scopes)
			if len(shares) != 1 || len(shares[0].GetAccessMethods()) != 1 {
				t.Fatalf("got shares %v, want one with the method in use", shares)
			}
			if app := shares[0].GetAccessMethods()[0].GetWebappOptions(); app != nil && !slices.Equal(app.AppNames, []string{"Collabora"}) {
				t.Errorf("offered apps are %v", app.AppNames)
			}
			ref := &provider.Reference{ResourceId: live.ResourceId}
			for name, req := range map[string]any{
				"upload": &provider.InitiateFileUploadRequest{Ref: ref},
				"mkdir":  &provider.CreateContainerRequest{Ref: ref},
				"delete": &provider.DeleteRequest{Ref: ref},
				"move":   &provider.MoveRequest{Source: ref, Destination: ref},
			} {
				got, err := scope.VerifyScope(t.Context(), scopes, req)
				if want := slices.Contains(strings.Fields(tc.allowed), name); err != nil || got != want {
					t.Errorf("%s: allowed %t (%v), want %t", name, got, err, want)
				}
			}
		})
	}
}
