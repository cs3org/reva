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

package share_test

import (
	"testing"

	authpb "github.com/cs3org/go-cs3apis/cs3/auth/provider/v1beta1"
	ocm "github.com/cs3org/go-cs3apis/cs3/sharing/ocm/v1beta1"
	provider "github.com/cs3org/go-cs3apis/cs3/storage/provider/v1beta1"
	ocmshare "github.com/cs3org/reva/v3/pkg/ocm/share"
	"github.com/cs3org/reva/v3/pkg/permissions"
	"google.golang.org/protobuf/proto"
)

func TestMethodRoleTreatsWebappUploadAsEditor(t *testing.T) {
	share := &ocm.Share{
		AccessMethods: []*ocm.AccessMethod{
			{
				Term: &ocm.AccessMethod_WebappOptions{
					WebappOptions: &ocm.WebappAccessMethod{
						Permissions: permissions.NewEditorRole().CS3ResourcePermissions(),
					},
				},
			},
		},
	}

	role, roleStr, found := ocmshare.MethodRole(share, ocmshare.Webapp)
	if !found || role != authpb.Role_ROLE_EDITOR {
		t.Fatalf("Webapp role = %v, want %v", role, authpb.Role_ROLE_EDITOR)
	}
	if roleStr != "editor" {
		t.Fatalf("Webapp role name = %q, want %q", roleStr, "editor")
	}
}

func TestMethodRoleTreatsWebappReadAsViewer(t *testing.T) {
	share := &ocm.Share{
		AccessMethods: []*ocm.AccessMethod{
			{
				Term: &ocm.AccessMethod_WebappOptions{
					WebappOptions: &ocm.WebappAccessMethod{
						Permissions: permissions.NewViewerRole().CS3ResourcePermissions(),
					},
				},
			},
		},
	}

	role, roleStr, found := ocmshare.MethodRole(share, ocmshare.Webapp)
	if !found || role != authpb.Role_ROLE_VIEWER {
		t.Fatalf("Webapp role = %v, want %v", role, authpb.Role_ROLE_VIEWER)
	}
	if roleStr != "viewer" {
		t.Fatalf("Webapp role name = %q, want %q", roleStr, "viewer")
	}
}

func TestGetRoleRefusesUnusableMethods(t *testing.T) {
	viewer := permissions.NewViewerRole().CS3ResourcePermissions()
	dav := ocmshare.NewWebDavAccessMethod(viewer, nil, nil)
	webapp := ocmshare.NewWebappAccessMethod(viewer, nil)

	malformed := map[string]*ocm.AccessMethod{
		"nil method":            nil,
		"no term":               {},
		"typed-nil webdav":      {Term: (*ocm.AccessMethod_WebdavOptions)(nil)},
		"no webdav options":     {Term: &ocm.AccessMethod_WebdavOptions{}},
		"no webdav permissions": ocmshare.NewWebDavAccessMethod(nil, nil, nil),
		"typed-nil webapp":      {Term: (*ocm.AccessMethod_WebappOptions)(nil)},
		"no webapp options":     {Term: &ocm.AccessMethod_WebappOptions{}},
		"no webapp permissions": ocmshare.NewWebappAccessMethod(nil, nil),
	}
	cases := map[string]*ocm.Share{
		"nil share":  nil,
		"no methods": {},
		"no rights": {AccessMethods: []*ocm.AccessMethod{
			ocmshare.NewWebDavAccessMethod(&provider.ResourcePermissions{}, nil, nil),
			ocmshare.NewWebappAccessMethod(&provider.ResourcePermissions{}, nil),
		}},
	}
	for name, m := range malformed {
		cases[name] = &ocm.Share{AccessMethods: []*ocm.AccessMethod{m}}
		// The position of the malformed method must not change the answer.
		cases[name+" before webdav"] = &ocm.Share{AccessMethods: []*ocm.AccessMethod{m, dav}}
		cases[name+" after webdav"] = &ocm.Share{AccessMethods: []*ocm.AccessMethod{dav, m}}
		cases[name+" after webapp"] = &ocm.Share{AccessMethods: []*ocm.AccessMethod{webapp, m}}
	}

	for name, share := range cases {
		t.Run(name, func(t *testing.T) {
			defer func() {
				if r := recover(); r != nil {
					t.Errorf("role check: GetRole panicked: %v", r)
				}
			}()
			role, roleStr := ocmshare.GetRole(share)
			if role != authpb.Role_ROLE_INVALID || roleStr != "invalid" {
				t.Errorf("role check: got %v %q, want the invalid role", role, roleStr)
			}
		})
	}
}

func TestGetRoleKeepsUsableMethods(t *testing.T) {
	viewer := permissions.NewViewerRole().CS3ResourcePermissions()
	editor := permissions.NewEditorRole().CS3ResourcePermissions()
	viewOnly := &provider.ResourcePermissions{GetPath: true, ListContainer: true, Stat: true}
	generic := &ocm.AccessMethod{Term: &ocm.AccessMethod_GenericOptions{}}

	for name, tc := range map[string]struct {
		methods []*ocm.AccessMethod
		role    authpb.Role
		roleStr string
	}{
		"webdav viewer":        {[]*ocm.AccessMethod{ocmshare.NewWebDavAccessMethod(viewer, nil, nil)}, authpb.Role_ROLE_VIEWER, "viewer"},
		"webdav editor":        {[]*ocm.AccessMethod{ocmshare.NewWebDavAccessMethod(editor, nil, nil)}, authpb.Role_ROLE_EDITOR, "editor"},
		"app-only view":        {[]*ocm.AccessMethod{ocmshare.NewWebappAccessMethod(viewOnly, nil)}, authpb.Role_ROLE_INVALID, "invalid"},
		"equal webdav and app": {[]*ocm.AccessMethod{ocmshare.NewWebDavAccessMethod(editor, nil, nil), ocmshare.NewWebappAccessMethod(editor, nil)}, authpb.Role_ROLE_EDITOR, "editor"},
		"other protocol first": {[]*ocm.AccessMethod{generic, ocmshare.NewWebDavAccessMethod(viewer, nil, nil)}, authpb.Role_ROLE_VIEWER, "viewer"},
	} {
		t.Run(name, func(t *testing.T) {
			role, roleStr := ocmshare.GetRole(&ocm.Share{AccessMethods: tc.methods})
			if role != tc.role || roleStr != tc.roleStr {
				t.Errorf("role check: got %v %q, want %v %q", role, roleStr, tc.role, tc.roleStr)
			}
		})
	}
}

func TestShareForMethod(t *testing.T) {
	dav := ocmshare.NewWebDavAccessMethod(&provider.ResourcePermissions{InitiateFileDownload: true}, nil, []string{"must-exchange-token"})
	app := ocmshare.NewWebappAccessMethod(&provider.ResourcePermissions{InitiateFileUpload: true}, nil)
	app.GetWebappOptions().AppNames = []string{"notes"}
	empty := ocmshare.NewWebDavAccessMethod(&provider.ResourcePermissions{}, nil, nil)
	view := ocmshare.NewWebappAccessMethod(&provider.ResourcePermissions{Stat: true}, nil)
	for _, tc := range []struct {
		name     string
		methods  []*ocm.AccessMethod
		kind     ocmshare.MethodKind
		want     *ocm.AccessMethod
		role     authpb.Role
		roleName string
	}{
		{"dav", []*ocm.AccessMethod{dav}, ocmshare.WebDAV, dav, authpb.Role_ROLE_VIEWER, "viewer"},
		{"app", []*ocm.AccessMethod{view}, ocmshare.Webapp, view, authpb.Role_ROLE_VIEWER, "viewer"},
		{"dav first", []*ocm.AccessMethod{dav, app}, ocmshare.WebDAV, dav, authpb.Role_ROLE_VIEWER, "viewer"},
		{"dav last", []*ocm.AccessMethod{app, dav}, ocmshare.WebDAV, dav, authpb.Role_ROLE_VIEWER, "viewer"},
		{"app first", []*ocm.AccessMethod{app, dav}, ocmshare.Webapp, app, authpb.Role_ROLE_EDITOR, "editor"},
		{"app last", []*ocm.AccessMethod{dav, app}, ocmshare.Webapp, app, authpb.Role_ROLE_EDITOR, "editor"},
		{"empty rights", []*ocm.AccessMethod{empty, app}, ocmshare.WebDAV, empty, authpb.Role_ROLE_INVALID, "invalid"},
		{"missing app", []*ocm.AccessMethod{dav}, ocmshare.Webapp, nil, authpb.Role_ROLE_INVALID, "invalid"},
		{"missing", []*ocm.AccessMethod{app}, ocmshare.WebDAV, nil, authpb.Role_ROLE_INVALID, "invalid"},
		{"malformed", []*ocm.AccessMethod{ocmshare.NewWebappAccessMethod(nil, nil)}, ocmshare.Webapp, nil, authpb.Role_ROLE_INVALID, "invalid"},
		{"none", nil, ocmshare.Webapp, nil, authpb.Role_ROLE_INVALID, "invalid"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			share := &ocm.Share{Id: &ocm.ShareId{OpaqueId: "one"}, Token: "token", AccessMethods: tc.methods}
			original := proto.CloneOf(share)
			role, name, found := ocmshare.MethodRole(share, tc.kind)
			if role != tc.role || name != tc.roleName || found != (tc.want != nil) {
				t.Fatalf("got role %v, name %q, found %t", role, name, found)
			}
			got := ocmshare.ForMethod(share, tc.kind)
			want := &ocm.Share{Id: original.Id, Token: original.Token}
			if tc.want != nil {
				want.AccessMethods = []*ocm.AccessMethod{tc.want}
			}
			if got == share || !proto.Equal(got, want) || !proto.Equal(share, original) {
				t.Fatal("expected a separate copy with the selected methods")
			}
		})
	}
}
