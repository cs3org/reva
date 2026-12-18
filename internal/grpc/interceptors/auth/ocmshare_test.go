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

package auth

import (
	"slices"
	"testing"

	"github.com/ReneKroon/ttlcache/v2"
	appprovider "github.com/cs3org/go-cs3apis/cs3/app/provider/v1beta1"
	authpb "github.com/cs3org/go-cs3apis/cs3/auth/provider/v1beta1"
	gateway "github.com/cs3org/go-cs3apis/cs3/gateway/v1beta1"
	ocm "github.com/cs3org/go-cs3apis/cs3/sharing/ocm/v1beta1"
	provider "github.com/cs3org/go-cs3apis/cs3/storage/provider/v1beta1"
	"github.com/cs3org/reva/v3/pkg/auth/scope"
	"github.com/cs3org/reva/v3/pkg/errtypes"
	"github.com/cs3org/reva/v3/pkg/ocm/share"
	"github.com/cs3org/reva/v3/pkg/permissions"
	"github.com/cs3org/reva/v3/pkg/utils/resourceid"
	"github.com/stretchr/testify/require"
)

func shareWithCachedChild(t *testing.T) (*ocm.Share, *provider.Reference) {
	t.Helper()
	previous := scopeExpansionCache
	scopeExpansionCache = ttlcache.NewCache()
	t.Cleanup(func() {
		_ = scopeExpansionCache.Close()
		scopeExpansionCache = previous
	})

	shared := &ocm.Share{
		Id:         &ocm.ShareId{OpaqueId: "share"},
		ResourceId: &provider.ResourceId{StorageId: "eos", OpaqueId: "resource"},
	}
	child := &provider.Reference{ResourceId: &provider.ResourceId{StorageId: "eos", OpaqueId: "child"}}
	key := resourceid.OwnCloudResourceIDWrap(shared.ResourceId) + scopeDelimiter + getRefKey(child)
	require.NoError(t, scopeExpansionCache.Set(key, nil))
	return shared, child
}

func TestOCMOpenInAppOnChild(t *testing.T) {
	folder, child := shareWithCachedChild(t)
	viewer := permissions.NewViewerRole().CS3ResourcePermissions()
	dav := share.NewWebDavAccessMethod(viewer, nil, nil)
	app := share.NewWebappAccessMethod(viewer, nil)
	app.GetWebappOptions().AppNames = []string{"Collabora"}
	for _, tc := range []struct {
		name    string
		methods []*ocm.AccessMethod
		open    bool
	}{
		{"Webapp", []*ocm.AccessMethod{app}, true},
		{"WebDAV", []*ocm.AccessMethod{dav}, false},
		{"both methods", []*ocm.AccessMethod{dav, app}, true},
		{"no method", nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			folder.AccessMethods = tc.methods
			scopes, err := scope.AddCodeFlowOCMShareScope(folder, authpb.Role_ROLE_VIEWER, nil)
			require.NoError(t, err)
			for _, req := range []any{
				&appprovider.OpenInAppRequest{ResourceInfo: &provider.ResourceInfo{Id: child.ResourceId}},
				&gateway.OpenInAppRequest{Ref: child, App: "Collabora"},
				&provider.StatRequest{Ref: child},
			} {
				direct, err := scope.VerifyScope(t.Context(), scopes, req)
				require.NoError(t, err)
				require.False(t, direct, "child %T needs expansion", req)
				ref, ok := extractRef(req, scopes)
				require.True(t, ok)
				err = resolveOCMShare(t.Context(), req, ref, scopes["ocmshare:share"], nil, nil, nil)
				_, stat := req.(*provider.StatRequest)
				if tc.open || (stat && len(tc.methods) != 0) {
					require.NoError(t, err, "%T", req)
				} else {
					var denied errtypes.PermissionDenied
					require.ErrorAs(t, err, &denied, "%T", req)
				}
			}
		})
	}
}

func TestOCMShareEditorOperations(t *testing.T) {
	shared, child := shareWithCachedChild(t)
	root := &provider.Reference{ResourceId: shared.ResourceId}
	file := permissions.NewFileEditorRole().CS3ResourcePermissions()
	davFile := share.NewWebDavAccessMethod(file, nil, nil)
	davFolder := share.NewWebDavAccessMethod(permissions.NewEditorRole().CS3ResourcePermissions(), nil, nil)
	appFile := share.NewWebappAccessMethod(file, nil)
	app := share.NewWebappAccessMethod(&provider.ResourcePermissions{
		GetPath: true, ListContainer: true, Stat: true, InitiateFileDownload: true, InitiateFileUpload: true,
		CreateContainer: true, Delete: true, Move: true,
	}, nil)
	for _, tc := range []struct {
		name    string
		methods []*ocm.AccessMethod
		allowed bool
	}{
		{"file WebDAV first", []*ocm.AccessMethod{davFile, app}, false},
		{"file Webapp first", []*ocm.AccessMethod{app, davFile}, false},
		{"folder WebDAV first", []*ocm.AccessMethod{davFolder, app}, true},
		{"folder Webapp first", []*ocm.AccessMethod{app, davFolder}, true},
		{"file launch", []*ocm.AccessMethod{appFile}, false},
		{"folder launch", []*ocm.AccessMethod{app}, true},
		{"file WebDAV", []*ocm.AccessMethod{davFile}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			shared.AccessMethods = tc.methods
			scopes, err := scope.AddCodeFlowOCMShareScope(shared, authpb.Role_ROLE_EDITOR, nil)
			require.NoError(t, err)
			for _, ref := range []*provider.Reference{root, child} {
				for _, req := range []any{
					&provider.CreateContainerRequest{Ref: ref},
					&provider.TouchFileRequest{Ref: ref},
					&provider.DeleteRequest{Ref: ref},
					&provider.MoveRequest{Source: ref, Destination: ref},
				} {
					direct, err := scope.VerifyScope(t.Context(), scopes, req)
					require.NoError(t, err)
					require.Equal(t, ref == root && tc.allowed, direct, "direct %T", req)
					if ref == root {
						continue
					}
					nested, ok := extractRef(req, scopes)
					require.True(t, ok)
					err = resolveOCMShare(t.Context(), req, nested, scopes["ocmshare:share"], nil, nil, nil)
					if tc.allowed {
						require.NoError(t, err, "expanded %T", req)
					} else {
						var denied errtypes.PermissionDenied
						require.ErrorAs(t, err, &denied, "expanded %T", req)
					}
				}
			}
		})
	}
}

func TestOCMShareMethodRights(t *testing.T) {
	shared, child := shareWithCachedChild(t)
	root := &provider.Reference{ResourceId: shared.ResourceId}
	davUploader := share.NewWebDavAccessMethod(permissions.NewUploaderRole().CS3ResourcePermissions(), nil, nil)
	editor := permissions.NewEditorRole().CS3ResourcePermissions()
	appEditor := share.NewWebappAccessMethod(editor, nil)
	// What a launch signs: the app method alone, with the rights of the WebDAV method.
	appWriter := share.NewWebappAccessMethod(&provider.ResourcePermissions{
		GetPath: true, ListContainer: true, Stat: true, InitiateFileDownload: true, InitiateFileUpload: true,
	}, nil)
	appViewer := share.NewWebappAccessMethod(permissions.NewViewerRole().CS3ResourcePermissions(), nil)
	for _, tc := range []struct {
		name    string
		role    authpb.Role
		methods []*ocm.AccessMethod
		allowed []string
	}{
		{"Uploader over WebDAV", authpb.Role_ROLE_EDITOR, []*ocm.AccessMethod{davUploader}, []string{"upload"}},
		{"Uploader, WebDAV first", authpb.Role_ROLE_EDITOR, []*ocm.AccessMethod{davUploader, appEditor}, []string{"upload"}},
		{"Uploader, Webapp first", authpb.Role_ROLE_EDITOR, []*ocm.AccessMethod{appEditor, davUploader}, []string{"upload"}},
		{"launch of an app writer with a WebDAV viewer", authpb.Role_ROLE_EDITOR, []*ocm.AccessMethod{appWriter}, []string{"upload"}},
		{"launch of an app viewer with a WebDAV editor", authpb.Role_ROLE_VIEWER, []*ocm.AccessMethod{appViewer}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			shared.AccessMethods = tc.methods
			scopes, err := scope.AddCodeFlowOCMShareScope(shared, tc.role, nil)
			require.NoError(t, err)
			for _, ref := range []*provider.Reference{root, child} {
				for name, req := range map[string]any{
					"mkdir":  &provider.CreateContainerRequest{Ref: ref},
					"touch":  &provider.TouchFileRequest{Ref: ref},
					"delete": &provider.DeleteRequest{Ref: ref},
					"move":   &provider.MoveRequest{Source: ref, Destination: ref},
					"upload": &provider.InitiateFileUploadRequest{Ref: ref},
				} {
					allowed := slices.Contains(tc.allowed, name)
					if ref == root {
						direct, err := scope.VerifyScope(t.Context(), scopes, req)
						require.NoError(t, err)
						require.Equal(t, allowed, direct, "direct %s", name)
						continue
					}
					nested, ok := extractRef(req, scopes)
					// A viewer scope does not expand editor requests at all.
					require.Equal(t, tc.role != authpb.Role_ROLE_VIEWER, ok, "expanded %s", name)
					if !ok {
						continue
					}
					err = resolveOCMShare(t.Context(), req, nested, scopes["ocmshare:share"], nil, nil, nil)
					if allowed {
						require.NoError(t, err, "expanded %s", name)
					} else {
						var denied errtypes.PermissionDenied
						require.ErrorAs(t, err, &denied, "expanded %s", name)
					}
				}
			}
		})
	}
}
