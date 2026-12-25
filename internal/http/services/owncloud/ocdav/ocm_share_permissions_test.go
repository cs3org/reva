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

package ocdav

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path"
	"strings"
	"testing"

	gateway "github.com/cs3org/go-cs3apis/cs3/gateway/v1beta1"
	rpc "github.com/cs3org/go-cs3apis/cs3/rpc/v1beta1"
	ocm "github.com/cs3org/go-cs3apis/cs3/sharing/ocm/v1beta1"
	provider "github.com/cs3org/go-cs3apis/cs3/storage/provider/v1beta1"
	"github.com/stretchr/testify/mock"
	"google.golang.org/grpc"

	mockgateway "github.com/cs3org/go-cs3apis/mocks/github.com/cs3org/go-cs3apis/cs3/gateway/v1beta1"
	"github.com/cs3org/reva/v3/pkg/appctx"
	"github.com/cs3org/reva/v3/pkg/permissions"
)

func TestSharePermissionsOfFile(t *testing.T) {
	const jwt = "Bearer eyJhbGciOiJIUzI1NiJ9.e30.c2ln"
	editor, fileEditor, viewer := permissions.NewEditorRole(), permissions.NewFileEditorRole(), permissions.NewViewerRole()
	for name, tc := range map[string]struct {
		target, auth string
		role         *permissions.Role
		want         string
	}{
		"folder editor, secret":          {"ocm/share-1/a.txt", "Bearer secret", editor, "11"},
		"folder editor, secret as user":  {"ocm/a.txt", "Basic c2VjcmV0Og==", editor, "11"},
		"folder editor, exchanged token": {"ocm/share-1/a.txt", jwt, editor, "11"},
		"folder viewer":                  {"ocm/share-1/a.txt", "Bearer secret", viewer, "1"},
		"single file, file editor":       {"ocm/share-1", "Bearer secret", fileEditor, "3"},
		"normal user":                    {"files/user/eos/a.txt", "", editor, "3"},
		"public link":                    {"public-files/link/a.txt", "Basic cHVibGljOnB3", editor, "3"},
	} {
		t.Run(name, func(t *testing.T) {
			gw := mockgateway.NewMockGatewayAPIClient(t)
			ok := &rpc.Status{Code: rpc.Code_CODE_OK}
			gw.EXPECT().Authenticate(mock.Anything, mock.Anything).Return(&gateway.AuthenticateResponse{Status: ok, User: testDavUser()}, nil).Maybe()
			gw.EXPECT().GetOCMShareByToken(mock.Anything, mock.Anything).Return(&ocm.GetOCMShareByTokenResponse{
				Status: ok, Share: &ocm.Share{Id: &ocm.ShareId{OpaqueId: "share-1"}},
			}, nil).Maybe()
			gw.EXPECT().Stat(mock.Anything, mock.Anything).RunAndReturn(func(_ context.Context, req *provider.StatRequest, _ ...grpc.CallOption) (*provider.StatResponse, error) {
				info := &provider.ResourceInfo{Path: req.Ref.Path, Type: provider.ResourceType_RESOURCE_TYPE_FILE, PermissionSet: tc.role.CS3ResourcePermissions()}
				if path.Base(req.Ref.Path) == "link" {
					info.Type = provider.ResourceType_RESOURCE_TYPE_CONTAINER
				}
				return &provider.StatResponse{Status: ok, Info: info}, nil
			})
			mockEmptyShareLookups(gw)
			stampGateway(gw)

			s := &svc{c: &Config{}, davHandler: &DavHandler{}}
			if err := s.davHandler.init(s.c); err != nil {
				t.Fatal(err)
			}
			req := httptest.NewRequest(MethodPropfind, "/remote.php/dav/"+tc.target,
				strings.NewReader(`<d:propfind xmlns:d="DAV:"><d:prop><x:share-permissions xmlns:x="http://open-collaboration-services.org/ns"/></d:prop></d:propfind>`))
			req.Header.Set(HeaderDepth, "0")
			if tc.auth != "" {
				req.Header.Set("Authorization", tc.auth)
			}
			rec := httptest.NewRecorder()
			davRouter(t, s).ServeHTTP(rec, req.WithContext(appctx.ContextSetUser(req.Context(), testDavUser())))
			if rec.Code != http.StatusMultiStatus || !strings.Contains(rec.Body.String(), ">"+tc.want+"</") {
				t.Errorf("want %s, got %d: %s", tc.want, rec.Code, rec.Body)
			}
		})
	}
}
