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
	"testing"

	"github.com/ReneKroon/ttlcache/v2"
	authpb "github.com/cs3org/go-cs3apis/cs3/auth/provider/v1beta1"
	gateway "github.com/cs3org/go-cs3apis/cs3/gateway/v1beta1"
	ocm "github.com/cs3org/go-cs3apis/cs3/sharing/ocm/v1beta1"
	provider "github.com/cs3org/go-cs3apis/cs3/storage/provider/v1beta1"
	"github.com/cs3org/reva/v3/pkg/auth/scope"
	"github.com/cs3org/reva/v3/pkg/errtypes"
	"github.com/cs3org/reva/v3/pkg/ocm/share"
	"github.com/cs3org/reva/v3/pkg/permissions"
	"github.com/cs3org/reva/v3/pkg/utils/resourceid"
)

// A file inside the share isn't named by the scope. It needs the same rights as the share itself.
func TestResolveOCMShareChecksRightsOnChild(t *testing.T) {
	previous := scopeExpansionCache
	scopeExpansionCache = ttlcache.NewCache()
	t.Cleanup(func() {
		_ = scopeExpansionCache.Close()
		scopeExpansionCache = previous
	})
	shared := &ocm.Share{Id: &ocm.ShareId{OpaqueId: "share"}, ResourceId: &provider.ResourceId{StorageId: "eos", OpaqueId: "folder"}}
	child := &provider.Reference{ResourceId: &provider.ResourceId{StorageId: "eos", OpaqueId: "child"}}
	// The cache says that child is inside the share.
	if err := scopeExpansionCache.Set(resourceid.OwnCloudResourceIDWrap(shared.ResourceId)+scopeDelimiter+getRefKey(child), nil); err != nil {
		t.Fatal(err)
	}
	fileEditor := share.NewWebDavAccessMethod(permissions.NewFileEditorRole().CS3ResourcePermissions(), nil, nil)
	app := share.NewWebappAccessMethod(permissions.NewEditorRole().CS3ResourcePermissions(), nil)

	for _, tc := range []struct {
		name    string
		method  *ocm.AccessMethod
		req     any
		allowed bool
	}{
		{"upload as file editor", fileEditor, &provider.InitiateFileUploadRequest{Ref: child}, true},
		{"delete as file editor", fileEditor, &provider.DeleteRequest{Ref: child}, false},
		{"open an app without an offer", fileEditor, &gateway.OpenInAppRequest{Ref: child}, false},
		{"delete as app editor", app, &provider.DeleteRequest{Ref: child}, true},
		{"open an offered app", app, &gateway.OpenInAppRequest{Ref: child}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			shared.AccessMethods = []*ocm.AccessMethod{tc.method}
			scopes, err := scope.AddCodeFlowOCMShareScope(shared, authpb.Role_ROLE_EDITOR, nil)
			if err != nil {
				t.Fatal(err)
			}
			err = resolveOCMShare(t.Context(), tc.req, child, scopes["ocmshare:share"], nil, nil, nil)
			if _, denied := err.(errtypes.PermissionDenied); (err == nil) != tc.allowed || denied == tc.allowed {
				t.Errorf("got %v, want allowed %t", err, tc.allowed)
			}
		})
	}
}
