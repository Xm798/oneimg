package services

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"oneimg/backend/config"
	"oneimg/backend/interfaces"
	"oneimg/backend/models"

	"gorm.io/gorm"
)

// pausedPurge runs a purge of bucket 2 with one image per batch and stops it
// while the first image is being deleted.
type pausedPurge struct {
	db      *gorm.DB
	bucket  models.Buckets
	resume  chan struct{}
	done    chan error
	mu      sync.Mutex
	deleted []string
}

func startPausedPurge(t *testing.T) *pausedPurge {
	t.Helper()
	previous := config.App
	config.App = &config.Config{ConfigSecret: "test-only-secret"}
	t.Cleanup(func() { config.App = previous })
	p := &pausedPurge{db: newServiceTestDB(t), resume: make(chan struct{}), done: make(chan error, 1)}
	entered := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p.mu.Lock()
		p.deleted = append(p.deleted, r.URL.Path)
		first := len(p.deleted) == 1
		p.mu.Unlock()
		if first {
			close(entered)
			<-p.resume
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(upstream.Close)
	if err := p.db.Create(&models.Settings{DefaultStorage: 1}).Error; err != nil {
		t.Fatal(err)
	}
	p.bucket = models.Buckets{Id: 2, Name: "purged", Type: "webdav", ConfigVersion: 1, Config: map[string]any{
		"webdav_url": upstream.URL + "/old", "webdav_user": "u", "webdav_pass": "p",
	}}
	other := models.Buckets{Id: 3, Name: "other", Type: "webdav", ConfigVersion: 1, Config: map[string]any{"webdav_url": upstream.URL + "/other"}}
	if err := p.db.Create(&[]models.Buckets{{Id: 1, Name: "local", Type: "default"}, p.bucket, other}).Error; err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 3; i++ {
		if err := p.db.Create(&models.Image{Url: fmt.Sprintf("/%d.png", i), Storage: "webdav", BucketId: 2}).Error; err != nil {
			t.Fatal(err)
		}
	}
	service := NewStorageService(p.db)
	service.purgeBatchSize = 1
	go func() { p.done <- service.Delete(context.Background(), 2, true) }()
	<-entered
	return p
}

// betweenBatches runs change, which needs the topology lock, between the first two batches.
func (p *pausedPurge) betweenBatches(t *testing.T, change func() error) (purgeErr error) {
	t.Helper()
	changed := make(chan error, 1)
	go func() { changed <- change() }()
	// Readers are refused as soon as change waits, which puts it before the next batch.
	for storageTopology.TryRLock() {
		storageTopology.RUnlock()
		time.Sleep(time.Millisecond)
	}
	close(p.resume)
	if err := <-changed; err != nil {
		t.Fatal(err)
	}
	return <-p.done
}

func (p *pausedPurge) requireKept(t *testing.T, wantImages []int, wantDeleted []string) {
	t.Helper()
	var ids []int
	if err := p.db.Model(&models.Image{}).Where("bucket_id = 2").Order("id").Pluck("id", &ids).Error; err != nil {
		t.Fatal(err)
	}
	var buckets int64
	if err := p.db.Model(&models.Buckets{}).Where("id = 2").Count(&buckets).Error; err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(ids, wantImages) || !slices.Equal(p.deleted, wantDeleted) || (buckets == 1) != (len(wantImages) > 0) {
		t.Fatalf("images = %v, deleted = %v, buckets = %d, want images %v, deleted %v", ids, p.deleted, buckets, wantImages, wantDeleted)
	}
}

func (p *pausedPurge) update(url, password string) error {
	_, err := NewStorageService(p.db).Update(2, StorageInput{Name: "purged", Type: "webdav", Config: map[string]any{
		"webdav_url": url, "webdav_user": "u", "webdav_pass": password,
	}})
	return err
}

func (p *pausedPurge) commitUpload() error {
	_, err := NewUploadService(p.db).commitUploadedFile(p.bucket, 1, nil, &interfaces.ImageUploadResult{
		URL: "/new.png", FileName: "new.png", Storage: "webdav", FileSize: 1,
	})
	return err
}

func TestPurgeLetsBucketEditsAndDeletionsThroughBetweenBatches(t *testing.T) {
	t.Chdir(t.TempDir())
	p := startPausedPurge(t)
	writeAccountingFile(t, "uploads/local.png", []byte("x"))
	local := models.Image{Url: "/uploads/local.png", Storage: "default", BucketId: 1}
	if err := p.db.Create(&local).Error; err != nil {
		t.Fatal(err)
	}
	remaining := make(chan int64, 1)
	err := p.betweenBatches(t, func() error {
		if _, err := NewStorageService(p.db).SetDisabled(3, true); err != nil {
			return err
		}
		var count int64
		err := p.db.Model(&models.Image{}).Where("bucket_id = 2").Count(&count).Error
		remaining <- count
		return errors.Join(err, NewImageService(p.db).Delete(context.Background(), local.Id))
	})
	if err != nil {
		t.Fatal(err)
	}
	if count := <-remaining; count == 0 {
		t.Fatal("another bucket could not be edited before the purge ended")
	}
	p.requireKept(t, nil, []string{"/old/1.png", "/old/2.png", "/old/3.png"})
}

func TestPurgeStopsWhenTheBucketMoves(t *testing.T) {
	p := startPausedPurge(t)
	moved := strings.Replace(p.bucket.Config["webdav_url"].(string), "/old", "/new", 1)
	if err := p.betweenBatches(t, func() error { return p.update(moved, "p") }); !errors.Is(err, ErrPurgeInterrupted) || !errors.Is(err, ErrStorageDelete) {
		t.Fatalf("purge = %v, want ErrPurgeInterrupted", err)
	}
	p.requireKept(t, []int{2, 3}, []string{"/old/1.png"})
}

func TestPurgeContinuesWithNewCredentials(t *testing.T) {
	p := startPausedPurge(t)
	if err := p.betweenBatches(t, func() error { return p.update(p.bucket.Config["webdav_url"].(string), "rotated") }); err != nil {
		t.Fatal(err)
	}
	p.requireKept(t, nil, []string{"/old/1.png", "/old/2.png", "/old/3.png"})
}

func TestPurgeStopsWhenTheBucketIsEnabledForNewUploads(t *testing.T) {
	p := startPausedPurge(t)
	var uploadErr error
	err := p.betweenBatches(t, func() error {
		_, err := NewStorageService(p.db).SetDisabled(2, false)
		uploadErr = p.commitUpload()
		return err
	})
	if !errors.Is(err, ErrPurgeInterrupted) || uploadErr != nil {
		t.Fatalf("purge = %v, upload = %v, want ErrPurgeInterrupted and a stored upload", err, uploadErr)
	}
	p.requireKept(t, []int{2, 3, 4}, []string{"/old/1.png"})
}

func TestPurgeRefusesUploadsBetweenBatches(t *testing.T) {
	p := startPausedPurge(t)
	upload := make(chan error, 1)
	go func() { upload <- p.commitUpload() }()
	close(p.resume)
	if err := <-p.done; err != nil {
		t.Fatal(err)
	}
	if err := <-upload; !errors.Is(err, ErrStorageDisabled) && !errors.Is(err, ErrStorageConfigChanged) {
		t.Fatalf("upload during the purge = %v, want it refused", err)
	}
	p.requireKept(t, nil, []string{"/old/1.png", "/old/2.png", "/old/3.png"})
}

func TestPurgesDeletionsUploadsAndEditsDoNotDeadlock(t *testing.T) {
	t.Chdir(t.TempDir())
	db := newServiceTestDB(t)
	previous := config.App
	config.App = &config.Config{ConfigSecret: "test-only-secret"}
	t.Cleanup(func() { config.App = previous })
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }))
	defer upstream.Close()
	if err := db.Create(&models.Settings{DefaultStorage: 1}).Error; err != nil {
		t.Fatal(err)
	}
	const perBucket = 12
	location := map[string]any{"webdav_url": upstream.URL, "webdav_user": "u", "webdav_pass": "p"}
	var images []models.Image
	for id := 2; id <= 4; id++ {
		if err := db.Create(&models.Buckets{Id: id, Name: fmt.Sprint(id), Type: "webdav", ConfigVersion: 1, Config: location}).Error; err != nil {
			t.Fatal(err)
		}
		// The buckets share a location, so their purges compete for the same objects.
		for i := range perBucket {
			images = append(images, models.Image{Url: fmt.Sprintf("/%d.png", i), Thumbnail: fmt.Sprintf("/%d.png", (i+id)%perBucket), Storage: "webdav", BucketId: id})
		}
	}
	if err := db.Create(&images).Error; err != nil {
		t.Fatal(err)
	}

	var work sync.WaitGroup
	fail := make(chan error, 100)
	run := func(fn func() error, allowed ...error) {
		work.Go(func() {
			err := fn()
			if err != nil && !slices.ContainsFunc(allowed, func(target error) bool { return errors.Is(err, target) }) {
				fail <- err
			}
		})
	}
	for id := 2; id <= 3; id++ {
		run(func() error {
			service := NewStorageService(db)
			service.purgeBatchSize = 3
			return service.Delete(context.Background(), id, true)
		})
		run(func() error {
			bucket := models.Buckets{Id: id, Type: "webdav", ConfigVersion: 1}
			_, err := NewUploadService(db).commitUploadedFile(bucket, 1, nil, &interfaces.ImageUploadResult{URL: "/new.png", Storage: "webdav", FileSize: 1})
			return err
		}, ErrStorageDisabled, ErrStorageConfigChanged)
	}
	for range 5 {
		run(func() error {
			_, err := NewStorageService(db).SetDisabled(4, rand.IntN(2) == 0)
			return err
		})
	}
	for _, index := range rand.Perm(len(images))[:12] {
		run(func() error { return NewImageService(db).Delete(context.Background(), images[index].Id) }, gorm.ErrRecordNotFound)
	}
	finished := make(chan struct{})
	go func() { work.Wait(); close(finished) }()
	select {
	case <-finished:
	case <-time.After(30 * time.Second):
		t.Fatal("deadlock")
	}
	close(fail)
	for err := range fail {
		t.Error(err)
	}
	var left int64
	if err := db.Model(&models.Image{}).Where("bucket_id IN (2, 3)").Count(&left).Error; err != nil || left != 0 {
		t.Fatalf("images left in purged buckets = %d, err = %v", left, err)
	}
}
