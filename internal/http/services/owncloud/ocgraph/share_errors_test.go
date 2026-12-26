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

package ocgraph

import (
	"cmp"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	userpb "github.com/cs3org/go-cs3apis/cs3/identity/user/v1beta1"
	ocmprovider "github.com/cs3org/go-cs3apis/cs3/ocm/provider/v1beta1"
	rpc "github.com/cs3org/go-cs3apis/cs3/rpc/v1beta1"
	collaboration "github.com/cs3org/go-cs3apis/cs3/sharing/collaboration/v1beta1"
	link "github.com/cs3org/go-cs3apis/cs3/sharing/link/v1beta1"
	ocm "github.com/cs3org/go-cs3apis/cs3/sharing/ocm/v1beta1"
	provider "github.com/cs3org/go-cs3apis/cs3/storage/provider/v1beta1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	rpcstatus "google.golang.org/grpc/status"

	"github.com/cs3org/reva/v3/pkg/appctx"
	"github.com/cs3org/reva/v3/pkg/errtypes"
	"github.com/cs3org/reva/v3/pkg/permissions"
	"github.com/cs3org/reva/v3/pkg/spaces"
)

// shareErrorsGateway only knows OCM shares. lookup, domain and answer are the codes of
// GetOCMShare, GetInfoByDomain and of the change itself. With CODE_UNAVAILABLE the call itself fails.
// shareErr and linkCode make the local lookups fail.
type shareErrorsGateway struct {
	ocmShareGateway
	lookup, domain, answer rpc.Code
	shareErr               error
	linkCode               rpc.Code
	update                 *ocm.UpdateOCMShareRequest
	linkUpdate             *link.UpdatePublicShareRequest
}

func callError(code rpc.Code) error {
	if code == rpc.Code_CODE_UNAVAILABLE {
		return rpcstatus.Error(codes.Unavailable, "connection refused")
	}
	return nil
}

func (g *shareErrorsGateway) GetShare(context.Context, *collaboration.GetShareRequest, ...grpc.CallOption) (*collaboration.GetShareResponse, error) {
	if g.shareErr != nil {
		return nil, g.shareErr
	}
	return &collaboration.GetShareResponse{Status: &rpc.Status{Code: rpc.Code_CODE_NOT_FOUND}}, nil
}

func (g *shareErrorsGateway) GetPublicShare(context.Context, *link.GetPublicShareRequest, ...grpc.CallOption) (*link.GetPublicShareResponse, error) {
	return &link.GetPublicShareResponse{Status: &rpc.Status{Code: cmp.Or(g.linkCode, rpc.Code_CODE_NOT_FOUND)}}, nil
}

func (g *shareErrorsGateway) GetOCMShare(context.Context, *ocm.GetOCMShareRequest, ...grpc.CallOption) (*ocm.GetOCMShareResponse, error) {
	if err := callError(g.lookup); err != nil {
		return nil, err
	}
	return &ocm.GetOCMShareResponse{Status: &rpc.Status{Code: g.lookup}, Share: &ocm.Share{
		Id:         &ocm.ShareId{OpaqueId: "1"},
		ResourceId: &provider.ResourceId{StorageId: "storage", OpaqueId: "file"},
		Grantee:    &provider.Grantee{Id: &provider.Grantee_UserId{UserId: &userpb.UserId{OpaqueId: "einstein"}}},
		Creator:    &userpb.UserId{OpaqueId: "marie"},
	}}, nil
}

func (g *shareErrorsGateway) GetInfoByDomain(context.Context, *ocmprovider.GetInfoByDomainRequest, ...grpc.CallOption) (*ocmprovider.GetInfoByDomainResponse, error) {
	if err := callError(g.domain); err != nil {
		return nil, err
	}
	return &ocmprovider.GetInfoByDomainResponse{Status: &rpc.Status{Code: g.domain}}, nil
}

func (g *shareErrorsGateway) CreateOCMShare(context.Context, *ocm.CreateOCMShareRequest, ...grpc.CallOption) (*ocm.CreateOCMShareResponse, error) {
	if err := callError(g.answer); err != nil {
		return nil, err
	}
	return &ocm.CreateOCMShareResponse{Status: &rpc.Status{Code: g.answer}}, nil
}

func (g *shareErrorsGateway) UpdateOCMShare(_ context.Context, req *ocm.UpdateOCMShareRequest, _ ...grpc.CallOption) (*ocm.UpdateOCMShareResponse, error) {
	g.update = req
	return &ocm.UpdateOCMShareResponse{Status: &rpc.Status{Code: g.answer}}, nil
}

func (g *shareErrorsGateway) RemoveOCMShare(context.Context, *ocm.RemoveOCMShareRequest, ...grpc.CallOption) (*ocm.RemoveOCMShareResponse, error) {
	return &ocm.RemoveOCMShareResponse{Status: &rpc.Status{Code: g.answer}}, nil
}

func (g *shareErrorsGateway) UpdatePublicShare(_ context.Context, req *link.UpdatePublicShareRequest, _ ...grpc.CallOption) (*link.UpdatePublicShareResponse, error) {
	g.linkUpdate = req
	return &link.UpdatePublicShareResponse{Status: &rpc.Status{Code: rpc.Code_CODE_INTERNAL}}, nil
}

func TestPasswordOfAShareOnAnotherResource(t *testing.T) {
	gw := &shareErrorsGateway{lookup: rpc.Code_CODE_OK}
	stampGateway(gw)
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"password":"x"}`))
	req.SetPathValue("resourceID", "storage$"+spaces.EncodeSpaceID("/home")+"!other")
	req.SetPathValue("shareID", "1")
	rec := httptest.NewRecorder()
	(&svc{c: &config{OCMEnabled: true}}).updateLinkPassword(rec, req)
	if rec.Code != http.StatusNotFound || gw.linkUpdate != nil {
		t.Errorf("status %d, want %d, link update %v", rec.Code, http.StatusNotFound, gw.linkUpdate)
	}
}

func TestLocalLookupErrorsWithoutOCM(t *testing.T) {
	// The user share provider returns its errors as they are, so gRPC gives them the code Unknown.
	missing := rpcstatus.Error(codes.Unknown, "gateway: error calling GetShare: "+errtypes.NotFound("1").Error())
	s := &svc{c: &config{}}
	for name, tc := range map[string]struct {
		shareErr error
		linkCode rpc.Code
		want     int
	}{
		"missing":             {shareErr: missing, want: http.StatusNotFound},
		"share lookup down":   {shareErr: rpcstatus.Error(codes.Unavailable, "connection refused"), want: http.StatusServiceUnavailable},
		"share lookup fails":  {shareErr: rpcstatus.Error(codes.Unknown, "database is gone"), want: http.StatusInternalServerError},
		"link lookup fails":   {shareErr: missing, linkCode: rpc.Code_CODE_INTERNAL, want: http.StatusInternalServerError},
		"link lookup refused": {shareErr: missing, linkCode: rpc.Code_CODE_PERMISSION_DENIED, want: http.StatusForbidden},
	} {
		for method, handler := range map[string]http.HandlerFunc{
			http.MethodPatch:  s.updateDrivePermissions,
			http.MethodDelete: s.deleteDrivePermissions,
			http.MethodPost:   s.updateLinkPassword,
		} {
			t.Run(name+" "+method, func(t *testing.T) {
				gw := &shareErrorsGateway{shareErr: tc.shareErr, linkCode: tc.linkCode}
				stampGateway(gw)
				req := httptest.NewRequest(method, "/", strings.NewReader(`{"password":"x"}`))
				req.SetPathValue("resourceID", "storage$"+spaces.EncodeSpaceID("/home")+"!file")
				req.SetPathValue("shareID", "1")
				rec := httptest.NewRecorder()
				handler(rec, req)
				if rec.Code != tc.want {
					t.Errorf("status %d, want %d: %s", rec.Code, tc.want, rec.Body)
				}
				if gw.linkUpdate != nil {
					t.Error("link updated after a failed lookup")
				}
			})
		}
	}
}

func TestShareErrors(t *testing.T) {
	const (
		ok       = rpc.Code_CODE_OK
		notFound = rpc.Code_CODE_NOT_FOUND
		internal = rpc.Code_CODE_INTERNAL
		denied   = rpc.Code_CODE_PERMISSION_DENIED
		down     = rpc.Code_CODE_UNAVAILABLE

		date      = `"expirationDateTime":"2030-01-02T15:04:05Z"`
		recipient = `{"@libre.graph.recipient.type":"remote","objectId":"einstein@remote.example"}`
	)
	role := fmt.Sprintf(`"roles":[%q]`, permissions.UnifiedRoleViewerID)
	invite := func(recipient string) string { return fmt.Sprintf(`{%s,"recipients":[%s]}`, role, recipient) }

	s := &svc{c: &config{OCMEnabled: true}}
	withoutOCM := &svc{c: &config{}}
	for name, tc := range map[string]struct {
		handler                func(http.ResponseWriter, *http.Request)
		body                   string
		lookup, domain, answer rpc.Code
		want                   int
		fields                 int // changed fields of the OCM share
	}{
		"update an unknown share":         {handler: s.updateDrivePermissions, body: `{` + role + `}`, lookup: notFound, want: http.StatusNotFound},
		"delete an unknown share":         {handler: s.deleteDrivePermissions, lookup: notFound, want: http.StatusNotFound},
		"password of an unknown share":    {handler: s.updateLinkPassword, body: `{"password":"x"}`, lookup: notFound, want: http.StatusNotFound},
		"password of a share":             {handler: s.updateLinkPassword, body: `{"password":"x"}`, lookup: ok, want: http.StatusNotFound},
		"password when the lookup fails":  {handler: s.updateLinkPassword, body: `{"password":"x"}`, lookup: internal, want: http.StatusInternalServerError},
		"password when lookup is down":    {handler: s.updateLinkPassword, body: `{"password":"x"}`, lookup: down, want: http.StatusInternalServerError},
		"update when the lookup fails":    {handler: s.updateDrivePermissions, body: `{` + role + `}`, lookup: internal, want: http.StatusInternalServerError},
		"delete when the lookup fails":    {handler: s.deleteDrivePermissions, lookup: internal, want: http.StatusInternalServerError},
		"update when the lookup is down":  {handler: s.updateDrivePermissions, body: `{` + role + `}`, lookup: down, want: http.StatusInternalServerError},
		"delete when the lookup is down":  {handler: s.deleteDrivePermissions, lookup: down, want: http.StatusInternalServerError},
		"delete without OCM":              {handler: withoutOCM.deleteDrivePermissions, lookup: internal, want: http.StatusNotFound},
		"update is refused":               {handler: s.updateDrivePermissions, body: `{` + role + `}`, lookup: ok, answer: denied, want: http.StatusForbidden, fields: 2},
		"delete is refused":               {handler: s.deleteDrivePermissions, lookup: ok, answer: notFound, want: http.StatusNotFound},
		"change only the date":            {handler: s.updateDrivePermissions, body: `{` + date + `}`, lookup: ok, answer: ok, want: http.StatusOK, fields: 1},
		"change the date with no roles":   {handler: s.updateDrivePermissions, body: `{` + date + `,"roles":[]}`, lookup: ok, answer: ok, want: http.StatusOK, fields: 1},
		"remove the date":                 {handler: s.updateDrivePermissions, body: `{"expirationDateTime":null}`, lookup: ok, answer: ok, want: http.StatusOK, fields: 1},
		"change the date and the role":    {handler: s.updateDrivePermissions, body: `{` + date + `,` + role + `}`, lookup: ok, answer: ok, want: http.StatusOK, fields: 3},
		"change nothing":                  {handler: s.updateDrivePermissions, body: `{}`, lookup: ok, want: http.StatusBadRequest},
		"share exists":                    {handler: s.share, body: invite(recipient), domain: ok, answer: rpc.Code_CODE_ALREADY_EXISTS, want: http.StatusConflict},
		"share fails":                     {handler: s.share, body: invite(recipient), domain: ok, answer: internal, want: http.StatusInternalServerError},
		"share with an unknown server":    {handler: s.share, body: invite(recipient), domain: notFound, want: http.StatusNotFound},
		"share when the lookup is down":   {handler: s.share, body: invite(recipient), domain: down, want: http.StatusServiceUnavailable},
		"share when the provider is down": {handler: s.share, body: invite(recipient), domain: ok, answer: down, want: http.StatusServiceUnavailable},
		"share without a recipient type":  {handler: s.share, body: invite(`{"objectId":"einstein"}`), want: http.StatusBadRequest},
		"share with an unnamed recipient": {handler: s.share, body: invite(`{"@libre.graph.recipient.type":"user"}`), want: http.StatusBadRequest},
	} {
		t.Run(name, func(t *testing.T) {
			gw := &shareErrorsGateway{lookup: tc.lookup, domain: tc.domain, answer: tc.answer}
			gw.user = &userpb.User{}
			stampGateway(gw)
			req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(tc.body))
			req = req.WithContext(appctx.ContextSetUser(t.Context(), &userpb.User{Id: &userpb.UserId{OpaqueId: "marie"}}))
			req.SetPathValue("resourceID", "storage$"+spaces.EncodeSpaceID("/home")+"!file")
			req.SetPathValue("shareID", "1")
			rec := httptest.NewRecorder()
			defer func() {
				if p := recover(); p != nil {
					t.Fatalf("panic: %v", p)
				}
			}()
			tc.handler(rec, req)
			if rec.Code != tc.want {
				t.Errorf("status %d, want %d: %s", rec.Code, tc.want, rec.Body)
			}
			if got := len(gw.update.GetField()); got != tc.fields {
				t.Errorf("%d fields changed, want %d", got, tc.fields)
			}
			if gw.linkUpdate != nil {
				t.Error("link updated, but there is none")
			}
		})
	}
}
