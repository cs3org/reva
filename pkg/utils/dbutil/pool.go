// Copyright 2018-2025 CERN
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

package dbutil

import (
	"net/url"
	"strings"
	"time"

	"gorm.io/gorm"
)

// Pool limits are deliberately small. database/sql defaults to an unbounded
// number of open connections, which is harmless for MySQL and SQLite but not for
// PostgreSQL: it forks one backend process per connection, each with its own
// ~2-5 MiB of private memory. On a 236 MiB box an unbounded pool exhausts RAM and
// the OOM killer takes the database down.
const (
	MaxOpenConns    = 8
	MaxIdleConns    = 2
	ConnMaxLifetime = 30 * time.Minute
	ConnMaxIdleTime = 5 * time.Minute
)

// InMemorySQLite reports whether a SQLite DSN names a database that lives only
// in memory. Such a database is dropped as soon as its last connection closes,
// so the pool must keep one connection open and must not expire it.
func InMemorySQLite(dsn string) bool {
	if dsn == "" {
		return false
	}
	name := dsn
	if i := strings.IndexByte(name, '?'); i >= 0 {
		if q, err := url.ParseQuery(name[i+1:]); err == nil && q.Get("mode") == "memory" {
			return true
		}
		name = name[:i]
	}
	return name == ":memory:" || strings.HasPrefix(name, "file::memory:")
}

// ConfigurePool applies bounded connection pool settings to a gorm handle.
// dbName is the configured database name. An in-memory SQLite database keeps a
// single connection and no expiry: closing the last connection would drop the
// schema, and a second connection would open a second, empty database.
func ConfigurePool(db *gorm.DB, dbName string) error {
	sqlDB, err := db.DB()
	if err != nil {
		return err
	}
	if InMemorySQLite(dbName) {
		sqlDB.SetMaxOpenConns(1)
		sqlDB.SetMaxIdleConns(1)
		return nil
	}
	sqlDB.SetMaxOpenConns(MaxOpenConns)
	sqlDB.SetMaxIdleConns(MaxIdleConns)
	sqlDB.SetConnMaxLifetime(ConnMaxLifetime)
	sqlDB.SetConnMaxIdleTime(ConnMaxIdleTime)
	return nil
}
