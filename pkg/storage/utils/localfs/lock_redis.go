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
	"time"

	provider "github.com/cs3org/go-cs3apis/cs3/storage/provider/v1beta1"
	"github.com/cs3org/reva/v3/pkg/errtypes"
	"github.com/cs3org/reva/v3/pkg/utils/cfg"
	"github.com/gomodule/redigo/redis"
	"github.com/pkg/errors"
	"google.golang.org/protobuf/encoding/protojson"
)

// redisLockStore keeps the locks of a tree in redis, so that every revad
// instance over that tree sees them.
type redisLockStore struct {
	pool      *redis.Pool
	keyPrefix string
}

type redisLockConfig struct {
	RedisAddress  string `mapstructure:"redis_address"`
	RedisUsername string `mapstructure:"redis_username"`
	RedisPassword string `mapstructure:"redis_password"`
	KeyPrefix     string `mapstructure:"key_prefix"`
}

func newRedisLockStore(options map[string]any) (*redisLockStore, error) {
	c := &redisLockConfig{RedisAddress: "127.0.0.1:6379", KeyPrefix: "localfs:"}
	if err := cfg.Decode(options, c); err != nil {
		return nil, errors.Wrap(err, "localfs: error reading the redis lock store configuration")
	}

	pool := &redis.Pool{
		MaxIdle:     10,
		IdleTimeout: 100 * time.Second,
		Dial: func() (redis.Conn, error) {
			return redis.Dial("tcp", c.RedisAddress,
				redis.DialUsername(c.RedisUsername),
				redis.DialPassword(c.RedisPassword),
			)
		},
	}
	return &redisLockStore{pool: pool, keyPrefix: c.KeyPrefix}, nil
}

// Close releases the connections to redis.
func (s *redisLockStore) Close() error {
	return s.pool.Close()
}

func (s *redisLockStore) key(key string) string {
	return s.keyPrefix + key
}

func (s *redisLockStore) Get(_ context.Context, key string) (*provider.Lock, error) {
	conn, err := s.pool.GetContext(context.Background())
	if err != nil {
		return nil, errors.Wrap(err, "localfs: error getting the redis connection")
	}
	defer conn.Close()

	payload, err := redis.Bytes(conn.Do("GET", s.key(key)))
	switch {
	case err == redis.ErrNil:
		return nil, errtypes.NotFound(key)
	case err != nil:
		return nil, errors.Wrap(err, "localfs: error reading the lock from redis")
	}

	lock := &provider.Lock{}
	if err := protojson.Unmarshal(payload, lock); err != nil {
		return nil, errors.Wrap(err, "localfs: malformed lock in redis")
	}
	return lock, nil
}

func (s *redisLockStore) Create(ctx context.Context, key string, lock *provider.Lock) error {
	return s.set(ctx, key, lock, "NX")
}

func (s *redisLockStore) Update(ctx context.Context, key string, lock *provider.Lock) error {
	return s.set(ctx, key, lock, "XX")
}

// set writes the lock with the given existence condition, so that two instances
// cannot both create the same lock.
func (s *redisLockStore) set(_ context.Context, key string, lock *provider.Lock, condition string) error {
	conn, err := s.pool.GetContext(context.Background())
	if err != nil {
		return errors.Wrap(err, "localfs: error getting the redis connection")
	}
	defer conn.Close()

	payload, err := protojson.Marshal(lock)
	if err != nil {
		return errors.Wrap(err, "localfs: error encoding the lock")
	}

	args := []any{s.key(key), payload, condition}
	// the lock also expires in redis, so a crashed revad does not keep it forever
	if expiration := lock.GetExpiration(); expiration.GetSeconds() > 0 {
		ttl := time.Until(time.Unix(int64(expiration.GetSeconds()), 0))
		if ttl <= 0 {
			return errtypes.BadRequest("lock expiration is in the past")
		}
		args = append(args, "EX", int(ttl.Seconds())+1)
	}

	reply, err := conn.Do("SET", args...)
	if err != nil {
		return errors.Wrap(err, "localfs: error storing the lock in redis")
	}
	if reply == nil {
		// SET with NX on a taken key, or with XX on a missing one, answers nil
		return errtypes.Conflict("resource already locked")
	}
	return nil
}

func (s *redisLockStore) Delete(_ context.Context, key string) error {
	conn, err := s.pool.GetContext(context.Background())
	if err != nil {
		return errors.Wrap(err, "localfs: error getting the redis connection")
	}
	defer conn.Close()

	if _, err := conn.Do("DEL", s.key(key)); err != nil {
		return errors.Wrap(err, "localfs: error removing the lock from redis")
	}
	return nil
}
