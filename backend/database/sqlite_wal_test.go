package database_test

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"oneimg/backend/config"
	"oneimg/backend/database"
	"oneimg/backend/models"

	"gorm.io/gorm"
)

func TestSQLiteOpenConfiguresWALAndPool(t *testing.T) {
	path := filepath.Join(t.TempDir(), "wal-pool.db")
	db, err := database.Open(&config.Config{SqlitePath: path})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })

	sqlDB, err := db.DB.DB()
	if err != nil {
		t.Fatal(err)
	}
	if got := sqlDB.Stats().MaxOpenConnections; got != 4 {
		t.Fatalf("MaxOpenConnections = %d, want 4", got)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	const poolSize = 4
	conns := make([]*sql.Conn, 0, poolSize)
	defer func() {
		for _, conn := range conns {
			_ = conn.Close()
		}
	}()

	for i := range poolSize {
		conn, err := sqlDB.Conn(ctx)
		if err != nil {
			t.Fatalf("conn %d: %v", i, err)
		}
		conns = append(conns, conn)
	}

	for i, conn := range conns {
		var journalMode string
		if err := conn.QueryRowContext(ctx, "PRAGMA journal_mode").Scan(&journalMode); err != nil {
			t.Fatalf("conn %d journal_mode: %v", i, err)
		}
		if !strings.EqualFold(journalMode, "wal") {
			t.Fatalf("conn %d journal_mode = %q, want wal", i, journalMode)
		}

		var busyTimeout int
		if err := conn.QueryRowContext(ctx, "PRAGMA busy_timeout").Scan(&busyTimeout); err != nil {
			t.Fatalf("conn %d busy_timeout: %v", i, err)
		}
		if busyTimeout != 5000 {
			t.Fatalf("conn %d busy_timeout = %d, want 5000", i, busyTimeout)
		}

		var synchronous int
		if err := conn.QueryRowContext(ctx, "PRAGMA synchronous").Scan(&synchronous); err != nil {
			t.Fatalf("conn %d synchronous: %v", i, err)
		}
		if synchronous != 1 {
			t.Fatalf("conn %d synchronous = %d, want 1 (NORMAL)", i, synchronous)
		}
	}
}

func TestSQLiteOpenSpecialPathCharacters(t *testing.T) {
	path := filepath.Join(t.TempDir(), "dir with # space", "my #1?test.db")
	db, err := database.Open(&config.Config{SqlitePath: path})
	if err != nil {
		t.Fatal(err)
	}
	if err := database.MigrateSchema(db.DB); err != nil {
		_ = db.Close()
		t.Fatal(err)
	}
	if err := db.DB.Create(&models.Tags{Name: "special-path"}).Error; err != nil {
		_ = db.Close()
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	if _, err := os.Stat(path); err != nil {
		t.Fatalf("expected database file at %q: %v", path, err)
	}

	reopened, err := database.Open(&config.Config{SqlitePath: path})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reopened.Close() })

	var tag models.Tags
	if err := reopened.DB.Where("name = ?", "special-path").First(&tag).Error; err != nil {
		t.Fatalf("read back from special path failed: %v", err)
	}
}

func TestSQLiteConcurrentWritesAndReadsNoBusy(t *testing.T) {
	path := filepath.Join(t.TempDir(), "stress.db")
	db, err := database.Open(&config.Config{SqlitePath: path})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := database.MigrateSchema(db.DB); err != nil {
		t.Fatal(err)
	}
	if err := db.DB.Create(&models.Buckets{Id: 1, Name: "local", Type: "default", Config: map[string]any{}}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.DB.Create(&models.Settings{DefaultStorage: 1, SEOTitle: "initial"}).Error; err != nil {
		t.Fatal(err)
	}

	const (
		reserveWorkers  = 4
		reserveIters    = 25
		reserveAmount   = int64(10)
		settingsWorkers = 2
		settingsIters   = 20
		imageWorkers    = 4
		imageIters      = 20
		readWorkers     = 4
		readIters       = 30
	)

	errCh := make(chan error, 64)
	recordErr := func(err error) {
		select {
		case errCh <- err:
		default:
		}
	}

	var wg sync.WaitGroup

	for w := range reserveWorkers {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for i := range reserveIters {
				err := db.DB.Transaction(func(tx *gorm.DB) error {
					allowed, err := database.ReserveUsage(tx, 1, reserveAmount)
					if err != nil {
						return err
					}
					if !allowed {
						return fmt.Errorf("reserve worker %d iter %d unexpectedly denied", worker, i)
					}
					return nil
				})
				if err != nil {
					recordErr(fmt.Errorf("reserve worker %d iter %d: %w", worker, i, err))
					return
				}
			}
		}(w)
	}

	for w := range settingsWorkers {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for i := range settingsIters {
				err := db.DB.Transaction(func(tx *gorm.DB) error {
					return tx.Model(&models.Settings{}).Where("id = 1").Update("seo_title", fmt.Sprintf("w%d-%d", worker, i)).Error
				})
				if err != nil {
					recordErr(fmt.Errorf("settings worker %d iter %d: %w", worker, i, err))
					return
				}
			}
		}(w)
	}

	for w := range imageWorkers {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for i := range imageIters {
				img := models.Image{
					Url:      fmt.Sprintf("/uploads/w%d-%d.png", worker, i),
					FileName: fmt.Sprintf("w%d-%d.png", worker, i),
					FileSize: 100,
					BucketId: 1,
					UserId:   1,
				}
				if err := db.DB.Create(&img).Error; err != nil {
					recordErr(fmt.Errorf("image insert worker %d iter %d: %w", worker, i, err))
					return
				}
				if err := db.DB.Delete(&img).Error; err != nil {
					recordErr(fmt.Errorf("image delete worker %d iter %d: %w", worker, i, err))
					return
				}
			}
		}(w)
	}

	for w := range readWorkers {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for i := range readIters {
				var count int64
				if err := db.DB.Model(&models.Image{}).Count(&count).Error; err != nil {
					recordErr(fmt.Errorf("read images worker %d iter %d: %w", worker, i, err))
					return
				}
				var bucket models.Buckets
				if err := db.DB.First(&bucket, 1).Error; err != nil {
					recordErr(fmt.Errorf("read bucket worker %d iter %d: %w", worker, i, err))
					return
				}
			}
		}(w)
	}

	wg.Wait()
	close(errCh)

	for err := range errCh {
		t.Errorf("concurrent SQLite operation failed: %v", err)
	}

	var bucket models.Buckets
	if err := db.DB.First(&bucket, 1).Error; err != nil {
		t.Fatal(err)
	}
	wantUsage := uint64(reserveWorkers*reserveIters) * uint64(reserveAmount)
	if bucket.Usage != wantUsage {
		t.Fatalf("bucket.Usage = %d, want %d", bucket.Usage, wantUsage)
	}
	var remaining int64
	if err := db.DB.Model(&models.Image{}).Count(&remaining).Error; err != nil {
		t.Fatal(err)
	}
	if remaining != 0 {
		t.Fatalf("remaining images = %d, want 0", remaining)
	}
}

func TestSQLiteCloseCheckpointsWAL(t *testing.T) {
	path := filepath.Join(t.TempDir(), "checkpoint.db")
	db, err := database.Open(&config.Config{SqlitePath: path})
	if err != nil {
		t.Fatal(err)
	}
	if err := database.MigrateSchema(db.DB); err != nil {
		_ = db.Close()
		t.Fatal(err)
	}
	for i := range 20 {
		if err := db.DB.Create(&models.Tags{Name: fmt.Sprintf("tag-%d", i)}).Error; err != nil {
			_ = db.Close()
			t.Fatal(err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	if info, err := os.Stat(path + "-wal"); err == nil && info.Size() > 0 {
		t.Fatalf("WAL file still nonempty after Close(): %d bytes", info.Size())
	} else if err != nil && !os.IsNotExist(err) {
		t.Fatalf("stat WAL after Close(): %v", err)
	}

	reopened, err := database.Open(&config.Config{SqlitePath: path})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reopened.Close() })
	var count int64
	if err := reopened.DB.Model(&models.Tags{}).Count(&count).Error; err != nil {
		t.Fatal(err)
	}
	if count != 20 {
		t.Fatalf("tags count after reopen = %d, want 20", count)
	}
}
