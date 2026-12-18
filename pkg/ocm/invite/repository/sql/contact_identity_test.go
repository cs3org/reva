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
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	dbsql "database/sql"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"gorm.io/gorm"

	userpb "github.com/cs3org/go-cs3apis/cs3/identity/user/v1beta1"
	invitepb "github.com/cs3org/go-cs3apis/cs3/ocm/invite/v1beta1"
	providerpb "github.com/cs3org/go-cs3apis/cs3/ocm/provider/v1beta1"
	rpc "github.com/cs3org/go-cs3apis/cs3/rpc/v1beta1"
	"github.com/cs3org/reva/v3/internal/grpc/services/ocminvitemanager"
	"github.com/cs3org/reva/v3/internal/http/services/opencloudmesh/ocmd"
	"github.com/cs3org/reva/v3/pkg/appctx"
	"github.com/cs3org/reva/v3/pkg/ocm/invite"
	"github.com/cs3org/reva/v3/pkg/ocm/invite/repository/registry"
	"github.com/google/uuid"
)

func TestProviderlessUnlinkAcrossDialects(t *testing.T) {
	forEachContactDialect(t, func(t *testing.T, repo invite.Repository, _ string) {
		m := repo.(*mgr)
		row := &OcmRemoteUser{Initiator: "legacy-owner", OpaqueUserID: "legacy-peer"}
		if err := m.db.Create(row).Error; err != nil {
			t.Fatal(err)
		}
		receipt, err := m.DeleteRemoteUserWithReceipt(t.Context(), &userpb.UserId{OpaqueId: row.Initiator}, &userpb.UserId{OpaqueId: row.OpaqueUserID})
		if err != nil || receipt == nil || !receipt.Changed {
			t.Fatalf("providerless legacy unlink: %v %v", receipt, err)
		}
	})
}

func TestExactContactOwnerAcrossDialects(t *testing.T) {
	forEachContactDialect(t, func(t *testing.T, repo invite.Repository, collation string) {
		ctx := context.Background()
		local := &userpb.UserId{OpaqueId: "00012", Idp: "directory", TenantId: "tenant-a", Type: userpb.UserType_USER_TYPE_PRIMARY}
		remote := &userpb.UserId{OpaqueId: "Peer ", Idp: "peer.example:8443"}
		if err := repo.AddRemoteUser(ctx, local, &userpb.User{Id: remote}); err != nil {
			t.Fatal(err)
		}
		public := &userpb.UserId{OpaqueId: local.OpaqueId, Idp: "local.example"}
		identityRepo := repo.(invite.ContactIdentityRepository)
		wrongCase := &userpb.UserId{OpaqueId: "peer ", Idp: remote.Idp}
		if got, err := identityRepo.GetContactIdentity(ctx, public, wrongCase); err != nil || got != nil {
			t.Fatalf("case neighbor selected: %v %v", got, err)
		}
		if removed, err := repo.(invite.ExactContactRepository).DeleteRemoteUserWithReceipt(ctx, local, wrongCase); err != nil || removed == nil || removed.Changed {
			t.Fatalf("case neighbor removed: %v %v", removed, err)
		}
		owner, err := identityRepo.GetContactIdentity(ctx, public, remote)
		if err != nil || !invite.SameLocalUser(local, owner) {
			t.Fatalf("stored owner: %v %v", owner, err)
		}
		other := &userpb.UserId{OpaqueId: local.OpaqueId, Idp: local.Idp, TenantId: "tenant-b", Type: local.Type}
		if _, err := repo.(invite.ExactContactRepository).DeleteRemoteUserWithReceipt(ctx, other, remote); err == nil {
			t.Fatal("same-opaque tenant could remove contact")
		}
		if removed, err := repo.(invite.ExactContactRepository).DeleteRemoteUserWithReceipt(ctx, local, remote); err != nil || removed == nil || !removed.Changed {
			t.Fatalf("exact deletion: %v %v", removed, err)
		}
		if err := repo.AddRemoteUser(ctx, local, &userpb.User{Id: remote}); err != nil {
			t.Fatalf("ordinary reconnect: %v", err)
		}
		// A reconnect that spells the provider in another case revives the
		// retired pair instead of reporting success with no active contact.
		if removed, err := repo.(invite.ExactContactRepository).DeleteRemoteUserWithReceipt(ctx, local, remote); err != nil || removed == nil || !removed.Changed {
			t.Fatalf("second exact deletion: %v %v", removed, err)
		}
		variant := &userpb.UserId{OpaqueId: remote.OpaqueId, Idp: "PEER.example:8443"}
		if err := repo.AddRemoteUser(ctx, local, &userpb.User{Id: variant}); err != nil {
			t.Fatalf("case-variant reconnect: %v", err)
		}
		if owner, err := identityRepo.GetContactIdentity(ctx, public, remote); err != nil || !invite.SameLocalUser(local, owner) {
			t.Fatalf("active contact after case-variant reconnect: %v %v", owner, err)
		}
		// Only the case-insensitive fixture gives both opaque IDs the same key.
		err = repo.AddRemoteUser(ctx, local, &userpb.User{Id: wrongCase})
		if collation == "utf8mb4_general_ci" {
			if !errors.Is(err, invite.ErrContactIdentityConflict) {
				t.Fatalf("collated neighbor: %v", err)
			}
		} else {
			if err != nil {
				t.Fatalf("distinct neighbor: %v", err)
			}
			for _, id := range []*userpb.UserId{remote, wrongCase} {
				got, err := repo.GetRemoteUser(ctx, local, id)
				if err != nil || got.GetId().GetOpaqueId() != id.OpaqueId {
					t.Fatalf("read back %q: got %v, %v", id.OpaqueId, got, err)
				}
			}
		}
		row := &OcmRemoteUser{Initiator: local.OpaqueId, OpaqueUserID: "legacy", Idp: remote.Idp}
		if err := repo.(*mgr).db.Create(row).Error; err != nil {
			t.Fatal(err)
		}
		legacy := &userpb.UserId{OpaqueId: row.OpaqueUserID, Idp: row.Idp}
		if owner, err := identityRepo.GetContactIdentity(ctx, public, legacy); !errors.Is(err, invite.ErrContactOwnerUnbound) || owner != nil {
			t.Fatalf("inferred legacy binding: %v %v", owner, err)
		}
		if removed, err := repo.(invite.ExactContactRepository).DeleteRemoteUserWithReceipt(ctx, local, legacy); err != nil || removed == nil || !removed.Changed {
			t.Fatalf("ordinary legacy unlink: %v %v", removed, err)
		}
	})
}

func TestCompetingRevivalKeepsFirstAcknowledgedOwner(t *testing.T) {
	for name, tenants := range map[string][2]string{"distinct owners": {"tenant-a", "tenant-b"}, "same owner": {"tenant-a", "tenant-a"}} {
		t.Run(name, func(t *testing.T) { competingRevival(t, tenants) })
	}
}

func competingRevival(t *testing.T, tenants [2]string) {
	forEachContactDialect(t, func(t *testing.T, repo invite.Repository, _ string) {
		type revivalAttemptKey struct{}
		ctx, cancel := context.WithTimeout(context.WithValue(context.Background(), revivalAttemptKey{}, true), 5*time.Second)
		defer cancel()
		db := repo.(*mgr).db
		remote := &userpb.UserId{OpaqueId: "peer", Idp: "remote.example:8443"}
		forward, origin := contactInviteService(t, repo)
		row := &OcmRemoteUser{Initiator: "local", OpaqueUserID: remote.OpaqueId, Idp: remote.Idp}
		if err := db.Create(row).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Delete(row).Error; err != nil {
			t.Fatal(err)
		}

		observed, resume, remove := pauseContactQueries(t, ctx, db, "contact_test:observed_retired_row", func(tx *gorm.DB) bool {
			return tx.Statement.Context.Value(revivalAttemptKey{}) == true && tx.RowsAffected == 1
		})
		defer remove()

		type attempt struct {
			owner *userpb.UserId
			res   *invitepb.ForwardInviteResponse
			err   error
		}
		req := &invitepb.ForwardInviteRequest{InviteToken: &invitepb.InviteToken{Token: remote.OpaqueId}, OriginSystemProvider: origin}
		results := make(chan attempt, 2)
		for _, tenant := range tenants {
			owner := &userpb.UserId{OpaqueId: row.Initiator, Idp: "directory", Type: userpb.UserType_USER_TYPE_PRIMARY, TenantId: tenant}
			go func() {
				res, err := forward.ForwardInvite(appctx.ContextSetUser(ctx, &userpb.User{Id: owner}), req)
				results <- attempt{owner: owner, res: res, err: err}
			}()
		}
		for range 2 {
			select {
			case <-observed:
			case <-ctx.Done():
				close(resume)
				<-results
				<-results
				t.Fatal("both attempts must observe the same retired row")
			}
		}
		close(resume)
		first, second := <-results, <-results
		if first.err != nil || second.err != nil {
			t.Fatalf("unexpected invite transport errors: %v and %v", first.err, second.err)
		}
		if first.res.GetStatus().GetCode() != rpc.Code_CODE_OK {
			first, second = second, first
		}
		if first.res.GetStatus().GetCode() != rpc.Code_CODE_OK {
			t.Fatalf("neither invite succeeded: %v and %v", first.res, second.res)
		}
		stored, err := repo.(invite.ContactIdentityRepository).GetContactIdentity(context.Background(), first.owner, remote)
		if err != nil || !invite.SameLocalUser(stored, first.owner) {
			t.Fatalf("winning binding replaced: %v %v", stored, err)
		}
		want := rpc.Code_CODE_INTERNAL
		// MySQL reaches the guarded zero-row update. SQLite rejects the
		// second writer's stale read transaction.
		if db.Name() == "mysql" {
			want = rpc.Code_CODE_PERMISSION_DENIED
			if invite.SameLocalUser(second.owner, first.owner) {
				want = rpc.Code_CODE_OK
			}
		}
		if got := second.res.GetStatus().GetCode(); got != want {
			t.Fatalf("second invite for owner %v: got %v, want %v", second.owner, second.res, want)
		}
	})
}

func contactInviteService(t *testing.T, repo invite.Repository) (invitepb.InviteAPIServer, *providerpb.ProviderInfo) {
	t.Helper()
	_, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	key, err := x509.MarshalPKCS8PrivateKey(private)
	if err != nil {
		t.Fatal(err)
	}
	keyPath := filepath.Join(t.TempDir(), "key.pem")
	if err := os.WriteFile(keyPath, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: key}), 0o600); err != nil {
		t.Fatal(err)
	}
	peer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req ocmd.InviteAcceptedRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "invalid test request", http.StatusBadRequest)
			return
		}
		_ = json.NewEncoder(w).Encode(ocmd.RemoteUser{UserID: req.Token})
	}))
	t.Cleanup(peer.Close)
	const driver = "contact-invite-test"
	registry.Register(driver, func(context.Context, map[string]any) (invite.Repository, error) { return repo, nil })
	t.Cleanup(func() { delete(registry.NewFuncs, driver) })
	svc, err := ocminvitemanager.New(context.Background(), map[string]any{
		"driver": driver, "signing_key": keyPath, "provider_domain": "local.example",
		"gatewaysvc": "localhost:0", "ocm_timeout": 2,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = svc.Close() })
	return svc.(invitepb.InviteAPIServer), &providerpb.ProviderInfo{
		Domain: "remote.example:8443",
		Services: []*providerpb.Service{{Endpoint: &providerpb.ServiceEndpoint{
			Type: &providerpb.ServiceType{Name: "OCM"}, Path: peer.URL,
		}}},
	}
}

func forEachContactDialect(t *testing.T, check func(*testing.T, invite.Repository, string)) {
	t.Helper()
	t.Run("sqlite", func(t *testing.T) { check(t, newSQLiteRepository(t), "") })
	raw := os.Getenv("REVA_TEST_MYSQL")
	for _, collation := range []string{"utf8mb4_general_ci", "utf8mb4_bin"} {
		t.Run("mysql/"+collation, func(t *testing.T) {
			if raw == "" {
				t.Skip("REVA_TEST_MYSQL is unset")
			}
			at := strings.LastIndex(raw, "@")
			if at < 0 {
				t.Fatal("invalid test database configuration")
			}
			creds, addr := raw[:at], raw[at+1:]
			colon := strings.Index(creds, ":")
			hp := strings.LastIndex(addr, ":")
			if colon < 0 || hp < 0 {
				t.Fatal("invalid test database configuration")
			}
			port, err := strconv.Atoi(addr[hp+1:])
			if err != nil {
				t.Fatal("invalid test database port")
			}
			user, password, host := creds[:colon], creds[colon+1:], addr[:hp]
			name := "ocm_i_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
			db, err := dbsql.Open("mysql", fmt.Sprintf("%s:%s@tcp(%s:%d)/", user, password, host, port))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = db.Close() })
			if _, err = db.Exec("CREATE DATABASE " + name + " CHARACTER SET utf8mb4 COLLATE " + collation); err != nil {
				t.Fatalf("create test database: %v", err)
			}
			t.Cleanup(func() { _, _ = db.Exec("DROP DATABASE " + name) })
			r, err := New(context.Background(), map[string]any{"db_engine": "mysql", "db_username": user, "db_password": password, "db_host": host, "db_port": port, "db_name": name, "provider_domain": "local.example.org"})
			if err != nil {
				t.Fatal(err)
			}
			sqlDB, err := r.(*mgr).db.DB()
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = sqlDB.Close() })
			var actual string
			err = sqlDB.QueryRow(`SELECT COLLATION_NAME FROM information_schema.COLUMNS
			WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = 'ocm_remote_users' AND COLUMN_NAME = 'opaque_user_id'`).Scan(&actual)
			if err != nil || actual != collation {
				t.Fatalf("opaque_user_id collation: got %q, %v, want %q", actual, err, collation)
			}
			check(t, r, actual)
		})
	}
}
