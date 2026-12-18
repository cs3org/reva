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

package gateway

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	appprovider "github.com/cs3org/go-cs3apis/cs3/app/provider/v1beta1"
	appregistry "github.com/cs3org/go-cs3apis/cs3/app/registry/v1beta1"
	authpb "github.com/cs3org/go-cs3apis/cs3/auth/provider/v1beta1"
	authregistry "github.com/cs3org/go-cs3apis/cs3/auth/registry/v1beta1"
	gateway "github.com/cs3org/go-cs3apis/cs3/gateway/v1beta1"
	userpb "github.com/cs3org/go-cs3apis/cs3/identity/user/v1beta1"
	rpc "github.com/cs3org/go-cs3apis/cs3/rpc/v1beta1"
	ocm "github.com/cs3org/go-cs3apis/cs3/sharing/ocm/v1beta1"
	provider "github.com/cs3org/go-cs3apis/cs3/storage/provider/v1beta1"
	types "github.com/cs3org/go-cs3apis/cs3/types/v1beta1"
	"github.com/cs3org/reva/v3/internal/grpc/services/authprovider"
	"github.com/cs3org/reva/v3/pkg/appctx"
	_ "github.com/cs3org/reva/v3/pkg/auth/manager/ocmexchangedtoken"
	_ "github.com/cs3org/reva/v3/pkg/auth/manager/ocmshares"
	"github.com/cs3org/reva/v3/pkg/auth/scope"
	ocmshare "github.com/cs3org/reva/v3/pkg/ocm/share"
	"github.com/cs3org/reva/v3/pkg/permissions"
	revaservice "github.com/cs3org/reva/v3/pkg/service"
	"github.com/cs3org/reva/v3/pkg/token"
	"github.com/cs3org/reva/v3/pkg/token/manager/jwt"
	gojwt "github.com/golang-jwt/jwt/v5"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"
)

func TestUserTypeLabel(t *testing.T) {
	for typ, want := range map[userpb.UserType]string{
		userpb.UserType_USER_TYPE_PRIMARY:     "primary",
		userpb.UserType_USER_TYPE_SECONDARY:   "secondary",
		userpb.UserType_USER_TYPE_SERVICE:     "service",
		userpb.UserType_USER_TYPE_LIGHTWEIGHT: "lightweight",
		userpb.UserType_USER_TYPE_FEDERATED:   "federated",
	} {
		if got := userTypeLabel(typ); got != want {
			t.Errorf("userTypeLabel(%v) = %q, want %q", typ, got, want)
		}
	}
}

const (
	exchangeSecret  = "exchange-test-secret"
	exchangeAddress = "ocm-exchange-test"
)

// exchangeGateway gives the shares that the exchanged-token manager reads again.
// Every share other than the given one is a healthy viewer share.
type exchangeGateway struct {
	gateway.GatewayAPIClient
	share *ocm.Share
	// lookup replaces the answer when it is set.
	lookup func() (*ocm.GetOCMShareResponse, error)
}

func (g *exchangeGateway) GetOCMShare(_ context.Context, req *ocm.GetOCMShareRequest, _ ...grpc.CallOption) (*ocm.GetOCMShareResponse, error) {
	if g.lookup != nil {
		return g.lookup()
	}
	share := g.share
	if id := req.GetRef().GetId().GetOpaqueId(); id != share.GetId().GetOpaqueId() {
		share = exchangeShare(id, permissions.NewViewerRole().CS3ResourcePermissions())
	}
	return &ocm.GetOCMShareResponse{Status: &rpc.Status{Code: rpc.Code_CODE_OK}, Share: share}, nil
}

func (g *exchangeGateway) GetOCMShareByToken(context.Context, *ocm.GetOCMShareByTokenRequest, ...grpc.CallOption) (*ocm.GetOCMShareByTokenResponse, error) {
	return nil, errors.New("lookup-secret")
}

type exchangeRegistry struct {
	authregistry.RegistryAPIClient
	address string
}

func (r *exchangeRegistry) GetAuthProviders(context.Context, *authregistry.GetAuthProvidersRequest, ...grpc.CallOption) (*authregistry.GetAuthProvidersResponse, error) {
	if r.address == "" {
		return &authregistry.GetAuthProvidersResponse{Status: &rpc.Status{Code: rpc.Code_CODE_NOT_FOUND}}, nil
	}
	return &authregistry.GetAuthProvidersResponse{
		Status:    &rpc.Status{Code: rpc.Code_CODE_OK},
		Providers: []*authregistry.ProviderInfo{{Address: r.address}},
	}, nil
}

// localAuthProvider calls the auth provider service without a listener.
type localAuthProvider struct {
	authpb.ProviderAPIClient
	srv authpb.ProviderAPIServer
}

func (p *localAuthProvider) Authenticate(ctx context.Context, req *authpb.AuthenticateRequest, _ ...grpc.CallOption) (*authpb.AuthenticateResponse, error) {
	return p.srv.Authenticate(ctx, req)
}

type countingSigner struct {
	token.Manager
	mints int
	// failAt is the number of the call that fails. Zero means no failure.
	failAt int
}

func (s *countingSigner) MintToken(ctx context.Context, u *userpb.User, scopes map[string]*authpb.Scope) (string, error) {
	s.mints++
	if s.mints == s.failAt {
		return "", errors.New("signer-secret " + u.GetId().GetOpaqueId())
	}
	return s.Manager.MintToken(ctx, u, scopes)
}

// useExchange wires the gateway to the real auth provider service and exchanged-token manager.
func useExchange(t *testing.T, live *ocm.Share) (*svc, *countingSigner) {
	t.Helper()
	srv, err := authprovider.New(context.Background(), map[string]any{
		"auth_manager": "ocmexchangedtoken",
		"auth_managers": map[string]map[string]any{"ocmexchangedtoken": {
			"token_managers": map[string]map[string]any{"jwt": {"secret": exchangeSecret}},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	revaservice.SetClientAt(exchangeAddress, &localAuthProvider{srv: srv.(authpb.ProviderAPIServer)})
	stampAuthPeers(&exchangeRegistry{address: exchangeAddress}, &exchangeGateway{share: live})
	t.Cleanup(func() {
		revaservice.SetClientAt(exchangeAddress, nil)
		stampAuthPeers(nil, nil)
	})

	mgr, err := jwt.New(map[string]any{"secret": exchangeSecret})
	if err != nil {
		t.Fatal(err)
	}
	signer := &countingSigner{Manager: mgr}
	return &svc{c: &config{DisableHomeCreationOnLogin: true}, tokenmgr: signer}, signer
}

func exchangeShare(id string, perms *provider.ResourcePermissions) *ocm.Share {
	return &ocm.Share{
		Id:         &ocm.ShareId{OpaqueId: id},
		ResourceId: &provider.ResourceId{StorageId: "stor", OpaqueId: "res-" + id},
		Token:      "shared-secret-" + id,
		Creator:    &userpb.UserId{OpaqueId: "owner", Idp: "local.example.com"},
		Grantee: &provider.Grantee{
			Type: provider.GranteeType_GRANTEE_TYPE_USER,
			Id:   &provider.Grantee_UserId{UserId: &userpb.UserId{OpaqueId: "remote-user", Idp: "remote.example.com", Type: userpb.UserType_USER_TYPE_FEDERATED}},
		},
		AccessMethods: []*ocm.AccessMethod{ocmshare.NewWebDavAccessMethod(perms, nil, nil)},
	}
}

// exchangedToken signs an Editor token for the shares. client_id stays absent,
// because the minter refuses two code-flow scopes and the reader does not.
func exchangedToken(t *testing.T, ids ...string) string {
	t.Helper()
	var scopes map[string]*authpb.Scope
	for _, id := range ids {
		var err error
		if scopes, err = scope.AddCodeFlowOCMShareScope(exchangeShare(id, permissions.NewEditorRole().CS3ResourcePermissions()), authpb.Role_ROLE_EDITOR, scopes); err != nil {
			t.Fatal(err)
		}
	}
	tkn, err := gojwt.NewWithClaims(gojwt.SigningMethodHS256, gojwt.MapClaims{
		"exp": time.Now().Add(time.Hour).Unix(),
		"user": &userpb.User{
			Id: &userpb.UserId{OpaqueId: "remote-user", Idp: "remote.example.com", Type: userpb.UserType_USER_TYPE_FEDERATED},
			Opaque: &types.Opaque{Map: map[string]*types.OpaqueEntry{
				"ocm-share-role": {Decoder: "plain", Value: []byte("editor")},
			}},
		},
		"scope": scopes,
	}).SignedString([]byte(exchangeSecret))
	if err != nil {
		t.Fatal(err)
	}
	return tkn
}

const launchAddress = "test-ocm-launch"

type launchRegistry struct{ appregistry.RegistryAPIClient }

func (launchRegistry) GetAppProviders(context.Context, *appregistry.GetAppProvidersRequest, ...grpc.CallOption) (*appregistry.GetAppProvidersResponse, error) {
	return &appregistry.GetAppProvidersResponse{
		Status: &rpc.Status{Code: rpc.Code_CODE_OK},
		Providers: []*appregistry.ProviderInfo{
			{Name: "Collabora", Address: launchAddress},
			{Name: "CodiMD", Address: launchAddress},
		},
	}, nil
}

type launchProvider struct {
	appprovider.ProviderAPIClient
	tokens []string
}

func (p *launchProvider) OpenInApp(_ context.Context, req *appprovider.OpenInAppRequest, _ ...grpc.CallOption) (*appprovider.OpenInAppResponse, error) {
	p.tokens = append(p.tokens, req.AccessToken)
	return &appprovider.OpenInAppResponse{Status: &rpc.Status{Code: rpc.Code_CODE_OK}}, nil
}

func TestOCMLaunchAuthStatus(t *testing.T) {
	const invalid = "not-a-real-token"
	for _, tt := range []struct {
		name, authType, clientID, token string
		registered                      bool
		want                            rpc.Code
	}{
		{"missing provider", "ocmexchangedtoken", ocmshare.WebappClientID, invalid, false, rpc.Code_CODE_UNAUTHENTICATED},
		{"invalid token", "ocmexchangedtoken", ocmshare.WebappClientID, invalid, true, rpc.Code_CODE_PERMISSION_DENIED},
		{"no webapp method", "ocmexchangedtoken", ocmshare.WebappClientID, exchangedToken(t, "share-one"), true, rpc.Code_CODE_NOT_FOUND},
		{"missing DAV provider", "ocmexchangedtoken", "share-one", invalid, false, rpc.Code_CODE_NOT_FOUND},
		{"other missing provider", "basic", ocmshare.WebappClientID, invalid, false, rpc.Code_CODE_NOT_FOUND},
	} {
		t.Run(tt.name, func(t *testing.T) {
			gw, signer := useExchange(t, exchangeShare("share-one", permissions.NewViewerRole().CS3ResourcePermissions()))
			if !tt.registered {
				stampAuthPeers(&exchangeRegistry{}, nil)
			}
			res, err := gw.Authenticate(t.Context(), &gateway.AuthenticateRequest{
				Type: tt.authType, ClientId: tt.clientID, ClientSecret: tt.token,
			})
			require.NoError(t, err)
			require.Equal(t, tt.want, res.GetStatus().GetCode())
			require.Zero(t, signer.mints)
		})
	}
}

func TestOCMLaunchOfferedApp(t *testing.T) {
	stampAppPeers(t, nil, launchRegistry{})
	live := exchangeShare("share-one", permissions.NewViewerRole().CS3ResourcePermissions())
	app := ocmshare.NewWebappAccessMethod(permissions.NewEditorRole().CS3ResourcePermissions(), nil)
	app.GetWebappOptions().AppNames = []string{"Collabora"}
	live.AccessMethods = append(live.AccessMethods, app)
	gw, signer := useExchange(t, live)
	res, err := gw.Authenticate(t.Context(), &gateway.AuthenticateRequest{
		Type: "ocmexchangedtoken", ClientId: ocmshare.WebappClientID, ClientSecret: exchangedToken(t, "share-one"),
	})
	require.NoError(t, err)
	require.Equal(t, rpc.Code_CODE_OK, res.GetStatus().GetCode())
	_, scopes, err := signer.DismantleToken(t.Context(), res.GetToken())
	require.NoError(t, err)
	ctx := appctx.ContextSetToken(appctx.ContextSetScopes(t.Context(), scopes), res.GetToken())
	client := &launchProvider{}
	revaservice.SetClientAt(launchAddress, client)
	t.Cleanup(func() { revaservice.SetClientAt(launchAddress, nil) })
	for name, want := range map[string]rpc.Code{"Collabora": rpc.Code_CODE_OK, "CodiMD": rpc.Code_CODE_PERMISSION_DENIED} {
		req := &gateway.OpenInAppRequest{Ref: &provider.Reference{ResourceId: live.ResourceId}, App: name}
		ok, err := scope.VerifyScope(ctx, scopes, req)
		require.NoError(t, err)
		require.True(t, ok)
		opened, err := gw.openLocalResources(ctx, &provider.ResourceInfo{Id: live.ResourceId}, req)
		require.NoError(t, err)
		require.Equal(t, want, opened.GetStatus().GetCode(), name)
	}
	require.Equal(t, []string{res.GetToken()}, client.tokens)
}

func TestOCMExchangeMint(t *testing.T) {
	t.Run("current grant", testExchangeMintsCurrentGrant)
	t.Run("server fault", testExchangeServerFault)
	t.Run("other login type", testOtherLoginServerFault)
}

func testExchangeMintsCurrentGrant(t *testing.T) {
	viewer := permissions.NewViewerRole().CS3ResourcePermissions()
	login := func(t *testing.T, live *ocm.Share, tkn string) (*gateway.AuthenticateResponse, *countingSigner) {
		t.Helper()
		gw, signer := useExchange(t, live)
		res, err := gw.Authenticate(context.Background(), &gateway.AuthenticateRequest{
			Type: "ocmexchangedtoken", ClientId: "share-one", ClientSecret: tkn,
		})
		if err != nil {
			t.Fatal(err)
		}
		return res, signer
	}

	t.Run("downgrade", func(t *testing.T) {
		live := exchangeShare("share-one", viewer)
		dav := live.AccessMethods[0]
		app := ocmshare.NewWebappAccessMethod(viewer, ocmshare.DefaultWebappRequirements)
		app.GetWebappOptions().AppNames = []string{"editor-app"}
		live.AccessMethods = append(live.AccessMethods, app)
		res, signer := login(t, live, exchangedToken(t, "share-one"))
		if res.GetStatus().GetCode() != rpc.Code_CODE_OK {
			t.Fatalf("remint check: got %v, want access", res.GetStatus().GetCode())
		}
		user, scopes, err := signer.DismantleToken(context.Background(), res.GetToken())
		if err != nil {
			t.Fatal(err)
		}
		if got := user.GetId().GetOpaqueId() + "@" + user.GetId().GetIdp(); got != "remote-user@remote.example.com" {
			t.Errorf("remint check: got user %q, want the grantee", got)
		}
		if got := string(user.GetOpaque().GetMap()["ocm-share-role"].GetValue()); got != "viewer" {
			t.Errorf("remint check: user role is %q, want viewer", got)
		}
		shares, err := scope.GetOCMSharesFromScopes(scopes)
		if err != nil || len(shares) != 1 || len(scopes) != 1 {
			t.Fatalf("remint check: got %d scopes with %d shares (%v), want one", len(scopes), len(shares), err)
		}
		if scopes["ocmshare:share-one"].GetRole() != authpb.Role_ROLE_VIEWER || shares[0].GetToken() != "" || !proto.Equal(shares[0].GetResourceId(), live.GetResourceId()) {
			t.Error("remint check: the scope must be a viewer scope on the share resource without the secret")
		}
		want := &ocm.Share{Id: live.GetId(), ResourceId: live.GetResourceId(), Creator: live.GetCreator(), AccessMethods: []*ocm.AccessMethod{dav}}
		if !proto.Equal(shares[0], want) {
			t.Error("remint check: the final token must carry the id and WebDAV method of the live share")
		}

		ref := &provider.Reference{Path: "/ocm/share-one/file"}
		for name, op := range map[string]struct {
			req  any
			want bool
		}{
			"stat":     {&provider.StatRequest{Ref: ref}, true},
			"download": {&provider.InitiateFileDownloadRequest{Ref: ref}, true},
			"upload":   {&provider.InitiateFileUploadRequest{Ref: ref}, false},
			"delete":   {&provider.DeleteRequest{Ref: ref}, false},
		} {
			if got, err := scope.VerifyScope(context.Background(), scopes, op.req); err != nil || got != op.want {
				t.Errorf("remint check: %s allowed=%t (%v), want %t", name, got, err, op.want)
			}
		}
	})

	rebound := exchangeShare("share-one", viewer)
	rebound.Grantee.GetUserId().OpaqueId = "someone-else"
	for name, tc := range map[string]struct {
		live *ocm.Share
		ids  []string
	}{
		"two grants":    {exchangeShare("share-one", viewer), []string{"share-one", "share-two"}},
		"other grantee": {rebound, []string{"share-one"}},
	} {
		t.Run(name, func(t *testing.T) {
			res, signer := login(t, tc.live, exchangedToken(t, tc.ids...))
			if got := res.GetStatus().GetCode(); got != rpc.Code_CODE_PERMISSION_DENIED {
				t.Errorf("remint check: got %v, want CODE_PERMISSION_DENIED", got)
			}
			if res.GetToken() != "" || res.GetUser() != nil || signer.mints != 0 {
				t.Errorf("remint check: a refused grant must not reach the signer, got %d mints", signer.mints)
			}
		})
	}
}

// A fault of the server must not look like a bad token.
func testExchangeServerFault(t *testing.T) {
	live := exchangeShare("share-one", permissions.NewViewerRole().CS3ResourcePermissions())
	for name, tc := range map[string]struct {
		lookup func() (*ocm.GetOCMShareResponse, error)
		failAt int
	}{
		"lookup error":       {lookup: func() (*ocm.GetOCMShareResponse, error) { return nil, errors.New("lookup-secret") }},
		"no lookup response": {lookup: func() (*ocm.GetOCMShareResponse, error) { return nil, nil }},
		"no lookup status":   {lookup: func() (*ocm.GetOCMShareResponse, error) { return &ocm.GetOCMShareResponse{Share: live}, nil }},
		"lookup failed": {lookup: func() (*ocm.GetOCMShareResponse, error) {
			return &ocm.GetOCMShareResponse{Status: &rpc.Status{Code: rpc.Code_CODE_INTERNAL, Message: "lookup-secret"}}, nil
		}},
		"first mint":  {failAt: 1},
		"second mint": {failAt: 2},
	} {
		t.Run(name, func(t *testing.T) {
			s, signer := useExchange(t, live)
			peer := &exchangeGateway{share: live, lookup: tc.lookup}
			stampAuthPeers(&exchangeRegistry{address: exchangeAddress}, peer)
			signer.failAt = tc.failAt

			var logs bytes.Buffer
			logger := zerolog.New(&logs)
			ctx := appctx.WithLogger(context.Background(), &logger)
			req := &gateway.AuthenticateRequest{Type: "ocmexchangedtoken", ClientId: "share-one", ClientSecret: exchangedToken(t, "share-one")}
			res, err := s.Authenticate(ctx, req)
			if err != nil {
				t.Fatal(err)
			}
			if got := res.GetStatus().GetCode(); got != rpc.Code_CODE_INTERNAL {
				t.Errorf("status check: got %v, want CODE_INTERNAL", got)
			}
			if res.GetToken() != "" || res.GetUser() != nil || signer.mints != tc.failAt {
				t.Errorf("status check: got token %t, user %t and %d mints, want none and %d", res.GetToken() != "", res.GetUser() != nil, signer.mints, tc.failAt)
			}
			for _, secret := range []string{"lookup-secret", req.ClientSecret} {
				if strings.Contains(res.GetStatus().GetMessage(), secret) || strings.Contains(logs.String(), secret) {
					t.Error("status check: the status or the log contains internal details")
				}
			}
			if strings.Contains(res.GetStatus().GetMessage(), "signer-secret") ||
				strings.Contains(logs.String(), "signer-secret") != (tc.failAt != 0) {
				t.Error("expected the signer error only in the log on mint failure")
			}

			peer.lookup, signer.failAt = nil, 0
			if res, err := s.Authenticate(ctx, req); err != nil || res.GetStatus().GetCode() != rpc.Code_CODE_OK {
				t.Errorf("status check: the next login must work, got %v (%v)", res.GetStatus().GetCode(), err)
			}
		})
	}
}

// Only exchanged tokens report a server fault as such.
func testOtherLoginServerFault(t *testing.T) {
	live := exchangeShare("share-one", permissions.NewViewerRole().CS3ResourcePermissions())
	s, signer := useExchange(t, live)
	signer.failAt = 1
	res, err := s.Authenticate(context.Background(), &gateway.AuthenticateRequest{Type: "ocmshares", ClientSecret: exchangedToken(t, "share-one")})
	if err != nil || res.GetStatus().GetCode() != rpc.Code_CODE_UNAUTHENTICATED {
		t.Errorf("status check: mint fault gives %v (%v), want CODE_UNAUTHENTICATED", res.GetStatus().GetCode(), err)
	}

	srv, err := authprovider.New(context.Background(), map[string]any{"auth_manager": "ocmshares"})
	if err != nil {
		t.Fatal(err)
	}
	login, err := srv.(authpb.ProviderAPIServer).Authenticate(context.Background(), &authpb.AuthenticateRequest{ClientId: "share-one", ClientSecret: "secret"})
	if err != nil || login.GetStatus().GetCode() != rpc.Code_CODE_UNAUTHENTICATED {
		t.Errorf("status check: lookup fault gives %v (%v), want CODE_UNAUTHENTICATED", login.GetStatus().GetCode(), err)
	}
}
