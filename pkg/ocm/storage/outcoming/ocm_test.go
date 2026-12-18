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

package outcoming

import (
	"context"
	"testing"

	authpb "github.com/cs3org/go-cs3apis/cs3/auth/provider/v1beta1"
	gateway "github.com/cs3org/go-cs3apis/cs3/gateway/v1beta1"
	userpb "github.com/cs3org/go-cs3apis/cs3/identity/user/v1beta1"
	ocmv1beta1 "github.com/cs3org/go-cs3apis/cs3/sharing/ocm/v1beta1"
	provider "github.com/cs3org/go-cs3apis/cs3/storage/provider/v1beta1"
	"github.com/cs3org/reva/v3/pkg/appctx"
	authscope "github.com/cs3org/reva/v3/pkg/auth/scope"
	ocmshare "github.com/cs3org/reva/v3/pkg/ocm/share"
	"github.com/cs3org/reva/v3/pkg/permissions"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

func TestMakeRelative(t *testing.T) {
	tests := []struct {
		in, want string
	}{
		{"/foo/bar", "./foo/bar"},
		{"foo/bar", "foo/bar"},
		{"/", "./"},
		{"", ""},
	}
	for _, tc := range tests {
		got := makeRelative(tc.in)
		if got != tc.want {
			t.Errorf("makeRelative(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestCandidateAndRelativePathFromRef_PathOnly(t *testing.T) {
	tests := []struct {
		name    string
		ref     *provider.Reference
		wantKey string
		wantRel string
	}{
		{
			name:    "share-specific dav path",
			ref:     &provider.Reference{Path: "/ocm/share123/sub/file.txt"},
			wantKey: "share123",
			wantRel: "/sub/file.txt",
		},
		{
			name:    "root-mounted dav path",
			ref:     &provider.Reference{Path: "/ocm"},
			wantKey: "",
			wantRel: "/",
		},
		{
			name:    "legacy bare token path",
			ref:     &provider.Reference{Path: "/token123/sub/file.txt"},
			wantKey: "token123",
			wantRel: "/sub/file.txt",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			gotKey, gotRel := candidateAndRelativePathFromRef(tc.ref)
			if gotKey != tc.wantKey || gotRel != tc.wantRel {
				t.Fatalf("candidateAndRelativePathFromRef(%+v) = (%q, %q), want (%q, %q)", tc.ref, gotKey, gotRel, tc.wantKey, tc.wantRel)
			}
		})
	}
}

func TestCandidateAndRelativePathFromRef_ResourceID(t *testing.T) {
	ref := &provider.Reference{
		ResourceId: &provider.ResourceId{OpaqueId: "share123:dir"},
		Path:       "file.txt",
	}

	gotKey, gotRel := candidateAndRelativePathFromRef(ref)
	if gotKey != "share123" || gotRel != "dir/file.txt" {
		t.Fatalf("candidateAndRelativePathFromRef(%+v) = (%q, %q), want (%q, %q)", ref, gotKey, gotRel, "share123", "dir/file.txt")
	}
}

func TestExposedPathFromReference_PathOnly(t *testing.T) {
	ref := &provider.Reference{Path: "/share123/sub/file.txt"}
	got := exposedPathFromReference(ref)
	if got != "/share123/sub/file.txt" {
		t.Errorf("got %q, want /share123/sub/file.txt", got)
	}
}

func TestExposedPathFromReference_ResourceIdWithColon(t *testing.T) {
	ref := &provider.Reference{
		ResourceId: &provider.ResourceId{StorageId: "tkn:sub/path"},
		Path:       "file.txt",
	}
	got := exposedPathFromReference(ref)
	if got != "/tkn/sub/path/file.txt" {
		t.Errorf("got %q, want /tkn/sub/path/file.txt", got)
	}
}

func TestExposedPathFromReference_ResourceIdNoColon(t *testing.T) {
	ref := &provider.Reference{
		ResourceId: &provider.ResourceId{StorageId: "tkn"},
		Path:       "file.txt",
	}
	got := exposedPathFromReference(ref)
	if got != "/tkn/file.txt" {
		t.Errorf("got %q, want /tkn/file.txt", got)
	}
}

func TestGetPermissionsFromShare_WebDAV(t *testing.T) {
	perms := &provider.ResourcePermissions{InitiateFileDownload: true, Stat: true}
	share := &ocmv1beta1.Share{
		AccessMethods: []*ocmv1beta1.AccessMethod{
			{
				Term: &ocmv1beta1.AccessMethod_WebdavOptions{
					WebdavOptions: &ocmv1beta1.WebDAVAccessMethod{
						Permissions: perms,
					},
				},
			},
		},
	}
	got := getPermissionsFromShare(share)
	if got != perms {
		t.Error("expected exact permission pointer from WebDAV method")
	}
}

func TestGetPermissionsFromShare_WebAppEditor(t *testing.T) {
	share := &ocmv1beta1.Share{
		AccessMethods: []*ocmv1beta1.AccessMethod{
			{
				Term: &ocmv1beta1.AccessMethod_WebappOptions{
					WebappOptions: &ocmv1beta1.WebappAccessMethod{
						Permissions: permissions.NewEditorRole().CS3ResourcePermissions(),
					},
				},
			},
		},
	}
	got := getPermissionsFromShare(share)
	if got == nil {
		t.Fatal("expected non-nil permissions for editor webapp")
	}
	if !got.InitiateFileUpload {
		t.Error("editor role should allow InitiateFileUpload")
	}
}

func TestGetPermissionsFromShare_WebAppViewer(t *testing.T) {
	share := &ocmv1beta1.Share{
		AccessMethods: []*ocmv1beta1.AccessMethod{
			{
				Term: &ocmv1beta1.AccessMethod_WebappOptions{
					WebappOptions: &ocmv1beta1.WebappAccessMethod{
						Permissions: permissions.NewViewerRole().CS3ResourcePermissions(),
					},
				},
			},
		},
	}
	got := getPermissionsFromShare(share)
	if got == nil {
		t.Fatal("expected non-nil permissions for viewer webapp")
	}
	if got.InitiateFileUpload {
		t.Error("viewer role should not allow InitiateFileUpload")
	}
}

func TestGetPermissionsFromShare_Empty(t *testing.T) {
	share := &ocmv1beta1.Share{AccessMethods: nil}
	got := getPermissionsFromShare(share)
	if got != nil {
		t.Errorf("expected nil permissions for empty methods, got %v", got)
	}
}

func TestScopedSharePermissionSet(t *testing.T) {
	viewer := permissions.NewViewerRole().CS3ResourcePermissions()
	editor := permissions.NewEditorRole().CS3ResourcePermissions()
	share := &ocmv1beta1.Share{
		Id:         &ocmv1beta1.ShareId{OpaqueId: "share-1"},
		ResourceId: &provider.ResourceId{StorageId: "stor", OpaqueId: "res"},
		Creator:    &userpb.UserId{OpaqueId: "creator"},
		AccessMethods: []*ocmv1beta1.AccessMethod{
			ocmshare.NewWebappAccessMethod(editor, nil),
			ocmshare.NewWebDavAccessMethod(viewer, nil, nil),
		},
	}
	for _, tc := range []struct {
		name string
		kind ocmshare.MethodKind
		want *provider.ResourcePermissions
	}{
		{"dav", ocmshare.WebDAV, viewer},
		{"app", ocmshare.Webapp, editor},
	} {
		t.Run(tc.name, func(t *testing.T) {
			role, _, _ := ocmshare.MethodRole(share, tc.kind)
			scopes, err := authscope.AddCodeFlowOCMShareScope(ocmshare.ForMethod(share, tc.kind), role, nil)
			require.NoError(t, err)
			scoped := shareFromContextScopes(appctx.ContextSetScopes(t.Context(), scopes), "share-1")
			require.NotNil(t, scoped)
			info := &provider.ResourceInfo{Path: "/notes"}
			fixResourceInfo(info, &provider.ResourceInfo{Path: "/"}, scoped, getPermissionsFromShare(scoped))
			require.True(t, proto.Equal(info.GetPermissionSet(), tc.want))
		})
	}
}

func TestFixResourceInfo(t *testing.T) {
	perms := &provider.ResourcePermissions{Stat: true}
	share := &ocmv1beta1.Share{Id: &ocmv1beta1.ShareId{OpaqueId: "share-x"}}
	info := &provider.ResourceInfo{Path: "/home/user/docs/file.txt"}
	shareInfo := &provider.ResourceInfo{Path: "/home/user/docs"}

	fixResourceInfo(info, shareInfo, share, perms)

	want := "/share-x/file.txt"
	if info.Path != want {
		t.Errorf("path: got %q, want %q", info.Path, want)
	}
	if info.PermissionSet != perms {
		t.Error("permission set not applied")
	}
}

func TestFixResourceInfo_RootLevel(t *testing.T) {
	perms := &provider.ResourcePermissions{Stat: true}
	share := &ocmv1beta1.Share{Id: &ocmv1beta1.ShareId{OpaqueId: "share-y"}}
	info := &provider.ResourceInfo{Path: "/data/shared"}
	shareInfo := &provider.ResourceInfo{Path: "/data/shared"}

	fixResourceInfo(info, shareInfo, share, perms)

	if info.Path != "/share-y" {
		t.Errorf("path: got %q, want /share-y", info.Path)
	}
}

func TestGetUploadProtocol(t *testing.T) {
	protocols := []*gateway.FileUploadProtocol{
		{Protocol: "tus", UploadEndpoint: "https://host/tus", Token: "tus-tok"},
		{Protocol: "simple", UploadEndpoint: "https://host/simple", Token: "simple-tok"},
	}

	ep, tok, ok := getUploadProtocol(protocols, "simple")
	if !ok {
		t.Fatal("expected to find simple protocol")
	}
	if ep != "https://host/simple" || tok != "simple-tok" {
		t.Errorf("got ep=%q tok=%q", ep, tok)
	}

	_, _, ok = getUploadProtocol(protocols, "nonexistent")
	if ok {
		t.Error("should not find nonexistent protocol")
	}
}

func TestGetDownloadProtocol(t *testing.T) {
	protocols := []*gateway.FileDownloadProtocol{
		{Protocol: "spaces", DownloadEndpoint: "https://host/spaces", Token: "sp-tok"},
		{Protocol: "simple", DownloadEndpoint: "https://host/simple", Token: "si-tok"},
	}

	ep, tok, ok := getDownloadProtocol(protocols, []string{"simple", "spaces"})
	if !ok {
		t.Fatal("expected to find a matching protocol")
	}
	// spaces comes first in the protocol list, so it should match first
	if ep != "https://host/spaces" || tok != "sp-tok" {
		t.Errorf("got ep=%q tok=%q", ep, tok)
	}

	_, _, ok = getDownloadProtocol(protocols, []string{"nonexistent"})
	if ok {
		t.Error("should not find nonexistent protocol")
	}
}

func TestShareIDFromContextScopes(t *testing.T) {
	share := &ocmv1beta1.Share{Id: &ocmv1beta1.ShareId{OpaqueId: "share-from-scope"}}
	scopes, err := authscope.AddCodeFlowOCMShareScope(share, authpb.Role_ROLE_VIEWER, nil)
	if err != nil {
		t.Fatalf("AddCodeFlowOCMShareScope returned error: %v", err)
	}

	ctx := appctx.ContextSetScopes(context.Background(), scopes)
	got := shareIDFromContextScopes(ctx)
	if got != "share-from-scope" {
		t.Fatalf("shareIDFromContextScopes() = %q, want %q", got, "share-from-scope")
	}
}

func TestShareIDFromContextScopesRequiresSingleOCMShare(t *testing.T) {
	shareA := &ocmv1beta1.Share{Id: &ocmv1beta1.ShareId{OpaqueId: "share-a"}}
	shareB := &ocmv1beta1.Share{Id: &ocmv1beta1.ShareId{OpaqueId: "share-b"}}

	scopes, err := authscope.AddCodeFlowOCMShareScope(shareA, authpb.Role_ROLE_VIEWER, nil)
	if err != nil {
		t.Fatalf("AddCodeFlowOCMShareScope(shareA) returned error: %v", err)
	}
	scopes, err = authscope.AddCodeFlowOCMShareScope(shareB, authpb.Role_ROLE_VIEWER, scopes)
	if err != nil {
		t.Fatalf("AddCodeFlowOCMShareScope(shareB) returned error: %v", err)
	}

	ctx := appctx.ContextSetScopes(context.Background(), scopes)
	if got := shareIDFromContextScopes(ctx); got != "" {
		t.Fatalf("shareIDFromContextScopes() = %q, want empty string", got)
	}
}

func TestShareFromContextScopesMatchesShareID(t *testing.T) {
	share := &ocmv1beta1.Share{
		Id:         &ocmv1beta1.ShareId{OpaqueId: "share-1"},
		Token:      "legacy-token",
		ResourceId: &provider.ResourceId{StorageId: "stor", OpaqueId: "res"},
		Creator:    &userpb.UserId{},
		AccessMethods: []*ocmv1beta1.AccessMethod{
			{
				Term: &ocmv1beta1.AccessMethod_WebdavOptions{
					WebdavOptions: &ocmv1beta1.WebDAVAccessMethod{
						Permissions: &provider.ResourcePermissions{Stat: true},
					},
				},
			},
		},
	}

	scopes, err := authscope.AddOCMShareScope(share, authpb.Role_ROLE_VIEWER, nil)
	if err != nil {
		t.Fatalf("AddOCMShareScope returned error: %v", err)
	}

	ctx := appctx.ContextSetScopes(context.Background(), scopes)
	got := shareFromContextScopes(ctx, "share-1")
	if got == nil {
		t.Fatal("shareFromContextScopes() returned nil")
	}
	if got.GetToken() != "legacy-token" || got.GetCreator() == nil || len(got.GetAccessMethods()) != 1 {
		t.Fatalf("shareFromContextScopes() returned incomplete share: %+v", got)
	}
}

func TestShareFromContextScopesMatchesLegacyToken(t *testing.T) {
	share := &ocmv1beta1.Share{
		Id:         &ocmv1beta1.ShareId{OpaqueId: "share-2"},
		Token:      "legacy-token",
		ResourceId: &provider.ResourceId{StorageId: "stor", OpaqueId: "res"},
		Creator:    &userpb.UserId{},
		AccessMethods: []*ocmv1beta1.AccessMethod{
			{
				Term: &ocmv1beta1.AccessMethod_WebdavOptions{
					WebdavOptions: &ocmv1beta1.WebDAVAccessMethod{
						Permissions: &provider.ResourcePermissions{Stat: true},
					},
				},
			},
		},
	}

	scopes, err := authscope.AddOCMShareScope(share, authpb.Role_ROLE_VIEWER, nil)
	if err != nil {
		t.Fatalf("AddOCMShareScope returned error: %v", err)
	}

	ctx := appctx.ContextSetScopes(context.Background(), scopes)
	got := shareFromContextScopes(ctx, "legacy-token")
	if got == nil || got.GetId().GetOpaqueId() != "share-2" {
		t.Fatalf("shareFromContextScopes() = %+v, want share-2", got)
	}
}

func TestShareFromContextScopesEmptyCandidateIncompleteShare(t *testing.T) {
	share := &ocmv1beta1.Share{
		Id:    &ocmv1beta1.ShareId{OpaqueId: "incomplete-share"},
		Token: "tok",
		// ResourceId intentionally nil -- incomplete scope payload.
		Creator:       &userpb.UserId{},
		AccessMethods: []*ocmv1beta1.AccessMethod{{Term: &ocmv1beta1.AccessMethod_WebdavOptions{WebdavOptions: &ocmv1beta1.WebDAVAccessMethod{Permissions: &provider.ResourcePermissions{Stat: true}}}}},
	}

	scopes, err := authscope.AddCodeFlowOCMShareScope(share, authpb.Role_ROLE_VIEWER, nil)
	if err != nil {
		t.Fatalf("AddCodeFlowOCMShareScope returned error: %v", err)
	}

	ctx := appctx.ContextSetScopes(context.Background(), scopes)
	if got := shareFromContextScopes(ctx, ""); got != nil {
		t.Fatalf("shareFromContextScopes(\"\") = %+v, want nil for incomplete share", got)
	}
}

func TestShareFromContextScopesEmptyCandidateOneCompleteShare(t *testing.T) {
	share := &ocmv1beta1.Share{
		Id:         &ocmv1beta1.ShareId{OpaqueId: "solo-share"},
		Token:      "tok",
		ResourceId: &provider.ResourceId{StorageId: "stor", OpaqueId: "res"},
		Creator:    &userpb.UserId{},
		AccessMethods: []*ocmv1beta1.AccessMethod{{Term: &ocmv1beta1.AccessMethod_WebdavOptions{
			WebdavOptions: &ocmv1beta1.WebDAVAccessMethod{Permissions: &provider.ResourcePermissions{Stat: true}},
		}}},
	}

	scopes, err := authscope.AddCodeFlowOCMShareScope(share, authpb.Role_ROLE_VIEWER, nil)
	if err != nil {
		t.Fatalf("AddCodeFlowOCMShareScope returned error: %v", err)
	}

	ctx := appctx.ContextSetScopes(context.Background(), scopes)
	got := shareFromContextScopes(ctx, "")
	if got == nil {
		t.Fatal("shareFromContextScopes(\"\") returned nil, want the single complete share")
	}
	if got.GetId().GetOpaqueId() != "solo-share" {
		t.Fatalf("shareFromContextScopes(\"\") returned %q, want solo-share", got.GetId().GetOpaqueId())
	}
}

func TestShareFromContextScopesEmptyCandidateTwoCompleteShares(t *testing.T) {
	shareA := &ocmv1beta1.Share{
		Id:         &ocmv1beta1.ShareId{OpaqueId: "share-a"},
		Token:      "tok-a",
		ResourceId: &provider.ResourceId{StorageId: "stor", OpaqueId: "res-a"},
		Creator:    &userpb.UserId{},
		AccessMethods: []*ocmv1beta1.AccessMethod{{Term: &ocmv1beta1.AccessMethod_WebdavOptions{
			WebdavOptions: &ocmv1beta1.WebDAVAccessMethod{Permissions: &provider.ResourcePermissions{Stat: true}},
		}}},
	}
	shareB := &ocmv1beta1.Share{
		Id:         &ocmv1beta1.ShareId{OpaqueId: "share-b"},
		Token:      "tok-b",
		ResourceId: &provider.ResourceId{StorageId: "stor", OpaqueId: "res-b"},
		Creator:    &userpb.UserId{},
		AccessMethods: []*ocmv1beta1.AccessMethod{{Term: &ocmv1beta1.AccessMethod_WebdavOptions{
			WebdavOptions: &ocmv1beta1.WebDAVAccessMethod{Permissions: &provider.ResourcePermissions{Stat: true}},
		}}},
	}

	scopes, err := authscope.AddCodeFlowOCMShareScope(shareA, authpb.Role_ROLE_VIEWER, nil)
	if err != nil {
		t.Fatalf("AddCodeFlowOCMShareScope(shareA) returned error: %v", err)
	}
	scopes, err = authscope.AddCodeFlowOCMShareScope(shareB, authpb.Role_ROLE_VIEWER, scopes)
	if err != nil {
		t.Fatalf("AddCodeFlowOCMShareScope(shareB) returned error: %v", err)
	}

	ctx := appctx.ContextSetScopes(context.Background(), scopes)
	if got := shareFromContextScopes(ctx, ""); got != nil {
		t.Fatalf("shareFromContextScopes(\"\") = %+v, want nil for ambiguous multi-share", got)
	}
}

func TestShareAndRelativePathFromRefRootMountedCodeFlow(t *testing.T) {
	share := &ocmv1beta1.Share{
		Id:         &ocmv1beta1.ShareId{OpaqueId: "root-share"},
		Token:      "tok",
		ResourceId: &provider.ResourceId{StorageId: "stor", OpaqueId: "res"},
		Creator:    &userpb.UserId{},
		AccessMethods: []*ocmv1beta1.AccessMethod{{Term: &ocmv1beta1.AccessMethod_WebdavOptions{
			WebdavOptions: &ocmv1beta1.WebDAVAccessMethod{Permissions: &provider.ResourcePermissions{Stat: true}},
		}}},
	}

	scopes, err := authscope.AddCodeFlowOCMShareScope(share, authpb.Role_ROLE_VIEWER, nil)
	if err != nil {
		t.Fatalf("AddCodeFlowOCMShareScope returned error: %v", err)
	}

	ctx := appctx.ContextSetScopes(context.Background(), scopes)
	d := &driver{}
	got, rel, err := d.shareAndRelativePathFromRef(ctx, &provider.Reference{Path: "/ocm"})
	if err != nil {
		t.Fatalf("shareAndRelativePathFromRef returned error: %v", err)
	}
	if got == nil || got.GetId().GetOpaqueId() != "root-share" {
		t.Fatalf("shareAndRelativePathFromRef returned share %+v, want root-share", got)
	}
	if rel != "./" {
		t.Fatalf("shareAndRelativePathFromRef returned rel %q, want \"./\"", rel)
	}
}

func TestResolveOCMSharePath(t *testing.T) {
	const file = "/home/einstein/report.txt"
	const dir = "/home/einstein/project"

	tests := []struct {
		name        string
		resource    string
		isContainer bool
		rel         string
		wantPath    string
		wantOK      bool
	}{
		// Single-file share: the share root resolves to the file. This is the
		// receiver's expected path and must not regress.
		{"file root empty", file, false, "", file, true},
		{"file root dot", file, false, ".", file, true},
		{"file root slash", file, false, "/", file, true},
		{"file root dot slash", file, false, "./", file, true},
		// Single-file share: receivers append the file name; it must
		// resolve to the file, not to "<file>/<file>".
		{"file by name", file, false, "./report.txt", file, true},
		{"file by name abs", file, false, "/report.txt", file, true},
		// Single-file share: any single segment resolves to the one file, so a
		// receiver name that differs from the storage path base is tolerated.
		{"file by other single segment", file, false, "./whatever", file, true},
		// Single-file share: a nested path is malformed for a file.
		{"file nested rejected", file, false, "./a/b.txt", "", false},
		// Folder share: children nest under the container.
		{"dir root", dir, true, "", dir, true},
		{"dir child", dir, true, "./notes.txt", dir + "/notes.txt", true},
		{"dir nested child", dir, true, "./sub/notes.txt", dir + "/sub/notes.txt", true},
	}

	for _, tc := range tests {
		got, ok := resolveOCMSharePath(tc.resource, tc.isContainer, tc.rel)
		if ok != tc.wantOK {
			t.Errorf("%s: ok = %v, want %v (path=%q)", tc.name, ok, tc.wantOK, got)
			continue
		}
		if ok && got != tc.wantPath {
			t.Errorf("%s: path = %q, want %q", tc.name, got, tc.wantPath)
		}
	}
}
