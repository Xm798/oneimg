package services

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/png"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"reflect"
	"sync"
	"testing"
	"time"

	"oneimg/backend/config"
	"oneimg/backend/database"
	"oneimg/backend/models"
	"oneimg/backend/storage"
	"oneimg/backend/utils/images"
	"oneimg/backend/utils/secureconfig"
	"oneimg/backend/utils/storageobject"
	"oneimg/internal/testdb"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

type fakeTopologyStore struct {
	bucketType string
	endpoint   string

	enterOnce sync.Once
	entered   chan string
	resume    <-chan struct{}
	createErr error
	onCreated func(key string)

	mu      sync.Mutex
	created []string
	deleted []string
}

func (s *fakeTopologyStore) Type() string { return s.bucketType }

func (s *fakeTopologyStore) Create(ctx context.Context, key string, _ io.ReadSeeker, _ string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.enterOnce.Do(func() {
		if s.entered != nil {
			s.entered <- key
		}
		if s.resume != nil {
			<-s.resume
		}
	})
	if s.createErr != nil {
		return s.createErr
	}
	s.mu.Lock()
	s.created = append(s.created, key)
	s.mu.Unlock()
	if s.onCreated != nil {
		s.onCreated(key)
	}
	return nil
}

func (s *fakeTopologyStore) Delete(_ context.Context, key string) error {
	s.mu.Lock()
	s.deleted = append(s.deleted, key)
	s.mu.Unlock()
	return nil
}

func (s *fakeTopologyStore) TestConnection(context.Context) (string, error) { return "ok", nil }

func (s *fakeTopologyStore) OpenMedia(context.Context, storage.MediaRequest) (*storage.MediaResult, error) {
	return nil, errors.New("not implemented")
}

func (s *fakeTopologyStore) PhysicalIdentity(key string) (string, error) {
	return s.bucketType + ":" + s.endpoint + "/" + key, nil
}

func (s *fakeTopologyStore) Close() error { return nil }

func (s *fakeTopologyStore) snapshotKeys() (created []string, deleted []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	created = append([]string(nil), s.created...)
	deleted = append([]string(nil), s.deleted...)
	return created, deleted
}

type fakeTopologyFactory struct {
	mu     sync.Mutex
	openFn func(models.Buckets) (*fakeTopologyStore, error)
	opened []*fakeTopologyStore
}

func (f *fakeTopologyFactory) Open(bucket models.Buckets) (storage.Store, error) {
	store, err := f.openFn(bucket)
	if err != nil {
		return nil, err
	}
	f.mu.Lock()
	f.opened = append(f.opened, store)
	f.mu.Unlock()
	return store, nil
}

func setupUploadTopologyEnv(t *testing.T) (*gorm.DB, models.User) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	images.InitImageService()

	db := testdb.New(t)
	origDB := database.GetDB()
	database.SetDB(db)
	t.Cleanup(func() { database.SetDB(origDB) })

	origApp := config.App
	config.App = &config.Config{ConfigSecret: "test-only-secret"}
	t.Cleanup(func() { config.App = origApp })

	if err := db.DB.Create(&models.Settings{
		ID:             1,
		DefaultStorage: 1,
		AllowedTypes:   "image/png,image/jpeg,image/webp,image/gif",
		MaxFileSize:    10 << 20,
		Thumbnail:      false,
		OriginalImage:  true,
	}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.DB.Create(&models.Buckets{
		Id:            1,
		Name:          "local",
		Type:          "default",
		Config:        map[string]any{},
		ConfigVersion: 1,
	}).Error; err != nil {
		t.Fatal(err)
	}
	if err := database.SyncSequences(db.DB, nil); err != nil {
		t.Fatal(err)
	}
	user := models.User{ID: 1, Username: "admin", Role: models.RoleAdmin}
	if err := db.DB.Create(&user).Error; err != nil {
		t.Fatal(err)
	}
	return db.DB, user
}

func makeTopologyPNGHeader(t *testing.T, filename string) (*multipart.FileHeader, func()) {
	t.Helper()
	return makeSizedPNGHeader(t, filename, 8)
}

// makeSizedPNGHeader builds a square image; different sides avoid deduplication.
func makeSizedPNGHeader(t *testing.T, filename string, side int) (*multipart.FileHeader, func()) {
	t.Helper()
	var imgBuf bytes.Buffer
	if err := png.Encode(&imgBuf, image.NewRGBA(image.Rect(0, 0, side, side))); err != nil {
		t.Fatal(err)
	}
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	part, err := writer.CreatePart(textproto.MIMEHeader{
		"Content-Disposition": {`form-data; name="images"; filename="` + filename + `"`},
		"Content-Type":        {"image/png"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := part.Write(imgBuf.Bytes()); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	form, err := multipart.NewReader(&body, writer.Boundary()).ReadForm(0)
	if err != nil {
		t.Fatal(err)
	}
	return form.File["images"][0], func() { _ = form.RemoveAll() }
}

func newUploadTestGinContext(user models.User) *gin.Context {
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/api/v1/images", nil)
	c.Set("user_id", user.ID)
	c.Set("user_role", user.Role)
	return c
}

func TestOtherWorkProceedsWhileAnUploadIsBlocked(t *testing.T) {
	t.Chdir(t.TempDir())
	db, user := setupUploadTopologyEnv(t)
	if err := db.Create(&models.Buckets{Id: 2, Name: "other", Type: "default", Config: map[string]any{}, ConfigVersion: 1}).Error; err != nil {
		t.Fatal(err)
	}
	size := int64(10)
	records := []models.Image{
		{Url: "/uploads/a.png", Storage: "default", BucketId: 1, FileSize: size, StorageBytes: &size},
		{Url: "/uploads/b.png", Storage: "default", BucketId: 2, FileSize: size, StorageBytes: &size},
	}
	if err := db.Create(&records).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Model(&models.Buckets{}).Where("id IN ?", []int{1, 2}).Update("usage", size).Error; err != nil {
		t.Fatal(err)
	}
	writeAccountingFile(t, "uploads/a.png", []byte("a"))
	writeAccountingFile(t, "uploads/b.png", []byte("b"))

	upload := func(store *fakeTopologyStore, bucketID, side int) error {
		header, cleanup := makeSizedPNGHeader(t, "photo.png", side)
		defer cleanup()
		service := NewUploadService(db)
		service.storageFactory = &fakeTopologyFactory{openFn: func(models.Buckets) (*fakeTopologyStore, error) { return store, nil }}
		results, err := service.UploadBatch(newUploadTestGinContext(user), user, []*multipart.FileHeader{header}, bucketID, nil)
		if err != nil {
			return err
		}
		return results[0].Error
	}

	entered, resume := make(chan string, 1), make(chan struct{})
	blocked := make(chan error, 1)
	go func() {
		blocked <- upload(&fakeTopologyStore{bucketType: "default", entered: entered, resume: resume}, 1, 8)
	}()
	<-entered

	others := make(chan error, 1)
	go func() {
		others <- errors.Join(
			upload(&fakeTopologyStore{bucketType: "default"}, 1, 9),
			upload(&fakeTopologyStore{bucketType: "default"}, 2, 10),
			NewImageService(db).Delete(context.Background(), records[0].Id),
			NewImageService(db).Delete(context.Background(), records[1].Id),
			NewStorageService(db).Delete(context.Background(), 2, true),
		)
	}()
	select {
	case err := <-others:
		if err != nil {
			t.Error(err)
		}
	case <-time.After(10 * time.Second):
		t.Error("uploads and deletes waited for a blocked upload")
	}
	close(resume)
	if err := <-blocked; err != nil {
		t.Fatal(err)
	}

	var images []models.Image
	if err := db.Find(&images).Error; err != nil {
		t.Fatal(err)
	}
	var stored uint64
	for _, image := range images {
		stored += imageStorageBytes(image)
	}
	var bucket models.Buckets
	if err := db.First(&bucket, 1).Error; err != nil {
		t.Fatal(err)
	}
	if len(images) != 2 || bucket.Usage != stored {
		t.Fatalf("images = %d, usage = %d, want 2 images and usage %d", len(images), bucket.Usage, stored)
	}
}

func TestSetDisabledDoesNotBlockOnUploadAndRollsBackCommit(t *testing.T) {
	db, user := setupUploadTopologyEnv(t)
	storageSvc := NewStorageService(db)
	bucket, err := storageSvc.Create(StorageInput{
		Name:          "remote-s3",
		Type:          "s3",
		CapacityBytes: 1 << 20,
		Config: map[string]any{
			"s3_endpoint":   "https://old.example.test",
			"s3_bucket":     "media",
			"s3_access_key": "ak-old",
			"s3_secret_key": "sk-old",
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	entered := make(chan string, 1)
	resume := make(chan struct{})
	var store *fakeTopologyStore
	factory := &fakeTopologyFactory{
		openFn: func(b models.Buckets) (*fakeTopologyStore, error) {
			store = &fakeTopologyStore{
				bucketType: b.Type,
				endpoint:   secureconfig.GetString(b.Config, "s3_endpoint"),
				entered:    entered,
				resume:     resume,
			}
			return store, nil
		},
	}

	hdr, cleanup := makeTopologyPNGHeader(t, "disable.png")
	defer cleanup()

	uploadSvc := NewUploadService(db)
	uploadSvc.storageFactory = factory

	type uploadOutcome struct {
		results []UploadFileResult
		err     error
	}
	done := make(chan uploadOutcome, 1)
	go func() {
		res, err := uploadSvc.UploadBatch(newUploadTestGinContext(user), user, []*multipart.FileHeader{hdr}, bucket.Id, nil)
		done <- uploadOutcome{res, err}
	}()

	<-entered

	start := time.Now()
	disabledBucket, err := storageSvc.SetDisabled(bucket.Id, true)
	elapsed := time.Since(start)
	if err != nil {
		close(resume)
		t.Fatalf("SetDisabled failed: %v", err)
	}
	if !disabledBucket.Disabled {
		close(resume)
		t.Fatal("SetDisabled did not mark bucket disabled")
	}
	if elapsed >= 100*time.Millisecond {
		close(resume)
		t.Fatalf("SetDisabled took %v, expected < 100ms (blocked on upload)", elapsed)
	}

	close(resume)
	outcome := <-done
	if outcome.err != nil {
		t.Fatalf("unexpected batch error: %v", outcome.err)
	}
	if len(outcome.results) != 1 || !errors.Is(outcome.results[0].Error, ErrStorageDisabled) {
		t.Fatalf("upload result = %#v, want ErrStorageDisabled", outcome.results)
	}

	var imageCount int64
	if err := db.Model(&models.Image{}).Where("bucket_id = ?", bucket.Id).Count(&imageCount).Error; err != nil || imageCount != 0 {
		t.Fatalf("imageCount = %d, err = %v, want 0", imageCount, err)
	}
	var latest models.Buckets
	if err := db.First(&latest, bucket.Id).Error; err != nil {
		t.Fatal(err)
	}
	if latest.Usage != 0 {
		t.Fatalf("bucket usage = %d, want 0", latest.Usage)
	}
	created, deleted := store.snapshotKeys()
	if len(created) == 0 || !reflect.DeepEqual(created, deleted) {
		t.Fatalf("snapshot store cleanup mismatch: created=%v deleted=%v", created, deleted)
	}
}

func TestIdentityChangingUpdateMidUploadRejectsCommitAndCleansOldStore(t *testing.T) {
	db, user := setupUploadTopologyEnv(t)
	storageSvc := NewStorageService(db)
	bucket, err := storageSvc.Create(StorageInput{
		Name:          "remote-s3",
		Type:          "s3",
		CapacityBytes: 1 << 20,
		Config: map[string]any{
			"s3_endpoint":   "https://old.example.test",
			"s3_bucket":     "media",
			"s3_access_key": "ak-old",
			"s3_secret_key": "sk-old",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if bucket.ConfigVersion != 1 {
		t.Fatalf("initial config_version = %d, want 1", bucket.ConfigVersion)
	}

	entered := make(chan string, 1)
	resume := make(chan struct{})
	var store *fakeTopologyStore
	factory := &fakeTopologyFactory{
		openFn: func(b models.Buckets) (*fakeTopologyStore, error) {
			store = &fakeTopologyStore{
				bucketType: b.Type,
				endpoint:   secureconfig.GetString(b.Config, "s3_endpoint"),
				entered:    entered,
				resume:     resume,
			}
			return store, nil
		},
	}

	hdr, cleanup := makeTopologyPNGHeader(t, "endpoint-change.png")
	defer cleanup()

	uploadSvc := NewUploadService(db)
	uploadSvc.storageFactory = factory

	type uploadOutcome struct {
		results []UploadFileResult
		err     error
	}
	done := make(chan uploadOutcome, 1)
	go func() {
		res, err := uploadSvc.UploadBatch(newUploadTestGinContext(user), user, []*multipart.FileHeader{hdr}, bucket.Id, nil)
		done <- uploadOutcome{res, err}
	}()

	<-entered

	start := time.Now()
	updated, err := storageSvc.Update(bucket.Id, StorageInput{
		Name:          "remote-s3",
		Type:          "s3",
		CapacityBytes: 1 << 20,
		Config: map[string]any{
			"s3_endpoint":   "https://new.example.test",
			"s3_bucket":     "media",
			"s3_access_key": "ak-new",
			"s3_secret_key": "sk-new",
		},
	})
	elapsed := time.Since(start)
	if err != nil {
		close(resume)
		t.Fatalf("Update failed: %v", err)
	}
	if elapsed >= 100*time.Millisecond {
		close(resume)
		t.Fatalf("Update took %v, expected < 100ms", elapsed)
	}
	if updated.ConfigVersion != 2 {
		close(resume)
		t.Fatalf("updated config_version = %d, want 2", updated.ConfigVersion)
	}

	close(resume)
	outcome := <-done
	if outcome.err != nil {
		t.Fatalf("unexpected batch error: %v", outcome.err)
	}
	if len(outcome.results) != 1 || !errors.Is(outcome.results[0].Error, ErrStorageConfigChanged) {
		t.Fatalf("upload result = %#v, want ErrStorageConfigChanged", outcome.results)
	}

	var imageCount int64
	if err := db.Model(&models.Image{}).Where("bucket_id = ?", bucket.Id).Count(&imageCount).Error; err != nil || imageCount != 0 {
		t.Fatalf("imageCount = %d, err = %v, want 0", imageCount, err)
	}
	var latest models.Buckets
	if err := db.First(&latest, bucket.Id).Error; err != nil {
		t.Fatal(err)
	}
	if latest.Usage != 0 || latest.ConfigVersion != 2 {
		t.Fatalf("latest usage=%d config_version=%d, want 0 and 2", latest.Usage, latest.ConfigVersion)
	}
	rawSecret, _ := latest.Config["s3_secret_key"].(string)
	if !secureconfig.IsEncryptedValue(rawSecret) || secureconfig.GetString(latest.Config, "s3_secret_key") != "sk-new" {
		t.Fatal("update did not encrypt and keep the replacement credential")
	}
	if store.endpoint != "https://old.example.test" {
		t.Fatalf("snapshot store endpoint = %q, want https://old.example.test", store.endpoint)
	}
	created, deleted := store.snapshotKeys()
	if len(created) == 0 || !reflect.DeepEqual(created, deleted) {
		t.Fatalf("old snapshot store did not clean up created object: created=%v deleted=%v", created, deleted)
	}
}

func TestCredentialAndMetadataOnlyUpdateMidUploadAllowsCommit(t *testing.T) {
	db, user := setupUploadTopologyEnv(t)
	storageSvc := NewStorageService(db)
	bucket, err := storageSvc.Create(StorageInput{
		Name:          "remote-s3",
		Type:          "s3",
		CapacityBytes: 1 << 20,
		Config: map[string]any{
			"s3_endpoint":   "https://same.example.test",
			"s3_bucket":     "media",
			"s3_access_key": "ak-old",
			"s3_secret_key": "sk-old",
			"s3_region":     "us-east-1",
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	entered := make(chan string, 1)
	resume := make(chan struct{})
	var store *fakeTopologyStore
	factory := &fakeTopologyFactory{
		openFn: func(b models.Buckets) (*fakeTopologyStore, error) {
			store = &fakeTopologyStore{
				bucketType: b.Type,
				endpoint:   secureconfig.GetString(b.Config, "s3_endpoint"),
				entered:    entered,
				resume:     resume,
			}
			return store, nil
		},
	}

	hdr, cleanup := makeTopologyPNGHeader(t, "rotate-creds.png")
	defer cleanup()

	uploadSvc := NewUploadService(db)
	uploadSvc.storageFactory = factory

	type uploadOutcome struct {
		results []UploadFileResult
		err     error
	}
	done := make(chan uploadOutcome, 1)
	go func() {
		res, err := uploadSvc.UploadBatch(newUploadTestGinContext(user), user, []*multipart.FileHeader{hdr}, bucket.Id, nil)
		done <- uploadOutcome{res, err}
	}()

	<-entered

	start := time.Now()
	updated, err := storageSvc.Update(bucket.Id, StorageInput{
		Name:          "remote-s3-renamed",
		Type:          "s3",
		CapacityBytes: 2 << 20,
		Config: map[string]any{
			"s3_endpoint":   "https://same.example.test",
			"s3_bucket":     "media",
			"s3_access_key": "ak-rotated",
			"s3_secret_key": "sk-rotated",
			"s3_region":     "ap-northeast-1",
			"public_domain": "https://cdn.example.test",
		},
	})
	elapsed := time.Since(start)
	if err != nil {
		close(resume)
		t.Fatalf("Update failed: %v", err)
	}
	if elapsed >= 100*time.Millisecond {
		close(resume)
		t.Fatalf("Update took %v, expected < 100ms", elapsed)
	}
	if updated.ConfigVersion != 1 {
		close(resume)
		t.Fatalf("config_version bumped to %d on credential/metadata-only update, want 1", updated.ConfigVersion)
	}

	close(resume)
	outcome := <-done
	if outcome.err != nil || len(outcome.results) != 1 || outcome.results[0].Error != nil {
		t.Fatalf("upload failed after non-identity update: err=%v results=%#v", outcome.err, outcome.results)
	}

	var imageCount int64
	if err := db.Model(&models.Image{}).Where("bucket_id = ?", bucket.Id).Count(&imageCount).Error; err != nil || imageCount != 1 {
		t.Fatalf("imageCount = %d, err = %v, want 1", imageCount, err)
	}
	var latest models.Buckets
	if err := db.First(&latest, bucket.Id).Error; err != nil {
		t.Fatal(err)
	}
	if latest.Usage == 0 || latest.ConfigVersion != 1 {
		t.Fatalf("latest usage=%d config_version=%d, want >0 and 1", latest.Usage, latest.ConfigVersion)
	}
	created, deleted := store.snapshotKeys()
	if len(created) == 0 || len(deleted) != 0 {
		t.Fatalf("unexpected store operations: created=%v deleted=%v", created, deleted)
	}
}

func TestBucketDeletePurgeMidUploadDoesNotBlockAndCleansNewObject(t *testing.T) {
	db, user := setupUploadTopologyEnv(t)

	var purgedMu sync.Mutex
	var purgedPaths []string
	davServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			purgedMu.Lock()
			purgedPaths = append(purgedPaths, r.URL.Path)
			purgedMu.Unlock()
			w.WriteHeader(http.StatusNoContent)
			return
		}
		w.WriteHeader(http.StatusMethodNotAllowed)
	}))
	defer davServer.Close()

	storageSvc := NewStorageService(db)
	bucket, err := storageSvc.Create(StorageInput{
		Name:          "remote-dav",
		Type:          "webdav",
		CapacityBytes: 1 << 20,
		Config: map[string]any{
			"webdav_url":  davServer.URL,
			"webdav_user": "u",
			"webdav_pass": "p",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	existingBytes := int64(42)
	existing := models.Image{
		Url:          "/existing.png",
		FileName:     "existing.png",
		FileSize:     existingBytes,
		StorageBytes: &existingBytes,
		Storage:      "webdav",
		BucketId:     bucket.Id,
		UserId:       user.ID,
	}
	if err := db.Create(&existing).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Model(&models.Buckets{}).Where("id = ?", bucket.Id).Update("usage", existingBytes).Error; err != nil {
		t.Fatal(err)
	}

	entered := make(chan string, 1)
	resume := make(chan struct{})
	var store *fakeTopologyStore
	factory := &fakeTopologyFactory{
		openFn: func(b models.Buckets) (*fakeTopologyStore, error) {
			store = &fakeTopologyStore{
				bucketType: b.Type,
				endpoint:   secureconfig.GetString(b.Config, "webdav_url"),
				entered:    entered,
				resume:     resume,
			}
			return store, nil
		},
	}

	hdr, cleanup := makeTopologyPNGHeader(t, "race-delete.png")
	defer cleanup()

	uploadSvc := NewUploadService(db)
	uploadSvc.storageFactory = factory

	type uploadOutcome struct {
		results []UploadFileResult
		err     error
	}
	done := make(chan uploadOutcome, 1)
	go func() {
		res, err := uploadSvc.UploadBatch(newUploadTestGinContext(user), user, []*multipart.FileHeader{hdr}, bucket.Id, nil)
		done <- uploadOutcome{res, err}
	}()

	<-entered

	deleteDone := make(chan error, 1)
	go func() {
		deleteDone <- storageSvc.Delete(context.Background(), bucket.Id, true)
	}()

	select {
	case err := <-deleteDone:
		if err != nil {
			close(resume)
			t.Fatalf("StorageService.Delete failed: %v", err)
		}
	case <-time.After(500 * time.Millisecond):
		close(resume)
		t.Fatal("StorageService.Delete blocked on in-flight upload")
	}

	purgedMu.Lock()
	gotPurged := append([]string(nil), purgedPaths...)
	purgedMu.Unlock()
	if !reflect.DeepEqual(gotPurged, []string{"/existing.png"}) {
		close(resume)
		t.Fatalf("purgedPaths = %v, want [/existing.png]", gotPurged)
	}

	close(resume)
	outcome := <-done
	if outcome.err != nil {
		t.Fatalf("unexpected batch error: %v", outcome.err)
	}
	if len(outcome.results) != 1 || (!errors.Is(outcome.results[0].Error, ErrStorageConfigChanged) && !errors.Is(outcome.results[0].Error, ErrStorageDisabled)) {
		t.Fatalf("upload result = %#v, want ErrStorageConfigChanged or ErrStorageDisabled", outcome.results)
	}

	var imageCount int64
	if err := db.Model(&models.Image{}).Where("bucket_id = ?", bucket.Id).Count(&imageCount).Error; err != nil || imageCount != 0 {
		t.Fatalf("imageCount for deleted bucket = %d, err = %v, want 0", imageCount, err)
	}
	var bucketCount int64
	if err := db.Model(&models.Buckets{}).Where("id = ?", bucket.Id).Count(&bucketCount).Error; err != nil || bucketCount != 0 {
		t.Fatalf("bucketCount = %d, err = %v, want 0", bucketCount, err)
	}
	created, deleted := store.snapshotKeys()
	if len(created) == 0 || !reflect.DeepEqual(created, deleted) {
		t.Fatalf("new object was not cleaned via snapshot store: created=%v deleted=%v", created, deleted)
	}
}

func TestUncertainUploadOutcomeWithConcurrentUpdateNeverDeletes(t *testing.T) {
	db, user := setupUploadTopologyEnv(t)
	storageSvc := NewStorageService(db)
	bucket, err := storageSvc.Create(StorageInput{
		Name:          "remote-s3",
		Type:          "s3",
		CapacityBytes: 1 << 20,
		Config: map[string]any{
			"s3_endpoint":   "https://old.example.test",
			"s3_bucket":     "media",
			"s3_access_key": "ak-old",
			"s3_secret_key": "sk-old",
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	entered := make(chan string, 1)
	resume := make(chan struct{})
	var store *fakeTopologyStore
	factory := &fakeTopologyFactory{
		openFn: func(b models.Buckets) (*fakeTopologyStore, error) {
			store = &fakeTopologyStore{
				bucketType: b.Type,
				endpoint:   secureconfig.GetString(b.Config, "s3_endpoint"),
				entered:    entered,
				resume:     resume,
				createErr:  storageobject.ErrOutcomeUncertain,
			}
			return store, nil
		},
	}

	hdr, cleanup := makeTopologyPNGHeader(t, "uncertain.png")
	defer cleanup()

	uploadSvc := NewUploadService(db)
	uploadSvc.storageFactory = factory

	type uploadOutcome struct {
		results []UploadFileResult
		err     error
	}
	done := make(chan uploadOutcome, 1)
	go func() {
		res, err := uploadSvc.UploadBatch(newUploadTestGinContext(user), user, []*multipart.FileHeader{hdr}, bucket.Id, nil)
		done <- uploadOutcome{res, err}
	}()

	<-entered

	updated, err := storageSvc.Update(bucket.Id, StorageInput{
		Name:          "remote-s3",
		Type:          "s3",
		CapacityBytes: 1 << 20,
		Config: map[string]any{
			"s3_endpoint":   "https://new.example.test",
			"s3_bucket":     "media",
			"s3_access_key": "ak-new",
			"s3_secret_key": "sk-new",
		},
	})
	if err != nil {
		close(resume)
		t.Fatalf("Update failed: %v", err)
	}
	if updated.ConfigVersion != 2 {
		close(resume)
		t.Fatalf("updated config_version = %d, want 2", updated.ConfigVersion)
	}

	close(resume)
	outcome := <-done
	if outcome.err != nil {
		t.Fatalf("unexpected batch error: %v", outcome.err)
	}
	if len(outcome.results) != 1 || !errors.Is(outcome.results[0].Error, storageobject.ErrOutcomeUncertain) {
		t.Fatalf("upload result = %#v, want ErrOutcomeUncertain", outcome.results)
	}

	var imageCount int64
	if err := db.Model(&models.Image{}).Where("bucket_id = ?", bucket.Id).Count(&imageCount).Error; err != nil || imageCount != 0 {
		t.Fatalf("imageCount = %d, err = %v, want 0", imageCount, err)
	}
	created, deleted := store.snapshotKeys()
	if len(created) != 0 || len(deleted) != 0 {
		t.Fatalf("uncertain upload must never invoke Delete: created=%v deleted=%v", created, deleted)
	}
}

func TestConfigVersionNormalizationEdgeCases(t *testing.T) {
	db, _ := setupUploadTopologyEnv(t)
	storageSvc := NewStorageService(db)

	// 1. WebDAV: trailing slash, default :443 port, uppercase host -> NO bump; base path change -> BUMP.
	dav, err := storageSvc.Create(StorageInput{
		Name: "dav-norm",
		Type: "webdav",
		Config: map[string]any{
			"webdav_url":  "https://dav.example.test/media",
			"webdav_user": "alice",
			"webdav_pass": "pass-1",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if dav.ConfigVersion != 1 {
		t.Fatalf("initial dav config_version = %d, want 1", dav.ConfigVersion)
	}

	dav, err = storageSvc.Update(dav.Id, StorageInput{
		Name: "dav-norm",
		Type: "webdav",
		Config: map[string]any{
			"webdav_url":  "HTTPS://DAV.EXAMPLE.TEST:443/media/",
			"webdav_user": "bob",
			"webdav_pass": "pass-2",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if dav.ConfigVersion != 1 {
		t.Fatalf("WebDAV equivalent URL + credential change bumped config_version to %d, want 1", dav.ConfigVersion)
	}

	dav, err = storageSvc.Update(dav.Id, StorageInput{
		Name: "dav-norm",
		Type: "webdav",
		Config: map[string]any{
			"webdav_url":  "https://dav.example.test/other",
			"webdav_user": "bob",
			"webdav_pass": "pass-3",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if dav.ConfigVersion != 2 {
		t.Fatalf("WebDAV base path change config_version = %d, want 2", dav.ConfigVersion)
	}

	// IPv6 default port alias should also not change identity.
	changed, err := storage.LocationChanged(
		"webdav",
		map[string]any{"webdav_url": "https://[2001:db8::1]/media"},
		map[string]any{"webdav_url": "https://[2001:DB8::1]:443/media/"},
	)
	if err != nil || changed {
		t.Fatalf("IPv6 WebDAV equivalent URL reported changed=%v err=%v, want false, nil", changed, err)
	}

	// A location that cannot be used is replaced like any other.
	changed, err = storage.LocationChanged(
		"webdav",
		map[string]any{"webdav_url": "dav.example.test/media"},
		map[string]any{"webdav_url": "https://dav.example.test/media"},
	)
	if err != nil || !changed {
		t.Fatalf("repairing an unusable URL reported changed=%v err=%v, want true, nil", changed, err)
	}

	// 2. FTP: host case / password-only -> NO bump; ftp_user change -> BUMP.
	ftpBucket, err := storageSvc.Create(StorageInput{
		Name: "ftp-norm",
		Type: "ftp",
		Config: map[string]any{
			"ftp_host": "ftp.example.test",
			"ftp_port": 21,
			"ftp_user": "alice",
			"ftp_pass": "pass-1",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if ftpBucket.ConfigVersion != 1 {
		t.Fatalf("initial ftp config_version = %d, want 1", ftpBucket.ConfigVersion)
	}

	ftpBucket, err = storageSvc.Update(ftpBucket.Id, StorageInput{
		Name: "ftp-norm",
		Type: "ftp",
		Config: map[string]any{
			"ftp_host": "FTP.EXAMPLE.TEST",
			"ftp_port": 21,
			"ftp_user": "alice",
			"ftp_pass": "pass-2",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if ftpBucket.ConfigVersion != 1 {
		t.Fatalf("FTP host case + pass rotation bumped config_version to %d, want 1", ftpBucket.ConfigVersion)
	}

	ftpBucket, err = storageSvc.Update(ftpBucket.Id, StorageInput{
		Name: "ftp-norm",
		Type: "ftp",
		Config: map[string]any{
			"ftp_host": "ftp.example.test",
			"ftp_port": 21,
			"ftp_user": "bob",
			"ftp_pass": "pass-3",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if ftpBucket.ConfigVersion != 2 {
		t.Fatalf("FTP user change config_version = %d, want 2", ftpBucket.ConfigVersion)
	}

	// 3. S3: default port + uppercase host + region/creds/public_domain -> NO bump; bucket change -> BUMP.
	s3Bucket, err := storageSvc.Create(StorageInput{
		Name: "s3-norm",
		Type: "s3",
		Config: map[string]any{
			"s3_endpoint":   "https://s3.example.test",
			"s3_bucket":     "bucket-a",
			"s3_access_key": "ak-1",
			"s3_secret_key": "sk-1",
			"s3_region":     "us-east-1",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	s3Bucket, err = storageSvc.Update(s3Bucket.Id, StorageInput{
		Name: "s3-norm",
		Type: "s3",
		Config: map[string]any{
			"s3_endpoint":   "HTTPS://S3.EXAMPLE.TEST:443/",
			"s3_bucket":     "bucket-a",
			"s3_access_key": "ak-2",
			"s3_secret_key": "sk-2",
			"s3_region":     "eu-west-1",
			"public_domain": "https://img.example.test",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if s3Bucket.ConfigVersion != 1 {
		t.Fatalf("S3 equivalent endpoint + metadata/creds bumped config_version to %d, want 1", s3Bucket.ConfigVersion)
	}

	s3Bucket, err = storageSvc.Update(s3Bucket.Id, StorageInput{
		Name: "s3-norm",
		Type: "s3",
		Config: map[string]any{
			"s3_endpoint":   "https://s3.example.test",
			"s3_bucket":     "bucket-b",
			"s3_access_key": "ak-2",
			"s3_secret_key": "sk-3",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if s3Bucket.ConfigVersion != 2 {
		t.Fatalf("S3 bucket change config_version = %d, want 2", s3Bucket.ConfigVersion)
	}
}
