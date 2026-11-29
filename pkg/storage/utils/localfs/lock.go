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
	"sync"
	"time"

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
type LockStore interface {
	// Get returns the lock held on the key, or an errtypes.NotFound.
	Get(ctx context.Context, key string) (*provider.Lock, error)
	// Create stores the lock when no lock is held on the key, and fails with an
	// errtypes.Conflict otherwise. It has to be atomic across instances.
	Create(ctx context.Context, key string, lock *provider.Lock) error
	// Update replaces the lock held on the key.
	Update(ctx context.Context, key string, lock *provider.Lock) error
	// Delete removes the lock held on the key.
	Delete(ctx context.Context, key string) error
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

func (s *memoryLockStore) Update(_ context.Context, key string, lock *provider.Lock) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.locks[key] = proto.Clone(lock).(*provider.Lock)
	return nil
}

func (s *memoryLockStore) Delete(_ context.Context, key string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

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

// lockKey names a lock by the path of the resource, so instances that mount the
// same tree at the same place share the keys.
func (fs *localfs) lockKey(ctx context.Context, ref *provider.Reference) (string, error) {
	p, err := fs.resolve(ctx, ref)
	if err != nil {
		return "", errors.Wrap(err, "localfs: error resolving reference")
	}
	return "localfs:" + path.Join(fs.conf.Root, p), nil
}

// liveLock returns the lock held on the key, and treats an expired lock as no
// lock at all.
func (fs *localfs) liveLock(ctx context.Context, key string) (*provider.Lock, error) {
	lock, err := fs.lockStore.Get(ctx, key)
	if err != nil {
		return nil, err
	}
	if lockExpired(lock) {
		if err := fs.lockStore.Delete(ctx, key); err != nil {
			return nil, errors.Wrap(err, "localfs: error removing the expired lock")
		}
		return nil, errtypes.NotFound(key)
	}
	return lock, nil
}

func lockExpired(lock *provider.Lock) bool {
	expiration := lock.GetExpiration()
	if expiration.GetSeconds() == 0 {
		return false
	}
	return time.Unix(int64(expiration.GetSeconds()), 0).Before(time.Now())
}

// sameLockHolder tells whether the two locks come from the same client. A lock
// without user and app name is a bare lock id, so it holds for any caller.
func sameLockHolder(a, b *provider.Lock) bool {
	if a.GetUser() != nil || b.GetUser() != nil {
		if !utils.UserEqual(a.GetUser(), b.GetUser()) {
			return false
		}
	}
	if a.GetAppName() != "" || b.GetAppName() != "" {
		return a.GetAppName() == b.GetAppName()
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
	if lock.GetType() == provider.LockType_LOCK_TYPE_SHARED {
		return errtypes.NotSupported("shared lock not supported")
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
	if lock.GetType() == provider.LockType_LOCK_TYPE_SHARED {
		return errtypes.NotSupported("shared lock not supported")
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
	if !sameLockHolder(existing, lock) {
		return errtypes.BadRequest("caller does not hold the lock")
	}
	if existingLockID != "" && existing.GetLockId() != existingLockID {
		return errtypes.BadRequest("mismatched existing lockId: " + existingLockID)
	}
	if lock.GetLockId() == "" {
		lock.LockId = existing.GetLockId()
	}
	// a refresh extends the lock, so keep the time it was originally taken
	lock.CreationTime = existing.GetCreationTime()

	if err := fs.lockStore.Update(ctx, key, lock); err != nil {
		return errors.Wrap(err, "localfs: error storing the refreshed lock")
	}
	return nil
}

// Unlock releases an existing lock of the reference.
func (fs *localfs) Unlock(ctx context.Context, ref *provider.Reference, lock *provider.Lock) error {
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
	if !sameLockHolder(existing, lock) {
		return errtypes.BadRequest("caller does not hold the lock")
	}

	if err := fs.lockStore.Delete(ctx, key); err != nil {
		return errors.Wrap(err, "localfs: error removing the lock")
	}
	return nil
}
