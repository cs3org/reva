// Copyright 2018-2024 CERN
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
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	gateway "github.com/cs3org/go-cs3apis/cs3/gateway/v1beta1"
	userpb "github.com/cs3org/go-cs3apis/cs3/identity/user/v1beta1"
	invitepb "github.com/cs3org/go-cs3apis/cs3/ocm/invite/v1beta1"
	ocmprovider "github.com/cs3org/go-cs3apis/cs3/ocm/provider/v1beta1"
	rpc "github.com/cs3org/go-cs3apis/cs3/rpc/v1beta1"
	collaboration "github.com/cs3org/go-cs3apis/cs3/sharing/collaboration/v1beta1"
	link "github.com/cs3org/go-cs3apis/cs3/sharing/link/v1beta1"
	ocm "github.com/cs3org/go-cs3apis/cs3/sharing/ocm/v1beta1"
	provider "github.com/cs3org/go-cs3apis/cs3/storage/provider/v1beta1"
	types "github.com/cs3org/go-cs3apis/cs3/types/v1beta1"
	"github.com/cs3org/reva/v3/internal/http/services/owncloud/ocs/conversions"
	"github.com/cs3org/reva/v3/pkg/appctx"
	"github.com/cs3org/reva/v3/pkg/permissions"
	"github.com/cs3org/reva/v3/pkg/service"
	"google.golang.org/grpc"
)

func TestGetStateFilter(t *testing.T) {
	tests := []struct {
		input    string
		expected collaboration.ShareState
	}{
		{"all", ocsStateUnknown},
		{"0", collaboration.ShareState_SHARE_STATE_ACCEPTED},
		{"1", collaboration.ShareState_SHARE_STATE_PENDING},
		{"2", collaboration.ShareState_SHARE_STATE_REJECTED},
		{"something_invalid", collaboration.ShareState_SHARE_STATE_ACCEPTED},
		{"", collaboration.ShareState_SHARE_STATE_ACCEPTED},
	}

	for _, tt := range tests {
		state := getStateFilter(tt.input)
		if state != tt.expected {
			t.Errorf("getStateFilter(\"%s\") returned %s instead of expected %s", tt.input, state, tt.expected)
		}
	}
}

func TestMapState(t *testing.T) {
	// case collaboration.ShareState_SHARE_STATE_PENDING:
	// 	mapped = ocsStatePending
	// case collaboration.ShareState_SHARE_STATE_ACCEPTED:
	// 	mapped = ocsStateAccepted
	// case collaboration.ShareState_SHARE_STATE_REJECTED:
	// 	mapped = ocsStateRejected
	// default:
	// 	mapped = ocsStateUnknown
	tests := []struct {
		input    collaboration.ShareState
		expected int
	}{
		{collaboration.ShareState_SHARE_STATE_PENDING, ocsStateAccepted},
		{collaboration.ShareState_SHARE_STATE_ACCEPTED, ocsStateAccepted},
		{collaboration.ShareState_SHARE_STATE_REJECTED, ocsStateRejected},
		{42, ocsStateUnknown},
	}

	for _, tt := range tests {
		state := mapState(tt.input)
		if state != tt.expected {
			t.Errorf("mapState(%d) returned %d instead of expected %d", tt.input, state, tt.expected)
		}
	}
}

// rightsGateway keeps the rights and the expiration it's asked to store.
type rightsGateway struct {
	gateway.GatewayAPIClient
	shareType  conversions.ShareType
	stat       *provider.StatResponse
	stored     []*provider.ResourcePermissions
	expiration bool
}

var storedID = &provider.ResourceId{StorageId: "storage", OpaqueId: "doc"}

func (g *rightsGateway) keep(p ...*provider.ResourcePermissions) error {
	g.stored = append(g.stored, p...)
	return fmt.Errorf("stop here")
}

func (g *rightsGateway) Stat(context.Context, *provider.StatRequest, ...grpc.CallOption) (*provider.StatResponse, error) {
	return g.stat, nil
}

func (g *rightsGateway) GetUserByClaim(context.Context, *userpb.GetUserByClaimRequest, ...grpc.CallOption) (*userpb.GetUserByClaimResponse, error) {
	return &userpb.GetUserByClaimResponse{Status: &rpc.Status{Code: rpc.Code_CODE_OK}, User: &userpb.User{Id: &userpb.UserId{OpaqueId: "marie"}}}, nil
}

func (g *rightsGateway) GetInfoByDomain(context.Context, *ocmprovider.GetInfoByDomainRequest, ...grpc.CallOption) (*ocmprovider.GetInfoByDomainResponse, error) {
	return &ocmprovider.GetInfoByDomainResponse{Status: &rpc.Status{Code: rpc.Code_CODE_OK}}, nil
}

func (g *rightsGateway) GetAcceptedUser(context.Context, *invitepb.GetAcceptedUserRequest, ...grpc.CallOption) (*invitepb.GetAcceptedUserResponse, error) {
	return &invitepb.GetAcceptedUserResponse{Status: &rpc.Status{Code: rpc.Code_CODE_OK}, RemoteUser: &userpb.User{Id: &userpb.UserId{OpaqueId: "marie"}}}, nil
}

func (g *rightsGateway) CreateShare(_ context.Context, req *collaboration.CreateShareRequest, _ ...grpc.CallOption) (*collaboration.CreateShareResponse, error) {
	return nil, g.keep(req.GetGrant().GetPermissions().GetPermissions())
}

func (g *rightsGateway) CreatePublicShare(_ context.Context, req *link.CreatePublicShareRequest, _ ...grpc.CallOption) (*link.CreatePublicShareResponse, error) {
	g.expiration = req.GetGrant().GetExpiration() != nil
	return nil, g.keep(req.GetGrant().GetPermissions().GetPermissions())
}

func (g *rightsGateway) CreateOCMShare(_ context.Context, req *ocm.CreateOCMShareRequest, _ ...grpc.CallOption) (*ocm.CreateOCMShareResponse, error) {
	return nil, g.keep(req.AccessMethods[0].GetWebdavOptions().GetPermissions(), req.AccessMethods[1].GetWebappOptions().GetPermissions())
}

func (g *rightsGateway) GetShare(context.Context, *collaboration.GetShareRequest, ...grpc.CallOption) (*collaboration.GetShareResponse, error) {
	return &collaboration.GetShareResponse{Share: &collaboration.Share{ResourceId: storedID}}, nil
}

func (g *rightsGateway) GetPublicShare(context.Context, *link.GetPublicShareRequest, ...grpc.CallOption) (*link.GetPublicShareResponse, error) {
	if g.shareType != conversions.ShareTypePublicLink {
		return &link.GetPublicShareResponse{}, nil
	}
	before := permissions.NewEditorRole()
	if g.stat.GetInfo().GetType() == isFolder {
		before = permissions.NewViewerRole() // so that Editor is a change
	}
	return &link.GetPublicShareResponse{Share: &link.PublicShare{
		ResourceId:  storedID,
		Permissions: &link.PublicSharePermissions{Permissions: before.CS3ResourcePermissions()},
		Expiration:  &types.Timestamp{Seconds: 1},
	}}, nil
}

func (g *rightsGateway) GetOCMShare(context.Context, *ocm.GetOCMShareRequest, ...grpc.CallOption) (*ocm.GetOCMShareResponse, error) {
	if g.shareType != conversions.ShareTypeFederatedCloudShare {
		return &ocm.GetOCMShareResponse{}, nil
	}
	return &ocm.GetOCMShareResponse{Share: &ocm.Share{ResourceId: storedID}}, nil
}

func (g *rightsGateway) UpdateShare(_ context.Context, req *collaboration.UpdateShareRequest, _ ...grpc.CallOption) (*collaboration.UpdateShareResponse, error) {
	return nil, g.keep(req.GetField().GetPermissions().GetPermissions())
}

func (g *rightsGateway) UpdatePublicShare(_ context.Context, req *link.UpdatePublicShareRequest, _ ...grpc.CallOption) (*link.UpdatePublicShareResponse, error) {
	return nil, g.keep(req.GetUpdate().GetGrant().GetPermissions().GetPermissions())
}

func (g *rightsGateway) UpdateOCMShare(_ context.Context, req *ocm.UpdateOCMShareRequest, _ ...grpc.CallOption) (*ocm.UpdateOCMShareResponse, error) {
	return nil, g.keep(req.Field[0].GetAccessMethods().GetWebdavOptions().GetPermissions(), req.Field[1].GetAccessMethods().GetWebappOptions().GetPermissions())
}

type rightsClients struct {
	service.Clients
	gw *rightsGateway
}

func (c *rightsClients) Gateway(context.Context) (gateway.GatewayAPIClient, error) { return c.gw, nil }

// service.SetGlobal keeps the first clients, so the tests change the gateway behind them.
var testClients = &rightsClients{}

// requestRights sends one request and returns the gateway with what it was asked to store.
func requestRights(shareType conversions.ShareType, stat *provider.StatResponse, method, query string) (*rightsGateway, *httptest.ResponseRecorder) {
	gw := &rightsGateway{shareType: shareType, stat: stat}
	testClients.gw = gw
	service.SetGlobal(testClients)

	target := fmt.Sprintf("/?path=/doc&shareType=%d&shareWith=marie&shareWithUser=marie&shareWithProvider=b.example&%s", shareType, query)
	r := httptest.NewRequest(method, target, nil)
	r.SetPathValue("shareid", "7")
	r = r.WithContext(appctx.ContextSetUser(r.Context(), &userpb.User{Id: &userpb.UserId{OpaqueId: "einstein"}}))
	w := httptest.NewRecorder()
	h := &Handler{pubRWLinkDefaultExpiration: time.Hour, pubRWLinkMaxExpiration: time.Hour}
	if method == http.MethodPost {
		h.CreateShare(w, r)
	} else {
		h.UpdateShare(w, r)
	}
	return gw, w
}

func statOf(t provider.ResourceType) *provider.StatResponse {
	rights := permissions.NewManagerRole().CS3ResourcePermissions()
	rights.DenyGrant = false
	return &provider.StatResponse{
		Status: &rpc.Status{Code: rpc.Code_CODE_OK},
		Info:   &provider.ResourceInfo{Type: t, Id: storedID, Path: "/doc", PermissionSet: rights},
	}
}

func checkRights(t *testing.T, gw *rightsGateway, w *httptest.ResponseRecorder, want string) {
	t.Helper()
	if want == "" {
		if len(gw.stored) != 0 || w.Body.Len() == 0 {
			t.Fatalf("want a refusal, stored %v, answer %q", gw.stored, w.Body)
		}
		return
	}
	if len(gw.stored) == 0 {
		t.Fatalf("nothing stored, answer %q", w.Body)
	}
	for _, p := range gw.stored {
		if got := permissions.RoleFromResourcePermissions(p).Name; got != want {
			t.Errorf("stored role %q, want %q", got, want)
		}
	}
}

const (
	isFile   = provider.ResourceType_RESOURCE_TYPE_FILE
	isFolder = provider.ResourceType_RESOURCE_TYPE_CONTAINER
)

var shareTypes = map[string]conversions.ShareType{
	"user": conversions.ShareTypeUser,
	"link": conversions.ShareTypePublicLink,
	"ocm":  conversions.ShareTypeFederatedCloudShare,
}

func TestOCSFileEditorCreate(t *testing.T) {
	for _, tc := range []struct {
		kind        provider.ResourceType
		query, want string
	}{
		{isFile, "permissions=1", permissions.RoleViewer},
		{isFile, "permissions=3", permissions.RoleFileEditor},
		{isFile, "permissions=15", permissions.RoleFileEditor},
		{isFile, "permissions=4", ""},
		{isFile, "permissions=64", ""},
		{isFolder, "permissions=3", ""},
		{isFolder, "permissions=15", permissions.RoleEditor},
	} {
		for name, shareType := range shareTypes {
			t.Run(fmt.Sprintf("%s %s %s", name, tc.kind, tc.query), func(t *testing.T) {
				gw, w := requestRights(shareType, statOf(tc.kind), http.MethodPost, tc.query)
				checkRights(t, gw, w, tc.want)
				canEdit := tc.want == permissions.RoleEditor || tc.want == permissions.RoleFileEditor
				if shareType == conversions.ShareTypePublicLink && gw.expiration != canEdit {
					t.Errorf("default expiration set: %v, want %v", gw.expiration, canEdit)
				}
			})
		}
	}
}

func TestOCSFileEditorUpdate(t *testing.T) {
	for _, tc := range []struct {
		name, query, want string
		stat              *provider.StatResponse
	}{
		{"file viewer", "permissions=1", permissions.RoleViewer, statOf(isFile)},
		{"file editor", "permissions=3", permissions.RoleFileEditor, statOf(isFile)},
		{"file with folder rights", "permissions=15", permissions.RoleFileEditor, statOf(isFile)},
		{"folder without create", "permissions=3", "", statOf(isFolder)},
		{"folder with read and create", "permissions=5", "", statOf(isFolder)},
		{"folder editor", "permissions=15", permissions.RoleEditor, statOf(isFolder)},
		{"answer without a status", "permissions=1", "", &provider.StatResponse{}},
	} {
		for name, shareType := range shareTypes {
			t.Run(name+" "+tc.name, func(t *testing.T) {
				gw, w := requestRights(shareType, tc.stat, http.MethodPut, tc.query)
				checkRights(t, gw, w, tc.want)
			})
		}
	}
}

func TestUpdateLinkRemovesDate(t *testing.T) {
	for query, want := range map[string]string{
		"permissions=3&expireDate=": "", // edit links have a maximum expiration
		"permissions=1&expireDate=": permissions.RoleViewer,
	} {
		gw, w := requestRights(conversions.ShareTypePublicLink, statOf(isFile), http.MethodPut, query)
		checkRights(t, gw, w, want)
	}
}
