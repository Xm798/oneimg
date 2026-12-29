package services

import (
	"testing"

	"oneimg/backend/models"
	"oneimg/backend/utils/webpcache"
)

func TestDeletingImagesClearsTheirWebPCopies(t *testing.T) {
	db := newServiceTestDB(t)
	previous := webpcache.Current()
	cache := webpcache.New(t.TempDir(), 1<<20)
	webpcache.SetCurrent(cache)
	t.Cleanup(func() { webpcache.SetCurrent(previous) })

	bucket := models.Buckets{Id: 7, Name: "remote", Type: "s3", Config: map[string]any{}}
	if err := db.Create(&bucket).Error; err != nil {
		t.Fatal(err)
	}
	stored := make([]models.Image, 3)
	for i := range stored {
		stored[i] = models.Image{Url: "/image", FileName: "image", BucketId: bucket.Id, UserId: 1}
		if err := db.Create(&stored[i]).Error; err != nil {
			t.Fatal(err)
		}
		if err := cache.Put(webpcache.Name(stored[i].Id, "image", 85), nil); err != nil {
			t.Fatal(err)
		}
	}
	requireCached := func(want ...bool) {
		t.Helper()
		for i, image := range stored {
			if _, found := cache.Open(webpcache.Name(image.Id, "image", 85)); found != want[i] {
				t.Fatalf("image %d cached = %v, want %v", i, found, want[i])
			}
		}
	}

	if err := commitDeletedImages(db, bucket.Id, stored[:1]); err != nil {
		t.Fatal(err)
	}
	requireCached(false, true, true)
	if err := NewStorageService(db).deleteBucketRecords(bucket); err != nil {
		t.Fatal(err)
	}
	requireCached(false, false, false)
}
