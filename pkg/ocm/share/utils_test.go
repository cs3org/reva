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
				if role, _ := ocmshare.GetRole(share); role != authpb.Role_ROLE_INVALID {
					t.Errorf("got role %v, want the invalid role", role)
				}
			}
		})
	}
}
