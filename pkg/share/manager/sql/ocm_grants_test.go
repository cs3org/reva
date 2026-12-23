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

package sql

import (
	"context"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	userpb "github.com/cs3org/go-cs3apis/cs3/identity/user/v1beta1"
	ocm "github.com/cs3org/go-cs3apis/cs3/sharing/ocm/v1beta1"
	provider "github.com/cs3org/go-cs3apis/cs3/storage/provider/v1beta1"
	typesv1beta1 "github.com/cs3org/go-cs3apis/cs3/types/v1beta1"
	"github.com/cs3org/reva/v3/pkg/errtypes"
	"github.com/cs3org/reva/v3/pkg/ocm/share"
	"github.com/cs3org/reva/v3/pkg/permissions"
	model "github.com/cs3org/reva/v3/pkg/share/manager/sql/model"
	"github.com/go-sql-driver/mysql"
	"google.golang.org/protobuf/proto"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const (
	file     = ocm.SharedResourceType_SHARE_RESOURCE_TYPE_FILE
	folder   = ocm.SharedResourceType_SHARE_RESOURCE_TYPE_CONTAINER
	embedded = ocm.SharedResourceType_SHARE_RESOURCE_TYPE_EMBEDDED
)

var grantRecipient = &userpb.User{Id: &userpb.UserId{OpaqueId: "marie", Idp: "local.example"}}

func storeGrant(t *testing.T, m *mgr, host, remoteID string, typ ocm.SharedResourceType, change func(*ocm.ReceivedShare)) *ocm.ShareId {
	t.Helper()
	now := &typesv1beta1.Timestamp{Seconds: uint64(time.Now().Unix())}
	rs := &ocm.ReceivedShare{
		Name:               "doc",
		RemoteShareId:      remoteID,
		Grantee:            &provider.Grantee{Type: provider.GranteeType_GRANTEE_TYPE_USER, Id: &provider.Grantee_UserId{UserId: grantRecipient.Id}},
		Owner:              &userpb.UserId{OpaqueId: "service", Idp: "owner.example"},
		Creator:            &userpb.UserId{OpaqueId: "alice", Idp: host},
		Ctime:              now,
		Mtime:              now,
		RecipientType:      ocm.RecipientType_RECIPIENT_TYPE_USER,
		SharedResourceType: typ,
		State:              ocm.ShareState_SHARE_STATE_ACCEPTED,
		Protocols: []*ocm.Protocol{share.NewWebDAVProtocol("https://peer.example/dav", "secret",
			&ocm.SharePermissions{Permissions: permissions.NewViewerRole().CS3ResourcePermissions()}, nil, nil)},
	}
	if change != nil {
		change(rs)
	}
	stored, err := m.StoreReceivedShare(context.Background(), rs)
	if err != nil {
		t.Fatal(err)
	}
	return stored.Id
}

func expiresIn(d time.Duration) func(*ocm.ReceivedShare) {
	return func(rs *ocm.ReceivedShare) {
		rs.Expiration = &typesv1beta1.Timestamp{Seconds: uint64(time.Now().Add(d).Unix())}
	}
}

func assertRows(t *testing.T, m *mgr, id *ocm.ShareId, want int64) {
	t.Helper()
	var shares, protocols int64
	if err := m.db.Unscoped().Model(&model.OcmReceivedShare{}).Where("id = ?", id.OpaqueId).Count(&shares).Error; err != nil {
		t.Fatal(err)
	}
	if err := m.db.Unscoped().Model(&model.OcmReceivedShareProtocol{}).Where("ocm_received_share_id = ?", id.OpaqueId).Count(&protocols).Error; err != nil {
		t.Fatal(err)
	}
	if shares != want || protocols != want {
		t.Fatalf("share %s: %d shares and %d protocols, want %d", id.OpaqueId, shares, protocols, want)
	}
}

// foldRemoteID makes SQLite find a remote share ID like MySQL does.
func foldRemoteID(tx *gorm.DB) {
	where, ok := tx.Statement.Clauses["WHERE"].Expression.(clause.Where)
	if !ok {
		return
	}
	for i, e := range where.Exprs {
		if expr, ok := e.(clause.Expr); ok && expr.SQL == "remote_share_id = ?" {
			where.Exprs[i] = clause.Expr{SQL: "rtrim(remote_share_id) = rtrim(?) COLLATE NOCASE", Vars: expr.Vars}
		}
	}
}

func TestWithdrawReceivedGrant(t *testing.T) {
	ctx := context.Background()
	m := openRepos(t)().(*mgr)
	// MySQL ignores case and trailing spaces. SQLite only does so if told to.
	if m.db.Name() == "sqlite" {
		if err := m.db.Callback().Query().Before("gorm:query").Register("test:fold", foldRemoteID); err != nil {
			t.Fatal(err)
		}
	}

	const host = "peer.example:8443"
	gone := []*ocm.ShareId{
		storeGrant(t, m, host, "ExactID", file, nil),
		storeGrant(t, m, "PEER.example:8443", "ExactID", folder, expiresIn(time.Hour)),
		storeGrant(t, m, host, "ExactID", file, func(rs *ocm.ReceivedShare) { rs.State = ocm.ShareState_SHARE_STATE_TRANSFERRING }),
	}
	kept := []*ocm.ShareId{
		storeGrant(t, m, host, "ExactID", file, expiresIn(-time.Hour)),
		storeGrant(t, m, "peer.example:8444", "ExactID", file, nil),
		storeGrant(t, m, host, "exactid", file, nil),
		storeGrant(t, m, host, "ExactID ", file, nil),
		storeGrant(t, m, host, "ExactID", embedded, nil),
	}
	grant := share.Grant{Origin: "Peer.example:8443", RemoteShareID: "ExactID", ResourceType: file, RecipientType: ocm.RecipientType_RECIPIENT_TYPE_USER}

	for name, change := range map[string]func(*share.Grant){
		"group":    func(g *share.Grant) { g.RecipientType = ocm.RecipientType_RECIPIENT_TYPE_GROUP },
		"owner":    func(g *share.Grant) { g.Origin = "owner.example" },
		"other id": func(g *share.Grant) { g.RemoteShareID = "other" },
	} {
		g := grant
		change(&g)
		if changed, err := m.WithdrawReceivedGrant(ctx, &g); err != nil || changed {
			t.Fatalf("%s: changed %v, %v", name, changed, err)
		}
	}
	if _, err := m.WithdrawReceivedGrant(ctx, &share.Grant{Origin: "https://peer.example", RemoteShareID: "ExactID"}); !errors.Is(err, share.ErrInvalidGrant) {
		t.Fatalf("invalid host: %v", err)
	}
	for i := range 2 {
		if changed, err := m.WithdrawReceivedGrant(ctx, &grant); err != nil || changed != (i == 0) {
			t.Fatalf("withdrawal %d: changed %v, %v", i, changed, err)
		}
	}
	for _, id := range gone {
		assertRows(t, m, id, 0)
	}
	for _, id := range kept {
		assertRows(t, m, id, 1)
	}

	grant.ResourceType = embedded
	if changed, err := m.WithdrawReceivedGrant(ctx, &grant); err != nil || !changed {
		t.Fatalf("embedded: changed %v, %v", changed, err)
	}
	assertRows(t, m, kept[len(kept)-1], 0)
}

// The first attempt ends like a MySQL deadlock, so it has to be tried again.
func TestFailedWithdrawalCommitsNothing(t *testing.T) {
	m := openRepos(t)().(*mgr)
	id := storeGrant(t, m, "peer.example", "42", file, nil)
	failed := errors.New("delete failed")
	failures := []error{&mysql.MySQLError{Number: 1213}, failed}
	if err := m.db.Callback().Delete().After("gorm:delete").Register("test:fail", func(tx *gorm.DB) {
		if tx.Statement.Table == "ocm_received_shares" {
			_ = tx.AddError(failures[0])
			failures = failures[1:]
		}
	}); err != nil {
		t.Fatal(err)
	}
	if changed, err := m.WithdrawReceivedGrant(context.Background(), &share.Grant{Origin: "peer.example", RemoteShareID: "42", ResourceType: file}); !errors.Is(err, failed) || changed {
		t.Fatalf("changed %v, %v", changed, err)
	}
	assertRows(t, m, id, 1)
}

func TestParallelWithdrawalsReportOnce(t *testing.T) {
	open := openRepos(t)
	managers := []*mgr{open().(*mgr), open().(*mgr), open().(*mgr)}
	for round := range 10 {
		storeGrant(t, managers[0], "peer.example", "42", file, nil)
		var wg sync.WaitGroup
		var reported atomic.Int32
		for _, m := range managers {
			wg.Go(func() {
				changed, err := m.WithdrawReceivedGrant(context.Background(), &share.Grant{Origin: "peer.example", RemoteShareID: "42", ResourceType: file})
				if err != nil {
					t.Error(err)
				}
				if changed {
					reported.Add(1)
				}
			})
		}
		wg.Wait()
		if reported.Load() != 1 {
			t.Fatalf("round %d: reported %d times", round, reported.Load())
		}
	}
}

func webdavRights(names ...string) *ocm.SharePermissions {
	has := func(n string) bool { return slices.Contains(names, n) }
	stat := has("read") || has("create") || has("update") || has("delete")
	return &ocm.SharePermissions{Reshare: has("share"), Permissions: &provider.ResourcePermissions{
		GetPath: stat, Stat: stat, ListContainer: has("read"), InitiateFileDownload: has("read"),
		CreateContainer: has("create"), InitiateFileUpload: has("update"), Delete: has("delete"), DeleteContainer: has("delete"),
	}}
}

func TestActiveWebDAVPermissionEffects(t *testing.T) {
	ctx := context.Background()
	viewer := permissions.NewViewerRole().CS3ResourcePermissions()
	editor := permissions.NewEditorRole().CS3ResourcePermissions()
	manager := permissions.NewManagerRole().CS3ResourcePermissions()
	all := []string{"read", "create", "update", "delete"}
	const legacyManager = model.OcmPermissionRead | model.OcmPermissionWrite | model.OcmPermissionCreate | model.OcmPermissionDelete | model.OcmPermissionShare
	webapp := func(rs *ocm.ReceivedShare) {
		rs.Protocols = append(rs.Protocols, share.NewWebappProtocol("https://peer.example/app", "secret", viewer, nil, nil, "", nil))
	}
	crate := func(rs *ocm.ReceivedShare) {
		rs.Protocols = []*ocm.Protocol{share.NewEmbeddedProtocol("{}")}
	}
	for _, tc := range []struct {
		name    string
		typ     ocm.SharedResourceType
		stored  model.OcmPermissions
		change  func(*ocm.ReceivedShare)
		rights  *ocm.SharePermissions
		want    *ocm.SharePermissions // nil if nothing changes
		app     model.OcmPermissions
		refused bool
	}{
		{name: "viewer again", typ: folder, stored: 1, rights: webdavRights("read")},
		{name: "editor again", typ: folder, stored: 15, rights: webdavRights(all...)},
		{name: "old manager again", typ: folder, stored: legacyManager, rights: webdavRights(append(all, "share")...)},
		{name: "viewer to editor", typ: folder, stored: 1, rights: webdavRights(all...), want: &ocm.SharePermissions{Permissions: editor}},
		{name: "editor to viewer", typ: folder, stored: 15, rights: webdavRights("read"), want: &ocm.SharePermissions{Permissions: viewer}},
		{name: "manager to editor", typ: folder, stored: legacyManager, rights: webdavRights(all...), want: &ocm.SharePermissions{Permissions: editor}},
		{name: "no delete", typ: folder, stored: 15, rights: webdavRights("read", "create", "update"), want: webdavRights("read", "create", "update")},
		{name: "drop box", typ: folder, stored: 1, rights: webdavRights("create", "update"), want: webdavRights("create", "update")},
		{name: "read and share", typ: file, stored: 1, rights: webdavRights("read", "share"), want: webdavRights("read", "share")},
		{name: "save a file", typ: file, stored: 1, rights: webdavRights("read", "update"), want: webdavRights("read", "update")},
		{name: "nothing", typ: file, stored: 15, rights: webdavRights(), want: webdavRights()},
		{name: "update only in a folder", typ: folder, stored: 1, rights: webdavRights("read", "update"), refused: true},
		{name: "create only on a file", typ: file, stored: 1, rights: webdavRights("read", "create"), refused: true},
		{name: "unknown right", typ: file, stored: 1, rights: &ocm.SharePermissions{Permissions: manager}, refused: true},
		{name: "no rights", typ: file, stored: 1, refused: true},
		{name: "with webapp", typ: folder, stored: 1, change: webapp, rights: webdavRights(append(all, "share")...), want: webdavRights(append(all, "share")...),
			app: model.OcmPermissionRead | model.OcmPermissionWrite | model.OcmPermissionShare},
		// A web app has no finer right than write.
		{name: "save a file with webapp", typ: file, stored: 1, change: webapp, rights: webdavRights("read", "update"), want: webdavRights("read", "update"),
			app: model.OcmPermissionRead | model.OcmPermissionWrite},
		{name: "embedded", typ: embedded, change: crate, rights: webdavRights("read"), refused: true},
		{name: "expired", typ: file, stored: 1, change: expiresIn(-time.Hour), rights: webdavRights()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := openRepos(t)().(*mgr)
			id := storeGrant(t, m, "peer.example", "42", tc.typ, func(rs *ocm.ReceivedShare) {
				rs.Mtime = &typesv1beta1.Timestamp{Seconds: 1}
				if tc.change != nil {
					tc.change(rs)
				}
			})
			if err := m.db.Model(&model.OcmReceivedShareProtocol{}).Where("ocm_received_share_id = ? AND type = ?", id.OpaqueId, model.WebDAVProtocol).
				Update("permissions", tc.stored).Error; err != nil {
				t.Fatal(err)
			}
			read := func() *ocm.ReceivedShare {
				t.Helper()
				got, err := m.GetReceivedShare(ctx, grantRecipient, shareRef(id))
				if err != nil {
					t.Fatal(err)
				}
				return got
			}
			want := read()
			grant := &share.Grant{Origin: "peer.example", RemoteShareID: "42", ResourceType: tc.typ}
			changed, err := m.ChangeReceivedWebDAVPermissions(ctx, grant, tc.rights)
			var unsupported errtypes.NotSupported
			if changed != (tc.want != nil) || errors.As(err, &unsupported) != tc.refused || (err != nil && !tc.refused) {
				t.Fatalf("changed %v, %v", changed, err)
			}
			got := read()
			if tc.want != nil {
				if got.Mtime.Seconds == 1 {
					t.Fatal("mtime not updated")
				}
				want.Mtime = got.Mtime
				want.Protocols[0].GetWebdavOptions().Permissions = tc.want
				if len(want.Protocols) == 2 {
					want.Protocols[1].GetWebappOptions().SharePermissions = webappPermissionsFromModel(tc.app)
				}
			}
			if !proto.Equal(got, want) {
				t.Fatalf("share %v, want %v", got, want)
			}
			if tc.refused {
				return
			}
			if changed, err := m.ChangeReceivedWebDAVPermissions(ctx, grant, tc.rights); err != nil || changed {
				t.Fatalf("repeated: changed %v, %v", changed, err)
			}
		})
	}
}

func TestOutgoingRoleMasksStayIdentical(t *testing.T) {
	const old = model.OcmPermissionRead | model.OcmPermissionWrite | model.OcmPermissionCreate | model.OcmPermissionDelete
	for _, tc := range []struct {
		role *permissions.Role
		mask model.OcmPermissions
		back *permissions.Role
	}{
		{permissions.NewViewerRole(), model.OcmPermissionRead, permissions.NewViewerRole()},
		{permissions.NewEditorRole(), old, permissions.NewEditorRole()},
		{permissions.NewManagerRole(), old, permissions.NewEditorRole()},
		{permissions.NewUploaderRole(), model.OcmPermissionCreate, permissions.NewUploaderRole()},
		{permissions.NewFileEditorRole(), model.OcmPermissionFileEditor, permissions.NewFileEditorRole()},
		{permissions.NewDeniedRole(), 0, permissions.NewDeniedRole()},
	} {
		got := outgoingWebDAVMask(tc.role.CS3ResourcePermissions())
		if got != tc.mask {
			t.Errorf("%s is stored as %d, want %d", tc.role.Name, got, tc.mask)
		}
		method := convertToCS3AccessMethod(&model.OcmShareProtocol{Type: model.WebDAVProtocol, Permissions: got})
		if p := method.GetWebdavOptions().GetPermissions(); !proto.Equal(p, tc.back.CS3ResourcePermissions()) {
			t.Errorf("%s comes back as %v", tc.role.Name, p)
		}
	}
}
