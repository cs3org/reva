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

	_ "github.com/glebarez/go-sqlite"
	_ "github.com/go-sql-driver/mysql"
	"github.com/google/uuid"
	"github.com/pkg/errors"

	"github.com/cs3org/reva/v3/cmd/revad/pkg/config"
	"github.com/cs3org/reva/v3/pkg/sharedconf"
	// Provides the database drivers of the store.
	_ "github.com/lib/pq"
)

// dbDialect selects the SQL flavour. PostgreSQL rejects the ? placeholder and
// the backquoted identifier, so the statements are rewritten for it.
type dbDialect int

const (
	dialectSQLite dbDialect = iota
	dialectPostgres
	dialectMySQL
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
	if engine == "mysql" {
		db, err := initializeMySQLDB(sharedconf.GetDBInfo(config.Database{
			Engine:     engine,
			DBUsername: c.DBUsername,
			DBPassword: c.DBPassword,
			DBHost:     c.DBHost,
			DBPort:     c.DBPort,
			DBName:     c.DBName,
		}))
		if err != nil {
			return dialectMySQL, nil, err
		}
		return dialectMySQL, db, nil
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

func initializeMySQLDB(info config.Database) (*sql.DB, error) {
	dsn := fmt.Sprintf("%s:%s@tcp(%s:%d)/%s?parseTime=true",
		info.DBUsername, info.DBPassword, info.DBHost, info.DBPort, info.DBName)
	db, err := sql.Open("mysql", dsn)
	if err != nil {
		return nil, errors.Wrap(err, "localfs: error opening mysql DB connection")
	}
	if err := migrate(db, dialectMySQL); err != nil {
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
	if dialect == dialectMySQL {
		for _, stmt := range mysqlMigrations() {
			if _, err := db.Exec(stmt); err != nil {
				return errors.Wrap(err, "localfs: error migrating the tables")
			}
		}
	}
	return nil
}

// mysqlMigrations widens the resource columns of a store created before the
// keys became byte-exact VARBINARY columns.
func mysqlMigrations() []string {
	return []string{
		"ALTER TABLE user_interaction MODIFY resource VARBINARY(1024) NOT NULL, MODIFY grantee VARBINARY(512) NOT NULL",
		"ALTER TABLE metadata MODIFY resource VARBINARY(1024) NOT NULL, MODIFY `key` VARBINARY(255) NOT NULL",
		"ALTER TABLE share_references MODIFY resource VARBINARY(1024) NOT NULL",
		"ALTER TABLE version_ids MODIFY resource VARBINARY(1024) NOT NULL",
		"ALTER TABLE resource_locks MODIFY resource VARBINARY(1024) NOT NULL, MODIFY lock_id VARBINARY(255) NOT NULL",
	}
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
			`CREATE TABLE IF NOT EXISTS version_ids (resource TEXT PRIMARY KEY, id TEXT)`,
			`CREATE TABLE IF NOT EXISTS version_metadata (version_id TEXT, version_key TEXT, "key" TEXT, "value" TEXT, PRIMARY KEY (version_id, version_key, "key"))`,
			`CREATE TABLE IF NOT EXISTS resource_locks (resource TEXT NOT NULL, lock_id TEXT NOT NULL, lock_json TEXT NOT NULL, expires_at BIGINT NOT NULL, PRIMARY KEY (resource, lock_id))`,
		}
	}
	if dialect == dialectMySQL {
		return []string{
			"CREATE TABLE IF NOT EXISTS recycled_entries (`key` VARCHAR(255) PRIMARY KEY, path TEXT)",
			"CREATE TABLE IF NOT EXISTS user_interaction (resource VARBINARY(1024), grantee VARBINARY(512), role VARCHAR(255) DEFAULT '', favorite INT DEFAULT 0, PRIMARY KEY (resource, grantee))",
			"CREATE TABLE IF NOT EXISTS metadata (resource VARBINARY(1024), `key` VARBINARY(255), `value` TEXT, PRIMARY KEY (resource, `key`))",
			"CREATE TABLE IF NOT EXISTS share_references (resource VARBINARY(1024) PRIMARY KEY, target TEXT)",
			"CREATE TABLE IF NOT EXISTS version_ids (resource VARBINARY(1024) PRIMARY KEY, id VARCHAR(255))",
			"CREATE TABLE IF NOT EXISTS version_metadata (version_id VARBINARY(255), version_key VARBINARY(255), `key` VARBINARY(255), `value` TEXT, PRIMARY KEY (version_id, version_key, `key`))",
			"CREATE TABLE IF NOT EXISTS resource_locks (resource VARBINARY(1024) NOT NULL, lock_id VARBINARY(255) NOT NULL, lock_json TEXT NOT NULL, expires_at BIGINT NOT NULL, PRIMARY KEY (resource, lock_id))",
		}
	}
	return []string{
		"CREATE TABLE IF NOT EXISTS recycled_entries (key TEXT PRIMARY KEY, path TEXT)",
		"CREATE TABLE IF NOT EXISTS user_interaction (resource TEXT, grantee TEXT, role TEXT DEFAULT '', favorite INTEGER DEFAULT 0, PRIMARY KEY (resource, grantee))",
		"CREATE TABLE IF NOT EXISTS metadata (resource TEXT, `key` TEXT, `value` TEXT, PRIMARY KEY (resource, `key`))",
		"CREATE TABLE IF NOT EXISTS share_references (resource TEXT PRIMARY KEY, target TEXT)",
		"CREATE TABLE IF NOT EXISTS version_ids (resource TEXT PRIMARY KEY, id TEXT)",
		"CREATE TABLE IF NOT EXISTS version_metadata (version_id TEXT, version_key TEXT, `key` TEXT, `value` TEXT, PRIMARY KEY (version_id, version_key, `key`))",
		"CREATE TABLE IF NOT EXISTS resource_locks (resource TEXT NOT NULL, lock_id TEXT NOT NULL, lock_json TEXT NOT NULL, expires_at INTEGER NOT NULL, PRIMARY KEY (resource, lock_id))",
	}
}

// sql picks the statement for the connection's dialect. PostgreSQL shares
// the SQLite statements because both implement the standard ON CONFLICT
// upsert clause.
func (fs *localfs) sql(sqliteStmt, mysqlStmt string) string {
	if fs.dialect == dialectMySQL {
		return mysqlStmt
	}
	return sqliteStmt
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
	err := fs.db.QueryRow(fs.q("SELECT path FROM recycled_entries WHERE `key`=?"), key).Scan(&filePath)
	if err != nil {
		return "", err
	}
	return filePath, nil
}

func (fs *localfs) removeFromRecycledDB(ctx context.Context, key string) error {
	stmt, err := fs.db.Prepare(fs.q("DELETE FROM recycled_entries WHERE `key`=?"))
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

// getVersionID returns the stable id that keys the versions of a resource.
// The id is stored in the database, so it survives overwrites (which create a
// new inode) and renames (copyMD moves the row).
func (fs *localfs) getVersionID(ctx context.Context, resource string) (string, bool, error) {
	var id string
	err := fs.db.QueryRow(fs.q("SELECT id FROM version_ids WHERE resource=?"), resource).Scan(&id)
	if err == sql.ErrNoRows {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return id, true, nil
}

// ensureVersionID returns the stable id of a resource, creating it on first
// use.
func (fs *localfs) ensureVersionID(ctx context.Context, resource string) (string, error) {
	if id, ok, err := fs.getVersionID(ctx, resource); err != nil {
		return "", err
	} else if ok {
		return id, nil
	}
	id := uuid.New().String()
	stmt := fs.sql(
		"INSERT INTO version_ids (resource, id) VALUES (?, ?) ON CONFLICT(resource) DO NOTHING",
		"INSERT INTO version_ids (resource, id) VALUES (?, ?) ON DUPLICATE KEY UPDATE resource=resource",
	)
	if _, err := fs.db.Exec(fs.q(stmt), resource, id); err != nil {
		return "", errors.Wrap(err, "localfs: error storing version id")
	}
	// Another writer may have inserted the row first; use the stored id.
	stored, ok, err := fs.getVersionID(ctx, resource)
	if err != nil {
		return "", err
	}
	if !ok {
		return "", errors.New("localfs: version id disappeared after insert")
	}
	if err := fs.adoptLegacyVersions(ctx, resource, stored); err != nil {
		return "", err
	}
	return stored, nil
}

func (fs *localfs) removeVersionID(ctx context.Context, resource string) error {
	_, err := fs.db.Exec(fs.q("DELETE FROM version_ids WHERE resource=?"), resource)
	if err != nil {
		return errors.Wrap(err, "localfs: error removing version id")
	}
	return nil
}

func (fs *localfs) moveVersionID(ctx context.Context, oldResource, newResource string) error {
	if err := fs.removeVersionID(ctx, newResource); err != nil {
		return err
	}
	return fs.moveResourceRows("version_ids", oldResource, newResource)
}

// aclIdentity drops the idp from an ACL grantee key. localfs lays users out by
// username, so the idp is not part of a user's identity here, and callers do not
// always know it: the share manager stores only the username, so a revoke
// arrives as "u:marie:primary@" while the grant was written as
// "u:marie:primary@https://idp.example.test". Matching on the identity keeps
// add, remove and resolution in agreement.
func aclIdentity(grantee string) string {
	if i := strings.LastIndex(grantee, "@"); i >= 0 {
		return grantee[:i]
	}
	return grantee
}

// aclIdentityArgs returns the length and prefix arguments used to match every
// row that belongs to the same identity as grantee.
func aclIdentityArgs(grantee string) (int64, string) {
	identity := aclIdentity(grantee)
	return int64(len(identity) + 1), identity + "@"
}

func (fs *localfs) addToACLDB(ctx context.Context, resource, grantee, role string) error {
	stmt, err := fs.db.Prepare(fs.q(fs.sql(
		"INSERT INTO user_interaction (resource, grantee, role) VALUES (?, ?, ?) ON CONFLICT(resource, grantee) DO UPDATE SET role=?",
		"INSERT INTO user_interaction (resource, grantee, role) VALUES (?, ?, ?) ON DUPLICATE KEY UPDATE role=?",
	)))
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
	// MySQL leaves role NULL on a favorite-only row; COALESCE keeps the scan working.
	grants, err := fs.db.Query(fs.q("SELECT grantee, COALESCE(role, '') FROM user_interaction WHERE resource=?"), resource)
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
	stmt, err := fs.db.Prepare(fs.q(fs.sql(
		"INSERT INTO user_interaction (resource, grantee, favorite) VALUES (?, ?, 1) ON CONFLICT(resource, grantee) DO UPDATE SET favorite=1",
		"INSERT INTO user_interaction (resource, grantee, favorite) VALUES (?, ?, 1) ON DUPLICATE KEY UPDATE favorite=1",
	)))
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
	stmt, err := fs.db.Prepare(fs.q(fs.sql(
		"INSERT INTO metadata (resource, `key`, `value`) VALUES (?, ?, ?) ON CONFLICT(resource, `key`) DO UPDATE SET `value`=?",
		"INSERT INTO metadata (resource, `key`, `value`) VALUES (?, ?, ?) ON DUPLICATE KEY UPDATE `value`=?",
	)))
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

// setVersionMetadata stores one key/value pair for a revision. The revision is
// identified by the resource's stable version id and the version key (the file
// name without the leading "v").
func (fs *localfs) setVersionMetadata(ctx context.Context, versionID, versionKey, key, value string) error {
	stmt := fs.sql(
		"INSERT INTO version_metadata (version_id, version_key, `key`, `value`) VALUES (?, ?, ?, ?) ON CONFLICT(version_id, version_key, `key`) DO UPDATE SET `value`=?",
		"INSERT INTO version_metadata (version_id, version_key, `key`, `value`) VALUES (?, ?, ?, ?) ON DUPLICATE KEY UPDATE `value`=?",
	)
	if _, err := fs.db.Exec(fs.q(stmt), versionID, versionKey, key, value, value); err != nil {
		return errors.Wrap(err, "localfs: error storing version metadata")
	}
	return nil
}

// getVersionMetadata returns the metadata of one revision, keyed by the
// version metadata key.
func (fs *localfs) getVersionMetadata(ctx context.Context, versionID, versionKey string) (map[string]string, error) {
	rows, err := fs.db.Query(fs.q("SELECT `key`, `value` FROM version_metadata WHERE version_id=? AND version_key=?"), versionID, versionKey)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	md := map[string]string{}
	for rows.Next() {
		var key, value string
		if err := rows.Scan(&key, &value); err != nil {
			return nil, err
		}
		md[key] = value
	}
	return md, rows.Err()
}

// deleteVersionMetadata removes every metadata row of a resource's revisions.
func (fs *localfs) deleteVersionMetadata(ctx context.Context, versionID string) error {
	if _, err := fs.db.Exec(fs.q("DELETE FROM version_metadata WHERE version_id=?"), versionID); err != nil {
		return errors.Wrap(err, "localfs: error deleting version metadata")
	}
	return nil
}

func (fs *localfs) addToReferencesDB(ctx context.Context, resource, target string) error {
	stmt, err := fs.db.Prepare(fs.q(fs.sql(
		"INSERT INTO share_references (resource, target) VALUES (?, ?) ON CONFLICT(resource) DO UPDATE SET target=?",
		"INSERT INTO share_references (resource, target) VALUES (?, ?) ON DUPLICATE KEY UPDATE target=?",
	)))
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

func (fs *localfs) copyMD(s string, t string) error {
	for _, table := range []string{"user_interaction", "metadata", "share_references"} {
		if err := fs.moveResourceRows(table, s, t); err != nil {
			return err
		}
	}
	if _, err := fs.db.Exec(fs.q("DELETE FROM version_ids WHERE resource=?"), t); err != nil {
		return errors.Wrap(err, "localfs: error removing the destination version id")
	}
	return fs.moveResourceRows("version_ids", s, t)
}

// moveResourceRows repoints the resource column of table from oldPath to
// newPath, including the descendants of a directory. The path boundary keeps
// a sibling such as /d2 from matching /d.
func (fs *localfs) moveResourceRows(table, oldPath, newPath string) error {
	rows, err := fs.db.Query(fs.q("SELECT resource FROM "+table+" WHERE resource = ? OR resource LIKE ? ESCAPE '!'"), oldPath, escapeLike(oldPath)+"/%")
	if err != nil {
		return errors.Wrap(err, "localfs: error listing rows to move")
	}
	var paths []string
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			rows.Close()
			return errors.Wrap(err, "localfs: error scanning rows to move")
		}
		paths = append(paths, p)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return errors.Wrap(err, "localfs: error reading rows to move")
	}
	rows.Close()
	for _, p := range paths {
		if _, err := fs.db.Exec(fs.q("UPDATE "+table+" SET resource=? WHERE resource=?"), newPath+strings.TrimPrefix(p, oldPath), p); err != nil {
			return errors.Wrap(err, "localfs: error moving row")
		}
	}
	return nil
}

func escapeLike(s string) string {
	return strings.NewReplacer("!", "!!", "%", "!%", "_", "!_").Replace(s)
}
