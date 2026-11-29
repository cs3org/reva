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
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/cs3org/reva/v3/pkg/errtypes"
)

// newRedisLockStoreForTest returns a store over the redis named by
// REVA_TEST_REDIS_ADDRESS, or skips the test when it is not set.
func newRedisLockStoreForTest(t *testing.T) *redisLockStore {
	t.Helper()

	address := os.Getenv("REVA_TEST_REDIS_ADDRESS")
	if address == "" {
		t.Skip("set REVA_TEST_REDIS_ADDRESS to run the redis lock store tests")
	}
	store, err := newRedisLockStore(map[string]any{
		"redis_address": address,
		"key_prefix":    fmt.Sprintf("localfs-test-%d:", time.Now().UnixNano()),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.pool.Close() })
	return store
}

// TestRedisLockStoreLifecycle covers the calls two revad instances make against a
// shared store: the second one has to lose the race for the lock.
func TestRedisLockStoreLifecycle(t *testing.T) {
	store := newRedisLockStoreForTest(t)
	ctx := context.Background()

	if _, err := store.Get(ctx, "key"); !isNotFound(err) {
		t.Fatalf("expected no lock, got %v", err)
	}
	if err := store.Create(ctx, "key", testLock("lock-1", time.Hour)); err != nil {
		t.Fatalf("Create: %v", err)
	}
	if err := store.Create(ctx, "key", testLock("lock-2", time.Hour)); !isConflict(err) {
		t.Fatalf("expected the second create to conflict, got %v", err)
	}

	got, err := store.Get(ctx, "key")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.GetLockId() != "lock-1" {
		t.Errorf("got lock id %q, want lock-1", got.GetLockId())
	}
	if got.GetUser().GetOpaqueId() != "einstein" {
		t.Errorf("the lock lost its user: %v", got.GetUser())
	}

	refreshed := testLock("lock-1", 2*time.Hour)
	if err := store.Replace(ctx, "key", got, refreshed); err != nil {
		t.Fatalf("Replace: %v", err)
	}
	got, err = store.Get(ctx, "key")
	if err != nil {
		t.Fatalf("Get after replace: %v", err)
	}
	if got.GetExpiration().GetSeconds() != refreshed.GetExpiration().GetSeconds() {
		t.Error("the replace did not store the new lock")
	}

	if err := store.Delete(ctx, "key", got); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if _, err := store.Get(ctx, "key"); !isNotFound(err) {
		t.Fatalf("expected the lock to be gone, got %v", err)
	}
}

// TestRedisLockStoreRejectsStaleWrites pins the conditional writes: a caller that
// read a lock which was replaced in the meantime must not remove or overwrite the
// lock of the caller that replaced it.
func TestRedisLockStoreRejectsStaleWrites(t *testing.T) {
	store := newRedisLockStoreForTest(t)
	ctx := context.Background()

	if err := store.Create(ctx, "key", testLock("lock-1", time.Hour)); err != nil {
		t.Fatalf("Create: %v", err)
	}
	stale, err := store.Get(ctx, "key")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}

	// another instance replaces the lock
	current := testLock("lock-2", time.Hour)
	if err := store.Replace(ctx, "key", stale, current); err != nil {
		t.Fatalf("Replace: %v", err)
	}

	if err := store.Delete(ctx, "key", stale); !isConflict(err) {
		t.Fatalf("expected the stale delete to conflict, got %v", err)
	}
	if err := store.Replace(ctx, "key", stale, testLock("lock-3", time.Hour)); !isConflict(err) {
		t.Fatalf("expected the stale replace to conflict, got %v", err)
	}

	got, err := store.Get(ctx, "key")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.GetLockId() != "lock-2" {
		t.Errorf("a stale write replaced the live lock, got %q", got.GetLockId())
	}
}

// TestRedisLockStoreExpiresInRedis makes sure a lock whose holder disappeared is
// gone from redis as well, so the resource is not locked forever.
func TestRedisLockStoreExpiresInRedis(t *testing.T) {
	store := newRedisLockStoreForTest(t)
	ctx := context.Background()

	if err := store.Create(ctx, "key", testLock("lock-1", 2*time.Second)); err != nil {
		t.Fatalf("Create: %v", err)
	}
	time.Sleep(3 * time.Second)
	if _, err := store.Get(ctx, "key"); !isNotFound(err) {
		t.Fatalf("expected the lock to expire in redis, got %v", err)
	}
}

func isConflict(err error) bool {
	_, ok := err.(errtypes.Conflict)
	return ok
}
