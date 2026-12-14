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
	"net"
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
	"github.com/go-sql-driver/mysql"
)

// postgresConfig reads the test server from REVA_TEST_POSTGRES_DSN and gives the
// test a database of its own, so it never touches the tables of that server.
func postgresConfig(t *testing.T) *Config {
	t.Helper()

	dsn := os.Getenv("REVA_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("set REVA_TEST_POSTGRES_DSN to run the postgres store tests")
	}
	host, port, username, password, err := parsePostgresDSN(dsn)
	if err != nil {
		t.Fatalf("parsing REVA_TEST_POSTGRES_DSN: %v", err)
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
		DBUsername:  username,
		DBPassword:  password,
		DBHost:      host,
		DBPort:      port,
		DBName:      name,
	}
}

// parsePostgresDSN extracts the connection options from a libpq connection
// string, in either URI form (postgres://user:pass@host:port/db) or keyword
// form (host=... user=... password=... port=...).
func parsePostgresDSN(dsn string) (host string, port int, username, password string, err error) {
	port = 5432
	if strings.HasPrefix(dsn, "postgres://") || strings.HasPrefix(dsn, "postgresql://") {
		u, perr := url.Parse(dsn)
		if perr != nil {
			return "", 0, "", "", perr
		}
		username = u.User.Username()
		password, _ = u.User.Password()
		host = u.Hostname()
		if p := u.Port(); p != "" {
			if port, err = strconv.Atoi(p); err != nil {
				return "", 0, "", "", fmt.Errorf("port %q: %w", p, err)
			}
		}
		return host, port, username, password, nil
	}

	kv, err := parseKeywordDSN(dsn)
	if err != nil {
		return "", 0, "", "", err
	}
	if h := kv["host"]; h != "" {
		host = strings.Split(h, ",")[0]
	}
	if p := kv["port"]; p != "" {
		if port, err = strconv.Atoi(p); err != nil {
			return "", 0, "", "", fmt.Errorf("port %q: %w", p, err)
		}
	}
	return host, port, kv["user"], kv["password"], nil
}

// parseKeywordDSN splits a libpq keyword/value string. Values may be single
// quoted and may contain backslash escapes.
func parseKeywordDSN(dsn string) (map[string]string, error) {
	kv := map[string]string{}
	for i := 0; i < len(dsn); {
		for i < len(dsn) && isDSNSpace(dsn[i]) {
			i++
		}
		if i == len(dsn) {
			break
		}
		start := i
		for i < len(dsn) && dsn[i] != '=' && !isDSNSpace(dsn[i]) {
			i++
		}
		if i == len(dsn) || dsn[i] != '=' {
			return nil, fmt.Errorf("malformed connection string near %q", dsn[start:])
		}
		key := dsn[start:i]
		i++

		var value strings.Builder
		if i < len(dsn) && dsn[i] == '\'' {
			i++
			closed := false
			for i < len(dsn) && !closed {
				switch dsn[i] {
				case '\\':
					if i+1 == len(dsn) {
						return nil, fmt.Errorf("unterminated escape in %q", key)
					}
					value.WriteByte(dsn[i+1])
					i += 2
				case '\'':
					closed = true
					i++
				default:
					value.WriteByte(dsn[i])
					i++
				}
			}
			if !closed {
				return nil, fmt.Errorf("unterminated quoted value for %q", key)
			}
		} else {
			for i < len(dsn) && !isDSNSpace(dsn[i]) {
				if dsn[i] == '\\' && i+1 < len(dsn) {
					value.WriteByte(dsn[i+1])
					i += 2
					continue
				}
				value.WriteByte(dsn[i])
				i++
			}
		}
		kv[key] = value.String()
	}
	return kv, nil
}

func isDSNSpace(b byte) bool {
	return b == ' ' || b == '\t' || b == '\n' || b == '\r'
}

func TestParsePostgresDSN(t *testing.T) {
	tests := []struct {
		name     string
		dsn      string
		host     string
		port     int
		username string
		password string
	}{
		{
			name:     "uri",
			dsn:      "postgres://reva:s3cret@db.example:5433/reva?sslmode=disable",
			host:     "db.example",
			port:     5433,
			username: "reva",
			password: "s3cret",
		},
		{
			name:     "keyword",
			dsn:      "host=localhost user=reva password=s3cret port=5433 dbname=reva sslmode=disable",
			host:     "localhost",
			port:     5433,
			username: "reva",
			password: "s3cret",
		},
		{
			name:     "keyword with quoted password",
			dsn:      `host=localhost user=reva password='s3 cret' dbname=reva`,
			host:     "localhost",
			port:     5432,
			username: "reva",
			password: "s3 cret",
		},
		{
			name:     "keyword defaults",
			dsn:      "user=reva dbname=reva",
			port:     5432,
			username: "reva",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			host, port, username, password, err := parsePostgresDSN(tt.dsn)
			if err != nil {
				t.Fatalf("parsePostgresDSN: %v", err)
			}
			if host != tt.host || port != tt.port || username != tt.username || password != tt.password {
				t.Errorf("got host=%q port=%d user=%q password=%q, want host=%q port=%d user=%q password=%q",
					host, port, username, password, tt.host, tt.port, tt.username, tt.password)
			}
		})
	}
}

// mysqlConfig reads the test server from REVA_TEST_MYSQL_DSN and gives the test
// a database of its own, so it never touches the tables of that server.
func mysqlConfig(t *testing.T) *Config {
	t.Helper()

	dsn := os.Getenv("REVA_TEST_MYSQL_DSN")
	if dsn == "" {
		t.Skip("set REVA_TEST_MYSQL_DSN to run the mysql store tests")
	}
	cfg, err := mysql.ParseDSN(dsn)
	if err != nil {
		t.Fatalf("parsing REVA_TEST_MYSQL_DSN: %v", err)
	}
	adminCfg := *cfg
	adminCfg.DBName = ""
	admin, err := sql.Open("mysql", adminCfg.FormatDSN())
	if err != nil {
		t.Fatal(err)
	}
	name := fmt.Sprintf("reva_localfs_%d", time.Now().UnixNano())
	if _, err := admin.Exec("CREATE DATABASE `" + name + "`"); err != nil {
		admin.Close()
		t.Fatalf("creating the database: %v", err)
	}
	t.Cleanup(func() {
		if _, err := admin.Exec("DROP DATABASE `" + name + "`"); err != nil {
			t.Errorf("dropping the database: %v", err)
		}
		admin.Close()
	})

	host, port := "127.0.0.1", 3306
	if cfg.Addr != "" {
		if h, p, err := net.SplitHostPort(cfg.Addr); err == nil {
			host = h
			if v, err := strconv.Atoi(p); err == nil {
				port = v
			}
		}
	}
	return &Config{
		Root:        t.TempDir(),
		DisableHome: true,
		DBEngine:    "mysql",
		DBUsername:  cfg.User,
		DBPassword:  cfg.Passwd,
		DBHost:      host,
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
	if engine == "mysql" {
		conf = mysqlConfig(t)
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

	fs = &localfs{dialect: dialectMySQL}
	if got := fs.q(query); got != query {
		t.Errorf("mysql statement changed: %q", got)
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
// every engine: sqlite takes ?, postgres takes $1..$n and double quotes, mysql
// takes ? and backquotes.
func TestStoreRoundTrip(t *testing.T) {
	for _, engine := range []string{"sqlite", "postgres", "mysql"} {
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
				// A favorite row has no ACL role; the column default must keep
				// the scan in getACLs working.
				if err := fs.addToFavoritesDB(ctx, "/fav", "u9"); err != nil {
					t.Fatalf("addToFavoritesDB: %v", err)
				}
				if got := readACLs(t, fs, "/fav"); got["u9"] != "" {
					t.Errorf("favorite row role = %q, want the empty default", got["u9"])
				}
				var favorite int
				if err := fs.db.QueryRow(fs.q("SELECT favorite FROM user_interaction WHERE resource=? AND grantee=?"), "/a", "u1").Scan(&favorite); err != nil {
					t.Fatalf("reading the favorite: %v", err)
				}
				if favorite != 0 {
					t.Errorf("favorite is %d, want 0", favorite)
				}
			})

			t.Run("null_role", func(t *testing.T) {
				if _, err := fs.db.Exec(fs.q("INSERT INTO user_interaction (resource, grantee, role) VALUES (?, ?, NULL)"), "/nullrole", "u8"); err != nil {
					t.Fatalf("inserting a null role: %v", err)
				}
				if got := readACLs(t, fs, "/nullrole"); got["u8"] != "" {
					t.Errorf("null role = %q, want the empty default", got["u8"])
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
				if err := fs.addToMetadataDB(ctx, "/from/child", "k", "v"); err != nil {
					t.Fatalf("addToMetadataDB child: %v", err)
				}
				if err := fs.copyMD("/from", "/to"); err != nil {
					t.Fatalf("copyMD: %v", err)
				}
				if got := readMetadata(t, fs, "/to"); got["k"] != "v" {
					t.Errorf("got %v, want k=v", got)
				}
				if got := readMetadata(t, fs, "/to/child"); got["k"] != "v" {
					t.Errorf("child got %v, want k=v", got)
				}
			})

			t.Run("version_ids", func(t *testing.T) {
				id, err := fs.ensureVersionID(ctx, "/v")
				if err != nil {
					t.Fatalf("ensureVersionID: %v", err)
				}
				got, ok, err := fs.getVersionID(ctx, "/v")
				if err != nil || !ok {
					t.Fatalf("getVersionID: %v ok=%v", err, ok)
				}
				if got != id {
					t.Errorf("id = %q, want %q", got, id)
				}
				if again, err := fs.ensureVersionID(ctx, "/v"); err != nil || again != id {
					t.Fatalf("second ensureVersionID = %q, %v; want %q", again, err, id)
				}
				childID, err := fs.ensureVersionID(ctx, "/v/child")
				if err != nil {
					t.Fatalf("ensureVersionID child: %v", err)
				}
				if err := fs.moveVersionID(ctx, "/v", "/w"); err != nil {
					t.Fatalf("moveVersionID: %v", err)
				}
				if _, ok, err := fs.getVersionID(ctx, "/v"); err != nil || ok {
					t.Fatalf("old resource still has an id (err=%v, ok=%v)", err, ok)
				}
				moved, ok, err := fs.getVersionID(ctx, "/w")
				if err != nil || !ok || moved != id {
					t.Fatalf("moved id = %q ok=%v err=%v, want %q", moved, ok, err, id)
				}
				childMoved, ok, err := fs.getVersionID(ctx, "/w/child")
				if err != nil || !ok || childMoved != childID {
					t.Fatalf("child moved id = %q ok=%v err=%v, want %q", childMoved, ok, err, childID)
				}
				if err := fs.removeVersionID(ctx, "/w"); err != nil {
					t.Fatalf("removeVersionID: %v", err)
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
