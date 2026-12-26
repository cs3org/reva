package ocgraph

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	gateway "github.com/cs3org/go-cs3apis/cs3/gateway/v1beta1"
	userpb "github.com/cs3org/go-cs3apis/cs3/identity/user/v1beta1"
	rpc "github.com/cs3org/go-cs3apis/cs3/rpc/v1beta1"
	link "github.com/cs3org/go-cs3apis/cs3/sharing/link/v1beta1"
	ocm "github.com/cs3org/go-cs3apis/cs3/sharing/ocm/v1beta1"
	provider "github.com/cs3org/go-cs3apis/cs3/storage/provider/v1beta1"
	types "github.com/cs3org/go-cs3apis/cs3/types/v1beta1"
	"google.golang.org/grpc"

	"github.com/cs3org/reva/v3/pkg/appctx"
	"github.com/cs3org/reva/v3/pkg/permissions"
)

type ocmListGateway struct {
	labelsGateway
	res *gateway.ListExistingOCMSharesResponse
	err error
}

func (g *ocmListGateway) ListExistingOCMShares(
	_ context.Context,
	_ *ocm.ListOCMSharesRequest,
	_ ...grpc.CallOption,
) (*gateway.ListExistingOCMSharesResponse, error) {
	return g.res, g.err
}

func TestSharedByMeRefusesExternalUsers(t *testing.T) {
	// This gateway has no list methods, so listing any shares panics.
	stampGateway(&receivedSharesGateway{})
	s := &svc{c: &config{OCMEnabled: true}}
	for _, userType := range []userpb.UserType{
		userpb.UserType_USER_TYPE_FEDERATED,
		userpb.UserType_USER_TYPE_LIGHTWEIGHT,
		userpb.UserType_USER_TYPE_GUEST,
	} {
		t.Run(userType.String(), func(t *testing.T) {
			user := &userpb.User{Id: &userpb.UserId{OpaqueId: "external", Type: userType}}
			req := httptest.NewRequest(http.MethodGet, "/me/drive/sharedByMe", nil)
			req = req.WithContext(appctx.ContextSetUser(req.Context(), user))
			rec := httptest.NewRecorder()
			s.getSharedByMe(rec, req)
			if rec.Code != http.StatusUnauthorized {
				t.Errorf("status %d, want %d: %s", rec.Code, http.StatusUnauthorized, rec.Body)
			}
		})
	}
}

func TestSharedByMeWhenListingOCMSharesFails(t *testing.T) {
	info := receivedShareInfo().ResourceInfo
	info.Id.OpaqueId = "200"
	info.ParentId = &provider.ResourceId{StorageId: "storage", SpaceId: info.Id.SpaceId, OpaqueId: "parent"}
	info.Name = "linked.txt"
	info.Path = "/users/alice/linked.txt"
	me := &userpb.User{Id: &userpb.UserId{OpaqueId: "me", Type: userpb.UserType_USER_TYPE_PRIMARY}}

	for _, tc := range []struct {
		name string
		res  *gateway.ListExistingOCMSharesResponse
		err  error
	}{
		{name: "call fails", err: errors.New("gateway down")},
		{name: "error status", res: &gateway.ListExistingOCMSharesResponse{Status: &rpc.Status{Code: rpc.Code_CODE_INTERNAL}}},
		{name: "no status", res: &gateway.ListExistingOCMSharesResponse{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stampGateway(&ocmListGateway{
				labelsGateway: labelsGateway{
					receivedSharesGateway: receivedSharesGateway{user: me},
					publicShares: []*gateway.PublicShareResourceInfo{{
						PublicShare: &link.PublicShare{
							Id:          &link.PublicShareId{OpaqueId: "link-1"},
							ResourceId:  info.Id,
							Token:       "token",
							Permissions: &link.PublicSharePermissions{Permissions: permissions.NewViewerRole().CS3ResourcePermissions()},
							Ctime:       &types.Timestamp{Seconds: 1700000000},
						},
						ResourceInfo: info,
					}},
				},
				res: tc.res,
				err: tc.err,
			})
			s := &svc{c: &config{OCMEnabled: true}}

			req := httptest.NewRequest(http.MethodGet, "/me/drive/sharedByMe", nil)
			req = req.WithContext(appctx.ContextSetUser(req.Context(), me))
			rec := httptest.NewRecorder()
			s.getSharedByMe(rec, req)

			var body labeledItemsBody
			if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
				t.Fatalf("status %d, body %s: %v", rec.Code, rec.Body.String(), err)
			}
			if rec.Code != http.StatusOK || len(body.Value) != 1 || body.Value[0].Name != "linked.txt" {
				t.Fatalf("status %d, body %s, want the public link", rec.Code, rec.Body.String())
			}
		})
	}
}
