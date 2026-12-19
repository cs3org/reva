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
	"testing"

	ocm "github.com/cs3org/go-cs3apis/cs3/sharing/ocm/v1beta1"
	provider "github.com/cs3org/go-cs3apis/cs3/storage/provider/v1beta1"
	"github.com/cs3org/reva/v3/pkg/permissions"
	libregraph "github.com/owncloud/libre-graph-api-go"
	"google.golang.org/protobuf/proto"
)

var davAndApp = []*ocm.AccessMethod{
	{Term: &ocm.AccessMethod_WebappOptions{WebappOptions: &ocm.WebappAccessMethod{}}},
	{Term: &ocm.AccessMethod_WebdavOptions{WebdavOptions: &ocm.WebDAVAccessMethod{}}},
}

func TestOCMFileEditorKeepsItsExactRights(t *testing.T) {
	fileEditor := permissions.NewFileEditorRole().CS3ResourcePermissions()
	if got := UnifiedRoleToOCMPermissions(permissions.UnifiedRoleFileEditorID); !proto.Equal(got, fileEditor) {
		t.Errorf("create sends %v, want File Editor", got)
	}
	if got := UnifiedRoleToOCMPermissions(permissions.UnifiedRoleEditorID); !got.GetDelete() || !got.GetCreateContainer() {
		t.Errorf("Editor lost rights: %v", got)
	}
	if got := UnifiedRoleToOCMPermissions(permissions.UnifiedRoleViewerID); got.GetInitiateFileUpload() || got.GetDelete() {
		t.Errorf("Viewer gained rights: %v", got)
	}

	for role, want := range map[string]func(*provider.ResourcePermissions) bool{
		permissions.UnifiedRoleFileEditorID: func(p *provider.ResourcePermissions) bool { return proto.Equal(p, fileEditor) },
		permissions.UnifiedRoleEditorID:     func(p *provider.ResourcePermissions) bool { return p.GetDelete() },
	} {
		req, err := (&svc{}).getOCMShareUpdateRequest(context.Background(), &libregraph.Permission{Roles: []string{role}}, provider.ResourceType_RESOURCE_TYPE_FILE, "1", davAndApp)
		if err != nil {
			t.Fatalf("%s: %v", role, err)
		}
		var sent []*ocm.AccessMethod
		for _, f := range req.GetField() {
			sent = append(sent, f.GetAccessMethods())
		}
		if len(sent) != 2 || !want(sent[0].GetWebdavOptions().GetPermissions()) {
			t.Errorf("%s: update sends %v", role, sent)
		}
	}
}

func TestOCMUpdateKeepsTheMethodsOfTheShare(t *testing.T) {
	ctx := context.Background()
	fileEditor := &libregraph.Permission{Roles: []string{permissions.UnifiedRoleFileEditorID}}
	app := davAndApp[0:1]
	dav := davAndApp[1:]
	appThenDav := []*ocm.AccessMethod{davAndApp[0], davAndApp[1]}
	davThenApp := []*ocm.AccessMethod{davAndApp[1], davAndApp[0]}

	// A share is updated only on the methods it has: JSON would append a missing one and SQL would not.
	for name, tc := range map[string]struct {
		methods        []*ocm.AccessMethod
		webdav, webapp bool
	}{
		"dav only": {dav, true, false}, "app only": {app, false, true},
		"app then dav": {appThenDav, true, true}, "dav then app": {davThenApp, true, true},
	} {
		req, err := (&svc{}).getOCMShareUpdateRequest(ctx, fileEditor, provider.ResourceType_RESOURCE_TYPE_FILE, "1", tc.methods)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		var gotDAV, gotApp bool
		for _, f := range req.GetField() {
			gotDAV = gotDAV || f.GetAccessMethods().GetWebdavOptions() != nil
			gotApp = gotApp || f.GetAccessMethods().GetWebappOptions() != nil
		}
		if gotDAV != tc.webdav || gotApp != tc.webapp {
			t.Fatalf("%s: update sends webdav %v, webapp %v", name, gotDAV, gotApp)
		}
	}
	// File Editor is a file role, and it does not mix with another role.
	if _, err := (&svc{}).getOCMShareUpdateRequest(ctx, fileEditor, provider.ResourceType_RESOURCE_TYPE_CONTAINER, "1", davAndApp); err == nil {
		t.Fatal("File Editor was accepted for a folder")
	}
	mixed := &libregraph.Permission{Roles: []string{permissions.UnifiedRoleFileEditorID, permissions.UnifiedRoleViewerID}}
	if _, err := (&svc{}).getOCMShareUpdateRequest(ctx, mixed, provider.ResourceType_RESOURCE_TYPE_FILE, "1", davAndApp); err == nil {
		t.Fatal("File Editor was accepted together with another role")
	}
}
