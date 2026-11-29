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

	other := appctx.ContextSetUser(context.Background(), &userpb.User{
		Id:       &userpb.UserId{OpaqueId: "marie", Idp: lockTestIdp},
		Username: "marie",
	})
	if _, ok := fs.RefreshLock(other, ref, testLock("lock-1", time.Hour), "lock-1").(errtypes.BadRequest); !ok {
		t.Fatalf("expected the refresh of another client to be refused, got %v", fs.RefreshLock(other, ref, testLock("lock-1", time.Hour), "lock-1"))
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

// TestLockHolderIsTheCaller makes sure the identity of a lock comes from the
// authenticated caller: a client must not lock in the name of somebody else.
func TestLockHolderIsTheCaller(t *testing.T) {
	fs, ctx, ref := newLockTestLocalfs(t)

	lock := testLock("lock-1", time.Hour)
	lock.User = &userpb.UserId{OpaqueId: "marie", Idp: lockTestIdp}
	if err := fs.SetLock(ctx, ref, lock); err != nil {
		t.Fatalf("SetLock: %v", err)
	}

	got, err := fs.GetLock(ctx, ref)
	if err != nil {
		t.Fatalf("GetLock: %v", err)
	}
	if got.GetUser().GetOpaqueId() != "einstein" {
		t.Errorf("the lock is held by %q, want the caller", got.GetUser().GetOpaqueId())
	}
}

// TestUnlockOfAnotherUser makes sure the holder is checked against the caller.
func TestUnlockOfAnotherUser(t *testing.T) {
	fs, ctx, ref := newLockTestLocalfs(t)

	if err := fs.SetLock(ctx, ref, testLock("lock-1", time.Hour)); err != nil {
		t.Fatalf("SetLock: %v", err)
	}

	marie := appctx.ContextSetUser(context.Background(), &userpb.User{
		Id:       &userpb.UserId{OpaqueId: "marie", Idp: lockTestIdp},
		Username: "marie",
	})
	if _, ok := fs.Unlock(marie, ref, testLock("lock-1", time.Hour)).(errtypes.BadRequest); !ok {
		t.Fatalf("expected another user not to unlock the resource, got %v", fs.Unlock(marie, ref, testLock("lock-1", time.Hour)))
	}
	if err := fs.Unlock(ctx, ref, testLock("lock-1", time.Hour)); err != nil {
		t.Fatalf("the holder must still be able to unlock, got %v", err)
	}
}

// TestNilLockIsRejected makes sure a malformed request is a bad request and not a
// panic in the driver.
func TestNilLockIsRejected(t *testing.T) {
	fs, ctx, ref := newLockTestLocalfs(t)

	if _, ok := fs.SetLock(ctx, ref, nil).(errtypes.BadRequest); !ok {
		t.Fatalf("expected a nil lock to be refused by SetLock, got %v", fs.SetLock(ctx, ref, nil))
	}
	if _, ok := fs.RefreshLock(ctx, ref, nil, "").(errtypes.BadRequest); !ok {
		t.Fatalf("expected a nil lock to be refused by RefreshLock, got %v", fs.RefreshLock(ctx, ref, nil, ""))
	}
	if _, ok := fs.Unlock(ctx, ref, nil).(errtypes.BadRequest); !ok {
		t.Fatalf("expected a nil lock to be refused by Unlock, got %v", fs.Unlock(ctx, ref, nil))
	}
}

// TestLocksArePerUserHome makes sure two users of a localhome tree can lock their
// own file, even though they name it the same way.
func TestLocksArePerUserHome(t *testing.T) {
	conf := &Config{Root: t.TempDir(), UserLayout: "{{.Username}}", ShareFolder: "/MyShares"}
	conf.ApplyDefaults()
	db, err := initializeDB(conf.Root, "test.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })

	for _, user := range []string{"einstein", "marie"} {
		dir := path.Join(conf.DataDirectory, user, "sf")
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path.Join(dir, "shared.txt"), []byte("shared"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	fs := &localfs{conf: conf, db: db, lockStore: newMemoryLockStore()}

	einstein := appctx.ContextSetUser(context.Background(), &userpb.User{
		Id:       &userpb.UserId{OpaqueId: "einstein", Idp: lockTestIdp},
		Username: "einstein",
	})
	marie := appctx.ContextSetUser(context.Background(), &userpb.User{
		Id:       &userpb.UserId{OpaqueId: "marie", Idp: lockTestIdp},
		Username: "marie",
	})
	ref := &provider.Reference{Path: "/sf/shared.txt"}

	if err := fs.SetLock(einstein, ref, testLock("lock-1", time.Hour)); err != nil {
		t.Fatalf("SetLock of einstein: %v", err)
	}
	if err := fs.SetLock(marie, ref, testLock("lock-2", time.Hour)); err != nil {
		t.Fatalf("SetLock of marie: %v", err)
	}

	for _, tc := range []struct {
		ctx  context.Context
		want string
	}{
		{ctx: einstein, want: "lock-1"},
		{ctx: marie, want: "lock-2"},
	} {
		got, err := fs.GetLock(tc.ctx, ref)
		if err != nil {
			t.Fatalf("GetLock: %v", err)
		}
		if got.GetLockId() != tc.want {
			t.Errorf("got lock %q, want %q", got.GetLockId(), tc.want)
		}
	}
}

func isNotFound(err error) bool {
	_, ok := err.(errtypes.NotFound)
	return ok
}
