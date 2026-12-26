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

package shares

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	gateway "github.com/cs3org/go-cs3apis/cs3/gateway/v1beta1"
	userpb "github.com/cs3org/go-cs3apis/cs3/identity/user/v1beta1"
	invitepb "github.com/cs3org/go-cs3apis/cs3/ocm/invite/v1beta1"
	ocmprovider "github.com/cs3org/go-cs3apis/cs3/ocm/provider/v1beta1"
	rpc "github.com/cs3org/go-cs3apis/cs3/rpc/v1beta1"
	ocm "github.com/cs3org/go-cs3apis/cs3/sharing/ocm/v1beta1"
	provider "github.com/cs3org/go-cs3apis/cs3/storage/provider/v1beta1"
	types "github.com/cs3org/go-cs3apis/cs3/types/v1beta1"
	"google.golang.org/grpc"

	"github.com/cs3org/reva/v3/pkg/appctx"
	"github.com/cs3org/reva/v3/pkg/ocm/share"
	"github.com/cs3org/reva/v3/pkg/permissions"
)

type ocmGateway struct {
	gateway.GatewayAPIClient
	created *ocm.CreateOCMShareRequest
}

func (g *ocmGateway) GetInfoByDomain(context.Context, *ocmprovider.GetInfoByDomainRequest, ...grpc.CallOption) (*ocmprovider.GetInfoByDomainResponse, error) {
	return &ocmprovider.GetInfoByDomainResponse{Status: &rpc.Status{Code: rpc.Code_CODE_OK}}, nil
}

func (g *ocmGateway) GetAcceptedUser(_ context.Context, req *invitepb.GetAcceptedUserRequest, _ ...grpc.CallOption) (*invitepb.GetAcceptedUserResponse, error) {
	return &invitepb.GetAcceptedUserResponse{Status: &rpc.Status{Code: rpc.Code_CODE_OK}, RemoteUser: &userpb.User{Id: req.RemoteUserId}}, nil
}

func (g *ocmGateway) CreateOCMShare(_ context.Context, req *ocm.CreateOCMShareRequest, _ ...grpc.CallOption) (*ocm.CreateOCMShareResponse, error) {
	g.created = req
	return &ocm.CreateOCMShareResponse{Status: &rpc.Status{Code: rpc.Code_CODE_INTERNAL}}, nil
}

func (g *ocmGateway) ListOCMShares(context.Context, *ocm.ListOCMSharesRequest, ...grpc.CallOption) (*ocm.ListOCMSharesResponse, error) {
	res := &ocm.ListOCMSharesResponse{}
	for _, id := range []string{"gone", "file"} {
		res.Shares = append(res.Shares, &ocm.Share{
			Id:            &ocm.ShareId{OpaqueId: id},
			ResourceId:    &provider.ResourceId{OpaqueId: id},
			Creator:       &userpb.UserId{},
			Owner:         &userpb.UserId{},
			Grantee:       &provider.Grantee{Id: &provider.Grantee_UserId{UserId: &userpb.UserId{OpaqueId: "einstein", Idp: "remote.example"}}},
			Ctime:         &types.Timestamp{},
			AccessMethods: []*ocm.AccessMethod{share.NewWebDavAccessMethod(permissions.NewViewerRole().CS3ResourcePermissions(), nil, nil)},
		})
	}
	return res, nil
}

func (g *ocmGateway) Stat(_ context.Context, req *provider.StatRequest, _ ...grpc.CallOption) (*provider.StatResponse, error) {
	if req.Ref.ResourceId.OpaqueId == "gone" {
		return &provider.StatResponse{Status: &rpc.Status{Code: rpc.Code_CODE_NOT_FOUND}}, nil
	}
	return &provider.StatResponse{Status: &rpc.Status{Code: rpc.Code_CODE_OK}, Info: &provider.ResourceInfo{Id: req.Ref.ResourceId}}, nil
}

func TestCreateFederatedShareExpiration(t *testing.T) {
	gw := &ocmGateway{}
	stampGateway(gw)
	for _, tc := range []struct {
		date    string
		created bool
		want    uint64
	}{
		{"2030-03-17", true, 1899936000},
		{"", true, 0},
		{"tomorrow", false, 0},
	} {
		gw.created = nil
		r := httptest.NewRequest(http.MethodPost, "/shares?shareWithUser=Einstein@remote.example&shareWithProvider=Remote.example&expireDate="+tc.date, nil)
		r = r.WithContext(appctx.ContextSetUser(r.Context(), &userpb.User{Id: &userpb.UserId{OpaqueId: "marie"}}))
		(&Handler{}).createFederatedCloudShare(httptest.NewRecorder(), r, &provider.ResourceInfo{}, permissions.NewViewerRole(), nil)
		if id := gw.created.GetGrantee().GetUserId(); tc.created && (id.GetOpaqueId() != "Einstein@remote.example" || id.GetIdp() != "remote.example") {
			t.Errorf("unexpected grantee %v", id)
		}
		if (gw.created != nil) != tc.created || gw.created.GetExpiration().GetSeconds() != tc.want {
			t.Errorf("date %q: request is %v", tc.date, gw.created)
		}
	}
}

// A file that is gone doesn't hide the other shares.
func TestListFederatedSharesWithoutAFile(t *testing.T) {
	ctx := appctx.ContextSetUser(t.Context(), &userpb.User{Id: &userpb.UserId{OpaqueId: "marie"}})
	shares, err := (&Handler{}).listOutcomingFederatedShares(ctx, &ocmGateway{}, nil)
	if err != nil || len(shares) != 1 || shares[0].ID != "file" {
		t.Errorf("got %v, %v, want only the share of the file", shares, err)
	}
}
