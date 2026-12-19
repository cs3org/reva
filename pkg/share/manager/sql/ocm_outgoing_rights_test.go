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

package sql

import (
	"context"
	"errors"
	"slices"
	"testing"

	userpb "github.com/cs3org/go-cs3apis/cs3/identity/user/v1beta1"
	ocm "github.com/cs3org/go-cs3apis/cs3/sharing/ocm/v1beta1"
	provider "github.com/cs3org/go-cs3apis/cs3/storage/provider/v1beta1"
	"github.com/cs3org/reva/v3/pkg/errtypes"
	"github.com/cs3org/reva/v3/pkg/ocm/share"
	"github.com/cs3org/reva/v3/pkg/permissions"
	model "github.com/cs3org/reva/v3/pkg/share/manager/sql/model"
	"google.golang.org/protobuf/proto"
)

const folder = ocm.SharedResourceType_SHARE_RESOURCE_TYPE_CONTAINER

func wirePermissions(t *testing.T, names ...string) *provider.ResourcePermissions {
	t.Helper()
	parsed, err := share.ParseWebDAVPermissions(names)
	if err != nil {
		t.Fatal(err)
	}
	return parsed.GetPermissions()
}

func storeOutgoingOf(m *mgr, ctx context.Context, owner *userpb.User, kind ocm.SharedResourceType, who string, p *provider.ResourcePermissions) (*ocm.Share, error) {
	sh := getOcmShare([]*ocm.AccessMethod{share.NewWebDavAccessMethod(p, nil, nil)},
		getUserOcmShareGrantee(who), owner.Id, getResourceId(), "token-"+who)
	sh.Grantee.GetUserId().Idp = "remote.example.org"
	id, err := m.GenerateID(ctx)
	if err != nil {
		return nil, err
	}
	sh.Id = id
	return m.StoreShare(ctx, sh, kind)
}

func rightsOf(sh *ocm.Share) *provider.ResourcePermissions {
	return sh.GetAccessMethods()[0].GetWebdavOptions().GetPermissions()
}

func webdavRow(t *testing.T, m *mgr, id *ocm.ShareId) model.OcmPermissions {
	t.Helper()
	var row model.OcmShareProtocol
	if err := m.db.Where("ocm_share_id = ? AND type = ?", id.OpaqueId, model.WebDAVProtocol).First(&row).Error; err != nil {
		t.Fatal(err)
	}
	return row.Permissions
}

func updateWebDAV(p *provider.ResourcePermissions) *ocm.UpdateOCMShareRequest_UpdateField {
	return &ocm.UpdateOCMShareRequest_UpdateField{Field: &ocm.UpdateOCMShareRequest_UpdateField_AccessMethods{
		AccessMethods: share.NewWebDavAccessMethod(p, nil, nil),
	}}
}

func TestOutgoingFolderCreateUpdateIsStoredExactly(t *testing.T) {
	forEachDialect(t, func(t *testing.T, m *mgr) {
		ctx, owner := ownerContext(t, "einstein")
		viewer := permissions.NewViewerRole().CS3ResourcePermissions()
		createUpdate := wirePermissions(t, "read", "create", "update")

		stored, err := storeOutgoingOf(m, ctx, owner, folder, "changed", viewer)
		if err != nil {
			t.Fatal(err)
		}
		ref := idRef(stored.Id)

		change, err := m.UpdateShare(ctx, owner, ref, updateWebDAV(createUpdate))
		if err != nil || !change.WebDAVPermissionsChanged {
			t.Fatalf("update to read, create, update: %v, %v", change, err)
		}
		got, err := m.GetShare(ctx, owner, ref)
		if err != nil || !share.SameWebDAVOperations(rightsOf(got), createUpdate) ||
			rightsOf(got).GetDelete() {
			t.Fatalf("read back %v, %v", rightsOf(got), err)
		}
		if names := share.WebDAVPermissionNames(rightsOf(change.After), false); !slices.Equal(names, []string{"read", "create", "update"}) {
			t.Fatalf("the committed share would be announced as %v", names)
		}

		// Going back leaves no create right behind.
		if _, err := m.UpdateShare(ctx, owner, ref, updateWebDAV(viewer)); err != nil {
			t.Fatal(err)
		}
		got, err = m.GetShare(ctx, owner, ref)
		if err != nil || !proto.Equal(rightsOf(got), viewer) || webdavRow(t, m, stored.Id) != model.OcmPermissionRead {
			t.Fatalf("back to Viewer: %v, mask %d, %v", rightsOf(got), webdavRow(t, m, stored.Id), err)
		}

		created, err := storeOutgoingOf(m, ctx, owner, folder, "created", createUpdate)
		if err != nil {
			t.Fatal(err)
		}
		got, err = m.GetShare(ctx, owner, idRef(created.Id))
		if err != nil || !share.SameWebDAVOperations(rightsOf(got), createUpdate) ||
			rightsOf(got).GetDelete() {
			t.Fatalf("created with read, create, update: %v, %v", rightsOf(got), err)
		}
	})
}

func TestOutgoingFolderRefusesUnpairedCreateAndUpdate(t *testing.T) {
	forEachDialect(t, func(t *testing.T, m *mgr) {
		ctx, owner := ownerContext(t, "einstein")
		viewer := permissions.NewViewerRole().CS3ResourcePermissions()
		// Update alone is a file right: a folder cannot overwrite without creating.
		readUpdate := proto.Clone(viewer).(*provider.ResourcePermissions)
		readUpdate.InitiateFileUpload = true

		stored, err := storeOutgoingOf(m, ctx, owner, folder, "kept", viewer)
		if err != nil {
			t.Fatal(err)
		}
		var bad errtypes.BadRequest
		if _, err := m.UpdateShare(ctx, owner, idRef(stored.Id), updateWebDAV(readUpdate)); !errors.As(err, &bad) {
			t.Fatalf("update: %v", err)
		}
		got, err := m.GetShare(ctx, owner, idRef(stored.Id))
		if err != nil || !proto.Equal(rightsOf(got), viewer) || webdavRow(t, m, stored.Id) != model.OcmPermissionRead {
			t.Fatalf("a refused update changed the row: %v, %v", rightsOf(got), err)
		}
		if _, err := storeOutgoingOf(m, ctx, owner, folder, "refused", readUpdate); !errors.As(err, &bad) {
			t.Fatalf("create: %v", err)
		}
		// The key must carry the IdP the insert used, or the lookup misses for the wrong reason.
		grantee := getUserOcmShareGrantee("refused")
		grantee.GetUserId().Idp = "remote.example.org"
		if _, err := m.GetShare(ctx, owner, &ocm.ShareReference{Spec: &ocm.ShareReference_Key{Key: &ocm.ShareKey{
			Owner: owner.Id, ResourceId: getResourceId(), Grantee: grantee,
		}}}); !errors.Is(err, share.ErrShareNotFound) {
			t.Fatalf("a refused create left a share: %v", err)
		}
	})
}

func TestOutgoingRoleMasksStayIdentical(t *testing.T) {
	forEachDialect(t, func(t *testing.T, m *mgr) {
		ctx, owner := ownerContext(t, "einstein")
		for _, tc := range []struct {
			name string
			kind ocm.SharedResourceType
			perm *provider.ResourcePermissions
			mask model.OcmPermissions
		}{
			{"viewer", folder, permissions.NewViewerRole().CS3ResourcePermissions(), 1},
			{"editor", folder, permissions.NewEditorRole().CS3ResourcePermissions(), 15},
			{"manager", folder, permissions.NewManagerRole().CS3ResourcePermissions(), 15},
			{"uploader", folder, permissions.NewUploaderRole().CS3ResourcePermissions(), 4},
			{"file-viewer", file, permissions.NewViewerRole().CS3ResourcePermissions(), 1},
			{"file-editor", file, permissions.NewFileEditorRole().CS3ResourcePermissions(), model.OcmPermissionFileEditor},
			{"file-full-editor", file, permissions.NewEditorRole().CS3ResourcePermissions(), 15},
		} {
			stored, err := storeOutgoingOf(m, ctx, owner, tc.kind, tc.name, tc.perm)
			if err != nil {
				t.Fatalf("%s: %v", tc.name, err)
			}
			if mask := webdavRow(t, m, stored.Id); mask != tc.mask {
				t.Errorf("%s is stored as %d, want %d", tc.name, mask, tc.mask)
			}
			got, err := m.GetShare(ctx, owner, idRef(stored.Id))
			if err != nil || !share.SameWebDAVOperations(rightsOf(got), tc.perm) || rightsOf(got).GetMove() != tc.perm.GetMove() {
				t.Errorf("%s reads back as %v, %v", tc.name, rightsOf(got), err)
			}
		}

		// Rows written before this change stay what they were: mask 15 is Editor.
		old, err := storeOutgoingOf(m, ctx, owner, folder, "old", permissions.NewViewerRole().CS3ResourcePermissions())
		if err != nil {
			t.Fatal(err)
		}
		if err := m.db.Model(&model.OcmShareProtocol{}).Where("ocm_share_id = ? AND type = ?", old.Id.OpaqueId, model.WebDAVProtocol).
			Update("permissions", 15).Error; err != nil {
			t.Fatal(err)
		}
		got, err := m.GetShare(ctx, owner, idRef(old.Id))
		if err != nil || !proto.Equal(rightsOf(got), permissions.NewEditorRole().CS3ResourcePermissions()) {
			t.Fatalf("an old Editor row reads as %v, %v", rightsOf(got), err)
		}
	})
}

// The sender's exact set must be accepted by our own receiver as announced.
func TestOutgoingExactRightsReachTheReceiver(t *testing.T) {
	forEachDialect(t, func(t *testing.T, m *mgr) {
		ctx, owner := ownerContext(t, "einstein")
		stored, err := storeOutgoingOf(m, ctx, owner, folder, "roundtrip", wirePermissions(t, "read", "create", "update"))
		if err != nil {
			t.Fatal(err)
		}
		sent, err := m.GetShare(ctx, owner, idRef(stored.Id))
		if err != nil {
			t.Fatal(err)
		}
		names := share.WebDAVPermissionNames(rightsOf(sent), false)
		snapshot, err := share.ParseWebDAVPermissionsForResource(folder, names)
		if err != nil {
			t.Fatal(err)
		}

		user := recipient("receiver")
		rs := grantShare(user, "remote.example:443", "roundtrip", folder)
		rs.Grantee.GetUserId().Type = user.Id.Type
		received := mustStore(t, m, rs)
		selector := &share.GrantWithdrawal{Origin: rs.Creator.Idp, RemoteShareID: rs.RemoteShareId, ResourceType: folder, RecipientType: rs.RecipientType}
		if receipt, err := m.ChangeReceivedWebDAVPermissions(context.Background(), selector, snapshot); err != nil || receipt == nil || !receipt.Changed {
			t.Fatalf("receiver refused %v: %v, %v", names, receipt, err)
		}
		// Both ends are compared with what was asked, not with each other: the lossy base agreed with itself.
		asked := wirePermissions(t, "read", "create", "update")
		got, err := m.GetReceivedShare(context.Background(), user, idRef(received.Id))
		if err != nil || !share.SameWebDAVOperations(rightsOf(sent), asked) ||
			!share.SameWebDAVOperations(got.GetProtocols()[0].GetWebdavOptions().GetPermissions().GetPermissions(), asked) {
			t.Fatalf("sender %v, receiver %v, %v", rightsOf(sent), got.GetProtocols()[0].GetWebdavOptions().GetPermissions(), err)
		}
	})
}

func TestOutgoingExactSetsDoNotConferMoveOrShare(t *testing.T) {
	forEachDialect(t, func(t *testing.T, m *mgr) {
		ctx, owner := ownerContext(t, "einstein")
		// The wire word write is create, update and delete. Native Move is not part of it.
		stored, err := storeOutgoingOf(m, ctx, owner, folder, "wire-write", wirePermissions(t, "read", "write"))
		if err != nil {
			t.Fatal(err)
		}
		ref := idRef(stored.Id)
		got, err := m.GetShare(ctx, owner, ref)
		if err != nil || rightsOf(got).GetMove() || !rightsOf(got).GetDelete() || webdavRow(t, m, stored.Id)&model.OcmPermissionExactWebDAV == 0 {
			t.Fatalf("wire write reads back as %v, mask %d, %v", rightsOf(got), webdavRow(t, m, stored.Id), err)
		}

		// The Editor role keeps its Move, and going back to it is the old mask again.
		editor := permissions.NewEditorRole().CS3ResourcePermissions()
		if _, err := m.UpdateShare(ctx, owner, ref, updateWebDAV(editor)); err != nil {
			t.Fatal(err)
		}
		got, err = m.GetShare(ctx, owner, ref)
		if err != nil || !rightsOf(got).GetMove() || webdavRow(t, m, stored.Id) != 15 {
			t.Fatalf("Editor reads back as %v, mask %d, %v", rightsOf(got), webdavRow(t, m, stored.Id), err)
		}

		// An off-role set has no place for the share bit, so it is refused and nothing changes.
		withShare := wirePermissions(t, "read", "create", "update")
		withShare.AddGrant = true
		var bad errtypes.BadRequest
		if _, err := m.UpdateShare(ctx, owner, ref, updateWebDAV(withShare)); !errors.As(err, &bad) || webdavRow(t, m, stored.Id) != 15 {
			t.Fatalf("share bit: %v, mask %d", err, webdavRow(t, m, stored.Id))
		}

		// Manager is the one set that may carry the share right, as it always was (stored 15, the share bit is not kept).
		// A neighbor that only looks like Manager or Uploader is not the role.
		if _, err := m.UpdateShare(ctx, owner, ref, updateWebDAV(permissions.NewManagerRole().CS3ResourcePermissions())); err != nil || webdavRow(t, m, stored.Id) != 15 {
			t.Fatalf("Manager: %v, mask %d", err, webdavRow(t, m, stored.Id))
		}
		editorShare := proto.Clone(editor).(*provider.ResourcePermissions)
		editorShare.AddGrant = true
		uploaderMove := proto.Clone(permissions.NewUploaderRole().CS3ResourcePermissions()).(*provider.ResourcePermissions)
		uploaderMove.Move = true
		for _, lookalike := range []*provider.ResourcePermissions{editorShare, uploaderMove} {
			if _, err := m.UpdateShare(ctx, owner, ref, updateWebDAV(lookalike)); !errors.As(err, &bad) {
				t.Fatalf("%v was accepted: %v", lookalike, err)
			}
		}
		if _, err := m.UpdateShare(ctx, owner, ref, updateWebDAV(permissions.NewUploaderRole().CS3ResourcePermissions())); err != nil || webdavRow(t, m, stored.Id) != model.OcmPermissionCreate {
			t.Fatalf("Uploader: %v, mask %d", err, webdavRow(t, m, stored.Id))
		}

		// A row without a type keeps working as before: no pairing rule applies to it.
		if err := m.db.Model(&model.OcmShare{}).Where("id = ?", stored.Id.OpaqueId).Update("item_type", "").Error; err != nil {
			t.Fatal(err)
		}
		if _, err := m.UpdateShare(ctx, owner, ref, updateWebDAV(permissions.NewFileEditorRole().CS3ResourcePermissions())); err != nil {
			t.Fatalf("untyped row: %v", err)
		}
	})
}

// Every set the shared rule accepts must be stored as asked, and every set it
// refuses must leave the row alone. The SQL store has no rule of its own.
func TestOutgoingEverySetIsStoredAsAskedOrRefused(t *testing.T) {
	forEachDialect(t, func(t *testing.T, m *mgr) {
		ctx, owner := ownerContext(t, "einstein")
		for _, kind := range []ocm.SharedResourceType{folder, ocm.SharedResourceType_SHARE_RESOURCE_TYPE_FILE} {
			viewer := permissions.NewViewerRole().CS3ResourcePermissions()
			stored, err := storeOutgoingOf(m, ctx, owner, kind, "every-"+kind.String(), viewer)
			if err != nil {
				t.Fatal(err)
			}
			for bits := 0; bits < 128; bits++ {
				p := &provider.ResourcePermissions{
					GetPath: true, Stat: true, ListContainer: true,
					InitiateFileDownload: bits&1 != 0, InitiateFileUpload: bits&2 != 0, CreateContainer: bits&4 != 0,
					Delete: bits&8 != 0, DeleteContainer: bits&16 != 0, Move: bits&32 != 0, AddGrant: bits&64 != 0,
				}
				_, err := m.UpdateShare(ctx, owner, idRef(stored.Id), updateWebDAV(p))
				want := share.CheckWebDAVRepresentable(kind, p)
				if (err == nil) != (want == nil) {
					t.Fatalf("%s %v: store says %v, rule says %v", kind, p, err, want)
				}
				if err != nil {
					continue
				}
				got, err := m.GetShare(ctx, owner, idRef(stored.Id))
				if err != nil || !slices.Equal(share.WebDAVPermissionNames(rightsOf(got), false), share.WebDAVPermissionNames(p, false)) ||
					rightsOf(got).GetMove() != p.GetMove() || rightsOf(got).GetDeleteContainer() != p.GetDeleteContainer() {
					t.Fatalf("%s %v reads back as %v, %v", kind, p, rightsOf(got), err)
				}
			}
		}
	})
}
