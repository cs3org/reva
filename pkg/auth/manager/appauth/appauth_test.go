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

package appauth

import (
	"context"
	"testing"

	appauthpb "github.com/cs3org/go-cs3apis/cs3/auth/applications/v1beta1"
	authpb "github.com/cs3org/go-cs3apis/cs3/auth/provider/v1beta1"
	gateway "github.com/cs3org/go-cs3apis/cs3/gateway/v1beta1"
	user "github.com/cs3org/go-cs3apis/cs3/identity/user/v1beta1"
	rpcv1beta1 "github.com/cs3org/go-cs3apis/cs3/rpc/v1beta1"
	"github.com/cs3org/reva/v3/pkg/errtypes"
	"github.com/cs3org/reva/v3/pkg/service"
	"google.golang.org/grpc"
)

type fakeGateway struct {
	service.Clients
	gateway.GatewayAPIClient
	scope string
}

func (g *fakeGateway) Gateway(context.Context) (gateway.GatewayAPIClient, error) { return g, nil }

func (g *fakeGateway) GetUserByClaim(context.Context, *user.GetUserByClaimRequest, ...grpc.CallOption) (*user.GetUserByClaimResponse, error) {
	return &user.GetUserByClaimResponse{Status: &rpcv1beta1.Status{Code: rpcv1beta1.Code_CODE_OK}, User: &user.User{Id: &user.UserId{OpaqueId: "marie"}}}, nil
}

func (g *fakeGateway) GetAppPassword(context.Context, *appauthpb.GetAppPasswordRequest, ...grpc.CallOption) (*appauthpb.GetAppPasswordResponse, error) {
	return &appauthpb.GetAppPasswordResponse{Status: &rpcv1beta1.Status{Code: rpcv1beta1.Code_CODE_OK}, AppPassword: &appauthpb.AppPassword{
		TokenScope: map[string]*authpb.Scope{"user": {}, g.scope: {}},
	}}, nil
}

// service.SetGlobal keeps the first resolver it gets, so all runs share this one.
var gw = &fakeGateway{}

func TestAppPasswordScopes(t *testing.T) {
	service.SetGlobal(gw)
	m, err := New(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for name, allowed := range map[string]bool{
		"user": true, "publicshare:1": true, "resourceinfo:1": true,
		"machine": false, "machine:x": false, "admin": false, "ocmshare:1": false, "userx": false,
	} {
		gw.scope = name
		_, _, err := m.Authenticate(t.Context(), "marie", "x")
		if _, denied := err.(errtypes.InvalidCredentials); denied == allowed || (allowed && err != nil) {
			t.Errorf("%s: %v", name, err)
		}
	}
}
