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

package permissions

import (
	"testing"
)

func TestNewPermissions(t *testing.T) {
	for val := int(PermissionMin); val <= int(PermissionMax); val++ {
		_, err := NewPermissions(val)
		if err != nil {
			t.Errorf("value %d should be a valid permissions", val)
		}
	}
}

func TestNewPermissionsWithInvalidValueShouldFail(t *testing.T) {
	vals := []int{
		int(PermissionInvalid),
		-1,
		int(PermissionMax) + 1,
	}
	for _, v := range vals {
		_, err := NewPermissions(v)
		if err == nil {
			t.Errorf("value %d should not be a valid permission", v)
		}
	}
}

func TestContainPermissionAll(t *testing.T) {
	table := map[int]OcsPermissions{
		1:  PermissionRead,
		2:  PermissionWrite,
		4:  PermissionCreate,
		8:  PermissionDelete,
		16: PermissionShare,
		63: PermissionAll,
	}

	p, _ := NewPermissions(63) // all permissions should contain all other permissions
	for _, value := range table {
		if !p.Contain(value) {
			t.Errorf("permissions %d should contain %d", p, value)
		}
	}
}
func TestContainPermissionRead(t *testing.T) {
	table := map[int]OcsPermissions{
		2:  PermissionWrite,
		4:  PermissionCreate,
		8:  PermissionDelete,
		16: PermissionShare,
		63: PermissionAll,
	}

	p, _ := NewPermissions(1) // read permission should not contain any other permissions
	if !p.Contain(PermissionRead) {
		t.Errorf("permissions %d should contain %d", p, PermissionRead)
	}
	for _, value := range table {
		if p.Contain(value) {
			t.Errorf("permissions %d should not contain %d", p, value)
		}
	}
}

func TestContainPermissionCustom(t *testing.T) {
	table := map[int]OcsPermissions{
		2:  PermissionWrite,
		8:  PermissionDelete,
		31: PermissionAll,
	}

	p, _ := NewPermissions(21) // read, create & share permission
	if !p.Contain(PermissionRead) {
		t.Errorf("permissions %d should contain %d", p, PermissionRead)
	}
	if !p.Contain(PermissionCreate) {
		t.Errorf("permissions %d should contain %d", p, PermissionCreate)
	}
	if !p.Contain(PermissionShare) {
		t.Errorf("permissions %d should contain %d", p, PermissionShare)
	}
	for _, value := range table {
		if p.Contain(value) {
			t.Errorf("permissions %d should not contain %d", p, value)
		}
	}
}

func TestContainWithMultiplePermissions(t *testing.T) {
	table := map[int][]OcsPermissions{
		3: {
			PermissionRead,
			PermissionWrite,
		},
		5: {
			PermissionRead,
			PermissionCreate,
		},
		31: {
			PermissionRead,
			PermissionWrite,
			PermissionCreate,
			PermissionDelete,
			PermissionShare,
		},
	}

	for key, value := range table {
		p, _ := NewPermissions(key)
		for _, v := range value {
			if !p.Contain(v) {
				t.Errorf("permissions %d should contain %d", p, v)
			}
		}
	}
}

func TestPermissions2Role(t *testing.T) {
	checkRole := func(expected, actual string) {
		if actual != expected {
			t.Errorf("Expected role %s actually got %s", expected, actual)
		}
	}

	table := map[OcsPermissions]string{
		PermissionRead:                   RoleViewer,
		PermissionRead | PermissionWrite: RoleFileEditor,
		PermissionRead | PermissionWrite | PermissionCreate | PermissionDelete: RoleEditor,
		PermissionAll:  RoleManager,
		PermissionNone: RoleDenied,
	}

	for permissions, role := range table {
		actual := RoleFromOCSPermissions(permissions).Name
		checkRole(role, actual)
	}
}

func TestWebDAVPermissionsIncludeReadGrant(t *testing.T) {
	tests := []struct {
		name     string
		role     *Role
		isDir    bool
		expected string
	}{
		{
			name:     "viewer",
			role:     NewViewerRole(),
			isDir:    false,
			expected: "G",
		},
		{
			name:     "file editor",
			role:     NewFileEditorRole(),
			isDir:    false,
			expected: "GNVW",
		},
		{
			name:     "folder editor",
			role:     NewEditorRole(),
			isDir:    true,
			expected: "GDNVCK",
		},
		{
			name:     "manager",
			role:     NewManagerRole(),
			isDir:    true,
			expected: "RGDNVCKZ",
		},
		{
			name:     "uploader",
			role:     NewUploaderRole(),
			isDir:    true,
			expected: "CK",
		},
		{
			name:     "denied",
			role:     NewDeniedRole(),
			isDir:    false,
			expected: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			actual := tt.role.WebDAVPermissions(tt.isDir, false, false, false, false)
			if actual != tt.expected {
				t.Fatalf("expected WebDAV permissions %q, got %q", tt.expected, actual)
			}
		})
	}
}

// The SQL stores keep the rights of local shares and links as OCS permissions.
func TestStoredRolesRoundTrip(t *testing.T) {
	for _, role := range []*Role{NewViewerRole(), NewFileEditorRole(), NewEditorRole(), NewUploaderRole()} {
		stored := OCSFromCS3Permission(role.CS3ResourcePermissions())
		got := RoleFromResourcePermissions(stored.AsCS3Permissions())
		if got.Name != role.Name || got.OCSPermissions() != role.OCSPermissions() {
			t.Errorf("role %s stored as %d comes back as %s with %d", role.Name, stored, got.Name, got.OCSPermissions())
		}
	}
}
