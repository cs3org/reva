package appprovider

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	apppb "github.com/cs3org/go-cs3apis/cs3/app/provider/v1beta1"
	authpb "github.com/cs3org/go-cs3apis/cs3/auth/provider/v1beta1"
	gateway "github.com/cs3org/go-cs3apis/cs3/gateway/v1beta1"
	userpb "github.com/cs3org/go-cs3apis/cs3/identity/user/v1beta1"
	rpc "github.com/cs3org/go-cs3apis/cs3/rpc/v1beta1"
	ocm "github.com/cs3org/go-cs3apis/cs3/sharing/ocm/v1beta1"
	provider "github.com/cs3org/go-cs3apis/cs3/storage/provider/v1beta1"
	typespb "github.com/cs3org/go-cs3apis/cs3/types/v1beta1"
	mockgateway "github.com/cs3org/go-cs3apis/mocks/github.com/cs3org/go-cs3apis/cs3/gateway/v1beta1"
	"github.com/cs3org/reva/v3/pkg/appctx"
	"github.com/cs3org/reva/v3/pkg/auth/manager/ocmexchangedtoken"
	"github.com/cs3org/reva/v3/pkg/auth/scope"
	ocmshare "github.com/cs3org/reva/v3/pkg/ocm/share"
	"github.com/cs3org/reva/v3/pkg/permissions"
	"github.com/cs3org/reva/v3/pkg/token/manager/jwt"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"
)

type ocmOpenGateway struct {
	gateway.GatewayAPIClient
	perms   *provider.ResourcePermissions
	open    *gateway.OpenInAppRequest
	openRes *apppb.OpenInAppResponse
	// authCode replaces the result of a valid token when it is set.
	authCode rpc.Code
}

func (g *ocmOpenGateway) Authenticate(_ context.Context, req *gateway.AuthenticateRequest, _ ...grpc.CallOption) (*gateway.AuthenticateResponse, error) {
	if req.Type != "ocmexchangedtoken" || req.ClientSecret != "exchanged.jwt.token" {
		return &gateway.AuthenticateResponse{Status: &rpc.Status{Code: rpc.Code_CODE_UNAUTHENTICATED}}, nil
	}
	if g.authCode != rpc.Code_CODE_INVALID {
		return &gateway.AuthenticateResponse{Status: &rpc.Status{Code: g.authCode}}, nil
	}
	return &gateway.AuthenticateResponse{
		Status: &rpc.Status{Code: rpc.Code_CODE_OK},
		Token:  "gateway-token",
		User: &userpb.User{Opaque: &typespb.Opaque{Map: map[string]*typespb.OpaqueEntry{
			"ocm-share-id": {Decoder: "plain", Value: []byte("share1")},
		}}},
	}, nil
}

func (g *ocmOpenGateway) GetOCMShare(_ context.Context, _ *ocm.GetOCMShareRequest, _ ...grpc.CallOption) (*ocm.GetOCMShareResponse, error) {
	return &ocm.GetOCMShareResponse{
		Status: &rpc.Status{Code: rpc.Code_CODE_OK},
		Share: &ocm.Share{AccessMethods: []*ocm.AccessMethod{
			{Term: &ocm.AccessMethod_WebappOptions{WebappOptions: &ocm.WebappAccessMethod{Permissions: g.perms}}},
		}},
	}, nil
}

func (g *ocmOpenGateway) OpenInApp(_ context.Context, req *gateway.OpenInAppRequest, _ ...grpc.CallOption) (*apppb.OpenInAppResponse, error) {
	g.open = req
	return g.openRes, nil
}

func postOCMOpen(t *testing.T, gw gateway.GatewayAPIClient, target string, form url.Values) *httptest.ResponseRecorder {
	t.Helper()
	stampGateway(gw)
	req := httptest.NewRequest(http.MethodPost, target, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if i := strings.Index(target, "/ocm-open/"); i >= 0 {
		req.SetPathValue("rel", target[i+len("/ocm-open/"):])
	}
	rec := httptest.NewRecorder()
	(&svc{conf: &Config{}}).handleOCMOpen(rec, req)
	return rec
}

func okOpen() *apppb.OpenInAppResponse {
	return &apppb.OpenInAppResponse{
		Status: &rpc.Status{Code: rpc.Code_CODE_OK},
		AppUrl: &apppb.OpenInAppURL{
			AppUrl:         "https://collabora.example/edit?x=1",
			Method:         http.MethodPost,
			FormParameters: map[string]string{"access_token": "wopi-token"},
		},
	}
}

func TestHandleOCMOpenLaunchesAppForShareRole(t *testing.T) {
	view := &provider.ResourcePermissions{Stat: true, GetPath: true, ListContainer: true}
	for name, tt := range map[string]struct {
		perms *provider.ResourcePermissions
		want  gateway.OpenInAppRequest_ViewMode
	}{
		"write": {&provider.ResourcePermissions{Stat: true, InitiateFileUpload: true}, gateway.OpenInAppRequest_VIEW_MODE_READ_WRITE},
		"read":  {&provider.ResourcePermissions{Stat: true, InitiateFileDownload: true}, gateway.OpenInAppRequest_VIEW_MODE_READ_ONLY},
		"view":  {view, gateway.OpenInAppRequest_VIEW_MODE_VIEW_ONLY},
	} {
		want := tt.want
		t.Run(name, func(t *testing.T) {
			gw := &ocmOpenGateway{perms: tt.perms, openRes: okOpen()}
			rec := postOCMOpen(t, gw, "/app/ocm-open/dir/notes.md", url.Values{
				"access_token": {"exchanged.jwt.token"},
				"appname":      {"CodiMD"},
			})
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, body %s", rec.Code, rec.Body)
			}
			if gw.open.GetRef().GetPath() != "/ocm/share1/dir/notes.md" || gw.open.GetApp() != "CodiMD" || gw.open.GetViewMode() != want {
				t.Fatalf("OpenInApp request = %v", gw.open)
			}
			body := rec.Body.String()
			if !strings.Contains(body, `action="https://collabora.example/edit?x=1"`) ||
				!strings.Contains(body, `name="access_token" value="wopi-token"`) {
				t.Fatalf("launch form missing: %s", body)
			}
			if csp := rec.Header().Get("Content-Security-Policy"); !strings.Contains(csp, "form-action https://collabora.example;") {
				t.Fatalf("CSP = %q", csp)
			}
		})
	}
}

func TestOCMOpenLaunchToken(t *testing.T) {
	cfg := map[string]any{"secret": "launch-test-key"}
	signer, err := jwt.New(cfg)
	require.NoError(t, err)
	manager, err := ocmexchangedtoken.New(t.Context(), map[string]any{
		"token_managers": map[string]map[string]any{"jwt": cfg},
	})
	require.NoError(t, err)
	user := &userpb.User{
		Id: &userpb.UserId{OpaqueId: "guest", Idp: "remote.example", Type: userpb.UserType_USER_TYPE_FEDERATED},
		Opaque: &typespb.Opaque{Map: map[string]*typespb.OpaqueEntry{
			"ocm-share-id":   {Decoder: "plain", Value: []byte("share1")},
			"ocm-share-role": {Decoder: "plain", Value: []byte("viewer")},
		}},
	}
	dav := ocmshare.NewWebDavAccessMethod(permissions.NewViewerRole().CS3ResourcePermissions(), nil, nil)
	app := ocmshare.NewWebappAccessMethod(permissions.NewEditorRole().CS3ResourcePermissions(), nil)
	app.GetWebappOptions().AppNames = []string{"notes"}
	share := &ocm.Share{
		Id:            &ocm.ShareId{OpaqueId: "share1"},
		ResourceId:    &provider.ResourceId{StorageId: "stor", OpaqueId: "res"},
		Grantee:       &provider.Grantee{Type: provider.GranteeType_GRANTEE_TYPE_USER, Id: &provider.Grantee_UserId{UserId: user.Id}},
		AccessMethods: []*ocm.AccessMethod{dav, app},
	}
	scopes, err := scope.AddCodeFlowOCMShareScope(ocmshare.ForMethod(share, ocmshare.WebDAV), authpb.Role_ROLE_VIEWER, nil)
	require.NoError(t, err)
	bearer, err := signer.MintToken(t.Context(), user, scopes)
	require.NoError(t, err)

	ok := &rpc.Status{Code: rpc.Code_CODE_OK}
	gw := mockgateway.NewMockGatewayAPIClient(t)
	gw.EXPECT().GetOCMShare(mock.Anything, mock.Anything).Return(&ocm.GetOCMShareResponse{Status: ok, Share: share}, nil).Twice()
	gw.EXPECT().Authenticate(mock.Anything, mock.Anything).RunAndReturn(func(ctx context.Context, req *gateway.AuthenticateRequest, _ ...grpc.CallOption) (*gateway.AuthenticateResponse, error) {
		require.Equal(t, "ocmexchangedtoken", req.Type)
		require.Equal(t, ocmshare.WebappClientID, req.ClientId)
		u, grants, err := manager.Authenticate(ctx, req.ClientId, req.ClientSecret)
		require.NoError(t, err)
		token, err := signer.MintToken(ctx, u, grants)
		require.NoError(t, err)
		return &gateway.AuthenticateResponse{Status: ok, User: u, Token: token}, nil
	}).Once()
	gw.EXPECT().OpenInApp(mock.Anything, mock.Anything).Run(func(ctx context.Context, req *gateway.OpenInAppRequest, _ ...grpc.CallOption) {
		require.Equal(t, gateway.OpenInAppRequest_VIEW_MODE_READ_WRITE, req.ViewMode)
		u, grants, err := signer.DismantleToken(ctx, appctx.ContextMustGetToken(ctx))
		require.NoError(t, err)
		require.Equal(t, "editor", string(u.GetOpaque().GetMap()["ocm-share-role"].GetValue()))
		require.Equal(t, authpb.Role_ROLE_EDITOR, grants["ocmshare:share1"].GetRole())
		shares, err := scope.GetOCMSharesFromScopes(grants)
		require.NoError(t, err)
		require.Len(t, shares, 1)
		require.Len(t, shares[0].GetAccessMethods(), 1)
		// The viewer WebDAV method leaves the app editor without delete, create and move.
		limited := proto.CloneOf(app)
		p := limited.GetWebappOptions().GetPermissions()
		p.Delete, p.CreateContainer, p.Move = false, false, false
		require.True(t, proto.Equal(limited, shares[0].GetAccessMethods()[0]))
	}).Return(okOpen(), nil).Once()
	rec := postOCMOpen(t, gw, "/app/ocm-open", url.Values{"access_token": {bearer}, "appname": {"notes"}})
	require.Equal(t, http.StatusOK, rec.Code)
}

func TestHandleOCMOpenRejectsBadRequests(t *testing.T) {
	good := url.Values{"access_token": {"exchanged.jwt.token"}}
	tests := []struct {
		name   string
		target string
		form   url.Values
		gw     *ocmOpenGateway
		want   int
	}{
		{"missing token", "/app/ocm-open", url.Values{}, &ocmOpenGateway{}, http.StatusUnauthorized},
		{"token refused", "/app/ocm-open", url.Values{"access_token": {"other"}}, &ocmOpenGateway{}, http.StatusUnauthorized},
		{"share removed", "/app/ocm-open", good, &ocmOpenGateway{authCode: rpc.Code_CODE_PERMISSION_DENIED}, http.StatusUnauthorized},
		{"webapp not offered", "/app/ocm-open", good, &ocmOpenGateway{authCode: rpc.Code_CODE_NOT_FOUND}, http.StatusForbidden},
		{"server fault", "/app/ocm-open", good, &ocmOpenGateway{authCode: rpc.Code_CODE_INTERNAL}, http.StatusInternalServerError},
		{"path traversal", "/app/ocm-open/a/../b", good, &ocmOpenGateway{perms: &provider.ResourcePermissions{Stat: true}}, http.StatusBadRequest},
		{"app not offered", "/app/ocm-open", good, &ocmOpenGateway{perms: &provider.ResourcePermissions{Stat: true}, openRes: &apppb.OpenInAppResponse{Status: &rpc.Status{Code: rpc.Code_CODE_PERMISSION_DENIED}}}, http.StatusForbidden},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rec := postOCMOpen(t, tt.gw, tt.target, tt.form)
			if rec.Code != tt.want {
				t.Fatalf("status = %d, want %d", rec.Code, tt.want)
			}
			if strings.Contains(rec.Body.String(), "exchanged.jwt.token") {
				t.Fatal("response leaks the access token")
			}
		})
	}
}

func TestHandleOCMOpenIgnoresTokenInQuery(t *testing.T) {
	gw := &ocmOpenGateway{perms: &provider.ResourcePermissions{Stat: true}, openRes: okOpen()}
	rec := postOCMOpen(t, gw, "/app/ocm-open?access_token=exchanged.jwt.token", url.Values{})
	if rec.Code != http.StatusUnauthorized || gw.open != nil {
		t.Fatalf("status = %d, open = %v", rec.Code, gw.open)
	}
}
