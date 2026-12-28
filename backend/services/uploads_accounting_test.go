package services

import (
	"errors"
	"mime/multipart"
	"slices"
	"testing"

	"oneimg/backend/models"
)

func TestUploadAccountingIsTransactionalForDefaultAndRemoteBuckets(t *testing.T) {
	for _, bucketType := range []string{"default", "s3"} {
		t.Run(bucketType, func(t *testing.T) {
			db, user := setupUploadTopologyEnv(t)
			if err := db.Model(&models.Settings{}).Where("id = ?", 1).Update("thumbnail", true).Error; err != nil {
				t.Fatal(err)
			}
			bucket := models.Buckets{Id: 1}
			if bucketType != "default" {
				bucket = models.Buckets{Id: 2, Name: "remote", Type: bucketType, Config: map[string]any{}, ConfigVersion: 1}
				if err := db.Create(&bucket).Error; err != nil {
					t.Fatal(err)
				}
			}
			tag := models.Tags{Name: "tag"}
			if err := db.Create(&tag).Error; err != nil {
				t.Fatal(err)
			}
			store := &fakeTopologyStore{bucketType: bucketType}
			service := NewUploadService(db)
			service.storageFactory = &fakeTopologyFactory{openFn: func(models.Buckets) (*fakeTopologyStore, error) { return store, nil }}
			first, cleanupFirst := makeSizedPNGHeader(t, "first.png", 8)
			defer cleanupFirst()
			second, cleanupSecond := makeSizedPNGHeader(t, "second.png", 64)
			defer cleanupSecond()

			results, err := service.UploadBatch(newUploadTestGinContext(user), user, []*multipart.FileHeader{first}, bucket.Id, []int{tag.Id})
			if err != nil || results[0].Error != nil {
				t.Fatalf("results = %#v, error = %v", results, err)
			}
			uploaded := results[0].Result
			want := uploaded.FileSize + uploaded.ThumbnailSize
			if uploaded.ThumbnailSize == 0 {
				t.Fatal("upload stored no thumbnail")
			}
			if err := db.Model(&models.Buckets{}).Where("id = ?", bucket.Id).Update("capacity", want+1).Error; err != nil {
				t.Fatal(err)
			}
			kept, _ := store.snapshotKeys()

			// The rejected file must not stop the rest of the batch.
			results, err = service.UploadBatch(newUploadTestGinContext(user), user, []*multipart.FileHeader{second, first}, bucket.Id, []int{tag.Id})
			if err != nil {
				t.Fatal(err)
			}
			if !errors.Is(results[0].Error, ErrStorageCapacityExceeded) || results[1].Error != nil || !results[1].Result.Duplicate {
				t.Fatalf("results = %#v", results)
			}
			created, deleted := store.snapshotKeys()
			if len(deleted) != 2 || !slices.Equal(deleted, created[len(kept):]) {
				t.Fatalf("created %v after %v, cleaned %v", created, kept, deleted)
			}

			if err := db.First(&bucket, bucket.Id).Error; err != nil {
				t.Fatal(err)
			}
			if bucket.Usage != uint64(want) {
				t.Fatalf("bucket usage = %d, want %d", bucket.Usage, want)
			}
			var images []models.Image
			if err := db.Find(&images).Error; err != nil {
				t.Fatal(err)
			}
			if len(images) != 1 || images[0].StorageBytes == nil || *images[0].StorageBytes != want {
				t.Fatalf("stored images = %#v", images)
			}
			var links int64
			if err := db.Model(&models.ImageToTags{}).Where("image_id = ?", images[0].Id).Count(&links).Error; err != nil || links != 1 {
				t.Fatalf("tag links = %d, err = %v, want 1", links, err)
			}
		})
	}
}

func TestUploadWithoutStoredThumbnailCountsOnlyMainImage(t *testing.T) {
	db, user := setupUploadTopologyEnv(t)
	if err := db.Model(&models.Settings{}).Where("id = ?", 1).Update("thumbnail", false).Error; err != nil {
		t.Fatal(err)
	}
	service := NewUploadService(db)
	service.storageFactory = &fakeTopologyFactory{openFn: func(models.Buckets) (*fakeTopologyStore, error) {
		return &fakeTopologyStore{bucketType: "default"}, nil
	}}
	header, cleanup := makeTopologyPNGHeader(t, "main.png")
	defer cleanup()
	results, err := service.UploadBatch(newUploadTestGinContext(user), user, []*multipart.FileHeader{header}, 1, nil)
	if err != nil || results[0].Error != nil {
		t.Fatalf("results = %#v, error = %v", results, err)
	}
	var image models.Image
	if err := db.First(&image).Error; err != nil {
		t.Fatal(err)
	}
	if image.StorageBytes == nil || *image.StorageBytes != results[0].Result.FileSize {
		t.Fatalf("storage_bytes = %v, want %d", image.StorageBytes, results[0].Result.FileSize)
	}
}
