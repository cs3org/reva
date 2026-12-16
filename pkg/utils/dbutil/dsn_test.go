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
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
)

func TestPostgresDSNEscapesValues(t *testing.T) {
	tests := []struct {
		name     string
		host     string
		password string
		dbname   string
	}{
		{"plain", "localhost", "secret", "reva"},
		{"leading quote", "localhost", "'secret", "reva"},
		{"space", "localhost", "se cret", "reva"},
		{"backslash", "localhost", `se\cret`, "reva"},
		{"at sign", "localhost", "se@cret", "reva"},
		{"tab", "localhost", "se\tcret", "reva"},
		{"newline", "localhost", "se\ncret", "reva"},
		{"dbname with space", "localhost", "secret", "re va"},
		{"unix socket", "/var/run/postgresql", "secret", "reva"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dsn := PostgresDSN(tt.host, 5432, "reva", tt.password, tt.dbname)
			if strings.Contains(dsn, "sslmode=disable") {
				t.Errorf("dsn must not force sslmode=disable: %q", dsn)
			}
			cfg, err := pgx.ParseConfig(dsn)
			if err != nil {
				t.Fatalf("parse %q: %v", dsn, err)
			}
			if cfg.Host != tt.host {
				t.Errorf("host = %q, want %q (dsn %q)", cfg.Host, tt.host, dsn)
			}
			if cfg.Password != tt.password {
				t.Errorf("password = %q, want %q (dsn %q)", cfg.Password, tt.password, dsn)
			}
			if cfg.Database != tt.dbname {
				t.Errorf("database = %q, want %q (dsn %q)", cfg.Database, tt.dbname, dsn)
			}
		})
	}
}

func TestInMemorySQLite(t *testing.T) {
	tests := []struct {
		dsn  string
		want bool
	}{
		{":memory:", true},
		{":memory:?cache=shared", true},
		{"file::memory:?cache=shared", true},
		{"file:test?mode=memory&cache=shared", true},
		{"localfs.db", false},
		{"file:localfs.db?cache=shared", false},
		{"", false},
	}
	for _, tt := range tests {
		if got := InMemorySQLite(tt.dsn); got != tt.want {
			t.Errorf("InMemorySQLite(%q) = %v, want %v", tt.dsn, got, tt.want)
		}
	}
}
