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
)

func TestGetRoleTreatsWebappUploadAsEditor(t *testing.T) {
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

	role, roleStr := ocmshare.GetRole(share)
	if role != authpb.Role_ROLE_EDITOR {
		t.Fatalf("GetRole() role = %v, want %v", role, authpb.Role_ROLE_EDITOR)
	}
	if roleStr != "editor" {
		t.Fatalf("GetRole() roleStr = %q, want %q", roleStr, "editor")
	}
}

func TestGetRoleTreatsWebappReadAsViewer(t *testing.T) {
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

	role, roleStr := ocmshare.GetRole(share)
	if role != authpb.Role_ROLE_VIEWER {
		t.Fatalf("GetRole() role = %v, want %v", role, authpb.Role_ROLE_VIEWER)
	}
	if roleStr != "viewer" {
		t.Fatalf("GetRole() roleStr = %q, want %q", roleStr, "viewer")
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
		"app-only view":        {[]*ocm.AccessMethod{ocmshare.NewWebappAccessMethod(viewOnly, nil)}, authpb.Role_ROLE_VIEWER, "viewer"},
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
