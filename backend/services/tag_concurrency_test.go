package services

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"oneimg/backend/interfaces"
	"oneimg/backend/models"

	"gorm.io/gorm"
)

// All transactions that touch tag links meet here. Reversed orders make them
// lock rows crosswise unless they take the bucket rows first.
func TestTagEditsUploadsAndDeletionsDoNotDeadlock(t *testing.T) {
	db := newServiceTestDB(t)
	buckets := []models.Buckets{{Id: 1, Name: "a", Type: "default", ConfigVersion: 1}, {Id: 2, Name: "b", Type: "default", ConfigVersion: 1}}
	if err := db.Create(&buckets).Error; err != nil {
		t.Fatal(err)
	}
	for round := range 10 {
		tags := make([]models.Tags, 10)
		for i := range tags {
			tags[i].Name = fmt.Sprintf("%d-%d", round, i)
		}
		if err := db.Create(&tags).Error; err != nil {
			t.Fatal(err)
		}
		var tagIDs, ids []int
		for _, tag := range tags {
			tagIDs = append(tagIDs, tag.Id)
		}
		images := make([]models.Image, 40)
		for i := range images {
			images[i] = models.Image{Url: fmt.Sprintf("/uploads/%d-%d.png", round, i), Storage: "default", BucketId: 1 + i%2, StorageBytes: new(int64)}
		}
		if err := db.Create(&images).Error; err != nil {
			t.Fatal(err)
		}
		inBucket := map[int][]models.Image{}
		for _, image := range images {
			ids = append(ids, image.Id)
			inBucket[image.BucketId] = append(inBucket[image.BucketId], image)
		}
		reversed := slices.Clone(ids)
		slices.Reverse(reversed)
		service := NewTagService(db)
		if err := service.UpdateImageTags(ids, tagIDs, nil); err != nil {
			t.Fatal(err)
		}

		var wg sync.WaitGroup
		start := make(chan struct{})
		run := func(name string, fn func() error) {
			wg.Go(func() {
				<-start
				if err := fn(); err != nil && !errors.Is(err, gorm.ErrRecordNotFound) && !errors.Is(err, errDuplicateDeleted) {
					t.Errorf("round %d: %s: %v", round, name, err)
				}
			})
		}
		run("edit", func() error { return service.UpdateImageTags(ids, tagIDs[:5], tagIDs[5:]) })
		run("reversed edit", func() error { return service.UpdateImageTags(reversed, tagIDs[5:], tagIDs[:5]) })
		run("delete tag", func() error { return service.Delete(tagIDs[0]) })
		for _, bucket := range buckets {
			run("delete images", func() error {
				return commitDeletedImages(db.WithContext(context.Background()), bucket.Id, inBucket[bucket.Id][:10])
			})
		}
		run("duplicate upload", func() error {
			image := images[0]
			_, err := NewUploadService(db).commitUploadedFile(buckets[0], 1, tagIDs, &interfaces.ImageUploadResult{ID: image.Id, URL: image.Url, Storage: "default", Duplicate: true})
			return err
		})
		close(start)
		wg.Wait()
		requireNoOrphanLinks(t, db)
	}
}

func requireNoOrphanLinks(t *testing.T, db *gorm.DB) {
	t.Helper()
	var orphans int64
	if err := db.Model(&models.ImageToTags{}).
		Where("image_id NOT IN (SELECT id FROM images) OR tag_id NOT IN (SELECT id FROM tags)").Count(&orphans).Error; err != nil || orphans != 0 {
		t.Fatalf("orphan tag links = %d, err = %v, want none", orphans, err)
	}
}

// The edit starts while the deletion of its image is about to commit.
func TestTagEditOfAnImageBeingDeletedFindsNoImage(t *testing.T) {
	db := newServiceTestDB(t)
	if err := db.Create(&models.Buckets{Id: 1, Name: "local", Type: "default"}).Error; err != nil {
		t.Fatal(err)
	}
	image := models.Image{Url: "/uploads/a.png", Storage: "default", BucketId: 1, StorageBytes: new(int64)}
	tag := models.Tags{Name: "tag"}
	if err := errors.Join(db.Create(&image).Error, db.Create(&tag).Error); err != nil {
		t.Fatal(err)
	}
	edited := make(chan error, 1)
	err := db.Transaction(func(tx *gorm.DB) error {
		if err := lockBucketRow(tx, 1); err != nil {
			return err
		}
		if err := tx.Delete(&image).Error; err != nil {
			return err
		}
		go func() { edited <- NewTagService(db).UpdateImageTags([]int{image.Id}, []int{tag.Id}, nil) }()
		time.Sleep(200 * time.Millisecond)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := <-edited; !errors.Is(err, gorm.ErrRecordNotFound) {
		t.Fatalf("edit = %v, want ErrRecordNotFound", err)
	}
	requireNoOrphanLinks(t, db)
}

// The edit removes one link and then inserts another that the deletion also locks.
func TestTagEditAndImageDeletionDoNotDeadlock(t *testing.T) {
	db := newServiceTestDB(t)
	if err := db.Create(&models.Buckets{Id: 1, Name: "local", Type: "default"}).Error; err != nil {
		t.Fatal(err)
	}
	image := models.Image{Url: "/uploads/a.png", Storage: "default", BucketId: 1, StorageBytes: new(int64)}
	tags := []models.Tags{{Name: "a"}, {Name: "b"}}
	if err := errors.Join(db.Create(&image).Error, db.Create(&tags).Error); err != nil {
		t.Fatal(err)
	}
	if err := NewTagService(db).UpdateImageTags([]int{image.Id}, []int{tags[0].Id, tags[1].Id}, nil); err != nil {
		t.Fatal(err)
	}
	unlinked := make(chan struct{})
	var once sync.Once
	if err := db.Callback().Delete().After("gorm:delete").Register("test:pause", func(*gorm.DB) {
		once.Do(func() { close(unlinked); time.Sleep(200 * time.Millisecond) })
	}); err != nil {
		t.Fatal(err)
	}
	edited := make(chan error, 1)
	go func() {
		edited <- NewTagService(db).UpdateImageTags([]int{image.Id}, []int{tags[0].Id}, []int{tags[1].Id})
	}()
	<-unlinked
	if err := errors.Join(commitDeletedImages(db, 1, []models.Image{image}), <-edited); err != nil {
		t.Fatal(err)
	}
	requireNoOrphanLinks(t, db)
}
