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

package localfs

import (
	"context"
	"os"
	"path"
	"testing"
	"time"

	userpb "github.com/cs3org/go-cs3apis/cs3/identity/user/v1beta1"
	provider "github.com/cs3org/go-cs3apis/cs3/storage/provider/v1beta1"
	types "github.com/cs3org/go-cs3apis/cs3/types/v1beta1"
	"github.com/cs3org/reva/v3/pkg/appctx"
	"github.com/cs3org/reva/v3/pkg/errtypes"
)

const (
	testAppName = "sync-client"
	lockTestIdp = "https://idp.example.test"
)

func newLockTestLocalfs(t *testing.T) (*localfs, context.Context, *provider.Reference) {
	t.Helper()

	conf := &Config{Root: t.TempDir(), UserLayout: "{{.Username}}", ShareFolder: "/MyShares"}
	conf.ApplyDefaults()
	db, err := initializeDB(conf.Root, "test.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })

	if err := os.MkdirAll(path.Join(conf.DataDirectory, "einstein", "sf"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path.Join(conf.DataDirectory, "einstein", "sf", "shared.txt"), []byte("shared"), 0600); err != nil {
		t.Fatal(err)
	}

	owner := &userpb.User{
		Id:       &userpb.UserId{OpaqueId: "einstein", Idp: lockTestIdp, Type: userpb.UserType_USER_TYPE_PRIMARY},
		Username: "einstein",
	}
	ctx := appctx.ContextSetUser(context.Background(), owner)
	return &localfs{conf: conf, db: db, lockStore: newMemoryLockStore()}, ctx, &provider.Reference{Path: "/sf/shared.txt"}
}

func testLock(id string, expiration time.Duration) *provider.Lock {
	return &provider.Lock{
		LockId:  id,
		AppName: testAppName,
		User:    &userpb.UserId{OpaqueId: "einstein", Idp: lockTestIdp},
		Type:    provider.LockType_LOCK_TYPE_EXCL,
		Expiration: &types.Timestamp{
			Seconds: uint64(time.Now().Add(expiration).Unix()),
		},
	}
}

func TestSetAndGetLock(t *testing.T) {
	fs, ctx, ref := newLockTestLocalfs(t)

	if _, err := fs.GetLock(ctx, ref); !isNotFound(err) {
		t.Fatalf("expected no lock on a free resource, got %v", err)
	}

	lock := testLock("lock-1", time.Hour)
	if err := fs.SetLock(ctx, ref, lock); err != nil {
		t.Fatalf("SetLock: %v", err)
	}
	if lock.GetCreationTime() == nil {
		t.Error("SetLock did not record the creation time")
	}

	got, err := fs.GetLock(ctx, ref)
	if err != nil {
		t.Fatalf("GetLock: %v", err)
	}
	if got.GetLockId() != "lock-1" {
		t.Errorf("got lock id %q, want lock-1", got.GetLockId())
	}
	if got.GetAppName() != testAppName {
		t.Errorf("got app name %q, want %s", got.GetAppName(), testAppName)
	}
}

func TestSetLockOnLockedResourceConflicts(t *testing.T) {
	fs, ctx, ref := newLockTestLocalfs(t)

	if err := fs.SetLock(ctx, ref, testLock("lock-1", time.Hour)); err != nil {
		t.Fatalf("SetLock: %v", err)
	}

	err := fs.SetLock(ctx, ref, testLock("lock-2", time.Hour))
	if _, ok := err.(errtypes.Conflict); !ok {
		t.Fatalf("expected a conflict on a locked resource, got %v", err)
	}

	got, err := fs.GetLock(ctx, ref)
	if err != nil {
		t.Fatalf("GetLock: %v", err)
	}
	if got.GetLockId() != "lock-1" {
		t.Errorf("the second lock replaced the first one, got %q", got.GetLockId())
	}
}

func TestSetLockRejectsSharedLocks(t *testing.T) {
	fs, ctx, ref := newLockTestLocalfs(t)

	lock := testLock("lock-1", time.Hour)
	lock.Type = provider.LockType_LOCK_TYPE_SHARED
	if _, ok := fs.SetLock(ctx, ref, lock).(errtypes.NotSupported); !ok {
		t.Fatalf("expected shared locks to be refused, got %v", fs.SetLock(ctx, ref, lock))
	}
}

// TestExpiredLockIsFree pins the expiry: a lock whose expiration has passed must
// not keep the resource locked, and it must be gone from the store.
func TestExpiredLockIsFree(t *testing.T) {
	fs, ctx, ref := newLockTestLocalfs(t)

	if err := fs.SetLock(ctx, ref, testLock("lock-1", -time.Minute)); err != nil {
		t.Fatalf("SetLock: %v", err)
	}
	if _, err := fs.GetLock(ctx, ref); !isNotFound(err) {
		t.Fatalf("expected the expired lock to be gone, got %v", err)
	}
	if err := fs.SetLock(ctx, ref, testLock("lock-2", time.Hour)); err != nil {
		t.Fatalf("SetLock after expiry: %v", err)
	}
}

func TestRefreshLock(t *testing.T) {
	fs, ctx, ref := newLockTestLocalfs(t)

	if err := fs.SetLock(ctx, ref, testLock("lock-1", time.Minute)); err != nil {
		t.Fatalf("SetLock: %v", err)
	}
	original, err := fs.GetLock(ctx, ref)
	if err != nil {
		t.Fatalf("GetLock: %v", err)
	}

	refreshed := testLock("lock-1", time.Hour)
	if err := fs.RefreshLock(ctx, ref, refreshed, "lock-1"); err != nil {
		t.Fatalf("RefreshLock: %v", err)
	}

	got, err := fs.GetLock(ctx, ref)
	if err != nil {
		t.Fatalf("GetLock: %v", err)
	}
	if got.GetExpiration().GetSeconds() <= original.GetExpiration().GetSeconds() {
		t.Error("the refresh did not extend the expiration")
	}
	if got.GetCreationTime().GetSeconds() != original.GetCreationTime().GetSeconds() {
		t.Error("the refresh changed the creation time")
	}
}

func TestRefreshLockOfAnotherClient(t *testing.T) {
	fs, ctx, ref := newLockTestLocalfs(t)

	if err := fs.SetLock(ctx, ref, testLock("lock-1", time.Minute)); err != nil {
		t.Fatalf("SetLock: %v", err)
	}

	other := testLock("lock-1", time.Hour)
	other.User = &userpb.UserId{OpaqueId: "marie", Idp: lockTestIdp}
	if _, ok := fs.RefreshLock(ctx, ref, other, "lock-1").(errtypes.BadRequest); !ok {
		t.Fatalf("expected the refresh of another client to be refused, got %v", fs.RefreshLock(ctx, ref, other, "lock-1"))
	}

	if _, ok := fs.RefreshLock(ctx, ref, testLock("lock-1", time.Hour), "lock-2").(errtypes.BadRequest); !ok {
		t.Fatal("expected a mismatched lock id to be refused")
	}
}

func TestRefreshMissingLock(t *testing.T) {
	fs, ctx, ref := newLockTestLocalfs(t)

	if _, ok := fs.RefreshLock(ctx, ref, testLock("lock-1", time.Hour), "").(errtypes.BadRequest); !ok {
		t.Fatal("expected refreshing a free resource to be a bad request")
	}
}

func TestUnlock(t *testing.T) {
	fs, ctx, ref := newLockTestLocalfs(t)

	if err := fs.SetLock(ctx, ref, testLock("lock-1", time.Hour)); err != nil {
		t.Fatalf("SetLock: %v", err)
	}
	if err := fs.Unlock(ctx, ref, testLock("lock-1", time.Hour)); err != nil {
		t.Fatalf("Unlock: %v", err)
	}
	if _, err := fs.GetLock(ctx, ref); !isNotFound(err) {
		t.Fatalf("expected the resource to be free after the unlock, got %v", err)
	}
	if _, ok := fs.Unlock(ctx, ref, testLock("lock-1", time.Hour)).(errtypes.BadRequest); !ok {
		t.Fatal("expected unlocking a free resource to be a bad request")
	}
}

func TestUnlockWithWrongLockId(t *testing.T) {
	fs, ctx, ref := newLockTestLocalfs(t)

	if err := fs.SetLock(ctx, ref, testLock("lock-1", time.Hour)); err != nil {
		t.Fatalf("SetLock: %v", err)
	}
	if _, ok := fs.Unlock(ctx, ref, testLock("lock-2", time.Hour)).(errtypes.BadRequest); !ok {
		t.Fatal("expected a mismatched lock id to be refused")
	}
	if _, err := fs.GetLock(ctx, ref); err != nil {
		t.Fatalf("the lock must survive a refused unlock, got %v", err)
	}
}

// TestLocksArePerResource makes sure the key follows the resource, so locking one
// file does not lock its directory or its sibling.
func TestLocksArePerResource(t *testing.T) {
	fs, ctx, ref := newLockTestLocalfs(t)

	if err := fs.SetLock(ctx, ref, testLock("lock-1", time.Hour)); err != nil {
		t.Fatalf("SetLock: %v", err)
	}
	for _, p := range []string{"/sf", "/sf/other.txt"} {
		if _, err := fs.GetLock(ctx, &provider.Reference{Path: p}); !isNotFound(err) {
			t.Errorf("%s must not be locked, got %v", p, err)
		}
	}
}

func isNotFound(err error) bool {
	_, ok := err.(errtypes.NotFound)
	return ok
}
