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
	"database/sql"
	"fmt"
	"net/url"
	"os"
	"path"
	"strconv"
	"strings"
	"testing"
	"time"

	userpb "github.com/cs3org/go-cs3apis/cs3/identity/user/v1beta1"
	provider "github.com/cs3org/go-cs3apis/cs3/storage/provider/v1beta1"
	"github.com/cs3org/reva/v3/cmd/revad/pkg/config"
	"github.com/cs3org/reva/v3/pkg/appctx"
)

// postgresConfig reads the test server from REVA_TEST_POSTGRES_DSN and gives the
// test a database of its own, so it never touches the tables of that server.
func postgresConfig(t *testing.T) *Config {
	t.Helper()

	dsn := os.Getenv("REVA_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("set REVA_TEST_POSTGRES_DSN to run the postgres store tests")
	}
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatalf("parsing REVA_TEST_POSTGRES_DSN: %v", err)
	}
	password, _ := u.User.Password()
	port := 5432
	if p := u.Port(); p != "" {
		if port, err = strconv.Atoi(p); err != nil {
			t.Fatalf("parsing the port of REVA_TEST_POSTGRES_DSN: %v", err)
		}
	}

	admin, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatal(err)
	}
	name := fmt.Sprintf("reva_localfs_%d", time.Now().UnixNano())
	if _, err := admin.Exec("CREATE DATABASE " + name); err != nil {
		admin.Close()
		t.Fatalf("creating the database: %v", err)
	}
	t.Cleanup(func() {
		admin.Exec("SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE datname = '" + name + "'")
		if _, err := admin.Exec("DROP DATABASE " + name); err != nil {
			t.Errorf("dropping the database: %v", err)
		}
		admin.Close()
	})

	return &Config{
		Root:        t.TempDir(),
		DisableHome: true,
		DBEngine:    "postgres",
		DBUsername:  u.User.Username(),
		DBPassword:  password,
		DBHost:      u.Hostname(),
		DBPort:      port,
		DBName:      name,
	}
}

// newTestStore returns a tree whose store runs on the engine, and skips the test
// when the engine has no server to talk to.
func newTestStore(t *testing.T, engine string) *localfs {
	t.Helper()

	conf := &Config{Root: t.TempDir(), DisableHome: true, DBEngine: engine}
	if engine == "postgres" {
		conf = postgresConfig(t)
	}

	dialect, db, err := openDB(conf)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return &localfs{conf: conf, dialect: dialect, db: db}
}

func TestQ(t *testing.T) {
	fs := &localfs{dialect: dialectSQLite}
	query := "INSERT INTO metadata (resource, `key`, `value`) VALUES (?, ?, ?)"
	if got := fs.q(query); got != query {
		t.Errorf("sqlite statement changed: %q", got)
	}

	fs = &localfs{dialect: dialectPostgres}
	want := `INSERT INTO metadata (resource, "key", "value") VALUES ($1, $2, $3)`
	if got := fs.q(query); got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestUnknownDBEngineIsRefused(t *testing.T) {
	conf := &Config{Root: t.TempDir(), DisableHome: true, DBEngine: "oracle"}
	if _, _, err := openDB(conf); err == nil {
		t.Fatal("expected an unknown engine to be refused")
	}
}

// TestPostgresDSN keeps the dbname next to an empty password. libpq drops a
// parameter whose unquoted value is empty, which silently connected to the
// database named after the user instead of the configured one.
func TestPostgresDSN(t *testing.T) {
	info := config.Database{
		Engine:     "postgres",
		DBHost:     "db.example.org",
		DBPort:     5432,
		DBUsername: "reva",
		DBName:     "reva_store",
	}

	dsn := postgresDSN(info)
	if !strings.Contains(dsn, "dbname='reva_store'") {
		t.Errorf("dsn lost the dbname: %q", dsn)
	}
	if strings.Contains(dsn, "password=") {
		t.Errorf("dsn has a password field without a password: %q", dsn)
	}

	info.DBPassword = "it's a secret"
	dsn = postgresDSN(info)
	if !strings.Contains(dsn, `password='it\'s a secret'`) {
		t.Errorf("dsn did not quote the password: %q", dsn)
	}
	if !strings.Contains(dsn, "dbname='reva_store'") {
		t.Errorf("dsn lost the dbname: %q", dsn)
	}
}

// TestStoreRoundTrip exercises the statements of the store, which have to run on
// both engines: sqlite takes ?, postgres takes $1..$n and double quotes.
func TestStoreRoundTrip(t *testing.T) {
	for _, engine := range []string{"sqlite", "postgres"} {
		t.Run(engine, func(t *testing.T) {
			fs := newTestStore(t, engine)
			ctx := context.Background()

			t.Run("acls", func(t *testing.T) {
				if err := fs.addToACLDB(ctx, "/a", "u1", "owner"); err != nil {
					t.Fatalf("addToACLDB: %v", err)
				}
				// the same resource and grantee updates the role instead of failing
				if err := fs.addToACLDB(ctx, "/a", "u1", "editor"); err != nil {
					t.Fatalf("addToACLDB: %v", err)
				}
				if err := fs.addToACLDB(ctx, "/a", "u2", "viewer"); err != nil {
					t.Fatalf("addToACLDB: %v", err)
				}

				got := readACLs(t, fs, "/a")
				if got["u1"] != "editor" || got["u2"] != "viewer" {
					t.Errorf("got %v, want u1=editor u2=viewer", got)
				}

				if err := fs.removeFromACLDB(ctx, "/a", "u2"); err != nil {
					t.Fatalf("removeFromACLDB: %v", err)
				}
				if got := readACLs(t, fs, "/a"); got["u2"] != "" {
					t.Errorf("the role of u2 is %q, want it emptied", got["u2"])
				}
			})

			t.Run("favorites", func(t *testing.T) {
				if err := fs.addToFavoritesDB(ctx, "/a", "u1"); err != nil {
					t.Fatalf("addToFavoritesDB: %v", err)
				}
				if err := fs.removeFromFavoritesDB(ctx, "/a", "u1"); err != nil {
					t.Fatalf("removeFromFavoritesDB: %v", err)
				}
				var favorite int
				if err := fs.db.QueryRow(fs.q("SELECT favorite FROM user_interaction WHERE resource=? AND grantee=?"), "/a", "u1").Scan(&favorite); err != nil {
					t.Fatalf("reading the favorite: %v", err)
				}
				if favorite != 0 {
					t.Errorf("favorite is %d, want 0", favorite)
				}
			})

			t.Run("metadata", func(t *testing.T) {
				if err := fs.addToMetadataDB(ctx, "/a", "k", "v1"); err != nil {
					t.Fatalf("addToMetadataDB: %v", err)
				}
				if err := fs.addToMetadataDB(ctx, "/a", "k", "v2"); err != nil {
					t.Fatalf("addToMetadataDB: %v", err)
				}
				if got := readMetadata(t, fs, "/a"); got["k"] != "v2" {
					t.Errorf("got %v, want k=v2", got)
				}
				if err := fs.removeFromMetadataDB(ctx, "/a", "k"); err != nil {
					t.Fatalf("removeFromMetadataDB: %v", err)
				}
				if got := readMetadata(t, fs, "/a"); len(got) != 0 {
					t.Errorf("got %v, want no metadata", got)
				}
			})

			t.Run("references", func(t *testing.T) {
				if err := fs.addToReferencesDB(ctx, "/a", "/target1"); err != nil {
					t.Fatalf("addToReferencesDB: %v", err)
				}
				if err := fs.addToReferencesDB(ctx, "/a", "/target2"); err != nil {
					t.Fatalf("addToReferencesDB: %v", err)
				}
				target, err := fs.getReferenceEntry(ctx, "/a")
				if err != nil {
					t.Fatalf("getReferenceEntry: %v", err)
				}
				if target != "/target2" {
					t.Errorf("got target %q, want /target2", target)
				}
			})

			t.Run("recycle bin", func(t *testing.T) {
				if err := fs.addToRecycledDB(ctx, "key1", "/p"); err != nil {
					t.Fatalf("addToRecycledDB: %v", err)
				}
				path, err := fs.getRecycledEntry(ctx, "key1")
				if err != nil {
					t.Fatalf("getRecycledEntry: %v", err)
				}
				if path != "/p" {
					t.Errorf("got path %q, want /p", path)
				}
				if err := fs.removeFromRecycledDB(ctx, "key1"); err != nil {
					t.Fatalf("removeFromRecycledDB: %v", err)
				}
			})

			t.Run("copy", func(t *testing.T) {
				if err := fs.addToMetadataDB(ctx, "/from", "k", "v"); err != nil {
					t.Fatalf("addToMetadataDB: %v", err)
				}
				if err := fs.copyMD("/from", "/to"); err != nil {
					t.Fatalf("copyMD: %v", err)
				}
				if got := readMetadata(t, fs, "/to"); got["k"] != "v" {
					t.Errorf("got %v, want k=v", got)
				}
			})
		})
	}
}

// TestNewLocalFSWithPostgres makes sure the engine option reaches the store that
// the tree actually uses.
func TestNewLocalFSWithPostgres(t *testing.T) {
	conf := postgresConfig(t)

	lfs, err := NewLocalFS(conf)
	if err != nil {
		t.Fatalf("NewLocalFS: %v", err)
	}
	t.Cleanup(func() { lfs.Shutdown(context.Background()) })
	fs, ok := lfs.(*localfs)
	if !ok {
		t.Fatalf("NewLocalFS returned %T", lfs)
	}
	if fs.dialect != dialectPostgres {
		t.Fatalf("the store runs on dialect %d, want postgres", fs.dialect)
	}

	ctx := context.Background()
	if err := fs.addToMetadataDB(ctx, "/x", "k", "v"); err != nil {
		t.Fatalf("addToMetadataDB: %v", err)
	}
	if got := readMetadata(t, fs, "/x"); got["k"] != "v" {
		t.Errorf("got %v, want k=v", got)
	}
}

// TestTwoInstancesShareTheStore is the reason the store moved: two revad over one
// tree used to keep their grants and their metadata in a file each. Both now see
// what the other wrote.
func TestTwoInstancesShareTheStore(t *testing.T) {
	conf := postgresConfig(t)
	conf.DisableHome = true

	a, err := NewLocalFS(conf)
	if err != nil {
		t.Fatalf("NewLocalFS: %v", err)
	}
	t.Cleanup(func() { a.Shutdown(context.Background()) })
	b, err := NewLocalFS(conf)
	if err != nil {
		t.Fatalf("NewLocalFS: %v", err)
	}
	t.Cleanup(func() { b.Shutdown(context.Background()) })

	ctx := appctx.ContextSetUser(context.Background(), &userpb.User{
		Id: &userpb.UserId{OpaqueId: "einstein", Idp: "localhost", Type: userpb.UserType_USER_TYPE_PRIMARY},
	})

	file := path.Join(conf.DataDirectory, "shared.txt")
	if err := os.WriteFile(file, []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	ref := &provider.Reference{ResourceId: nil, Path: "/shared.txt"}

	if err := a.SetArbitraryMetadata(ctx, ref, &provider.ArbitraryMetadata{
		Metadata: map[string]string{"colour": "blue"},
	}); err != nil {
		t.Fatalf("SetArbitraryMetadata: %v", err)
	}

	md, err := b.GetMD(ctx, ref, []string{"*"})
	if err != nil {
		t.Fatalf("GetMD: %v", err)
	}
	if got := md.GetArbitraryMetadata().GetMetadata()["colour"]; got != "blue" {
		t.Errorf("the second instance reads colour=%q, want blue", got)
	}
}

func readACLs(t *testing.T, fs *localfs, resource string) map[string]string {
	t.Helper()

	rows, err := fs.getACLs(context.Background(), resource)
	if err != nil {
		t.Fatalf("getACLs: %v", err)
	}
	defer rows.Close()

	got := map[string]string{}
	for rows.Next() {
		var grantee, role string
		if err := rows.Scan(&grantee, &role); err != nil {
			t.Fatalf("scanning a grant: %v", err)
		}
		got[grantee] = role
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("reading the grants: %v", err)
	}
	return got
}

func readMetadata(t *testing.T, fs *localfs, resource string) map[string]string {
	t.Helper()

	rows, err := fs.getMetadata(context.Background(), resource)
	if err != nil {
		t.Fatalf("getMetadata: %v", err)
	}
	defer rows.Close()

	got := map[string]string{}
	for rows.Next() {
		var key, value string
		if err := rows.Scan(&key, &value); err != nil {
			t.Fatalf("scanning a metadata entry: %v", err)
		}
		got[key] = value
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("reading the metadata: %v", err)
	}
	return got
}
