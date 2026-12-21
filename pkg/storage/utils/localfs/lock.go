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
	"path"
	"strings"
	"sync"
	"time"

	userpb "github.com/cs3org/go-cs3apis/cs3/identity/user/v1beta1"
	provider "github.com/cs3org/go-cs3apis/cs3/storage/provider/v1beta1"
	types "github.com/cs3org/go-cs3apis/cs3/types/v1beta1"
	"github.com/cs3org/reva/v3/pkg/errtypes"
	"github.com/cs3org/reva/v3/pkg/utils"
	"github.com/pkg/errors"
	"google.golang.org/protobuf/proto"
)

// LockStore keeps the locks of a localfs tree. A single revad keeps them in
// memory; several revad instances over the same tree have to share a store,
// because the filesystem itself carries no lock.
//
// Replace and Delete are conditional on the lock that was read: the lock of a
// resource can expire and be taken by another caller between the read and the
// write, and an unconditional write would then remove the lock of that caller.
type LockStore interface {
	// Get returns the lock held on the key, or an errtypes.NotFound.
	Get(ctx context.Context, key string) (*provider.Lock, error)
	// Create stores the lock when no lock is held on the key, and fails with an
	// errtypes.Conflict otherwise. It has to be atomic across instances.
	Create(ctx context.Context, key string, lock *provider.Lock) error
	// Replace stores newLock in place of oldLock, and fails with an
	// errtypes.Conflict when the key no longer holds oldLock.
	Replace(ctx context.Context, key string, oldLock, newLock *provider.Lock) error
	// Delete removes oldLock, and fails with an errtypes.Conflict when the key no
	// longer holds it.
	Delete(ctx context.Context, key string, oldLock *provider.Lock) error
}

// memoryLockStore keeps the locks of a single process.
type memoryLockStore struct {
	mu    sync.Mutex
	locks map[string]*provider.Lock
}

func newMemoryLockStore() *memoryLockStore {
	return &memoryLockStore{locks: map[string]*provider.Lock{}}
}

func (s *memoryLockStore) Get(_ context.Context, key string) (*provider.Lock, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	lock, ok := s.locks[key]
	if !ok {
		return nil, errtypes.NotFound(key)
	}
	return proto.Clone(lock).(*provider.Lock), nil
}

func (s *memoryLockStore) Create(_ context.Context, key string, lock *provider.Lock) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if _, ok := s.locks[key]; ok {
		return errtypes.Conflict("resource already locked")
	}
	s.locks[key] = proto.Clone(lock).(*provider.Lock)
	return nil
}

func (s *memoryLockStore) Replace(_ context.Context, key string, oldLock, newLock *provider.Lock) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if !proto.Equal(s.locks[key], oldLock) {
		return errtypes.Conflict("the lock changed")
	}
	s.locks[key] = proto.Clone(newLock).(*provider.Lock)
	return nil
}

func (s *memoryLockStore) Delete(_ context.Context, key string, oldLock *provider.Lock) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if !proto.Equal(s.locks[key], oldLock) {
		return errtypes.Conflict("the lock changed")
	}
	delete(s.locks, key)
	return nil
}

// newLockStore returns the store the configuration selects.
func newLockStore(c *Config) (LockStore, error) {
	options := c.LockStores[c.LockStore]
	switch c.LockStore {
	case "memory", "":
		return newMemoryLockStore(), nil
	case "redis":
		return newRedisLockStore(options)
	default:
		return nil, errtypes.NotFound("lock store not found: " + c.LockStore)
	}
}

// lockKey names a lock by the canonical storage path of the resource, so that a
// path and a resource id of the same file share the lock, two users with a home
// of their own do not, and instances that mount the tree at the same place agree.
func (fs *localfs) lockKey(ctx context.Context, ref *provider.Reference) (string, error) {
	p, err := fs.resolve(ctx, ref)
	if err != nil {
		return "", errors.Wrap(err, "localfs: error resolving reference")
	}
	// resolve returns an internal path for a resource id and a namespace path for
	// a path reference; only the latter has to be mapped to its user's directory.
	if !strings.HasPrefix(p, fs.conf.DataDirectory) {
		p = fs.wrap(ctx, p)
	}
	return "localfs:" + path.Clean(p), nil
}

// liveLock returns the lock held on the key, and treats an expired lock as no
// lock at all.
func (fs *localfs) liveLock(ctx context.Context, key string) (*provider.Lock, error) {
	for range 3 {
		lock, err := fs.lockStore.Get(ctx, key)
		if err != nil {
			return nil, err
		}
		if !lockExpired(lock) {
			return lock, nil
		}
		// the lock may have been taken again in the meantime, and then the delete
		// conflicts and the new lock is the live one
		if err := fs.lockStore.Delete(ctx, key, lock); err != nil {
			if _, ok := err.(errtypes.Conflict); !ok {
				return nil, errors.Wrap(err, "localfs: error removing the expired lock")
			}
			continue
		}
		return nil, errtypes.NotFound(key)
	}
	return nil, errtypes.NotFound(key)
}

func lockExpired(lock *provider.Lock) bool {
	expiration := lock.GetExpiration()
	if expiration.GetSeconds() == 0 {
		return false
	}
	return time.Unix(int64(expiration.GetSeconds()), 0).Before(time.Now())
}

// lockHolder returns the authenticated caller, which is the only source of the
// identity a lock is held by: a client must not be able to lock in the name of
// somebody else.
func lockHolder(ctx context.Context) (*userpb.UserId, error) {
	u, err := getUser(ctx)
	if err != nil {
		return nil, err
	}
	if u.GetId() == nil {
		return nil, errtypes.UserRequired("")
	}
	return u.Id, nil
}

// heldBy tells whether the lock was taken by the caller.
func heldBy(lock *provider.Lock, holder *userpb.UserId, appName string) bool {
	if lock.GetUser() != nil && !utils.UserEqual(lock.GetUser(), holder) {
		return false
	}
	if lock.GetAppName() != "" && lock.GetAppName() != appName {
		return false
	}
	return true
}

// GetLock returns the lock on the reference.
func (fs *localfs) GetLock(ctx context.Context, ref *provider.Reference) (*provider.Lock, error) {
	key, err := fs.lockKey(ctx, ref)
	if err != nil {
		return nil, err
	}
	return fs.liveLock(ctx, key)
}

// SetLock locks the reference. A localfs tree holds one lock per resource, so a
// second lock is refused until the first one expires or is released.
func (fs *localfs) SetLock(ctx context.Context, ref *provider.Reference, lock *provider.Lock) error {
	if lock == nil {
		return errtypes.BadRequest("no lock to set")
	}
	if lock.GetType() == provider.LockType_LOCK_TYPE_SHARED {
		return errtypes.NotSupported("shared lock not supported")
	}

	holder, err := lockHolder(ctx)
	if err != nil {
		return err
	}

	key, err := fs.lockKey(ctx, ref)
	if err != nil {
		return err
	}
	if existing, err := fs.liveLock(ctx, key); err == nil {
		return errtypes.Conflict("file is already locked, lockId: " + existing.GetLockId())
	} else if _, ok := err.(errtypes.NotFound); !ok {
		return err
	}

	lock.User = holder
	if lock.GetCreationTime() == nil {
		lock.CreationTime = &types.Timestamp{Seconds: uint64(time.Now().Unix())}
	}
	if err := fs.lockStore.Create(ctx, key, lock); err != nil {
		if _, ok := err.(errtypes.Conflict); ok {
			// another instance took the lock between the read and the write
			return errtypes.Conflict("file is already locked")
		}
		return errors.Wrap(err, "localfs: error storing the lock")
	}
	return nil
}

// RefreshLock extends an existing lock of the reference.
func (fs *localfs) RefreshLock(ctx context.Context, ref *provider.Reference, lock *provider.Lock, existingLockID string) error {
	if lock == nil {
		return errtypes.BadRequest("no lock to refresh")
	}
	if lock.GetType() == provider.LockType_LOCK_TYPE_SHARED {
		return errtypes.NotSupported("shared lock not supported")
	}

	holder, err := lockHolder(ctx)
	if err != nil {
		return err
	}

	key, err := fs.lockKey(ctx, ref)
	if err != nil {
		return err
	}
	existing, err := fs.liveLock(ctx, key)
	if err != nil {
		if _, ok := err.(errtypes.NotFound); ok {
			return errtypes.BadRequest("file was not locked")
		}
		return err
	}
	if !heldBy(existing, holder, lock.GetAppName()) {
		return errtypes.BadRequest("caller does not hold the lock")
	}
	if existingLockID != "" && existing.GetLockId() != existingLockID {
		return errtypes.BadRequest("mismatched existing lockId: " + existingLockID)
	}

	refreshed := proto.Clone(lock).(*provider.Lock)
	refreshed.User = existing.GetUser()
	if refreshed.GetLockId() == "" {
		refreshed.LockId = existing.GetLockId()
	}
	// a refresh extends the lock, so keep the time it was originally taken
	refreshed.CreationTime = existing.GetCreationTime()

	if err := fs.lockStore.Replace(ctx, key, existing, refreshed); err != nil {
		if _, ok := err.(errtypes.Conflict); ok {
			return errtypes.Conflict("the lock changed while refreshing it")
		}
		return errors.Wrap(err, "localfs: error storing the refreshed lock")
	}
	return nil
}

// Unlock releases an existing lock of the reference.
func (fs *localfs) Unlock(ctx context.Context, ref *provider.Reference, lock *provider.Lock) error {
	if lock == nil {
		return errtypes.BadRequest("no lock to release")
	}

	holder, err := lockHolder(ctx)
	if err != nil {
		return err
	}

	key, err := fs.lockKey(ctx, ref)
	if err != nil {
		return err
	}
	existing, err := fs.liveLock(ctx, key)
	if err != nil {
		if _, ok := err.(errtypes.NotFound); ok {
			return errtypes.BadRequest("file was not locked")
		}
		return err
	}
	if existing.GetLockId() != lock.GetLockId() {
		return errtypes.BadRequest("lock id does not match")
	}
	if !heldBy(existing, holder, lock.GetAppName()) {
		return errtypes.BadRequest("caller does not hold the lock")
	}

	if err := fs.lockStore.Delete(ctx, key, existing); err != nil {
		if _, ok := err.(errtypes.Conflict); ok {
			return errtypes.Conflict("the lock changed while releasing it")
		}
		return errors.Wrap(err, "localfs: error removing the lock")
	}
	return nil
}
