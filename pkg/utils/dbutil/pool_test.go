package dbutil

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"gorm.io/driver/postgres"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

// TestConfigurePoolBoundsConnections pins the pool limits, because the default
// (unbounded) is what breaks PostgreSQL on small machines.
func TestConfigurePoolBoundsConnections(t *testing.T) {
	dsn := os.Getenv("REVA_TEST_POSTGRES")
	if dsn == "" {
		t.Skip("REVA_TEST_POSTGRES not set")
	}
	db, err := gorm.Open(postgres.Open(dsn), &gorm.Config{})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if err := ConfigurePool(db, ""); err != nil {
		t.Fatalf("ConfigurePool: %v", err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatalf("db.DB(): %v", err)
	}
	if got := sqlDB.Stats().MaxOpenConnections; got != MaxOpenConns {
		t.Errorf("MaxOpenConnections = %d, want %d", got, MaxOpenConns)
	}

	// Opening more handles than the cap must block rather than exceed it, so
	// each acquisition gets a short deadline and a timeout is the expected
	// outcome once the pool is saturated.
	ctx := t.Context()
	held := 0
	timeouts := 0
	for i := 0; i < MaxOpenConns*3; i++ {
		cctx, cancel := context.WithTimeout(ctx, 300*time.Millisecond)
		conn, err := sqlDB.Conn(cctx)
		cancel()
		if err != nil {
			if i < MaxOpenConns {
				t.Fatalf("acquisition %d failed before the pool was saturated: %v", i, err)
			}
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Errorf("acquisition %d failed with %v, want a deadline", i, err)
			}
			timeouts++
			continue
		}
		held++
		defer conn.Close()
	}
	if held > MaxOpenConns {
		t.Errorf("acquired %d connections, want <= %d", held, MaxOpenConns)
	}
	if timeouts == 0 {
		t.Error("no acquisition timed out, the pool cap was not enforced")
	}
	if open := sqlDB.Stats().OpenConnections; open > MaxOpenConns {
		t.Errorf("OpenConnections = %d, want <= %d", open, MaxOpenConns)
	}
}

// TestConfigurePoolKeepsInMemorySQLite pins the in-memory special case: a single
// connection, kept alive, so the schema is not dropped when the pool recycles.
func TestConfigurePoolKeepsInMemorySQLite(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if err := ConfigurePool(db, ":memory:"); err != nil {
		t.Fatalf("ConfigurePool: %v", err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatalf("db.DB(): %v", err)
	}
	if got := sqlDB.Stats().MaxOpenConnections; got != 1 {
		t.Errorf("MaxOpenConnections = %d, want 1", got)
	}
	if err := db.Exec("CREATE TABLE t (id INTEGER)").Error; err != nil {
		t.Fatalf("create: %v", err)
	}
	for i := 0; i < 5; i++ {
		if err := db.Exec("INSERT INTO t (id) VALUES (?)", i).Error; err != nil {
			t.Fatalf("insert %d: %v", i, err)
		}
	}
	var n int64
	if err := db.Raw("SELECT count(*) FROM t").Scan(&n).Error; err != nil {
		t.Fatalf("count: %v", err)
	}
	if n != 5 {
		t.Errorf("count = %d, want 5", n)
	}
}
