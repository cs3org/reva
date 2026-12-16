package localfs

import (
	"context"
	"database/sql"
	"fmt"
	"testing"
)

func TestMySQLMigrationWidensKeys(t *testing.T) {
	cfg := mysqlConfig(t)
	dsn := fmt.Sprintf("%s:%s@tcp(%s:%d)/%s", cfg.DBUsername, cfg.DBPassword, cfg.DBHost, cfg.DBPort, cfg.DBName)
	db, err := sql.Open("mysql", dsn)
	if err != nil {
		t.Fatal(err)
	}
	old := []string{
		"CREATE TABLE version_ids (resource VARCHAR(255) PRIMARY KEY, id VARCHAR(255))",
		"CREATE TABLE user_interaction (resource VARCHAR(255), grantee VARCHAR(255), role VARCHAR(255) DEFAULT '', favorite INT DEFAULT 0, PRIMARY KEY (resource, grantee))",
		"CREATE TABLE metadata (resource VARCHAR(255), `key` VARCHAR(255), `value` TEXT, PRIMARY KEY (resource, `key`))",
		"CREATE TABLE share_references (resource VARCHAR(255) PRIMARY KEY, target TEXT)",
		"CREATE TABLE resource_locks (resource VARCHAR(255) NOT NULL, lock_id VARCHAR(255) NOT NULL, lock_json TEXT NOT NULL, expires_at BIGINT NOT NULL, PRIMARY KEY (resource, lock_id))",
	}
	for _, stmt := range old {
		if _, err := db.Exec(stmt); err != nil {
			db.Close()
			t.Fatalf("creating the old schema: %v", err)
		}
	}
	db.Close()

	fs, err := NewLocalFS(cfg)
	if err != nil {
		t.Fatalf("NewLocalFS: %v", err)
	}
	defer fs.Shutdown(context.Background())

	store := fs.(*localfs)
	for _, c := range []struct{ table, column string }{
		{"version_ids", "resource"},
		{"user_interaction", "resource"},
		{"user_interaction", "grantee"},
		{"metadata", "resource"},
		{"share_references", "resource"},
		{"resource_locks", "resource"},
	} {
		var dataType string
		err := store.db.QueryRow(
			"SELECT DATA_TYPE FROM information_schema.columns WHERE table_schema = DATABASE() AND table_name = ? AND column_name = ?",
			c.table, c.column).Scan(&dataType)
		if err != nil {
			t.Fatalf("%s.%s: %v", c.table, c.column, err)
		}
		if dataType != "varbinary" {
			t.Errorf("%s.%s is %q, want varbinary", c.table, c.column, dataType)
		}
	}
}
