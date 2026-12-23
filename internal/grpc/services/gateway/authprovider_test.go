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

	authpb "github.com/cs3org/go-cs3apis/cs3/auth/provider/v1beta1"
	authregistry "github.com/cs3org/go-cs3apis/cs3/auth/registry/v1beta1"
	gateway "github.com/cs3org/go-cs3apis/cs3/gateway/v1beta1"
	userpb "github.com/cs3org/go-cs3apis/cs3/identity/user/v1beta1"
	rpc "github.com/cs3org/go-cs3apis/cs3/rpc/v1beta1"
	ocm "github.com/cs3org/go-cs3apis/cs3/sharing/ocm/v1beta1"
	provider "github.com/cs3org/go-cs3apis/cs3/storage/provider/v1beta1"
	"github.com/cs3org/reva/v3/internal/grpc/services/authprovider"
	"github.com/cs3org/reva/v3/pkg/appctx"
	_ "github.com/cs3org/reva/v3/pkg/auth/manager/ocmexchangedtoken"
	"github.com/cs3org/reva/v3/pkg/auth/scope"
	ocmshare "github.com/cs3org/reva/v3/pkg/ocm/share"
	"github.com/cs3org/reva/v3/pkg/permissions"
	revaservice "github.com/cs3org/reva/v3/pkg/service"
	"github.com/cs3org/reva/v3/pkg/token"
	"github.com/cs3org/reva/v3/pkg/token/manager/jwt"
	"github.com/rs/zerolog"
	"google.golang.org/grpc"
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

type exchangeRegistry struct {
	authregistry.RegistryAPIClient
	empty bool
}

// exchangePeer is the gateway that the token manager calls back.
type exchangePeer struct {
	gateway.GatewayAPIClient
	share     *ocm.Share
	lookupErr error
}

func (r exchangeRegistry) GetAuthProviders(context.Context, *authregistry.GetAuthProvidersRequest, ...grpc.CallOption) (*authregistry.GetAuthProvidersResponse, error) {
	if r.empty {
		return &authregistry.GetAuthProvidersResponse{Status: &rpc.Status{Code: rpc.Code_CODE_NOT_FOUND}}, nil
	}
	return &authregistry.GetAuthProvidersResponse{
		Status:    &rpc.Status{Code: rpc.Code_CODE_OK},
		Providers: []*authregistry.ProviderInfo{{Address: "ocm-exchange-test"}},
	}, nil
}

func (p *exchangePeer) GetOCMShare(context.Context, *ocm.GetOCMShareRequest, ...grpc.CallOption) (*ocm.GetOCMShareResponse, error) {
	return &ocm.GetOCMShareResponse{Status: &rpc.Status{Code: rpc.Code_CODE_OK}, Share: p.share}, p.lookupErr
}

type exchangeAuthClient struct {
	authpb.ProviderAPIClient
	srv authpb.ProviderAPIServer
}

func (c *exchangeAuthClient) Authenticate(ctx context.Context, req *authpb.AuthenticateRequest, _ ...grpc.CallOption) (*authpb.AuthenticateResponse, error) {
	return c.srv.Authenticate(ctx, req)
}

// failingSigner fails on call number failAt. Zero means never.
type failingSigner struct {
	token.Manager
	mints, failAt int
}

func (s *failingSigner) MintToken(ctx context.Context, u *userpb.User, scopes map[string]*authpb.Scope) (string, error) {
	s.mints++
	if s.mints == s.failAt {
		return "", errors.New("signer details")
	}
	return s.Manager.MintToken(ctx, u, scopes)
}

// A fault of the server must not look like a bad token.
func TestExchangedTokenStatus(t *testing.T) {
	secret := map[string]any{"secret": "exchange-test-secret"}
	srv, err := authprovider.New(t.Context(), map[string]any{
		"auth_manager": "ocmexchangedtoken",
		"auth_managers": map[string]map[string]any{"ocmexchangedtoken": {
			"token_managers": map[string]map[string]any{"jwt": secret},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	revaservice.SetClientAt("ocm-exchange-test", &exchangeAuthClient{srv: srv.(authpb.ProviderAPIServer)})
	t.Cleanup(func() {
		revaservice.SetClientAt("ocm-exchange-test", nil)
		stampAuthPeers(nil, nil)
	})
	signer, err := jwt.New(secret)
	if err != nil {
		t.Fatal(err)
	}
	user := &userpb.User{Id: &userpb.UserId{OpaqueId: "remote-user", Idp: "remote.example.com"}}
	share := &ocm.Share{
		Id: &ocm.ShareId{OpaqueId: "share-one"}, ResourceId: &provider.ResourceId{StorageId: "stor", OpaqueId: "res"},
		Grantee:       &provider.Grantee{Type: provider.GranteeType_GRANTEE_TYPE_USER, Id: &provider.Grantee_UserId{UserId: user.Id}},
		AccessMethods: []*ocm.AccessMethod{ocmshare.NewWebDavAccessMethod(permissions.NewViewerRole().CS3ResourcePermissions(), nil, nil)},
	}
	scopes, err := scope.AddCodeFlowOCMShareScope(share, authpb.Role_ROLE_VIEWER, nil)
	if err != nil {
		t.Fatal(err)
	}
	tkn, err := signer.MintToken(t.Context(), user, scopes)
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name, authType string
		lookupErr      error
		failAt         int
		want           rpc.Code
	}{
		{"works", "ocmexchangedtoken", nil, 0, rpc.Code_CODE_OK},
		{"share lookup", "ocmexchangedtoken", errors.New("lookup details " + tkn), 0, rpc.Code_CODE_INTERNAL},
		{"first mint", "ocmexchangedtoken", nil, 1, rpc.Code_CODE_INTERNAL},
		{"second mint", "ocmexchangedtoken", nil, 2, rpc.Code_CODE_INTERNAL},
		{"other login type", "ocmshares", nil, 1, rpc.Code_CODE_UNAUTHENTICATED},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stampAuthPeers(exchangeRegistry{}, &exchangePeer{share: share, lookupErr: tc.lookupErr})
			s := &svc{c: &config{DisableHomeCreationOnLogin: true}, tokenmgr: &failingSigner{Manager: signer, failAt: tc.failAt}}
			var logs bytes.Buffer
			logger := zerolog.New(&logs)
			res, err := s.Authenticate(appctx.WithLogger(t.Context(), &logger), &gateway.AuthenticateRequest{Type: tc.authType, ClientId: "share-one", ClientSecret: tkn})
			if err != nil || res.GetStatus().GetCode() != tc.want {
				t.Fatalf("got %v (%v), want %v", res.GetStatus(), err, tc.want)
			}
			if strings.Contains(res.GetStatus().GetMessage(), "details") || strings.Contains(logs.String(), tkn) {
				t.Errorf("details in the answer %q or the token in the log", res.GetStatus().GetMessage())
			}
		})
	}

	// Only a share without a webapp gives NOT_FOUND to the launch page.
	for _, tc := range []struct {
		name, client string
		reg          exchangeRegistry
		want         rpc.Code
	}{
		{"launch without a webapp", ocmshare.WebappClientID, exchangeRegistry{}, rpc.Code_CODE_NOT_FOUND},
		{"launch without an auth provider", ocmshare.WebappClientID, exchangeRegistry{empty: true}, rpc.Code_CODE_UNAUTHENTICATED},
		{"WebDAV without an auth provider", "share-one", exchangeRegistry{empty: true}, rpc.Code_CODE_NOT_FOUND},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stampAuthPeers(tc.reg, &exchangePeer{share: share})
			s := &svc{c: &config{DisableHomeCreationOnLogin: true}, tokenmgr: signer}
			res, err := s.Authenticate(t.Context(), &gateway.AuthenticateRequest{Type: "ocmexchangedtoken", ClientId: tc.client, ClientSecret: tkn})
			if err != nil || res.GetStatus().GetCode() != tc.want {
				t.Errorf("got %v (%v), want %v", res.GetStatus(), err, tc.want)
			}
		})
	}
}
