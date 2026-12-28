package services

import (
	"context"
	"errors"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"
	"time"

	"oneimg/backend/interfaces"
	"oneimg/backend/models"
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
		results, err := service.UploadBatch(newUploadTestGinContext(user), user, []*multipart.FileHeader{makeTopologyPNGHeader(t, "photo.png")}, 2, nil)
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
