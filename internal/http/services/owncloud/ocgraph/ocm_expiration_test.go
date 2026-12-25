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
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	userpb "github.com/cs3org/go-cs3apis/cs3/identity/user/v1beta1"
	ocmprovider "github.com/cs3org/go-cs3apis/cs3/ocm/provider/v1beta1"
	rpc "github.com/cs3org/go-cs3apis/cs3/rpc/v1beta1"
	ocm "github.com/cs3org/go-cs3apis/cs3/sharing/ocm/v1beta1"
	provider "github.com/cs3org/go-cs3apis/cs3/storage/provider/v1beta1"
	"google.golang.org/grpc"

	"github.com/cs3org/reva/v3/pkg/appctx"
	"github.com/cs3org/reva/v3/pkg/permissions"
	"github.com/cs3org/reva/v3/pkg/spaces"
)

type ocmShareGateway struct {
	receivedSharesGateway
	req *ocm.CreateOCMShareRequest
}

func (g *ocmShareGateway) Stat(context.Context, *provider.StatRequest, ...grpc.CallOption) (*provider.StatResponse, error) {
	return &provider.StatResponse{
		Status: &rpc.Status{Code: rpc.Code_CODE_OK},
		Info:   &provider.ResourceInfo{PermissionSet: permissions.NewManagerRole().CS3ResourcePermissions()},
	}, nil
}

func (g *ocmShareGateway) GetInfoByDomain(context.Context, *ocmprovider.GetInfoByDomainRequest, ...grpc.CallOption) (*ocmprovider.GetInfoByDomainResponse, error) {
	return &ocmprovider.GetInfoByDomainResponse{Status: &rpc.Status{Code: rpc.Code_CODE_OK}}, nil
}

func (g *ocmShareGateway) CreateOCMShare(_ context.Context, req *ocm.CreateOCMShareRequest, _ ...grpc.CallOption) (*ocm.CreateOCMShareResponse, error) {
	g.req = req
	return &ocm.CreateOCMShareResponse{
		Status: &rpc.Status{Code: rpc.Code_CODE_OK},
		Share: &ocm.Share{
			Grantee:       req.Grantee,
			Creator:       &userpb.UserId{OpaqueId: "marie"},
			AccessMethods: req.AccessMethods,
			Expiration:    req.Expiration,
		},
	}, nil
}

func TestOCMShareExpiration(t *testing.T) {
	exp := time.Now().Add(24 * time.Hour).UTC().Truncate(time.Second)
	for name, field := range map[string]string{
		"date":    fmt.Sprintf(`"expirationDateTime":%q,`, exp.Format(time.RFC3339)),
		"no date": "",
	} {
		t.Run(name, func(t *testing.T) {
			gw := &ocmShareGateway{receivedSharesGateway: receivedSharesGateway{user: &userpb.User{}}}
			stampGateway(gw)
			body := fmt.Sprintf(`{%s"roles":[%q],"recipients":[{"@libre.graph.recipient.type":"remote","objectId":"einstein@remote.example"}]}`,
				field, permissions.UnifiedRoleViewerID)
			req := httptest.NewRequest(http.MethodPost, "/invite", strings.NewReader(body))
			req = req.WithContext(appctx.ContextSetUser(t.Context(), &userpb.User{Id: &userpb.UserId{OpaqueId: "marie"}}))
			req.SetPathValue("resourceID", "storage$"+spaces.EncodeSpaceID("/home")+"!file")
			rec := httptest.NewRecorder()
			(&svc{c: &config{}}).share(rec, req)
			if rec.Code != http.StatusOK || gw.req == nil {
				t.Fatalf("status %d: %s", rec.Code, rec.Body)
			}

			want := field != ""
			if got := gw.req.Expiration; (got != nil) != want || want && int64(got.Seconds) != exp.Unix() {
				t.Errorf("request has expiration %v", got)
			}
			if got := strings.Contains(rec.Body.String(), "expirationDateTime"); got != want {
				t.Errorf("answer %s", rec.Body)
			}
		})
	}
}
