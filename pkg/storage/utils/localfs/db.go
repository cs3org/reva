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
	"path"
	"strconv"
	"strings"

	"github.com/cs3org/reva/v3/cmd/revad/pkg/config"
	"github.com/cs3org/reva/v3/pkg/sharedconf"
	// Provides the database drivers of the store.
	_ "github.com/lib/pq"
	_ "github.com/glebarez/go-sqlite"
	"github.com/pkg/errors"
)

// dbDialect selects the SQL flavour. PostgreSQL rejects the ? placeholder and
// the backquoted identifier, so the statements are rewritten for it.
type dbDialect int

const (
	dialectSQLite dbDialect = iota
	dialectPostgres
)

const (
	// The store answers one short query at a time per request; a handful of
	// connections covers the concurrent Stat calls and bounds what an abandoned
	// result set can hold.
	maxOpenConns = 8
	maxIdleConns = 8
)

// openDB opens the database that holds the ACLs, the favorites, the metadata,
// the share references and the recycle bin of the tree. When the engine is unset
// it follows the shared engine, so a deployment that moves [shared] to postgres
// moves localfs too; an unset or sqlite engine keeps the file next to the tree.
func openDB(c *Config) (dbDialect, *sql.DB, error) {
	engine := c.DBEngine
	if engine == "" {
		engine = sharedconf.GetDBInfo(config.Database{}).Engine
	}

	if engine == "" || engine == "sqlite" {
		db, err := initializeSQLiteDB(c)
		if err != nil {
			return dialectSQLite, nil, err
		}
		return dialectSQLite, db, nil
	}
	if engine != "postgres" {
		return dialectSQLite, nil, fmt.Errorf("localfs: unsupported database engine: %s", engine)
	}

	db, err := initializePostgresDB(sharedconf.GetDBInfo(config.Database{
		Engine:     engine,
		DBUsername: c.DBUsername,
		DBPassword: c.DBPassword,
		DBHost:     c.DBHost,
		DBPort:     c.DBPort,
		DBName:     c.DBName,
	}))
	if err != nil {
		return dialectPostgres, nil, err
	}
	return dialectPostgres, db, nil
}

func setPoolLimits(db *sql.DB) {
	db.SetMaxOpenConns(maxOpenConns)
	db.SetMaxIdleConns(maxIdleConns)
}

func initializeSQLiteDB(c *Config) (*sql.DB, error) {
	dbName := "localfs.db"
	if !c.DisableHome {
		dbName = "localhomefs.db"
	}
	db, err := sql.Open("sqlite", path.Join(c.Root, dbName))
	if err != nil {
		return nil, errors.Wrap(err, "localfs: error opening DB connection")
	}
	if err := migrate(db, dialectSQLite); err != nil {
		db.Close()
		return nil, err
	}
	setPoolLimits(db)
	return db, nil
}

// postgresDSN builds a libpq keyword/value connection string. libpq drops a
// parameter whose unquoted value is empty, so an empty password used to swallow
// the dbname that follows it and connect to the database named after the user.
func postgresDSN(info config.Database) string {
	fields := []string{
		"host=" + pqValue(info.DBHost),
		fmt.Sprintf("port=%d", info.DBPort),
		"user=" + pqValue(info.DBUsername),
		"dbname=" + pqValue(info.DBName),
		"sslmode=disable",
	}
	if info.DBPassword != "" {
		fields = append(fields, "password="+pqValue(info.DBPassword))
	}
	return strings.Join(fields, " ")
}

func pqValue(v string) string {
	v = strings.ReplaceAll(v, `\`, `\\`)
	v = strings.ReplaceAll(v, "'", `\'`)
	return "'" + v + "'"
}

func initializePostgresDB(info config.Database) (*sql.DB, error) {
	db, err := sql.Open("postgres", postgresDSN(info))
	if err != nil {
		return nil, errors.Wrap(err, "localfs: error opening postgres DB connection")
	}
	if err := migrate(db, dialectPostgres); err != nil {
		db.Close()
		return nil, err
	}
	setPoolLimits(db)
	return db, nil
}

func migrate(db *sql.DB, dialect dbDialect) error {
	for _, stmt := range schema(dialect) {
		if _, err := db.Exec(stmt); err != nil {
			return errors.Wrap(err, "localfs: error creating the tables")
		}
	}
	return nil
}

// schema returns the DDL of the store. PostgreSQL takes the same TEXT keys and
// INTEGER favorite as sqlite, but it rejects the unquoted key and value columns
// that sqlite tolerates, so they are quoted on both.
func schema(dialect dbDialect) []string {
	if dialect == dialectPostgres {
		return []string{
			`CREATE TABLE IF NOT EXISTS recycled_entries (key TEXT PRIMARY KEY, path TEXT)`,
			`CREATE TABLE IF NOT EXISTS user_interaction (resource TEXT, grantee TEXT, role TEXT DEFAULT '', favorite INTEGER DEFAULT 0, PRIMARY KEY (resource, grantee))`,
			`CREATE TABLE IF NOT EXISTS metadata (resource TEXT, "key" TEXT, "value" TEXT, PRIMARY KEY (resource, "key"))`,
			`CREATE TABLE IF NOT EXISTS share_references (resource TEXT PRIMARY KEY, target TEXT)`,
		}
	}
	return []string{
		"CREATE TABLE IF NOT EXISTS recycled_entries (key TEXT PRIMARY KEY, path TEXT)",
		"CREATE TABLE IF NOT EXISTS user_interaction (resource TEXT, grantee TEXT, role TEXT DEFAULT '', favorite INTEGER DEFAULT 0, PRIMARY KEY (resource, grantee))",
		"CREATE TABLE IF NOT EXISTS metadata (resource TEXT, `key` TEXT, `value` TEXT, PRIMARY KEY (resource, `key`))",
		"CREATE TABLE IF NOT EXISTS share_references (resource TEXT PRIMARY KEY, target TEXT)",
	}
}

// q adapts a statement to the dialect of the connection. The statements are
// written for sqlite, which takes the ? placeholder and the backquoted
// identifier; postgres wants $1..$n and double quotes.
func (fs *localfs) q(query string) string {
	if fs.dialect != dialectPostgres {
		return query
	}
	query = strings.ReplaceAll(query, "`", `"`)
	var b strings.Builder
	b.Grow(len(query) + 8)
	n := 0
	for i := 0; i < len(query); i++ {
		if query[i] != '?' {
			b.WriteByte(query[i])
			continue
		}
		n++
		b.WriteByte('$')
		b.WriteString(strconv.Itoa(n))
	}
	return b.String()
}

func (fs *localfs) addToRecycledDB(ctx context.Context, key, fileName string) error {
	stmt, err := fs.db.Prepare(fs.q("INSERT INTO recycled_entries VALUES (?, ?)"))
	if err != nil {
		return errors.Wrap(err, "localfs: error preparing statement")
	}
	defer stmt.Close()
	_, err = stmt.Exec(key, fileName)
	if err != nil {
		return errors.Wrap(err, "localfs: error executing insert statement")
	}
	return nil
}

func (fs *localfs) getRecycledEntry(ctx context.Context, key string) (string, error) {
	var filePath string
	err := fs.db.QueryRow(fs.q("SELECT path FROM recycled_entries WHERE key=?"), key).Scan(&filePath)
	if err != nil {
		return "", err
	}
	return filePath, nil
}

func (fs *localfs) removeFromRecycledDB(ctx context.Context, key string) error {
	stmt, err := fs.db.Prepare(fs.q("DELETE FROM recycled_entries WHERE key=?"))
	if err != nil {
		return errors.Wrap(err, "localfs: error preparing statement")
	}
	defer stmt.Close()
	_, err = stmt.Exec(key)
	if err != nil {
		return errors.Wrap(err, "localfs: error executing delete statement")
	}
	return nil
}

func (fs *localfs) addToACLDB(ctx context.Context, resource, grantee, role string) error {
	stmt, err := fs.db.Prepare(fs.q("INSERT INTO user_interaction (resource, grantee, role) VALUES (?, ?, ?) ON CONFLICT(resource, grantee) DO UPDATE SET role=?"))
	if err != nil {
		return errors.Wrap(err, "localfs: error preparing statement")
	}
	defer stmt.Close()
	_, err = stmt.Exec(resource, grantee, role, role)
	if err != nil {
		return errors.Wrap(err, "localfs: error executing insert statement")
	}
	return nil
}

func (fs *localfs) getACLs(ctx context.Context, resource string) (*sql.Rows, error) {
	grants, err := fs.db.Query(fs.q("SELECT grantee, role FROM user_interaction WHERE resource=?"), resource)
	if err != nil {
		return nil, err
	}
	return grants, nil
}

func (fs *localfs) removeFromACLDB(ctx context.Context, resource, grantee string) error {
	stmt, err := fs.db.Prepare(fs.q("UPDATE user_interaction SET role='' WHERE resource=? AND grantee=?"))
	if err != nil {
		return errors.Wrap(err, "localfs: error preparing statement")
	}
	defer stmt.Close()
	_, err = stmt.Exec(resource, grantee)
	if err != nil {
		return errors.Wrap(err, "localfs: error executing delete statement")
	}
	return nil
}

func (fs *localfs) addToFavoritesDB(ctx context.Context, resource, grantee string) error {
	stmt, err := fs.db.Prepare(fs.q("INSERT INTO user_interaction (resource, grantee, favorite) VALUES (?, ?, 1) ON CONFLICT(resource, grantee) DO UPDATE SET favorite=1"))
	if err != nil {
		return errors.Wrap(err, "localfs: error preparing statement")
	}
	defer stmt.Close()
	_, err = stmt.Exec(resource, grantee)
	if err != nil {
		return errors.Wrap(err, "localfs: error executing insert statement")
	}
	return nil
}

func (fs *localfs) removeFromFavoritesDB(ctx context.Context, resource, grantee string) error {
	stmt, err := fs.db.Prepare(fs.q("UPDATE user_interaction SET favorite=0 WHERE resource=? AND grantee=?"))
	if err != nil {
		return errors.Wrap(err, "localfs: error preparing statement")
	}
	defer stmt.Close()
	_, err = stmt.Exec(resource, grantee)
	if err != nil {
		return errors.Wrap(err, "localfs: error executing delete statement")
	}
	return nil
}

func (fs *localfs) addToMetadataDB(ctx context.Context, resource, key, value string) error {
	stmt, err := fs.db.Prepare(fs.q("INSERT INTO metadata (resource, `key`, `value`) VALUES (?, ?, ?) ON CONFLICT(resource, `key`) DO UPDATE SET `value`=?"))
	if err != nil {
		return errors.Wrap(err, "localfs: error preparing statement")
	}
	defer stmt.Close()
	_, err = stmt.Exec(resource, key, value, value)
	if err != nil {
		return errors.Wrap(err, "localfs: error executing insert statement")
	}
	return nil
}

func (fs *localfs) removeFromMetadataDB(ctx context.Context, resource, key string) error {
	stmt, err := fs.db.Prepare(fs.q("DELETE FROM metadata WHERE resource=? AND `key`=?"))
	if err != nil {
		return errors.Wrap(err, "localfs: error preparing statement")
	}
	defer stmt.Close()
	_, err = stmt.Exec(resource, key)
	if err != nil {
		return errors.Wrap(err, "localfs: error executing delete statement")
	}
	return nil
}

func (fs *localfs) getMetadata(ctx context.Context, resource string) (*sql.Rows, error) {
	grants, err := fs.db.Query(fs.q("SELECT `key`, `value` FROM metadata WHERE resource=?"), resource)
	if err != nil {
		return nil, err
	}
	return grants, nil
}

func (fs *localfs) addToReferencesDB(ctx context.Context, resource, target string) error {
	stmt, err := fs.db.Prepare(fs.q("INSERT INTO share_references (resource, target) VALUES (?, ?) ON CONFLICT(resource) DO UPDATE SET target=?"))
	if err != nil {
		return errors.Wrap(err, "localfs: error preparing statement")
	}
	defer stmt.Close()
	_, err = stmt.Exec(resource, target, target)
	if err != nil {
		return errors.Wrap(err, "localfs: error executing insert statement")
	}
	return nil
}

func (fs *localfs) getReferenceEntry(ctx context.Context, resource string) (string, error) {
	var target string
	err := fs.db.QueryRow(fs.q("SELECT target FROM share_references WHERE resource=?"), resource).Scan(&target)
	if err != nil {
		return "", err
	}
	return target, nil
}

func (fs *localfs) copyMD(s string, t string) (err error) {
	stmt, err := fs.db.Prepare(fs.q("UPDATE user_interaction SET resource=? WHERE resource=?"))
	if err != nil {
		return errors.Wrap(err, "localfs: error preparing statement")
	}
	defer stmt.Close()
	_, err = stmt.Exec(t, s)
	if err != nil {
		return errors.Wrap(err, "localfs: error executing update statement")
	}

	stmt, err = fs.db.Prepare(fs.q("UPDATE metadata SET resource=? WHERE resource=?"))
	if err != nil {
		return errors.Wrap(err, "localfs: error preparing statement")
	}
	defer stmt.Close()
	_, err = stmt.Exec(t, s)
	if err != nil {
		return errors.Wrap(err, "localfs: error executing update statement")
	}

	stmt, err = fs.db.Prepare(fs.q("UPDATE share_references SET resource=? WHERE resource=?"))
	if err != nil {
		return errors.Wrap(err, "localfs: error preparing statement")
	}
	defer stmt.Close()
	_, err = stmt.Exec(t, s)
	if err != nil {
		return errors.Wrap(err, "localfs: error executing update statement")
	}
	return nil
}
