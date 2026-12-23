// Copyright 2018-2026 CERN
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//	http://www.apache.org/licenses/LICENSE-2.0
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

package ocmshareprovider

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	rpc "github.com/cs3org/go-cs3apis/cs3/rpc/v1beta1"
	ocm "github.com/cs3org/go-cs3apis/cs3/sharing/ocm/v1beta1"
	providerpb "github.com/cs3org/go-cs3apis/cs3/storage/provider/v1beta1"
	"github.com/cs3org/reva/v3/pkg/ocm/share"
	"github.com/cs3org/reva/v3/pkg/permissions"
)

func webdavNames(t *testing.T, s *service, ctx context.Context, id *ocm.ShareId) []string {
	t.Helper()
	got, err := s.repo.GetShare(ctx, einstein, byID(id))
	if err != nil {
		t.Fatal(err)
	}
	return wirePermissions(got)
}

func TestOutgoingEverySetIsStoredAsAskedOrRefused(t *testing.T) {
	forEachRepo(t, func(t *testing.T, s *service, sent *recordingNotifier, ctx context.Context) {
		for _, typ := range []ocm.SharedResourceType{ocm.SharedResourceType_SHARE_RESOURCE_TYPE_FILE, ocm.SharedResourceType_SHARE_RESOURCE_TYPE_CONTAINER} {
			stored := storeOutgoing(t, s, ctx, typ)
			for bits := range 16 {
				read, create, update, remove := bits&1 != 0, bits&2 != 0, bits&4 != 0, bits&8 != 0
				var want []string
				for name, on := range map[string]bool{"read": read, "create": create, "update": update, "delete": remove} {
					if on {
						want = append(want, name)
					}
				}
				before := webdavNames(t, s, ctx, stored.Id)
				res, err := s.UpdateOCMShare(ctx, &ocm.UpdateOCMShareRequest{Ref: byID(stored.Id), Field: []*ocm.UpdateOCMShareRequest_UpdateField{rights(&providerpb.ResourcePermissions{
					Stat: true, GetPath: true, ListContainer: read, InitiateFileDownload: read, CreateContainer: create, InitiateFileUpload: update, Delete: remove,
				})}})
				if err != nil {
					t.Fatal(err)
				}
				after := webdavNames(t, s, ctx, stored.Id)
				// Without read, the right to upload is that of an Uploader, who can create files.
				if create != update && (create || (typ == ocm.SharedResourceType_SHARE_RESOURCE_TYPE_CONTAINER && read)) {
					if res.Status.Code != rpc.Code_CODE_INVALID_ARGUMENT || !slices.Equal(before, after) {
						t.Fatalf("%v %v: %v, stored %v", typ, want, res, after)
					}
					wantNotifications(t, "refused", sent)
					continue
				}
				if update && !read && !create {
					want = append(want, "create")
				}
				if got := expandWrite(after); res.Status.Code != rpc.Code_CODE_OK || !sameNames(got, want) {
					t.Fatalf("%v %v: %v, stored %v", typ, want, res, got)
				}
				got := sent.take()
				if len(after) == 0 || slices.Equal(before, after) {
					continue
				}
				names, _ := json.Marshal(after)
				if len(got) != 1 || !strings.Contains(got[0], fmt.Sprintf(`"permissions":%s`, names)) {
					t.Fatalf("%v %v: sent %v", typ, want, got)
				}
			}
		}
	})
}

func expandWrite(names []string) []string {
	if i := slices.Index(names, "write"); i >= 0 {
		return slices.Replace(slices.Clone(names), i, i+1, "create", "update", "delete")
	}
	return names
}

func sameNames(a, b []string) bool {
	return slices.Equal(slices.Sorted(slices.Values(a)), slices.Sorted(slices.Values(b)))
}

func TestRoleRightsInNotifications(t *testing.T) {
	forEachRepo(t, func(t *testing.T, s *service, sent *recordingNotifier, ctx context.Context) {
		for _, tc := range []struct {
			typ  ocm.SharedResourceType
			role *permissions.Role
			want []string
		}{
			{ocm.SharedResourceType_SHARE_RESOURCE_TYPE_FILE, permissions.NewFileEditorRole(), []string{"read", "update"}},
			{ocm.SharedResourceType_SHARE_RESOURCE_TYPE_CONTAINER, permissions.NewEditorRole(), []string{"read", "write"}},
			{ocm.SharedResourceType_SHARE_RESOURCE_TYPE_CONTAINER, permissions.NewUploaderRole(), []string{"create", "update"}},
			// Shares from before the resource type was stored.
			{ocm.SharedResourceType_SHARE_RESOURCE_TYPE_INVALID, permissions.NewFileEditorRole(), []string{"read", "update"}},
		} {
			stored := storeOutgoing(t, s, ctx, tc.typ)
			res, err := s.UpdateOCMShare(ctx, &ocm.UpdateOCMShareRequest{Ref: byID(stored.Id), Field: []*ocm.UpdateOCMShareRequest_UpdateField{rights(tc.role.CS3ResourcePermissions())}})
			if err != nil || res.Status.Code != rpc.Code_CODE_OK || !slices.Equal(webdavNames(t, s, ctx, stored.Id), tc.want) {
				t.Fatalf("%s: %v %v, stored %v", tc.role.Name, res, err, webdavNames(t, s, ctx, stored.Id))
			}
		}
	})
}

func TestNewShareRights(t *testing.T) {
	fileEditor := share.NewWebDavAccessMethod(permissions.NewFileEditorRole().CS3ResourcePermissions(), nil, nil)
	shareFixture{resource: providerpb.ResourceType_RESOURCE_TYPE_CONTAINER, methods: []*ocm.AccessMethod{fileEditor}, disco: capableDiscovery(), expectInvalid: true}.run(t)

	// Other servers refuse "update" in a new share.
	wire, stored, _, _ := shareFixture{methods: []*ocm.AccessMethod{fileEditor}, disco: capableDiscovery()}.run(t)
	if got := webdavs(wire.Protocols)[0].Permissions; !slices.Equal(got, []string{"read", "write"}) {
		t.Fatalf("sent %v", got)
	}
	if got := wirePermissions(stored); !slices.Equal(got, []string{"read", "update"}) {
		t.Fatalf("stored %v", got)
	}
}
