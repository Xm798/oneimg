package services

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"oneimg/backend/interfaces"
	"oneimg/backend/models"
	"oneimg/backend/utils/images"
	"oneimg/backend/utils/storageobject"

	"gorm.io/gorm"
)

func requireNoTagLinks(t *testing.T, db *gorm.DB) {
	t.Helper()
	var links int64
	if err := db.Model(&models.ImageToTags{}).Count(&links).Error; err != nil || links != 0 {
		t.Fatalf("tag links = %d, err = %v, want none", links, err)
	}
}

// Both transactions touch the bucket, the image and its tags, so they need one
// lock order. The deletion runs without its in-process locks to let them meet.
func TestDuplicateUploadAndDeletionOfItsImageDoNotDeadlock(t *testing.T) {
	db := newServiceTestDB(t)
	bucket := models.Buckets{Id: 1, Name: "local", Type: "default", ConfigVersion: 1}
	if err := db.Create(&bucket).Error; err != nil {
		t.Fatal(err)
	}
	image := models.Image{Url: "/uploads/a.png", Storage: "default", BucketId: 1}
	if err := db.Create(&image).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&models.ImageToTags{ImageId: image.Id, TagId: 1}).Error; err != nil {
		t.Fatal(err)
	}
	unlinked := make(chan struct{})
	var once sync.Once
	if err := db.Callback().Delete().After("gorm:delete").Register("test:pause", func(tx *gorm.DB) {
		if tx.Statement.Table == "image_to_tags" {
			once.Do(func() { close(unlinked); time.Sleep(200 * time.Millisecond) })
		}
	}); err != nil {
		t.Fatal(err)
	}
	deleted := make(chan error, 1)
	go func() { deleted <- commitDeletedImages(db, 1, []models.Image{image}) }()
	<-unlinked
	_, err := NewUploadService(db).commitUploadedFile(bucket, 1, []int{1}, &interfaces.ImageUploadResult{
		ID: image.Id, URL: image.Url, Storage: "default", Duplicate: true,
	})
	if !errors.Is(err, errDuplicateDeleted) || !errors.Is(err, storageobject.ErrConflict) {
		t.Fatalf("duplicate commit = %v, want errDuplicateDeleted", err)
	}
	if err := <-deleted; err != nil {
		t.Fatal(err)
	}
	requireNoTagLinks(t, db)
}

func TestUploadStoresTheFileWhenItsDuplicateIsBeingDeleted(t *testing.T) {
	db, user := setupUploadTopologyEnv(t)
	entered, resume := make(chan struct{}), make(chan struct{})
	var once sync.Once
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		once.Do(func() { close(entered) })
		<-resume
		w.WriteHeader(http.StatusNoContent)
	}))
	defer upstream.Close()
	if err := db.Create(&models.Buckets{Id: 2, Name: "dav", Type: "webdav", ConfigVersion: 1, Config: map[string]any{"webdav_url": upstream.URL}}).Error; err != nil {
		t.Fatal(err)
	}
	store := &fakeTopologyStore{bucketType: "webdav"}
	service := NewUploadService(db)
	service.storageFactory = &fakeTopologyFactory{openFn: func(models.Buckets) (*fakeTopologyStore, error) { return store, nil }}
	upload := func() UploadFileResult {
		results, err := service.UploadBatch(context.Background(), user, []*multipart.FileHeader{makeTopologyPNGHeader(t, "photo.png")}, 2, nil)
		if err != nil {
			t.Fatal(err)
		}
		return results[0]
	}
	original := upload()
	if original.Error != nil {
		t.Fatal(original.Error)
	}
	if again := upload(); again.Error != nil || again.ImageID != original.ImageID || !again.Result.Duplicate {
		t.Fatalf("second upload = %+v, want the first image", again)
	}

	deleted := make(chan error, 1)
	go func() { deleted <- NewImageService(db).Delete(context.Background(), original.ImageID) }()
	<-entered
	uploaded := make(chan UploadFileResult, 1)
	go func() { uploaded <- upload() }()
	select {
	case result := <-uploaded:
		t.Fatalf("upload = %+v before the deletion of its duplicate ended", result)
	case <-time.After(100 * time.Millisecond):
	}
	close(resume)
	if err := <-deleted; err != nil {
		t.Fatal(err)
	}
	result := <-uploaded
	if result.Error != nil || result.Result.Duplicate {
		t.Fatalf("upload = %+v, want a newly stored image", result)
	}
	var images []models.Image
	if err := db.Find(&images).Error; err != nil {
		t.Fatal(err)
	}
	created, removed := store.snapshotKeys()
	if len(images) != 1 || images[0].Id != result.ImageID || !slices.Contains(created, images[0].Url) || images[0].Url == original.Result.URL || len(removed) != 0 {
		t.Fatalf("images = %+v, created = %v, removed = %v", images, created, removed)
	}
}

// lostDuplicate uploads a file to a local bucket and removes its main object. The
// old thumbnail stays, as does the poster, which another image uses too.
func lostDuplicate(t *testing.T) (db *gorm.DB, original models.Image, upload func() UploadFileResult) {
	t.Helper()
	t.Chdir(t.TempDir())
	db, user := setupUploadTopologyEnv(t)
	if err := db.Model(&models.Settings{}).Where("1 = 1").Update("thumbnail", true).Error; err != nil {
		t.Fatal(err)
	}
	upload = func() UploadFileResult {
		results, err := NewUploadService(db).UploadBatch(context.Background(), user, []*multipart.FileHeader{makeTopologyPNGHeader(t, "photo.png")}, 1, []int{1})
		if err != nil {
			t.Error(err)
			return UploadFileResult{}
		}
		return results[0]
	}
	if err := db.Create(&models.Tags{Name: "tag"}).Error; err != nil {
		t.Fatal(err)
	}
	first := upload()
	if first.Error != nil {
		t.Fatal(first.Error)
	}
	shared := models.Image{Url: "/uploads/shared.png", Storage: "default", BucketId: 1, StorageBytes: new(int64)}
	if err := db.Create(&shared).Error; err != nil {
		t.Fatal(err)
	}
	writeAccountingFile(t, "uploads/shared.png", []byte("shared"))
	created := time.Date(2020, 1, 2, 3, 4, 5, 0, time.UTC)
	if err := db.Model(&models.Image{}).Where("id = ?", first.ImageID).Updates(map[string]any{
		"poster": shared.Url, "created_at": created, "storage_bytes": nil,
	}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.First(&original, first.ImageID).Error; err != nil {
		t.Fatal(err)
	}
	if original.Thumbnail == "" {
		t.Fatal("the upload has no thumbnail")
	}
	if err := os.Remove("." + original.Url); err != nil {
		t.Fatal(err)
	}
	return db, original, upload
}

func requireRestored(t *testing.T, db *gorm.DB, original models.Image) {
	t.Helper()
	var images []models.Image
	if err := db.Order("id").Find(&images).Error; err != nil {
		t.Fatal(err)
	}
	if len(images) != 2 || images[0].Id != original.Id {
		t.Fatalf("images = %+v, want the original record and the one that shares its poster", images)
	}
	restored := images[0]
	if restored.Url == original.Url || restored.URLSearch != models.SearchKey(restored.Url) || !restored.CreatedAt.Equal(original.CreatedAt) {
		t.Fatalf("restored = %+v, original = %+v", restored, original)
	}
	bytes, known := localStoredBytes(restored, "uploads", "data")
	if !known || restored.StorageBytes == nil || *restored.StorageBytes != bytes {
		t.Fatalf("restored = %+v, want the size of its %d stored bytes", restored, bytes)
	}
	var bucket models.Buckets
	if err := db.First(&bucket, 1).Error; err != nil {
		t.Fatal(err)
	}
	if bucket.Usage != uint64(bytes) {
		t.Fatalf("usage = %d, want %d", bucket.Usage, bytes)
	}
	var links int64
	if err := db.Model(&models.ImageToTags{}).Where("image_id = ?", original.Id).Count(&links).Error; err != nil || links != 1 {
		t.Fatalf("tag links = %d, err = %v, want 1", links, err)
	}
	var files []string
	for _, root := range []string{"uploads", "data/thumbnails"} {
		if err := filepath.WalkDir(root, func(name string, entry fs.DirEntry, err error) error {
			if err == nil && !entry.IsDir() {
				files = append(files, name)
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	want := []string{"uploads/shared.png", restored.Url[1:], "data" + restored.Thumbnail}
	slices.Sort(files)
	slices.Sort(want)
	if !slices.Equal(files, want) {
		t.Fatalf("files = %v, want %v", files, want)
	}
}

func TestUploadRestoresADuplicateThatLostItsMainObject(t *testing.T) {
	db, original, upload := lostDuplicate(t)
	result := upload()
	if result.Error != nil || result.Result.Duplicate || result.ImageID != original.Id {
		t.Fatalf("upload = %+v, want the file stored for image %d", result, original.Id)
	}
	requireRestored(t, db, original)
	if again := upload(); again.Error != nil || !again.Result.Duplicate || again.ImageID != original.Id {
		t.Fatalf("next upload = %+v, want the restored image", again)
	}
}

// waitForObjectLock returns once something waits for the lock on key that the test holds.
func waitForObjectLock(t *testing.T, key string) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		objectLocks.Lock()
		waiting := objectLocks.entries[key] != nil && objectLocks.entries[key].refs > 1
		objectLocks.Unlock()
		if waiting {
			return
		}
	}
	t.Fatalf("nothing waits for the lock on %q", key)
}

func TestDeleteLocksTheObjectsOfAnImageRestoredMeanwhile(t *testing.T) {
	t.Chdir(t.TempDir())
	db := newServiceTestDB(t)
	bucket := models.Buckets{Id: 1, Name: "local", Type: "default"}
	if err := db.Create(&bucket).Error; err != nil {
		t.Fatal(err)
	}
	image := models.Image{Url: "/uploads/lost.png", Storage: "default", BucketId: 1}
	if err := db.Create(&image).Error; err != nil {
		t.Fatal(err)
	}
	restored := image
	restored.Url = "/uploads/restored.png"
	writeAccountingFile(t, "uploads/restored.png", []byte("restored"))
	oldKeys, err := imageObjectKeys(image, bucket)
	if err != nil {
		t.Fatal(err)
	}
	newKeys, err := imageObjectKeys(restored, bucket)
	if err != nil {
		t.Fatal(err)
	}

	unlockOld, unlockNew := lockObjects(oldKeys), lockObjects(newKeys)
	deleted := make(chan error, 1)
	go func() { deleted <- NewImageService(db).Delete(context.Background(), image.Id) }()
	waitForObjectLock(t, oldKeys[0])
	if err := db.Model(&image).Update("url", restored.Url).Error; err != nil {
		t.Fatal(err)
	}
	unlockOld()
	waitForObjectLock(t, newKeys[0])
	if _, err := os.Stat("uploads/restored.png"); err != nil {
		t.Fatalf("object was deleted without its lock: %v", err)
	}
	unlockNew()
	if err := <-deleted; err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat("uploads/restored.png"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("restored file: %v, want it deleted", err)
	}
	requireImages(t, db, 1)
}

func TestConcurrentUploadsRestoreALostDuplicateOnce(t *testing.T) {
	db, original, upload := lostDuplicate(t)
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			result := upload()
			for errors.Is(result.Error, images.ErrProcessingBusy) {
				result = upload()
			}
			if result.Error != nil || result.ImageID != original.Id {
				t.Errorf("upload = %+v, want image %d", result, original.Id)
			}
		})
	}
	wg.Wait()
	requireRestored(t, db, original)
}

func TestUploadKeepsADuplicateWhoseObjectCannotBeChecked(t *testing.T) {
	db, user := setupUploadTopologyEnv(t)
	store := &fakeTopologyStore{bucketType: "default"}
	service := NewUploadService(db)
	service.storageFactory = &fakeTopologyFactory{openFn: func(models.Buckets) (*fakeTopologyStore, error) { return store, nil }}
	var ids []int
	for range 2 {
		results, err := service.UploadBatch(context.Background(), user, []*multipart.FileHeader{makeTopologyPNGHeader(t, "photo.png")}, 1, nil)
		if err != nil || results[0].Error != nil {
			t.Fatal(err, results)
		}
		ids = append(ids, results[0].ImageID)
		store.lost, store.existsErr = true, errors.New("timeout")
	}
	if created, _ := store.snapshotKeys(); ids[0] != ids[1] || len(created) != 2 {
		t.Fatalf("images = %v, objects = %v, want one image with its thumbnail", ids, created)
	}
}

func TestUploadRemovesTheHiddenB2VersionsOfALostDuplicate(t *testing.T) {
	for name, shared := range map[string]bool{"unused": false, "used by another image": true} {
		t.Run(name, func(t *testing.T) {
			db, user := setupUploadTopologyEnv(t)
			var mu sync.Mutex
			var deleted []string
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodDelete {
					mu.Lock()
					defer mu.Unlock()
					deleted = append(deleted, r.URL.Path+"@"+r.URL.Query().Get("versionId"))
					w.WriteHeader(http.StatusNoContent)
					return
				}
				key := r.URL.Query().Get("prefix")
				_, _ = fmt.Fprintf(w, `<ListVersionsResult><IsTruncated>false</IsTruncated>`+
					`<DeleteMarker><Key>%[1]s</Key><VersionId>marker</VersionId><IsLatest>true</IsLatest></DeleteMarker>`+
					`<Version><Key>%[1]s</Key><VersionId>old</VersionId><IsLatest>false</IsLatest></Version></ListVersionsResult>`, key)
			}))
			defer upstream.Close()
			if err := db.Create(&models.Buckets{Id: 2, Name: "b2", Type: "b2", ConfigVersion: 1, Config: map[string]any{
				"b2_endpoint": upstream.URL, "b2_bucket": "media", "b2_access_key": "ak", "b2_secret_key": "sk",
			}}).Error; err != nil {
				t.Fatal(err)
			}
			store := &fakeTopologyStore{bucketType: "b2"}
			service := NewUploadService(db)
			service.storageFactory = &fakeTopologyFactory{openFn: func(models.Buckets) (*fakeTopologyStore, error) { return store, nil }}
			upload := func() UploadFileResult {
				results, err := service.UploadBatch(context.Background(), user, []*multipart.FileHeader{makeTopologyPNGHeader(t, "photo.png")}, 2, nil)
				if err != nil || results[0].Error != nil {
					t.Fatal(err, results)
				}
				return results[0]
			}
			original := upload()
			if shared {
				if err := db.Create(&models.Image{Url: original.Result.URL, Storage: "b2", BucketId: 2}).Error; err != nil {
					t.Fatal(err)
				}
			}
			store.lost = true
			if again := upload(); again.ImageID != original.ImageID || again.Result.URL == original.Result.URL {
				t.Fatalf("upload = %+v, want image %d stored under a new name", again, original.ImageID)
			}
			for _, version := range []string{"old", "marker"} {
				if got := slices.Contains(deleted, "/media"+original.Result.URL+"@"+version); got == shared {
					t.Errorf("version %q of the old object deleted = %v, want %v (deleted: %v)", version, got, !shared, deleted)
				}
			}
		})
	}
}
