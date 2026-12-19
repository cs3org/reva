// Copyright 2018-2026 CERN
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://www.apache.org/licenses/LICENSE-2.0
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package sql

import (
	"context"
	dbsql "database/sql"
	"path/filepath"
	"testing"
	"time"

	userpb "github.com/cs3org/go-cs3apis/cs3/identity/user/v1beta1"
	"github.com/cs3org/reva/v3/pkg/errtypes"
	"github.com/cs3org/reva/v3/pkg/ocm/invite"
	"github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"gorm.io/gorm"
)

func TestLocalContactAliasesAfterUpgrade(t *testing.T) {
	ctx := t.Context()
	local := newInitiatorID()
	mixed, lower := "Peer.example:8443", "peer.example:8443"
	for _, tc := range []struct {
		name          string
		first, second string
	}{
		{"mixed first", mixed, lower}, {"lower first", lower, mixed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "legacy.db")
			db, err := dbsql.Open("sqlite3", path)
			require.NoError(t, err)
			defer db.Close()
			_, err = db.Exec(`CREATE TABLE ocm_remote_users (id integer PRIMARY KEY AUTOINCREMENT,
				created_at datetime, updated_at datetime, deleted_at datetime, initiator text,
				opaque_user_id text, idp text, email text, display_name text);
				CREATE UNIQUE INDEX i_ocmremoteuser_unique ON ocm_remote_users(initiator, opaque_user_id, idp)`)
			require.NoError(t, err)
			for _, host := range []string{tc.first, tc.second} {
				_, err := db.Exec("INSERT INTO ocm_remote_users(initiator, opaque_user_id, idp, display_name) VALUES (?, ?, ?, ?)", local.OpaqueId, "Bob ", host, host)
				require.NoError(t, err)
			}
			repo, err := New(ctx, map[string]any{"db_engine": "sqlite", "db_name": path})
			require.NoError(t, err)
			m := repo.(*mgr)
			pool, err := m.db.DB()
			require.NoError(t, err)
			defer pool.Close()
			users, err := m.FindRemoteUsers(ctx, local, "")
			require.NoError(t, err)
			require.Len(t, users, 2)
			for _, listed := range users {
				got, err := m.GetRemoteUser(ctx, local, listed.Id)
				require.NoError(t, err)
				require.True(t, proto.Equal(listed, got))
				require.Equal(t, listed.Id.Idp, got.DisplayName)
			}
			third := &userpb.UserId{OpaqueId: "Bob ", Idp: "PEER.example:8443"}
			_, err = m.GetRemoteUser(ctx, local, third)
			require.ErrorAs(t, err, new(errtypes.PermissionDenied))
			require.ErrorAs(t, m.DeleteRemoteUser(ctx, local, third), new(errtypes.PermissionDenied))
			third.Idp = "peer.example:9443"
			require.NoError(t, m.DeleteRemoteUser(ctx, local, third))
			_, err = m.GetRemoteUser(ctx, local, third)
			require.ErrorAs(t, err, new(errtypes.NotFound))
			first := &userpb.UserId{OpaqueId: "Bob ", Idp: tc.first}
			second := &userpb.UserId{OpaqueId: "Bob ", Idp: tc.second}
			_, err = m.GetContactIdentity(ctx, local, first)
			require.ErrorAs(t, err, new(errtypes.PermissionDenied))
			receipt, err := m.DeleteRemoteUserWithReceipt(ctx, local, first)
			require.ErrorAs(t, err, new(errtypes.PermissionDenied))
			require.Nil(t, receipt)
			for range 2 {
				require.NoError(t, m.DeleteRemoteUser(ctx, local, first))
				users, err = m.FindRemoteUsers(ctx, local, "")
				require.NoError(t, err)
				require.Len(t, users, 1)
				require.Equal(t, second.Idp, users[0].Id.Idp)
			}
			require.NoError(t, m.DeleteRemoteUser(ctx, local, second))
			var rows []OcmRemoteUser
			require.NoError(t, m.db.Unscoped().Order("id").Find(&rows).Error)
			require.Len(t, rows, 2)
			require.Equal(t, []string{tc.first, tc.second}, []string{rows[0].Idp, rows[1].Idp})
			require.True(t, rows[0].DeletedAt.Valid && rows[1].DeletedAt.Valid)
		})
	}
}

func TestSignedRemovalRechecksAliases(t *testing.T) {
	ctx := t.Context()
	m := newSQLiteRepository(t).(*mgr)
	local := newInitiatorID()
	remote := newRemoteUser("bob", "peer.example")
	require.NoError(t, m.AddRemoteUser(ctx, local, remote))
	owner, err := m.GetContactIdentity(ctx, local, remote.Id)
	require.NoError(t, err)
	require.True(t, invite.SameLocalUser(local, owner))
	require.NoError(t, m.db.Create(&OcmRemoteUser{Initiator: local.OpaqueId, OpaqueUserID: "bob", Idp: "PEER.example"}).Error)
	receipt, err := m.DeleteRemoteUserWithReceipt(ctx, owner, remote.Id)
	require.ErrorAs(t, err, new(errtypes.PermissionDenied))
	require.Nil(t, receipt)
	users, err := m.FindRemoteUsers(ctx, local, "")
	require.NoError(t, err)
	require.Len(t, users, 2)
}

func TestContactAdmissionHistory(t *testing.T) {
	ctx := t.Context()
	local := newInitiatorID()
	local.TenantId = "owner"
	binding, err := proto.Marshal(local)
	require.NoError(t, err)
	for _, tc := range []struct {
		name    string
		retired []bool
		want    error
	}{
		{"retired first", []bool{true, false}, invite.ErrUserAlreadyAccepted},
		{"active first", []bool{false, true}, invite.ErrUserAlreadyAccepted},
		{"two active", []bool{false, false}, invite.ErrContactIdentityConflict},
		{"two retired", []bool{true, true}, invite.ErrContactIdentityConflict},
		{"one active among retired", []bool{true, true, false}, invite.ErrUserAlreadyAccepted},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := newSQLiteRepository(t).(*mgr)
			for i, retired := range tc.retired {
				row := &OcmRemoteUser{Initiator: local.OpaqueId, OpaqueUserID: "bob", Idp: []string{"Peer.example", "peer.example", "PeEr.example"}[i],
					LocalPrincipal: binding, DisplayName: "original", Email: "original@example.org"}
				require.NoError(t, m.db.Create(row).Error)
				if retired {
					require.NoError(t, m.db.Delete(row).Error)
				}
			}
			var before, after []OcmRemoteUser
			require.NoError(t, m.db.Unscoped().Order("id").Find(&before).Error)
			remote := newRemoteUser("bob", "PEER.example")
			for range 2 {
				require.ErrorIs(t, m.AddRemoteUser(ctx, local, remote), tc.want)
			}
			if tc.want == invite.ErrUserAlreadyAccepted {
				other := proto.CloneOf(local)
				other.TenantId = "other"
				require.ErrorAs(t, m.AddRemoteUser(ctx, other, remote), new(errtypes.PermissionDenied))
			}
			require.NoError(t, m.db.Unscoped().Order("id").Find(&after).Error)
			require.Equal(t, before, after)
		})
	}
}

func TestContactInsertAndRevivalSpelling(t *testing.T) {
	forEachContactDialect(t, func(t *testing.T, repo invite.Repository, _ string) {
		ctx := t.Context()
		m := repo.(*mgr)
		local := newInitiatorID()
		remote := newRemoteUser("Peer ", "Peer.example:8443")
		require.NoError(t, m.AddRemoteUser(ctx, local, remote))
		require.Equal(t, "Peer.example:8443", remote.Id.Idp)
		binding, err := proto.Marshal(local)
		require.NoError(t, err)
		legacy := &OcmRemoteUser{Initiator: local.OpaqueId, OpaqueUserID: "old", Idp: "PeER.example:8443", LocalPrincipal: binding}
		require.NoError(t, m.db.Create(legacy).Error)
		require.NoError(t, m.db.Delete(legacy).Error)
		revive := newRemoteUser("old", "peer.example:8443")
		other := proto.CloneOf(local)
		other.TenantId = "other"
		require.ErrorAs(t, m.AddRemoteUser(ctx, other, revive), new(errtypes.PermissionDenied))
		require.NoError(t, m.AddRemoteUser(ctx, local, revive))
		db, err := gorm.Open(m.db.Dialector)
		require.NoError(t, err)
		pool, err := db.DB()
		require.NoError(t, err)
		defer pool.Close()
		reopened := &mgr{db: db, c: m.c}
		list, err := reopened.FindRemoteUsers(ctx, local, "")
		require.NoError(t, err)
		require.Len(t, list, 2)
		for _, tc := range []struct {
			user   *userpb.User
			stored string
		}{
			{remote, "peer.example:8443"}, {revive, legacy.Idp},
		} {
			got, err := reopened.GetRemoteUser(ctx, local, tc.user.Id)
			require.NoError(t, err)
			require.Equal(t, tc.stored, got.Id.Idp)
			require.Equal(t, tc.user.Id.OpaqueId, got.Id.OpaqueId)
			require.Equal(t, tc.user.Mail, got.Mail)
			require.True(t, proto.Equal(list[0], got) || proto.Equal(list[1], got))
			owner, err := reopened.GetContactIdentity(ctx, local, tc.user.Id)
			require.NoError(t, err)
			require.True(t, invite.SameLocalUser(owner, local))
			require.ErrorIs(t, reopened.AddRemoteUser(ctx, local, tc.user), invite.ErrUserAlreadyAccepted)
			for range 2 {
				require.NoError(t, reopened.DeleteRemoteUser(ctx, local, tc.user.Id))
			}
			_, err = reopened.GetRemoteUser(ctx, local, tc.user.Id)
			require.ErrorAs(t, err, new(errtypes.NotFound))
		}
	})
}

// pauseContactQueries holds each matching read until both transactions have observed the starting state.
func pauseContactQueries(t *testing.T, ctx context.Context, db *gorm.DB, name string, matches func(*gorm.DB) bool) (<-chan struct{}, chan<- struct{}, func()) {
	t.Helper()
	observed, resume := make(chan struct{}, 2), make(chan struct{})
	callbacks := db.Callback().Query()
	require.NoError(t, callbacks.After("gorm:query").Register(name, func(tx *gorm.DB) {
		if tx.Error != nil || !matches(tx) {
			return
		}
		observed <- struct{}{}
		select {
		case <-resume:
		case <-ctx.Done():
		}
	}))
	return observed, resume, func() { _ = callbacks.Remove(name) }
}

func TestCompetingFirstContactInsert(t *testing.T) {
	forEachContactDialect(t, func(t *testing.T, repo invite.Repository, collation string) {
		m := repo.(*mgr)
		pool, err := m.db.DB()
		require.NoError(t, err)
		pool.SetMaxOpenConns(2)
		type insertKey struct{}
		ctx, cancel := context.WithTimeout(context.WithValue(t.Context(), insertKey{}, true), 10*time.Second)
		defer cancel()
		observed, resume, remove := pauseContactQueries(t, ctx, m.db, "contact_test:observed_absence", func(tx *gorm.DB) bool {
			return tx.Statement.Context.Value(insertKey{}) != nil && tx.RowsAffected == 0
		})
		defer remove()
		type result struct {
			owner *userpb.UserId
			user  *userpb.User
			err   error
		}
		results := make(chan result, 2)
		for _, host := range []string{"Peer.example:8443", "PEER.example:8443"} {
			owner := newInitiatorID()
			owner.TenantId = host
			user := newRemoteUser("Peer ", host)
			go func() { results <- result{owner, user, m.AddRemoteUser(ctx, owner, user)} }()
		}
		for range 2 {
			select {
			case <-observed:
			case <-ctx.Done():
				close(resume)
				<-results
				<-results
				t.Fatal("both transactions must observe an absent contact")
			}
		}
		connections := pool.Stats().InUse
		close(resume)
		winner, loser := <-results, <-results
		require.Equal(t, 2, connections)
		if winner.err != nil {
			winner, loser = loser, winner
		}
		require.NoError(t, winner.err)
		if collation != "" {
			require.ErrorIs(t, loser.err, invite.ErrContactIdentityConflict)
		} else {
			var busy sqlite3.Error
			require.ErrorAs(t, loser.err, &busy)
			require.Equal(t, sqlite3.ErrBusy, busy.Code)
		}
		users, err := m.FindRemoteUsers(t.Context(), winner.owner, "")
		require.NoError(t, err)
		require.Len(t, users, 1)
		require.Equal(t, "peer.example:8443", users[0].Id.Idp)
		require.Equal(t, "Peer ", users[0].Id.OpaqueId)
		require.Equal(t, winner.user.Mail, users[0].Mail)
		owner, err := m.GetContactIdentity(t.Context(), winner.owner, loser.user.Id)
		require.NoError(t, err)
		require.True(t, invite.SameLocalUser(owner, winner.owner))
		require.ErrorAs(t, m.AddRemoteUser(t.Context(), loser.owner, loser.user), new(errtypes.PermissionDenied))
		require.ErrorIs(t, m.AddRemoteUser(t.Context(), winner.owner, winner.user), invite.ErrUserAlreadyAccepted)
	})
}
