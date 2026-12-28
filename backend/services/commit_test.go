package services

import (
	"context"
	"database/sql"
	"errors"
	"mime/multipart"
	"os"
	"slices"
	"testing"
	"time"

	"oneimg/backend/models"

	"gorm.io/gorm"
)

var errReplyLost = errors.New("connection lost during commit")

// hookedPool runs a hook before each transaction and can replace the COMMIT of
// the first one.
type hookedPool struct {
	gorm.ConnPool
	begun   int
	onBegin func(n int) error
	commit  func(tx *sql.Tx) error
}

func withPoolHooks(db *gorm.DB, pool *hookedPool) *gorm.DB {
	hooked := db.Session(&gorm.Session{NewDB: true})
	pool.ConnPool = hooked.Statement.ConnPool
	hooked.Statement.ConnPool = pool
	return hooked
}

func (p *hookedPool) BeginTx(ctx context.Context, opts *sql.TxOptions) (gorm.ConnPool, error) {
	p.begun++
	if p.onBegin != nil {
		if err := p.onBegin(p.begun); err != nil {
			return nil, err
		}
	}
	hooked := p.commit != nil && p.begun == 1
	if hooked {
		// The hook decides the outcome, as a server does once it has the COMMIT.
		ctx = context.WithoutCancel(ctx)
	}
	tx, err := p.ConnPool.(gorm.TxBeginner).BeginTx(ctx, opts)
	if err != nil || !hooked {
		return tx, err
	}
	return &hookedTx{Tx: tx, commit: p.commit}, nil
}

type hookedTx struct {
	*sql.Tx
	commit    func(tx *sql.Tx) error
	committed bool
}

func (t *hookedTx) Commit() error {
	t.committed = true
	return t.commit(t.Tx)
}

func (t *hookedTx) Rollback() error {
	if t.committed {
		return sql.ErrTxDone
	}
	return t.Tx.Rollback()
}

func uploadToFake(t *testing.T, db *gorm.DB, user models.User, ctx context.Context, store *fakeTopologyStore) UploadFileResult {
	t.Helper()
	header, cleanup := makeTopologyPNGHeader(t, "photo.png")
	defer cleanup()
	c := newUploadTestGinContext(user)
	c.Request = c.Request.WithContext(ctx)
	service := NewUploadService(db)
	service.storageFactory = &fakeTopologyFactory{openFn: func(models.Buckets) (*fakeTopologyStore, error) { return store, nil }}
	results, err := service.UploadBatch(c, user, []*multipart.FileHeader{header}, 1, nil)
	if err != nil {
		t.Fatal(err)
	}
	return results[0]
}

func storedImagesAndUsage(t *testing.T, db *gorm.DB) ([]models.Image, uint64) {
	t.Helper()
	var images []models.Image
	if err := db.Find(&images).Error; err != nil {
		t.Fatal(err)
	}
	var bucket models.Buckets
	if err := db.First(&bucket, 1).Error; err != nil {
		t.Fatal(err)
	}
	return images, bucket.Usage
}

func TestUploadIsRecordedWhenTheClientDisconnectsAfterTheWrite(t *testing.T) {
	db, user := setupUploadTopologyEnv(t)
	if err := db.Model(&models.Settings{}).Where("id = ?", 1).Update("thumbnail", true).Error; err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	store := &fakeTopologyStore{bucketType: "default", onCreated: func(string) { cancel() }}

	result := uploadToFake(t, db, user, ctx, store)
	if result.Error != nil {
		t.Fatal(result.Error)
	}
	images, usage := storedImagesAndUsage(t, db)
	created, deleted := store.snapshotKeys()
	if len(images) != 1 || !slices.Equal(created, []string{images[0].Url, images[0].Thumbnail}) || len(deleted) != 0 {
		t.Fatalf("images = %+v, created = %v, deleted = %v", images, created, deleted)
	}
	if usage != imageStorageBytes(images[0]) {
		t.Fatalf("usage = %d, want %d", usage, imageStorageBytes(images[0]))
	}
}

func TestUploadKeepsObjectsUnlessTheRecordIsKnownToBeAbsent(t *testing.T) {
	for _, tc := range []struct {
		name         string
		commit       func(tx *sql.Tx) error
		onBegin      func(n int) error
		wantErr      error
		wantRecorded bool
		wantDeleted  bool
	}{
		{
			name:         "committed but the reply was lost",
			commit:       func(tx *sql.Tx) error { return errors.Join(tx.Commit(), errReplyLost) },
			wantRecorded: true,
		},
		{
			name: "commit takes effect after the error",
			commit: func(tx *sql.Tx) error {
				time.AfterFunc(300*time.Millisecond, func() { _ = tx.Commit() })
				return errReplyLost
			},
			wantRecorded: true,
		},
		{
			name:        "rolled back",
			commit:      func(tx *sql.Tx) error { return errors.Join(tx.Rollback(), errReplyLost) },
			wantErr:     errReplyLost,
			wantDeleted: true,
		},
		{
			name:   "outcome cannot be checked",
			commit: func(tx *sql.Tx) error { return errors.Join(tx.Commit(), errReplyLost) },
			onBegin: func(n int) error {
				if n > 1 {
					return errors.New("database unreachable")
				}
				return nil
			},
			wantErr:      errCommitUnsettled,
			wantRecorded: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, user := setupUploadTopologyEnv(t)
			hooked := withPoolHooks(db, &hookedPool{commit: tc.commit, onBegin: tc.onBegin})
			store := &fakeTopologyStore{bucketType: "default"}

			result := uploadToFake(t, hooked, user, context.Background(), store)
			if !errors.Is(result.Error, tc.wantErr) {
				t.Fatalf("error = %v, want %v", result.Error, tc.wantErr)
			}
			images, usage := storedImagesAndUsage(t, db)
			created, deleted := store.snapshotKeys()
			if recorded := len(images) == 1; recorded != tc.wantRecorded || (usage > 0) != tc.wantRecorded {
				t.Fatalf("images = %d, usage = %d, want recorded %v", len(images), usage, tc.wantRecorded)
			}
			if result.Error == nil && result.ImageID != images[0].Id {
				t.Fatalf("image id = %d, want %d", result.ImageID, images[0].Id)
			}
			if tc.wantDeleted && !slices.Equal(created, deleted) || !tc.wantDeleted && len(deleted) != 0 {
				t.Fatalf("created = %v, deleted = %v, want deleted %v", created, deleted, tc.wantDeleted)
			}
		})
	}
}

func TestImageDeleteCommitsWhenTheClientDisconnectsAfterObjectRemoval(t *testing.T) {
	t.Chdir(t.TempDir())
	db := newServiceTestDB(t)
	if err := db.Create(&models.Buckets{Id: 1, Name: "local", Type: "default", Usage: 10}).Error; err != nil {
		t.Fatal(err)
	}
	size := int64(10)
	record := models.Image{Url: "/uploads/gone.png", Storage: "default", BucketId: 1, FileSize: size, StorageBytes: &size}
	if err := db.Create(&record).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&models.ImageToTags{ImageId: record.Id, TagId: 1}).Error; err != nil {
		t.Fatal(err)
	}
	writeAccountingFile(t, "uploads/gone.png", []byte("object"))

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	hooked := withPoolHooks(db, &hookedPool{onBegin: func(int) error {
		if _, err := os.Stat("uploads/gone.png"); !os.IsNotExist(err) {
			t.Error("record transaction started before the object was removed")
		}
		cancel()
		return nil
	}})
	if err := NewImageService(hooked).Delete(ctx, record.Id); err != nil {
		t.Fatal(err)
	}
	images, usage := storedImagesAndUsage(t, db)
	var links int64
	if err := db.Model(&models.ImageToTags{}).Count(&links).Error; err != nil {
		t.Fatal(err)
	}
	if len(images) != 0 || usage != 0 || links != 0 {
		t.Fatalf("images = %d, usage = %d, tag links = %d, want none", len(images), usage, links)
	}
}
