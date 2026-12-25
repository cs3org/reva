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
	"strings"
	"testing"

	userpb "github.com/cs3org/go-cs3apis/cs3/identity/user/v1beta1"
	rpc "github.com/cs3org/go-cs3apis/cs3/rpc/v1beta1"
	collaboration "github.com/cs3org/go-cs3apis/cs3/sharing/collaboration/v1beta1"
	link "github.com/cs3org/go-cs3apis/cs3/sharing/link/v1beta1"
	ocm "github.com/cs3org/go-cs3apis/cs3/sharing/ocm/v1beta1"
	provider "github.com/cs3org/go-cs3apis/cs3/storage/provider/v1beta1"
	"google.golang.org/grpc"

	"github.com/cs3org/reva/v3/pkg/appctx"
	"github.com/cs3org/reva/v3/pkg/ocm/share"
	"github.com/cs3org/reva/v3/pkg/permissions"
)

type ocmPermissionsGateway struct {
	receivedSharesGateway
	sent []*ocm.Share
}

func (g *ocmPermissionsGateway) Stat(context.Context, *provider.StatRequest, ...grpc.CallOption) (*provider.StatResponse, error) {
	return &provider.StatResponse{Status: &rpc.Status{Code: rpc.Code_CODE_OK}, Info: receivedShareInfo().ResourceInfo}, nil
}

func (g *ocmPermissionsGateway) ListShares(context.Context, *collaboration.ListSharesRequest, ...grpc.CallOption) (*collaboration.ListSharesResponse, error) {
	return &collaboration.ListSharesResponse{}, nil
}

func (g *ocmPermissionsGateway) ListPublicShares(context.Context, *link.ListPublicSharesRequest, ...grpc.CallOption) (*link.ListPublicSharesResponse, error) {
	return &link.ListPublicSharesResponse{}, nil
}

func (g *ocmPermissionsGateway) ListOCMShares(context.Context, *ocm.ListOCMSharesRequest, ...grpc.CallOption) (*ocm.ListOCMSharesResponse, error) {
	return &ocm.ListOCMSharesResponse{Shares: g.sent}, nil
}

func TestPermissionsOfOCMShares(t *testing.T) {
	viewer := permissions.NewViewerRole().CS3ResourcePermissions()
	editor := permissions.NewEditorRole().CS3ResourcePermissions()
	uploader := permissions.NewUploaderRole().CS3ResourcePermissions()
	for name, tc := range map[string]struct {
		methods []*ocm.AccessMethod
		want    string
	}{
		"web app only":       {[]*ocm.AccessMethod{share.NewWebappAccessMethod(viewer, nil)}, `"roles":["` + permissions.UnifiedRoleViewerID + `"]`},
		"web app and WebDAV": {[]*ocm.AccessMethod{share.NewWebappAccessMethod(viewer, nil), share.NewWebDavAccessMethod(editor, nil, nil)}, `"roles":["` + permissions.UnifiedRoleEditorID + `"]`},
		"WebDAV and web app": {[]*ocm.AccessMethod{share.NewWebDavAccessMethod(editor, nil, nil), share.NewWebappAccessMethod(viewer, nil)}, `"roles":["` + permissions.UnifiedRoleEditorID + `"]`},
		"uploader":           {[]*ocm.AccessMethod{share.NewWebDavAccessMethod(uploader, nil, nil)}, `"@libre.graph.permissions.actions":["`},
		"unknown method":     {[]*ocm.AccessMethod{{}}, `"@libre.graph.permissions.actions":[]`},
		"no method":          {nil, `"@libre.graph.permissions.actions":[]`},
	} {
		t.Run(name, func(t *testing.T) {
			me := &userpb.User{Id: &userpb.UserId{OpaqueId: "me"}}
			stampGateway(&ocmPermissionsGateway{
				receivedSharesGateway: receivedSharesGateway{user: me},
				sent:                  []*ocm.Share{{Id: &ocm.ShareId{OpaqueId: "1"}, Creator: me.Id, AccessMethods: tc.methods}},
			})
			s := &svc{c: &config{OCMEnabled: true}}
			_, _, perms, err := s.getPermissionsByCs3Reference(appctx.ContextSetUser(t.Context(), me), &provider.Reference{})
			if err != nil || len(perms) != 1 {
				t.Fatalf("got %v, %v", perms, err)
			}
			if got := string(mustJSON(t, perms[0])); !strings.Contains(got, tc.want) {
				t.Errorf("got %s, want %s", got, tc.want)
			}
		})
	}
}
