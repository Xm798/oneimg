package database_test

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"oneimg/backend/config"
	"oneimg/backend/database"
)

func TestWithStartupLockValidation(t *testing.T) {
	called := false
	if err := database.WithStartupLock(context.Background(), nil, func(*database.Database) error {
		called = true
		return nil
	}); err == nil || called {
		t.Fatalf("nil database accepted: err=%v called=%v", err, called)
	}
	if err := database.WithStartupLock(context.Background(), &database.Database{}, func(*database.Database) error {
		called = true
		return nil
	}); err == nil || called {
		t.Fatalf("nil gorm DB accepted: err=%v called=%v", err, called)
	}
}

func TestWithStartupLockSQLitePassthrough(t *testing.T) {
	db, err := database.Open(&config.Config{SqlitePath: filepath.Join(t.TempDir(), "oneimg.db")})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	var received *database.Database
	sentinel := errors.New("step failed")
	err = database.WithStartupLock(context.Background(), db, func(locked *database.Database) error {
		received = locked
		return sentinel
	})
	if !errors.Is(err, sentinel) {
		t.Fatalf("error = %v, want %v", err, sentinel)
	}
	if received != db {
		t.Fatal("SQLite startup lock should pass through the existing database handle")
	}
}

func TestWithStartupLockPostgresSerializesAndReleasesOnPanic(t *testing.T) {
	raw, enabled := os.LookupEnv("ONEIMG_TEST_POSTGRES_URL")
	if !enabled {
		t.Skip("PostgreSQL integration explicitly disabled")
	}
	if raw == "" {
		t.Fatal("ONEIMG_TEST_POSTGRES_URL is empty")
	}

	adminCfg := &config.Config{DBType: "postgres", DatabaseURL: raw}
	admin, err := database.OpenPostgres(adminCfg, "public")
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()

	var nonce [12]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		t.Fatal(err)
	}
	schema := "oneimg_test_" + hex.EncodeToString(nonce[:])
	if err := admin.DB.Exec(`CREATE SCHEMA "` + schema + `"`).Error; err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		conn, err := database.OpenPostgres(adminCfg, "public")
		if err != nil {
			return
		}
		defer conn.Close()
		_ = conn.DB.Exec(`DROP SCHEMA "` + schema + `" CASCADE`).Error
	})

	pool1, err := database.OpenPostgres(adminCfg, schema)
	if err != nil {
		t.Fatal(err)
	}
	defer pool1.Close()

	pool2, err := database.OpenPostgres(adminCfg, schema)
	if err != nil {
		t.Fatal(err)
	}
	defer pool2.Close()

	tryAcquireOnPool2 := func() bool {
		t.Helper()
		sqlDB, err := pool2.DB.DB()
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		conn, err := sqlDB.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		var acquired bool
		if err := conn.QueryRowContext(ctx, "SELECT pg_try_advisory_lock($1)", database.MigrationLock).Scan(&acquired); err != nil {
			t.Fatal(err)
		}
		if acquired {
			if _, err := conn.ExecContext(ctx, "SELECT pg_advisory_unlock($1)", database.MigrationLock); err != nil {
				t.Fatal(err)
			}
		}
		return acquired
	}

	lockClassID := uint32(uint64(database.MigrationLock) >> 32)
	lockObjID := uint32(database.MigrationLock)
	holderLockCount := func(pid int) int {
		t.Helper()
		var count int
		if err := pool2.DB.Raw(
			"SELECT COUNT(*) FROM pg_locks WHERE locktype = 'advisory' AND pid = ? AND granted AND classid = ? AND objid = ? AND objsubid = 1",
			pid, lockClassID, lockObjID,
		).Scan(&count).Error; err != nil {
			t.Fatal(err)
		}
		return count
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	// Normal execution: lock is held inside fn and released after return.
	var normalPID int
	if err := database.WithStartupLock(ctx, pool1, func(locked *database.Database) error {
		if err := locked.DB.Raw("SELECT pg_backend_pid()").Scan(&normalPID).Error; err != nil {
			return err
		}
		if got := holderLockCount(normalPID); got != 1 {
			t.Fatalf("expected holder pid %d to hold MigrationLock, count=%d", normalPID, got)
		}
		if tryAcquireOnPool2() {
			t.Fatal("second session acquired MigrationLock while WithStartupLock was active")
		}
		var one int
		return locked.DB.Raw("SELECT 1").Scan(&one).Error
	}); err != nil {
		t.Fatal(err)
	}
	if got := holderLockCount(normalPID); got != 0 {
		t.Fatalf("MigrationLock was not released by pid %d after WithStartupLock returned (count=%d)", normalPID, got)
	}
	if err := database.WithStartupLock(ctx, pool2, func(locked *database.Database) error {
		var one int
		return locked.DB.Raw("SELECT 1").Scan(&one).Error
	}); err != nil {
		t.Fatalf("second pool could not acquire MigrationLock after normal return: %v", err)
	}

	// Panic inside fn: deferred unlock + conn close must still release the lock.
	var panicPID int
	panicked := false
	func() {
		defer func() {
			if recover() != nil {
				panicked = true
			}
		}()
		_ = database.WithStartupLock(ctx, pool1, func(locked *database.Database) error {
			if err := locked.DB.Raw("SELECT pg_backend_pid()").Scan(&panicPID).Error; err != nil {
				t.Fatal(err)
			}
			if got := holderLockCount(panicPID); got != 1 {
				t.Fatalf("expected holder pid %d to hold MigrationLock before panic, count=%d", panicPID, got)
			}
			if tryAcquireOnPool2() {
				t.Fatal("second session acquired MigrationLock before panic")
			}
			panic("simulated startup panic")
		})
	}()
	if !panicked {
		t.Fatal("expected panic from fn")
	}
	if got := holderLockCount(panicPID); got != 0 {
		t.Fatalf("MigrationLock was not released by pid %d after panic (count=%d)", panicPID, got)
	}
	if err := database.WithStartupLock(ctx, pool2, func(locked *database.Database) error {
		var one int
		return locked.DB.Raw("SELECT 1").Scan(&one).Error
	}); err != nil {
		t.Fatalf("second pool could not acquire MigrationLock after panic: %v", err)
	}
}
