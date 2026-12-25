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

	role, roleStr, _ := ocmshare.MethodRole(share, ocmshare.Webapp)
	if role != authpb.Role_ROLE_EDITOR {
		t.Fatalf("role = %v, want %v", role, authpb.Role_ROLE_EDITOR)
	}
	if roleStr != "editor" {
		t.Fatalf("roleStr = %q, want %q", roleStr, "editor")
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

	role, roleStr, _ := ocmshare.MethodRole(share, ocmshare.Webapp)
	if role != authpb.Role_ROLE_VIEWER {
		t.Fatalf("role = %v, want %v", role, authpb.Role_ROLE_VIEWER)
	}
	if roleStr != "viewer" {
		t.Fatalf("roleStr = %q, want %q", roleStr, "viewer")
	}
}

func TestMethodRoleRefusesUnusableMethods(t *testing.T) {
	dav := ocmshare.NewWebDavAccessMethod(permissions.NewViewerRole().CS3ResourcePermissions(), nil, nil)
	for name, m := range map[string]*ocm.AccessMethod{
		"nil method":            nil,
		"no term":               {},
		"typed-nil webdav":      {Term: (*ocm.AccessMethod_WebdavOptions)(nil)},
		"no webdav permissions": ocmshare.NewWebDavAccessMethod(nil, nil, nil),
		"typed-nil webapp":      {Term: (*ocm.AccessMethod_WebappOptions)(nil)},
		"no webapp permissions": ocmshare.NewWebappAccessMethod(nil, nil),
	} {
		t.Run(name, func(t *testing.T) {
			// The position of the malformed method must not change the answer.
			for _, methods := range [][]*ocm.AccessMethod{{m, dav}, {dav, m}} {
				share := &ocm.Share{AccessMethods: methods}
				if ocmshare.ValidateAccessMethods(share) == nil {
					t.Error("the share is accepted")
				}
				if role, _, found := ocmshare.MethodRole(share, ocmshare.WebDAV); found || role != authpb.Role_ROLE_INVALID {
					t.Errorf("got role %v, want the invalid role", role)
				}
			}
		})
	}
}

func TestForMethod(t *testing.T) {
	dav := ocmshare.NewWebDavAccessMethod(permissions.NewViewerRole().CS3ResourcePermissions(), nil, nil)
	app := ocmshare.NewWebappAccessMethod(permissions.NewEditorRole().CS3ResourcePermissions(), nil)
	empty := ocmshare.NewWebDavAccessMethod(&provider.ResourcePermissions{}, nil, nil)
	for _, tc := range []struct {
		name    string
		methods []*ocm.AccessMethod
		kind    ocmshare.MethodKind
		want    *ocm.AccessMethod
		role    authpb.Role
	}{
		{"WebDAV first", []*ocm.AccessMethod{dav, app}, ocmshare.WebDAV, dav, authpb.Role_ROLE_VIEWER},
		{"WebDAV last", []*ocm.AccessMethod{app, dav}, ocmshare.WebDAV, dav, authpb.Role_ROLE_VIEWER},
		{"Webapp last", []*ocm.AccessMethod{dav, app}, ocmshare.Webapp, app, authpb.Role_ROLE_EDITOR},
		{"empty rights", []*ocm.AccessMethod{empty, app}, ocmshare.WebDAV, empty, authpb.Role_ROLE_INVALID},
		{"missing", []*ocm.AccessMethod{dav}, ocmshare.Webapp, nil, authpb.Role_ROLE_INVALID},
	} {
		t.Run(tc.name, func(t *testing.T) {
			share := &ocm.Share{Token: "token", AccessMethods: tc.methods}
			if role, _, found := ocmshare.MethodRole(share, tc.kind); role != tc.role || found != (tc.want != nil) {
				t.Errorf("got role %v, found %t, want %v", role, found, tc.role)
			}
			got := ocmshare.ForMethod(share, tc.kind)
			want := &ocm.Share{Token: "token"}
			if tc.want != nil {
				want.AccessMethods = []*ocm.AccessMethod{tc.want}
			}
			if !proto.Equal(got, want) || len(share.AccessMethods) != len(tc.methods) {
				t.Errorf("got %v, want a copy with the method in use only", got)
			}
		})
	}
}
