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
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	authpb "github.com/cs3org/go-cs3apis/cs3/auth/provider/v1beta1"
	gateway "github.com/cs3org/go-cs3apis/cs3/gateway/v1beta1"
	grouppb "github.com/cs3org/go-cs3apis/cs3/identity/group/v1beta1"
	userpb "github.com/cs3org/go-cs3apis/cs3/identity/user/v1beta1"
	invitepb "github.com/cs3org/go-cs3apis/cs3/ocm/invite/v1beta1"
	providerpb "github.com/cs3org/go-cs3apis/cs3/ocm/provider/v1beta1"
	rpc "github.com/cs3org/go-cs3apis/cs3/rpc/v1beta1"
	link "github.com/cs3org/go-cs3apis/cs3/sharing/link/v1beta1"
	ocmv1beta1 "github.com/cs3org/go-cs3apis/cs3/sharing/ocm/v1beta1"
	provider "github.com/cs3org/go-cs3apis/cs3/storage/provider/v1beta1"
	types "github.com/cs3org/go-cs3apis/cs3/types/v1beta1"
	mockgateway "github.com/cs3org/go-cs3apis/mocks/github.com/cs3org/go-cs3apis/cs3/gateway/v1beta1"
	ocsconfig "github.com/cs3org/reva/v3/internal/http/services/owncloud/ocs/config"
	"github.com/cs3org/reva/v3/internal/http/services/owncloud/ocs/conversions"
	"github.com/cs3org/reva/v3/internal/http/services/owncloud/ocs/handlers/apps/sharing/shares"
	"github.com/cs3org/reva/v3/pkg/appctx"
	"github.com/cs3org/reva/v3/pkg/auth/scope"
	"github.com/cs3org/reva/v3/pkg/errtypes"
	ocmshare "github.com/cs3org/reva/v3/pkg/ocm/share"
	ocmjson "github.com/cs3org/reva/v3/pkg/ocm/share/repository/json"
	"github.com/cs3org/reva/v3/pkg/permissions"
	"github.com/cs3org/reva/v3/pkg/service"
	"github.com/cs3org/reva/v3/pkg/share/manager/sql"
	gojwt "github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
	"google.golang.org/protobuf/proto"
)

// fakeGateway holds the shares as the owner left them.
type fakeGateway struct {
	gateway.GatewayAPIClient
	mu     sync.Mutex
	shares map[string]*ocmv1beta1.Share
	tokens []string
}

func (g *fakeGateway) GetOCMShare(ctx context.Context, req *ocmv1beta1.GetOCMShareRequest, _ ...grpc.CallOption) (*ocmv1beta1.GetOCMShareResponse, error) {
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

type testClients struct {
	service.Clients
	mu sync.Mutex
	gw *fakeGateway
}

func (c *testClients) Gateway(context.Context) (gateway.GatewayAPIClient, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.gw, nil
}

// service.SetGlobal keeps the first clients, thus the tests change the gateway behind them.
var clients = &testClients{}

func setGateway(shares ...*ocmv1beta1.Share) *fakeGateway {
	gw := &fakeGateway{shares: map[string]*ocmv1beta1.Share{}}
	for _, s := range shares {
		gw.shares[s.GetId().GetOpaqueId()] = s
	}
	clients.mu.Lock()
	clients.gw = gw
	clients.mu.Unlock()
	return gw
}

// useGateway sets the gateway for one test. The other tests expect the default share.
func useGateway(t *testing.T, shares ...*ocmv1beta1.Share) *fakeGateway {
	t.Cleanup(func() { setGateway(defaultShare()) })
	return setGateway(shares...)
}

func defaultShare() *ocmv1beta1.Share {
	return liveShare("share-abc", "res", permissions.NewViewerRole())
}

func TestWebappScopeRights(t *testing.T) {
	// The Webapp rows of the SQL store have no delete, create or move right.
	appWrite := &provider.ResourcePermissions{GetPath: true, ListContainer: true, Stat: true, InitiateFileUpload: true}
	appView := &provider.ResourcePermissions{GetPath: true, ListContainer: true, Stat: true}
	viewer := permissions.NewViewerRole().CS3ResourcePermissions()
	createUpdate := proto.CloneOf(viewer)
	createUpdate.InitiateFileUpload = true
	createUpdate.CreateContainer = true
	editor := permissions.NewEditorRole().CS3ResourcePermissions()
	const all, upload, none = "all", "upload", "none"
	for _, tc := range []struct {
		name     string
		dav, app *provider.ResourcePermissions
		allowed  string
	}{
		{"Webapp only", nil, appWrite, all},
		{"WebDAV editor", editor, appWrite, all},
		{"WebDAV read, create and update", createUpdate, appWrite, "upload mkdir touch"},
		{"WebDAV viewer", viewer, appWrite, upload},
		{"WebDAV uploader", permissions.NewUploaderRole().CS3ResourcePermissions(), appWrite, upload},
		{"Webapp view", editor, appView, none},
	} {
		t.Run(tc.name, func(t *testing.T) {
			app := ocmshare.NewWebappAccessMethod(tc.app, ocmshare.DefaultWebappRequirements)
			live := defaultShare()
			live.AccessMethods = []*ocmv1beta1.AccessMethod{app}
			if tc.dav != nil {
				live.AccessMethods = append(live.AccessMethods, ocmshare.NewWebDavAccessMethod(tc.dav, nil, nil))
			}
			mgr := testJWTManager()
			useGateway(t, live)
			tok := mintFor(t, mgr, ocmshare.ForMethod(live, ocmshare.WebDAV))
			user, scopes, err := authenticate(t, mgr, ocmshare.WebappClientID, tok)
			require.NoError(t, err)
			require.NotNil(t, user)
			shares, err := scope.GetOCMSharesFromScopes(scopes)
			require.NoError(t, err)
			require.Len(t, shares[0].GetAccessMethods(), 1)
			require.NotNil(t, shares[0].GetAccessMethods()[0].GetWebappOptions())
			ref := &provider.Reference{ResourceId: live.ResourceId}
			for name, req := range map[string]any{
				"upload": &provider.InitiateFileUploadRequest{Ref: ref},
				"mkdir":  &provider.CreateContainerRequest{Ref: ref},
				"touch":  &provider.TouchFileRequest{Ref: ref},
				"delete": &provider.DeleteRequest{Ref: ref},
				"move":   &provider.MoveRequest{Source: ref, Destination: ref},
			} {
				ok, err := scope.VerifyScope(t.Context(), scopes, req)
				require.NoError(t, err)
				want := tc.allowed == all || slices.Contains(strings.Fields(tc.allowed), name)
				require.Equal(t, want, ok, name)
			}
			ok, err := scope.VerifyScope(t.Context(), scopes, &provider.InitiateFileDownloadRequest{Ref: ref})
			require.NoError(t, err)
			require.True(t, ok, "WOPI must still fetch the file")
		})
	}
}

func TestMain(m *testing.M) {
	service.SetGlobal(clients)
	setGateway(defaultShare())
	os.Exit(m.Run())
}

// holder is the remote user that the tokens are for and that the shares name as grantee.
func holder() *userpb.UserId {
	return &userpb.UserId{OpaqueId: "remote-user", Idp: "remote.example.com", Type: userpb.UserType_USER_TYPE_FEDERATED}
}

func userGrantee(id *userpb.UserId) *provider.Grantee {
	return &provider.Grantee{
		Type: provider.GranteeType_GRANTEE_TYPE_USER,
		Id:   &provider.Grantee_UserId{UserId: id},
	}
}

func liveShare(id, resource string, role *permissions.Role) *ocmv1beta1.Share {
	return &ocmv1beta1.Share{
		Id:            &ocmv1beta1.ShareId{OpaqueId: id},
		ResourceId:    &provider.ResourceId{StorageId: "stor", OpaqueId: resource},
		Grantee:       userGrantee(holder()),
		AccessMethods: []*ocmv1beta1.AccessMethod{ocmshare.NewWebDavAccessMethod(role.CS3ResourcePermissions(), nil, nil)},
	}
}

func mintFor(t *testing.T, mgr *manager, s *ocmv1beta1.Share) string {
	t.Helper()
	role, roleStr := ocmshare.GetRole(s)
	scopes, err := scope.AddCodeFlowOCMShareScope(s, role, nil)
	if err != nil {
		t.Fatal(err)
	}
	u := &userpb.User{
		Id: holder(),
		Opaque: &types.Opaque{Map: map[string]*types.OpaqueEntry{
			"ocm-share-role": {Decoder: "plain", Value: []byte(roleStr)},
		}},
	}
	tok, err := mgr.tokenmgr.MintToken(context.Background(), u, scopes)
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

func TestAuthenticateUsesCurrentRole(t *testing.T) {
	mgr := testJWTManager()
	tok := mintFor(t, mgr, liveShare("share-abc", "res", permissions.NewEditorRole()))
	gw := useGateway(t, liveShare("share-abc", "res", permissions.NewViewerRole()))

	user, scopes, err := mgr.Authenticate(context.Background(), "share-abc", tok)
	if err != nil {
		t.Fatal(err)
	}
	if got := scopes["ocmshare:share-abc"].GetRole(); got != authpb.Role_ROLE_VIEWER {
		t.Errorf("scope role: got %v, want viewer", got)
	}
	shares, _ := scope.GetOCMSharesFromScopes(scopes)
	if len(shares) != 1 || shares[0].GetAccessMethods()[0].GetWebdavOptions().GetPermissions().GetInitiateFileUpload() {
		t.Errorf("scope share must carry the current permissions, got %v", shares)
	}
	if got := string(user.GetOpaque().GetMap()["ocm-share-role"].GetValue()); got != "viewer" {
		t.Errorf("user role: got %q, want viewer", got)
	}
	if len(gw.tokens) != 1 || gw.tokens[0] != tok {
		t.Errorf("the share must be read with the bearer token, got %v", gw.tokens)
	}

	t.Run("binding variants", testBindingVariants)
	t.Run("live rights", testLiveRights)
	t.Run("reopened json store", testReopenedJSONStore)
}

func TestAuthenticateShareMethods(t *testing.T) {
	viewer := permissions.NewViewerRole().CS3ResourcePermissions()
	editor := permissions.NewEditorRole().CS3ResourcePermissions()
	davRead := ocmshare.NewWebDavAccessMethod(viewer, nil, nil)
	davWrite := ocmshare.NewWebDavAccessMethod(editor, nil, nil)
	appView := ocmshare.NewWebappAccessMethod(&provider.ResourcePermissions{Stat: true}, nil)
	appRead := ocmshare.NewWebappAccessMethod(viewer, nil)
	appWrite := ocmshare.NewWebappAccessMethod(editor, nil)
	const (
		read    = authpb.Role_ROLE_VIEWER
		write   = authpb.Role_ROLE_EDITOR
		invalid = authpb.Role_ROLE_INVALID
	)
	roleNames := map[authpb.Role]string{read: "viewer", write: "editor", invalid: "invalid"}
	for _, tc := range []struct {
		name             string
		dav, app         *ocmv1beta1.AccessMethod
		davRole, appRole authpb.Role
	}{
		{"app write", nil, appWrite, invalid, write},
		{"app view", nil, appView, invalid, read},
		{"dav read and app write", davRead, appWrite, read, write},
		{"dav write and app view", davWrite, appView, write, read},
		{"dav read", davRead, nil, read, invalid},
		{"dav write", davWrite, nil, write, invalid},
		{"both read", davRead, appRead, read, read},
		{"both write", davWrite, appWrite, write, write},
		{"empty dav", ocmshare.NewWebDavAccessMethod(&provider.ResourcePermissions{}, nil, nil), appWrite, invalid, write},
		{"empty app", davWrite, ocmshare.NewWebappAccessMethod(&provider.ResourcePermissions{}, nil), write, invalid},
	} {
		for order, pair := range map[string][]*ocmv1beta1.AccessMethod{
			"dav first": {tc.dav, tc.app},
			"app first": {tc.app, tc.dav},
		} {
			t.Run(tc.name+"/"+order, func(t *testing.T) {
				mgr := testJWTManager()
				live := defaultShare()
				live.AccessMethods = slices.DeleteFunc(pair, func(m *ocmv1beta1.AccessMethod) bool { return m == nil })
				useGateway(t, live)
				tok := mintFor(t, mgr, ocmshare.ForMethod(live, ocmshare.WebDAV))
				for _, entry := range []struct {
					clientID string
					method   *ocmv1beta1.AccessMethod
					role     authpb.Role
				}{
					{"share-abc", tc.dav, tc.davRole},
					{"", tc.dav, tc.davRole},
					{ocmshare.WebappClientID, tc.app, tc.appRole},
				} {
					user, scopes, err := authenticate(t, mgr, entry.clientID, tok)
					if entry.method == nil {
						if entry.clientID == ocmshare.WebappClientID {
							require.ErrorAs(t, err, new(errtypes.NotFound))
							require.Nil(t, user)
							require.Nil(t, scopes)
						} else {
							wantRefused(t, user, scopes, err)
						}
						continue
					}
					method := entry.method
					if entry.clientID == ocmshare.WebappClientID && entry.role == write && tc.dav != nil && tc.dav != davWrite {
						// The Webapp scope takes delete, create and move from the WebDAV method.
						method = proto.CloneOf(method)
						p := method.GetWebappOptions().GetPermissions()
						p.Delete, p.CreateContainer, p.Move = false, false, false
					}
					want := &ocmv1beta1.Share{Id: live.Id, AccessMethods: []*ocmv1beta1.AccessMethod{method}}
					wantCurrent(t, want, entry.role, roleNames[entry.role], user, scopes, err)
					ref := &provider.Reference{ResourceId: live.ResourceId}
					if entry.clientID != ocmshare.WebappClientID && entry.role != invalid {
						ok, err := scope.VerifyScope(t.Context(), scopes, &provider.InitiateFileDownloadRequest{Ref: ref})
						require.NoError(t, err)
						require.True(t, ok)
					}
					ok, err := scope.VerifyScope(t.Context(), scopes, &provider.InitiateFileUploadRequest{Ref: ref})
					require.NoError(t, err)
					require.Equal(t, entry.role == write, ok)
				}
			})
		}
	}
}

func TestWebappFileEditorScope(t *testing.T) {
	file := permissions.NewFileEditorRole().CS3ResourcePermissions()
	dav := ocmshare.NewWebDavAccessMethod(file, nil, nil)
	write := &provider.ResourcePermissions{Stat: true, InitiateFileDownload: true, InitiateFileUpload: true}
	folderWrite := proto.CloneOf(write)
	folderWrite.Delete, folderWrite.CreateContainer, folderWrite.Move = true, true, true
	read := permissions.NewViewerRole().CS3ResourcePermissions()
	for _, tc := range []struct {
		name      string
		dav       *ocmv1beta1.AccessMethod
		app, want *provider.ResourcePermissions
		role      authpb.Role
		roleName  string
		folder    bool
	}{
		{"file editor", dav, write, file, authpb.Role_ROLE_EDITOR, "editor", false},
		{"Webapp file editor", nil, file, file, authpb.Role_ROLE_EDITOR, "editor", false},
		{"Webapp viewer", dav, read, read, authpb.Role_ROLE_VIEWER, "viewer", false},
		{"folder editor", ocmshare.NewWebDavAccessMethod(permissions.NewEditorRole().CS3ResourcePermissions(), nil, nil), write, folderWrite, authpb.Role_ROLE_EDITOR, "editor", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			app := ocmshare.NewWebappAccessMethod(tc.app, ocmshare.DefaultWebappRequirements)
			app.GetWebappOptions().AppNames = []string{"Collabora"}
			want := proto.CloneOf(app)
			want.GetWebappOptions().Permissions = tc.want
			live := defaultShare()
			live.AccessMethods = []*ocmv1beta1.AccessMethod{app}
			if tc.dav != nil {
				live.AccessMethods = append(live.AccessMethods, tc.dav)
			}
			mgr := testJWTManager()
			useGateway(t, live)
			tok := mintFor(t, mgr, ocmshare.ForMethod(live, ocmshare.WebDAV))
			for range len(live.AccessMethods) {
				before := proto.CloneOf(live)
				user, scopes, err := authenticate(t, mgr, ocmshare.WebappClientID, tok)
				wantCurrent(t, &ocmv1beta1.Share{Id: live.Id, AccessMethods: []*ocmv1beta1.AccessMethod{want}}, tc.role, tc.roleName, user, scopes, err)
				require.True(t, proto.Equal(before, live))
				ref := &provider.Reference{ResourceId: live.ResourceId}
				ok, err := scope.VerifyScope(t.Context(), scopes, &provider.InitiateFileUploadRequest{Ref: ref})
				require.NoError(t, err)
				require.Equal(t, tc.role == authpb.Role_ROLE_EDITOR, ok)
				for _, req := range []any{
					&provider.CreateContainerRequest{Ref: ref}, &provider.TouchFileRequest{Ref: ref},
					&provider.DeleteRequest{Ref: ref}, &provider.MoveRequest{Source: ref, Destination: ref},
				} {
					ok, err := scope.VerifyScope(t.Context(), scopes, req)
					require.NoError(t, err)
					require.Equal(t, tc.folder, ok, "%T", req)
				}
				slices.Reverse(live.AccessMethods)
			}
		})
	}
}

func TestAuthenticateAfterWebappUpdate(t *testing.T) {
	mgr := testJWTManager()
	dav := defaultShare()
	live := defaultShare()
	live.AccessMethods = []*ocmv1beta1.AccessMethod{
		ocmshare.NewWebappAccessMethod(permissions.NewViewerRole().CS3ResourcePermissions(), nil),
		dav.AccessMethods[0],
	}
	tok := mintFor(t, mgr, live)
	useGateway(t, live)
	user, scopes, err := authenticate(t, mgr, "share-abc", tok)
	wantCurrent(t, dav, authpb.Role_ROLE_VIEWER, "viewer", user, scopes, err)

	live.AccessMethods[0] = ocmshare.NewWebappAccessMethod(permissions.NewEditorRole().CS3ResourcePermissions(), nil)
	user, scopes, err = authenticate(t, mgr, "share-abc", tok)
	wantCurrent(t, dav, authpb.Role_ROLE_VIEWER, "viewer", user, scopes, err)
	user, scopes, err = authenticate(t, mgr, ocmshare.WebappClientID, tok)
	app := proto.CloneOf(live.AccessMethods[0])
	app.GetWebappOptions().Permissions.Delete, app.GetWebappOptions().Permissions.CreateContainer, app.GetWebappOptions().Permissions.Move = false, false, false
	wantCurrent(t, &ocmv1beta1.Share{Id: live.Id, AccessMethods: []*ocmv1beta1.AccessMethod{app}}, authpb.Role_ROLE_EDITOR, "editor", user, scopes, err)
	user, scopes, err = authenticate(t, mgr, "share-abc", tok)
	wantCurrent(t, dav, authpb.Role_ROLE_VIEWER, "viewer", user, scopes, err)
}

func TestOCSFileEditorUpdate(t *testing.T) {
	ok := &rpc.Status{Code: rpc.Code_CODE_OK}
	file := &provider.StatResponse{Status: ok, Info: &provider.ResourceInfo{Type: provider.ResourceType_RESOURCE_TYPE_FILE}}
	folder := &provider.StatResponse{Status: ok, Info: &provider.ResourceInfo{Type: provider.ResourceType_RESOURCE_TYPE_CONTAINER}}
	fileEditor := permissions.NewFileEditorRole()
	for _, tc := range []struct {
		name, mask string
		stat       *provider.StatResponse
		want       *permissions.Role
	}{
		{"file read and write", "3", file, fileEditor},
		{"file create response", "7", file, fileEditor},
		{"file editor", "15", file, fileEditor},
		{"file editor with deny grant", "47", file, fileEditor},
		{"folder read and write", "3", folder, permissions.NewDeniedRole()},
		{"folder editor", "15", folder, permissions.NewEditorRole()},
		{"unrecognized mask", "11", nil, permissions.NewDeniedRole()},
		{"missing stat status", "7", &provider.StatResponse{}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testOCSUpdate(t, tc.mask, tc.stat, tc.want)
		})
	}
}

func testOCSUpdate(t *testing.T, mask string, stat *provider.StatResponse, want *permissions.Role) {
	ctx := t.Context()
	repo, err := sql.NewOCMShareManager(ctx, map[string]any{
		"db_engine": "sqlite", "db_name": filepath.Join(t.TempDir(), "shares.db"),
	})
	require.NoError(t, err)
	id, err := repo.GenerateID(ctx)
	require.NoError(t, err)
	file := liveShare(id.OpaqueId, "res", permissions.NewViewerRole())
	file.Owner = &userpb.UserId{OpaqueId: "owner"}
	file.Creator = file.Owner
	file.Ctime, file.Mtime = &types.Timestamp{}, &types.Timestamp{}
	_, err = repo.StoreShare(ctx, file)
	require.NoError(t, err)

	mgr := testJWTManager()
	token := mintFor(t, mgr, file)
	gw := mockgateway.NewMockGatewayAPIClient(t)
	useGateway(t, file).GatewayAPIClient = gw
	ok := &rpc.Status{Code: rpc.Code_CODE_OK}
	gw.EXPECT().GetPublicShare(mock.Anything, mock.Anything).Return(&link.GetPublicShareResponse{}, nil)
	if stat != nil {
		gw.EXPECT().Stat(mock.Anything, &provider.StatRequest{Ref: &provider.Reference{ResourceId: file.ResourceId}}).
			Return(stat, nil).Once()
	}
	var update *ocmv1beta1.UpdateOCMShareRequest
	if want != nil {
		gw.EXPECT().UpdateOCMShare(mock.Anything, mock.Anything).
			Run(func(_ context.Context, req *ocmv1beta1.UpdateOCMShareRequest, _ ...grpc.CallOption) {
				update = req
			}).Return(&ocmv1beta1.UpdateOCMShareResponse{Status: ok}, nil).Once()
	}

	r := httptest.NewRequest(http.MethodPut, "/shares/"+id.OpaqueId+"?permissions="+mask, nil)
	r.SetPathValue("shareid", id.OpaqueId)
	w := httptest.NewRecorder()
	(&shares.Handler{}).UpdateShare(w, r)
	if want == nil {
		require.Equal(t, http.StatusInternalServerError, w.Code)
		return
	}
	require.Equal(t, http.StatusOK, w.Code)
	require.Len(t, update.GetField(), 2)
	var webdav, webapp *provider.ResourcePermissions
	for _, field := range update.Field {
		method := field.GetAccessMethods()
		if dav := method.GetWebdavOptions(); dav != nil {
			webdav = dav.GetPermissions()
		}
		if app := method.GetWebappOptions(); app != nil {
			webapp = app.GetPermissions()
		}
	}
	require.True(t, proto.Equal(want.CS3ResourcePermissions(), webdav), "WebDAV: got %v, want %s", webdav, want.Name)
	require.True(t, proto.Equal(want.CS3ResourcePermissions(), webapp), "Webapp: got %v, want %s", webapp, want.Name)
	if want.Name != permissions.RoleFileEditor {
		return
	}

	live, err := repo.UpdateShare(ctx, &userpb.User{Id: file.Owner}, update.Ref, update.Field...)
	require.NoError(t, err)
	setGateway(live)
	user, scopes, err := authenticate(t, mgr, id.OpaqueId, token)
	wantCurrent(t, live, authpb.Role_ROLE_EDITOR, "editor", user, scopes, err)
}

func TestOCSFileEditorCreate(t *testing.T) {
	const file = provider.ResourceType_RESOURCE_TYPE_FILE
	for _, tc := range []struct {
		name         string
		shareType    conversions.ShareType
		kind         provider.ResourceType
		mask, status int
	}{
		{"file read and write", conversions.ShareTypeFederatedCloudShare, file, 3, http.StatusOK},
		{"file create response", conversions.ShareTypeFederatedCloudShare, file, 7, http.StatusOK},
		{"unrecognized mask", conversions.ShareTypeFederatedCloudShare, file, 11, http.StatusNotFound},
		{"folder", conversions.ShareTypeFederatedCloudShare, provider.ResourceType_RESOURCE_TYPE_CONTAINER, 7, http.StatusNotFound},
		{"local file", conversions.ShareTypeUser, file, 7, http.StatusNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gw := mockgateway.NewMockGatewayAPIClient(t)
			useGateway(t).GatewayAPIClient = gw
			ok := &rpc.Status{Code: rpc.Code_CODE_OK}
			owner := &userpb.User{Id: &userpb.UserId{OpaqueId: "owner"}}
			info := &provider.ResourceInfo{
				Id: &provider.ResourceId{StorageId: "stor", OpaqueId: "res"}, Type: tc.kind,
				Path: "/doc", MimeType: "text/plain", PermissionSet: permissions.NewManagerRole().CS3ResourcePermissions(),
			}
			info.PermissionSet.DenyGrant = false
			gw.EXPECT().Stat(mock.Anything, mock.Anything).Return(&provider.StatResponse{Status: ok, Info: info}, nil)
			created := &ocmv1beta1.Share{
				Id: &ocmv1beta1.ShareId{OpaqueId: "share"}, ResourceId: info.Id, Grantee: userGrantee(holder()),
				Owner: owner.Id, Creator: owner.Id, Ctime: &types.Timestamp{},
			}
			if tc.status == http.StatusOK {
				gw.EXPECT().GetInfoByDomain(mock.Anything, mock.Anything).Return(&providerpb.GetInfoByDomainResponse{Status: ok}, nil)
				gw.EXPECT().GetAcceptedUser(mock.Anything, mock.Anything).Return(&invitepb.GetAcceptedUserResponse{
					Status: ok, RemoteUser: &userpb.User{Id: holder()},
				}, nil)
				gw.EXPECT().GetUser(mock.Anything, mock.Anything).Return(&userpb.GetUserResponse{Status: ok, User: owner}, nil)
				gw.EXPECT().CreateOCMShare(mock.Anything, mock.Anything).
					Run(func(_ context.Context, req *ocmv1beta1.CreateOCMShareRequest, _ ...grpc.CallOption) {
						created.AccessMethods = req.AccessMethods
					}).Return(&ocmv1beta1.CreateOCMShareResponse{Status: ok, Share: created}, nil).Once()
			}
			path := fmt.Sprintf("/shares?format=json&path=/doc&shareType=%d&permissions=%d", tc.shareType, tc.mask)
			path += "&shareWith=peer&shareWithUser=remote-user&shareWithProvider=remote.example.com"
			r := httptest.NewRequestWithContext(appctx.ContextSetUser(t.Context(), owner), http.MethodPost, path, nil)
			w := httptest.NewRecorder()
			h := &shares.Handler{}
			h.Init(&ocsconfig.Config{}, nil)
			h.CreateShare(w, r)
			require.Equal(t, tc.status, w.Code)
			if tc.status == http.StatusOK {
				want := permissions.NewFileEditorRole().CS3ResourcePermissions()
				require.Len(t, created.AccessMethods, 2)
				require.True(t, proto.Equal(want, created.AccessMethods[0].GetWebdavOptions().GetPermissions()))
				require.True(t, proto.Equal(want, created.AccessMethods[1].GetWebappOptions().GetPermissions()))
				require.Contains(t, w.Body.String(), `"permissions":7`)
			} else {
				require.Contains(t, w.Body.String(), "no deny grant on resource")
			}
		})
	}
}

func TestAuthenticateRefusesRemovedShare(t *testing.T) {
	mgr := testJWTManager()
	tok := mintFor(t, mgr, liveShare("share-gone", "res", permissions.NewEditorRole()))
	useGateway(t)

	_, _, err := mgr.Authenticate(context.Background(), "share-gone", tok)
	if _, ok := err.(errtypes.InvalidCredentials); !ok {
		t.Errorf("expected InvalidCredentials, got %T: %v", err, err)
	}
}

func TestAuthenticateRefusesOtherResource(t *testing.T) {
	mgr := testJWTManager()
	tok := mintFor(t, mgr, liveShare("share-abc", "res", permissions.NewEditorRole()))
	useGateway(t, liveShare("share-abc", "other-res", permissions.NewEditorRole()))

	_, _, err := mgr.Authenticate(context.Background(), "share-abc", tok)
	if _, ok := err.(errtypes.InvalidCredentials); !ok {
		t.Errorf("expected InvalidCredentials, got %T: %v", err, err)
	}
}

// signToken signs a token without client_id. MintToken always sets it for a code-flow
// scope and refuses two of them, but the token manager accepts such a token.
func signToken(t *testing.T, u *userpb.User, scopes map[string]*authpb.Scope) string {
	t.Helper()
	tok, err := gojwt.NewWithClaims(gojwt.SigningMethodHS256, gojwt.MapClaims{
		"exp":   time.Now().Add(time.Hour).Unix(),
		"user":  u,
		"scope": scopes,
	}).SignedString([]byte("testsecret123"))
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

// authenticate reports a panic as a failure of the case, so that the other cases still run.
func authenticate(t *testing.T, mgr *manager, shareID, tok string) (user *userpb.User, scopes map[string]*authpb.Scope, err error) {
	t.Helper()
	defer func() {
		if r := recover(); r != nil {
			t.Fatalf("grant check: Authenticate panicked: %v", r)
		}
	}()
	return mgr.Authenticate(context.Background(), shareID, tok)
}

func wantRefused(t *testing.T, user *userpb.User, scopes map[string]*authpb.Scope, err error) {
	t.Helper()
	if _, ok := err.(errtypes.InvalidCredentials); !ok {
		t.Errorf("grant check: got error %T, want InvalidCredentials", err)
	}
	if user != nil || scopes != nil {
		t.Errorf("grant check: a refusal must not return a user (%t) or scopes (%d)", user != nil, len(scopes))
	}
}

// wantCurrent checks that the user role and the only share scope come from live.
func wantCurrent(t *testing.T, live *ocmv1beta1.Share, role authpb.Role, roleStr string, user *userpb.User, scopes map[string]*authpb.Scope, err error) {
	t.Helper()
	if err != nil {
		t.Fatalf("grant check: got error %T, want access", err)
	}
	if got := string(user.GetOpaque().GetMap()["ocm-share-role"].GetValue()); got != roleStr {
		t.Errorf("role check: user role is %q, want %q", got, roleStr)
	}
	if got := scopes["ocmshare:"+live.GetId().GetOpaqueId()].GetRole(); got != role {
		t.Errorf("role check: scope role is %v, want %v", got, role)
	}
	shares, err := scope.GetOCMSharesFromScopes(scopes)
	if err != nil || len(shares) != 1 {
		t.Fatalf("grant check: got %d share scopes (%v), want 1", len(shares), err)
	}
	if shares[0].GetToken() != "" {
		t.Error("grant check: the scope carries the shared secret")
	}
	if !proto.Equal(&ocmv1beta1.Share{AccessMethods: shares[0].GetAccessMethods()}, &ocmv1beta1.Share{AccessMethods: live.GetAccessMethods()}) {
		t.Error("rights check: the scope does not carry the current access methods")
	}
}

func testBindingVariants(t *testing.T) {
	mixedCase := &userpb.UserId{OpaqueId: "remote-user", Idp: "Remote.Example.com:8443", Type: userpb.UserType_USER_TYPE_FEDERATED}

	for _, tc := range []struct {
		name     string
		target   string
		holder   *userpb.UserId
		scopeKey string
		launchID string
		// mint sets client_id from the scope. Without it the claim is absent.
		mint   bool
		live   func(*ocmv1beta1.Share)
		refuse bool
	}{
		{name: "named with client_id", target: "share-abc", mint: true},
		{name: "named without client_id", target: "share-abc"},
		{name: "root with client_id", mint: true},
		{name: "root without client_id"},
		{name: "same launch id", launchID: "share-abc", mint: true},
		{name: "provider with port and mixed case", target: "share-abc", holder: mixedCase, mint: true, live: func(s *ocmv1beta1.Share) {
			s.Grantee = userGrantee(proto.Clone(mixedCase).(*userpb.UserId))
		}},
		{name: "tenant only on the share", target: "share-abc", mint: true, live: func(s *ocmv1beta1.Share) {
			s.Grantee.GetUserId().TenantId = "tenant-a"
		}},

		{name: "other target", target: "share-other", mint: true, refuse: true},
		{name: "scope key of another share", target: "share-abc", scopeKey: "ocmshare:share-other", mint: true, refuse: true},
		{name: "scope key of another share at the root", scopeKey: "ocmshare:share-other", refuse: true},
		{name: "launch id of another share", launchID: "share-other", mint: true, refuse: true},
		{name: "live id of another share", target: "share-abc", mint: true, refuse: true, live: func(s *ocmv1beta1.Share) {
			s.Id = &ocmv1beta1.ShareId{OpaqueId: "share-other"}
		}},
		{name: "other storage", target: "share-abc", mint: true, refuse: true, live: func(s *ocmv1beta1.Share) {
			s.ResourceId.StorageId = "other-stor"
		}},
		{name: "other resource", target: "share-abc", mint: true, refuse: true, live: func(s *ocmv1beta1.Share) {
			s.ResourceId.OpaqueId = "other-res"
		}},
		// The stores also give the share to its owner, and SQL compares the owner
		// without the provider, so a successful read does not prove the grantee.
		{name: "other grantee, owner has the id of the holder", target: "share-abc", mint: true, refuse: true, live: func(s *ocmv1beta1.Share) {
			s.Owner = &userpb.UserId{OpaqueId: "remote-user"}
			s.Creator = &userpb.UserId{OpaqueId: "remote-user"}
			s.Grantee = userGrantee(&userpb.UserId{OpaqueId: "someone-else", Idp: "remote.example.com"})
		}},
		{name: "same id at another provider", target: "share-abc", mint: true, refuse: true, live: func(s *ocmv1beta1.Share) {
			s.Grantee.GetUserId().Idp = "other.example.com"
		}},
		{name: "other provider spelling", target: "share-abc", mint: true, refuse: true, live: func(s *ocmv1beta1.Share) {
			s.Grantee.GetUserId().Idp = "Remote.example.com"
		}},
		{name: "no grantee", target: "share-abc", mint: true, refuse: true, live: func(s *ocmv1beta1.Share) {
			s.Grantee = nil
		}},
		{name: "group grantee", target: "share-abc", mint: true, refuse: true, live: func(s *ocmv1beta1.Share) {
			s.Grantee = &provider.Grantee{
				Type: provider.GranteeType_GRANTEE_TYPE_GROUP,
				Id:   &provider.Grantee_GroupId{GroupId: &grouppb.GroupId{OpaqueId: "remote-user", Idp: "remote.example.com"}},
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mgr := testJWTManager()
			if tc.holder == nil {
				tc.holder = holder()
			}
			scopes, err := scope.AddCodeFlowOCMShareScope(liveShare("share-abc", "res", permissions.NewEditorRole()), authpb.Role_ROLE_EDITOR, nil)
			if err != nil {
				t.Fatal(err)
			}
			if tc.scopeKey != "" {
				scopes[tc.scopeKey] = scopes["ocmshare:share-abc"]
				delete(scopes, "ocmshare:share-abc")
			}
			u := &userpb.User{Id: tc.holder, Opaque: &types.Opaque{Map: map[string]*types.OpaqueEntry{
				"ocm-share-role": {Decoder: "plain", Value: []byte("editor")},
			}}}
			if tc.launchID != "" {
				u.Opaque.Map["ocm-share-id"] = &types.OpaqueEntry{Decoder: "plain", Value: []byte(tc.launchID)}
			}
			var tok string
			if tc.mint {
				if tok, err = mgr.tokenmgr.MintToken(context.Background(), u, scopes); err != nil {
					t.Fatal(err)
				}
			} else {
				tok = signToken(t, u, scopes)
			}
			if _, _, err := mgr.tokenmgr.DismantleToken(context.Background(), tok); err != nil {
				t.Fatalf("binding check: the token itself must be valid: %v", err)
			}

			live := liveShare("share-abc", "res", permissions.NewViewerRole())
			live.Token = "live-secret"
			if tc.live != nil {
				tc.live(live)
			}
			gw := useGateway(t)
			gw.shares["share-abc"] = live

			user, got, err := authenticate(t, mgr, tc.target, tok)
			if tc.refuse {
				wantRefused(t, user, got, err)
				return
			}
			wantCurrent(t, live, authpb.Role_ROLE_VIEWER, "viewer", user, got, err)
			if len(gw.tokens) != 1 || gw.tokens[0] != tok {
				t.Errorf("binding check: got %d reads, want one with the bearer token", len(gw.tokens))
			}
		})
	}
}

func testLiveRights(t *testing.T) {
	viewer := permissions.NewViewerRole().CS3ResourcePermissions()
	editor := permissions.NewEditorRole().CS3ResourcePermissions()
	viewOnly := &provider.ResourcePermissions{GetPath: true, ListContainer: true, Stat: true}
	methods := func(m ...*ocmv1beta1.AccessMethod) []*ocmv1beta1.AccessMethod { return m }

	for _, tc := range []struct {
		name    string
		methods []*ocmv1beta1.AccessMethod
		role    authpb.Role
		roleStr string
	}{
		{"webdav viewer", methods(ocmshare.NewWebDavAccessMethod(viewer, nil, nil)), authpb.Role_ROLE_VIEWER, "viewer"},
		{"webdav editor", methods(ocmshare.NewWebDavAccessMethod(editor, nil, nil)), authpb.Role_ROLE_EDITOR, "editor"},
		{name: "app-only view", methods: methods(ocmshare.NewWebappAccessMethod(viewOnly, nil))},

		{name: "no methods"},
		{name: "nil method", methods: methods(nil)},
		{name: "no term", methods: methods(&ocmv1beta1.AccessMethod{})},
		{name: "no webdav options", methods: methods(&ocmv1beta1.AccessMethod{Term: &ocmv1beta1.AccessMethod_WebdavOptions{}})},
		{name: "no webdav permissions", methods: methods(ocmshare.NewWebDavAccessMethod(nil, nil, nil))},
		{name: "no webapp options", methods: methods(&ocmv1beta1.AccessMethod{Term: &ocmv1beta1.AccessMethod_WebappOptions{}})},
		{name: "no webapp permissions", methods: methods(ocmshare.NewWebappAccessMethod(nil, nil))},
		{name: "malformed second method", methods: methods(ocmshare.NewWebDavAccessMethod(viewer, nil, nil), ocmshare.NewWebappAccessMethod(nil, nil))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mgr := testJWTManager()
			scopes, err := scope.AddCodeFlowOCMShareScope(liveShare("share-abc", "res", permissions.NewEditorRole()), authpb.Role_ROLE_EDITOR,
				map[string]*authpb.Scope{"unrelated": {Role: authpb.Role_ROLE_VIEWER}})
			if err != nil {
				t.Fatal(err)
			}
			tok, err := mgr.tokenmgr.MintToken(context.Background(), &userpb.User{Id: holder()}, scopes)
			if err != nil {
				t.Fatal(err)
			}
			live := liveShare("share-abc", "res", permissions.NewViewerRole())
			live.AccessMethods = tc.methods
			useGateway(t, live)

			user, got, err := authenticate(t, mgr, "share-abc", tok)
			if tc.roleStr == "" {
				wantRefused(t, user, got, err)
				return
			}
			wantCurrent(t, live, tc.role, tc.roleStr, user, got, err)
			if got["unrelated"].GetRole() != authpb.Role_ROLE_VIEWER || len(got) != 2 {
				t.Errorf("grant check: the other scopes must stay, got %d scopes", len(got))
			}
		})
	}
}

func testAmbiguousTarget(t *testing.T) {
	type add func(*ocmv1beta1.Share, authpb.Role, map[string]*authpb.Scope) (map[string]*authpb.Scope, error)
	for kind, addScope := range map[string]add{
		"code-flow": scope.AddCodeFlowOCMShareScope,
		"legacy":    scope.AddOCMShareScope,
	} {
		for _, editorID := range []string{"share-one", "share-two"} {
			for _, target := range []string{"", "share-one", "share-two"} {
				t.Run(kind+"/editor on "+editorID+"/target "+target, func(t *testing.T) {
					mgr := testJWTManager()
					var scopes map[string]*authpb.Scope
					for _, id := range []string{"share-one", "share-two"} {
						role := permissions.NewViewerRole()
						if id == editorID {
							role = permissions.NewEditorRole()
						}
						s := liveShare(id, "res-"+id, role)
						s.Token = "secret-" + id
						authRole, _ := ocmshare.GetRole(s)
						var err error
						if scopes, err = addScope(s, authRole, scopes); err != nil {
							t.Fatal(err)
						}
					}
					tok := signToken(t, &userpb.User{Id: holder(), Opaque: &types.Opaque{Map: map[string]*types.OpaqueEntry{
						"ocm-share-role": {Decoder: "plain", Value: []byte("editor")},
					}}}, scopes)

					// The refusal must come from the selection, not from a token that does not decode.
					_, decoded, err := mgr.tokenmgr.DismantleToken(context.Background(), tok)
					if err != nil {
						t.Fatalf("multi check: the token itself must be valid: %v", err)
					}
					grants, err := scope.GetOCMSharesFromScopes(decoded)
					if err != nil || len(grants) != 2 || grants[0].GetId().GetOpaqueId() == grants[1].GetId().GetOpaqueId() {
						t.Fatalf("multi check: the token must carry two shares, got %d (%v)", len(grants), err)
					}

					gw := useGateway(t,
						liveShare("share-one", "res-share-one", permissions.NewViewerRole()),
						liveShare("share-two", "res-share-two", permissions.NewViewerRole()))
					user, got, err := authenticate(t, mgr, target, tok)
					wantRefused(t, user, got, err)
					if len(gw.tokens) != 0 {
						t.Errorf("multi check: got %d share reads before the refusal, want none", len(gw.tokens))
					}
				})
			}
		}
	}
}

// testReopenedJSONStore reads the share from a file that a new store opens, because
// the JSON store can hold access methods without permissions.
func testReopenedJSONStore(t *testing.T) {
	viewer := permissions.NewViewerRole().CS3ResourcePermissions()
	for name, tc := range map[string]struct {
		method *ocmv1beta1.AccessMethod
		refuse bool
	}{
		"healthy":               {ocmshare.NewWebDavAccessMethod(viewer, nil, nil), false},
		"no term":               {&ocmv1beta1.AccessMethod{}, true},
		"no webdav options":     {&ocmv1beta1.AccessMethod{Term: &ocmv1beta1.AccessMethod_WebdavOptions{}}, true},
		"no webdav permissions": {ocmshare.NewWebDavAccessMethod(nil, nil, nil), true},
		"no webapp permissions": {ocmshare.NewWebappAccessMethod(nil, ocmshare.DefaultWebappRequirements), true},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			conf := map[string]any{"file": filepath.Join(t.TempDir(), "shares.json")}
			stored := liveShare("share-abc", "res", permissions.NewViewerRole())
			stored.Owner = &userpb.UserId{OpaqueId: "owner", Idp: "local.example.com"}
			stored.Creator = stored.Owner
			stored.AccessMethods = []*ocmv1beta1.AccessMethod{tc.method}

			store, err := ocmjson.New(ctx, conf)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := store.StoreShare(ctx, stored); err != nil {
				t.Fatal(err)
			}
			if store, err = ocmjson.New(ctx, conf); err != nil {
				t.Fatal(err)
			}
			live, err := store.GetShare(ctx, &userpb.User{Id: holder()}, &ocmv1beta1.ShareReference{
				Spec: &ocmv1beta1.ShareReference_Id{Id: stored.GetId()},
			})
			if err != nil {
				t.Fatal(err)
			}
			if len(live.GetAccessMethods()) != 1 {
				t.Fatalf("rights check: the store returned %d access methods, want 1", len(live.GetAccessMethods()))
			}

			mgr := testJWTManager()
			tok := mintFor(t, mgr, liveShare("share-abc", "res", permissions.NewEditorRole()))
			useGateway(t, live)
			user, scopes, err := authenticate(t, mgr, "share-abc", tok)
			if tc.refuse {
				wantRefused(t, user, scopes, err)
				return
			}
			wantCurrent(t, live, authpb.Role_ROLE_VIEWER, "viewer", user, scopes, err)
		})
	}
}
