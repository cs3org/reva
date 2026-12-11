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

// replaceScript swaps the payload only when the key still holds the payload that
// was read, so a lock that expired and was taken again is not overwritten.
const replaceScript = `
if redis.call("GET", KEYS[1]) == ARGV[1] then
	redis.call("SET", KEYS[1], ARGV[2], unpack(ARGV, 3))
	return 1
end
return 0`

// deleteScript removes the key only when it still holds the payload that was read.
const deleteScript = `
if redis.call("GET", KEYS[1]) == ARGV[1] then
	return redis.call("DEL", KEYS[1])
end
return 0`

// redisLockStore keeps the locks of a tree in redis, so that every revad
// instance over that tree sees them.
type redisLockStore struct {
	pool      *redis.Pool
	keyPrefix string
}

type redisLockConfig struct {
	RedisAddress   string `mapstructure:"redis_address"`
	RedisUsername  string `mapstructure:"redis_username"`
	RedisPassword  string `mapstructure:"redis_password"`
	KeyPrefix      string `mapstructure:"key_prefix"`
	ConnectTimeout string `mapstructure:"connect_timeout"`
	CommandTimeout string `mapstructure:"command_timeout"`
}

func newRedisLockStore(options map[string]any) (*redisLockStore, error) {
	c := &redisLockConfig{
		RedisAddress:   "127.0.0.1:6379",
		KeyPrefix:      "localfs:",
		ConnectTimeout: "2s",
		CommandTimeout: "5s",
	}
	if err := cfg.Decode(options, c); err != nil {
		return nil, errors.Wrap(err, "localfs: error reading the redis lock store configuration")
	}
	connectTimeout, err := time.ParseDuration(c.ConnectTimeout)
	if err != nil {
		return nil, errors.Wrap(err, "localfs: invalid connect_timeout of the redis lock store")
	}
	commandTimeout, err := time.ParseDuration(c.CommandTimeout)
	if err != nil {
		return nil, errors.Wrap(err, "localfs: invalid command_timeout of the redis lock store")
	}

	// without a timeout a redis that accepts connections but stops answering
	// holds the request open past its deadline
	dialOptions := []redis.DialOption{
		redis.DialConnectTimeout(connectTimeout),
		redis.DialReadTimeout(commandTimeout),
		redis.DialWriteTimeout(commandTimeout),
		redis.DialUsername(c.RedisUsername),
		redis.DialPassword(c.RedisPassword),
	}
	pool := &redis.Pool{
		MaxIdle:     10,
		IdleTimeout: 100 * time.Second,
		// the context of the request also bounds the dial, so a lock call cannot
		// outlive its deadline while connecting
		DialContext: func(ctx context.Context) (redis.Conn, error) {
			return redis.DialContext(ctx, "tcp", c.RedisAddress, dialOptions...)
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

func (s *redisLockStore) Get(ctx context.Context, key string) (*provider.Lock, error) {
	conn, err := s.pool.GetContext(ctx)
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
	conn, err := s.pool.GetContext(ctx)
	if err != nil {
		return errors.Wrap(err, "localfs: error getting the redis connection")
	}
	defer conn.Close()

	payload, err := protojson.Marshal(lock)
	if err != nil {
		return errors.Wrap(err, "localfs: error encoding the lock")
	}

	args := []any{s.key(key), payload, "NX"}
	args, err = withExpiration(args, lock)
	if err != nil {
		return err
	}

	reply, err := conn.Do("SET", args...)
	if err != nil {
		return errors.Wrap(err, "localfs: error storing the lock in redis")
	}
	if reply == nil {
		// SET with NX on a taken key answers nil
		return errtypes.Conflict("resource already locked")
	}
	return nil
}

func (s *redisLockStore) Replace(ctx context.Context, key string, oldLock, newLock *provider.Lock) error {
	conn, err := s.pool.GetContext(ctx)
	if err != nil {
		return errors.Wrap(err, "localfs: error getting the redis connection")
	}
	defer conn.Close()

	oldPayload, err := protojson.Marshal(oldLock)
	if err != nil {
		return errors.Wrap(err, "localfs: error encoding the lock")
	}
	newPayload, err := protojson.Marshal(newLock)
	if err != nil {
		return errors.Wrap(err, "localfs: error encoding the lock")
	}

	args := []any{replaceScript, 1, s.key(key), oldPayload, newPayload}
	args, err = withExpiration(args, newLock)
	if err != nil {
		return err
	}

	swapped, err := redis.Int(conn.Do("EVAL", args...))
	if err != nil {
		return errors.Wrap(err, "localfs: error replacing the lock in redis")
	}
	if swapped == 0 {
		return errtypes.Conflict("the lock changed")
	}
	return nil
}

func (s *redisLockStore) Delete(ctx context.Context, key string, oldLock *provider.Lock) error {
	conn, err := s.pool.GetContext(ctx)
	if err != nil {
		return errors.Wrap(err, "localfs: error getting the redis connection")
	}
	defer conn.Close()

	oldPayload, err := protojson.Marshal(oldLock)
	if err != nil {
		return errors.Wrap(err, "localfs: error encoding the lock")
	}

	deleted, err := redis.Int(conn.Do("EVAL", deleteScript, 1, s.key(key), oldPayload))
	if err != nil {
		return errors.Wrap(err, "localfs: error removing the lock from redis")
	}
	if deleted == 0 {
		return errtypes.Conflict("the lock changed")
	}
	return nil
}

// withExpiration appends the expiration of the lock, so a revad that dies does
// not keep the resource locked.
func withExpiration(args []any, lock *provider.Lock) ([]any, error) {
	expiration := lock.GetExpiration()
	if expiration.GetSeconds() == 0 {
		return args, nil
	}
	ttl := time.Until(time.Unix(int64(expiration.GetSeconds()), 0))
	if ttl <= 0 {
		return nil, errtypes.BadRequest("lock expiration is in the past")
	}
	return append(args, "EX", int(ttl.Seconds())+1), nil
}
