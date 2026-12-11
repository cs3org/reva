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
	"os"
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
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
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

func TestMain(m *testing.M) {
	service.SetGlobal(clients)
	setGateway(defaultShare())
	os.Exit(m.Run())
}

func liveShare(id, resource string, role *permissions.Role) *ocmv1beta1.Share {
	return &ocmv1beta1.Share{
		Id:            &ocmv1beta1.ShareId{OpaqueId: id},
		ResourceId:    &provider.ResourceId{StorageId: "stor", OpaqueId: resource},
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
		Id: &userpb.UserId{OpaqueId: "remote-user", Idp: "remote.example.com", Type: userpb.UserType_USER_TYPE_FEDERATED},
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
