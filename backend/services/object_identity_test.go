package services

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"oneimg/backend/config"
	"oneimg/backend/models"
	"oneimg/backend/storage"

	"gorm.io/gorm"
)

func TestEndpointUpdateCannotChangeCrossBucketReferencesDuringDeletion(t *testing.T) {
	db := newServiceTestDB(t)
	config.App = &config.Config{ConfigSecret: "test-only-secret"}
	deleting, resume := make(chan struct{}), make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodDelete {
			t.Error("unexpected upstream method", r.Method)
		}
		close(deleting)
		<-resume
		w.WriteHeader(http.StatusNoContent)
	}))
	defer upstream.Close()
	buckets := []models.Buckets{
		{Id: 2, Name: "a", Type: "webdav", Config: map[string]any{"webdav_url": upstream.URL, "webdav_user": "test", "webdav_pass": "test-only"}},
		{Id: 3, Name: "b", Type: "webdav", Config: map[string]any{"webdav_url": "http://unused.example.test", "webdav_user": "test", "webdav_pass": "test-only"}},
	}
	if err := db.Create(&buckets).Error; err != nil {
		t.Fatal(err)
	}
	records := []models.Image{{Url: "/same.png", Storage: "webdav", BucketId: 2}, {Url: "/same.png", Storage: "webdav", BucketId: 3}}
	if err := db.Create(&records).Error; err != nil {
		t.Fatal(err)
	}
	deleted := make(chan error, 1)
	go func() { deleted <- NewImageService(db).Delete(context.Background(), records[0].Id) }()
	<-deleting
	updated, started := make(chan error, 1), make(chan struct{})
	go func() {
		close(started)
		_, err := NewStorageService(db).Update(3, StorageInput{Name: "b", Type: "webdav", Config: map[string]any{"webdav_url": upstream.URL, "webdav_pass": "new-test-only"}})
		updated <- err
	}()
	<-started
	select {
	case err := <-updated:
		close(resume)
		t.Fatal("configuration changed during a physical deletion", err)
	case <-time.After(50 * time.Millisecond):
	}
	close(resume)
	if err := <-deleted; err != nil {
		t.Fatal(err)
	}
	if err := <-updated; err != nil {
		t.Fatal(err)
	}
}

func TestHistoricalCrossReferencesAndConcurrentDeletion(t *testing.T) {
	t.Chdir(t.TempDir())
	db := newServiceTestDB(t)
	if err := db.Create(&models.Buckets{Id: 1, Name: "local", Type: "default", Usage: 20}).Error; err != nil {
		t.Fatal(err)
	}
	for _, file := range []string{"uploads/shared.png", "uploads/b.png", "data/thumbnails/only-a.webp"} {
		writeAccountingFile(t, file, []byte("original"))
	}
	records := []models.Image{
		{Url: "/uploads/shared.png", Thumbnail: "/thumbnails/only-a.webp", Storage: "default", BucketId: 1, FileSize: 10},
		{Url: "uploads/b.png", Thumbnail: "uploads/shared.png", Storage: "default", BucketId: 1, FileSize: 10},
	}
	if err := db.Create(&records).Error; err != nil {
		t.Fatal(err)
	}
	service := NewImageService(db)
	if err := service.Delete(context.Background(), records[0].Id); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat("uploads/shared.png"); err != nil {
		t.Fatal("shared main/thumbnail removed")
	}
	if _, err := os.Stat("data/thumbnails/only-a.webp"); !os.IsNotExist(err) {
		t.Fatal("unreferenced thumbnail retained")
	}
	if err := service.Delete(context.Background(), records[1].Id); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat("uploads/shared.png"); !os.IsNotExist(err) {
		t.Fatal("last reference not cleaned")
	}
	for i := range records {
		records[i].Id = 0
		records[i].Url = "/uploads/shared.png"
		records[i].Thumbnail = ""
	}
	writeAccountingFile(t, "uploads/shared.png", []byte("new"))
	if err := db.Create(&records).Error; err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for _, record := range records {
		wg.Add(1)
		go func(id int) { defer wg.Done(); errs <- service.Delete(context.Background(), id) }(record.Id)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	objectLocks.Lock()
	defer objectLocks.Unlock()
	if len(objectLocks.entries) != 0 {
		t.Fatal("object lock entries leaked")
	}
}

func TestPhysicalIdentityAcrossLogicalBuckets(t *testing.T) {
	db := newServiceTestDB(t)
	cfg := map[string]any{"s3_endpoint": "https://storage.example.test", "s3_bucket": "media"}
	a := models.Buckets{Id: 2, Name: "a", Type: "s3", Config: cfg}
	b := models.Buckets{Id: 3, Name: "b", Type: "s3", Config: cfg}
	if err := db.Create(&[]models.Buckets{a, b}).Error; err != nil {
		t.Fatal(err)
	}
	records := []models.Image{{Url: "/same.png", Storage: "s3", BucketId: 2}, {Thumbnail: "same.png", Storage: "s3", BucketId: 3}}
	if err := db.Create(&records).Error; err != nil {
		t.Fatal(err)
	}
	identity, err := storage.PhysicalIdentity(a, records[0].Url)
	if err != nil {
		t.Fatal(err)
	}
	references, err := findObjectReferences(db, a, records[:1])
	if err != nil || !references.used[identity] {
		t.Fatal("logical bucket alias defeated reference protection", err)
	}
}

func TestCustomLocalPathDeletionUsesActualObject(t *testing.T) {
	t.Chdir(t.TempDir())
	db := newServiceTestDB(t)
	if err := db.Create(&models.Buckets{Id: 1, Type: "default", Usage: 10}).Error; err != nil {
		t.Fatal(err)
	}
	writeAccountingFile(t, "custom/photo.png", []byte("actual object"))
	writeAccountingFile(t, "uploads/custom/photo.png", []byte("unrelated object"))
	record := models.Image{Url: "/custom/photo.png", Storage: "default", BucketId: 1, FileSize: 10}
	if err := db.Create(&record).Error; err != nil {
		t.Fatal(err)
	}
	if err := NewImageService(db).Delete(context.Background(), record.Id); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat("custom/photo.png"); !os.IsNotExist(err) {
		t.Fatal("actual object was not deleted", err)
	}
	data, err := os.ReadFile("uploads/custom/photo.png")
	if err != nil || string(data) != "unrelated object" {
		t.Fatal("a different object was deleted", err)
	}
}

func TestDeleteRemovesLocalFileRegisteredInRemoteBucket(t *testing.T) {
	remote := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		t.Errorf("remote storage received %s %s", r.Method, r.URL.Path)
	}))
	defer remote.Close()
	for name, remove := range map[string]func(*gorm.DB, int) error{
		"image": func(db *gorm.DB, id int) error { return NewImageService(db).Delete(context.Background(), id) },
		"purge": func(db *gorm.DB, _ int) error { return NewStorageService(db).Delete(context.Background(), 2, true) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Chdir(t.TempDir())
			db := newServiceTestDB(t)
			if err := db.Create(&models.Buckets{Id: 2, Name: "dav", Type: "webdav", Config: map[string]any{"webdav_url": remote.URL}}).Error; err != nil {
				t.Fatal(err)
			}
			writeAccountingFile(t, "uploads/imported.png", []byte("local"))
			record := models.Image{Url: "/uploads/imported.png", Storage: "default", BucketId: 2, FileSize: 5}
			if err := db.Create(&record).Error; err != nil {
				t.Fatal(err)
			}
			if err := remove(db, record.Id); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat("uploads/imported.png"); !os.IsNotExist(err) {
				t.Fatalf("local file was kept: %v", err)
			}
		})
	}
}

func TestLocalFileSharedWithRecordInRemoteBucketSurvivesDeletion(t *testing.T) {
	remote := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		t.Errorf("remote storage received %s %s", r.Method, r.URL.Path)
	}))
	defer remote.Close()
	const localBucket, remoteBucket = 3, 2
	remove := map[string]func(*gorm.DB, models.Image) error{
		"delete": func(db *gorm.DB, record models.Image) error {
			return NewImageService(db).Delete(context.Background(), record.Id)
		},
		"purge": func(db *gorm.DB, record models.Image) error {
			return NewStorageService(db).Delete(context.Background(), record.BucketId, true)
		},
	}
	for name, first := range remove {
		for direction, removeRemoteFirst := range map[string]bool{"remote bucket first": true, "local bucket first": false} {
			t.Run(name+"/"+direction, func(t *testing.T) {
				t.Chdir(t.TempDir())
				db := newServiceTestDB(t)
				if err := db.Create(&[]models.Buckets{
					{Id: remoteBucket, Name: "dav", Type: "webdav", Config: map[string]any{"webdav_url": remote.URL}},
					{Id: localBucket, Name: "local", Type: "default"},
				}).Error; err != nil {
					t.Fatal(err)
				}
				files := []string{"uploads/shared.png", "data/thumbnails/shared.webp"}
				for _, file := range files {
					writeAccountingFile(t, file, []byte("local"))
				}
				records := []models.Image{
					{Url: "/uploads/shared.png", Thumbnail: "/thumbnails/shared.webp", Storage: "default", BucketId: remoteBucket},
					{Url: "uploads/shared.png", Thumbnail: "data/thumbnails/shared.webp", Storage: "default", BucketId: localBucket},
				}
				if err := db.Create(&records).Error; err != nil {
					t.Fatal(err)
				}
				if !removeRemoteFirst {
					records[0], records[1] = records[1], records[0]
				}

				if err := first(db, records[0]); err != nil {
					t.Fatal(err)
				}
				for _, file := range files {
					if _, err := os.Stat(file); err != nil {
						t.Errorf("file still used by the other record was removed: %v", err)
					}
				}
				if err := NewImageService(db).Delete(context.Background(), records[1].Id); err != nil {
					t.Fatal(err)
				}
				for _, file := range files {
					if _, err := os.Stat(file); !os.IsNotExist(err) {
						t.Errorf("%s was kept after its last record: %v", file, err)
					}
				}
			})
		}
	}
}

func TestPurgeSeparatesLocalAndRemoteObjectsWithTheSameKey(t *testing.T) {
	t.Chdir(t.TempDir())
	objects := &remoteObjects{}
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		objects.remove(strings.TrimPrefix(r.URL.Path, "/"))
		w.WriteHeader(http.StatusNoContent)
	}))
	defer remote.Close()
	const key = "/uploads/same.png"
	backend := objects.backend("webdav", nil)
	backend.put(key)
	writeAccountingFile(t, "uploads/same.png", []byte("local"))

	db := newServiceTestDB(t)
	if err := db.Create(&models.Buckets{Id: 2, Name: "dav", Type: "webdav", Config: map[string]any{"webdav_url": remote.URL}}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&[]models.Image{
		{Url: key, Storage: "default", BucketId: 2},
		{Url: key, Storage: "webdav", BucketId: 2},
	}).Error; err != nil {
		t.Fatal(err)
	}
	if err := NewStorageService(db).Delete(context.Background(), 2, true); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat("uploads/same.png"); !os.IsNotExist(err) {
		t.Errorf("local file was kept: %v", err)
	}
	if backend.exists(key) {
		t.Error("remote object was kept")
	}
}

func TestBlankObjectKeysAreIgnoredByDeletion(t *testing.T) {
	for name, remove := range map[string]func(*gorm.DB, int) error{
		"image": func(db *gorm.DB, id int) error { return NewImageService(db).Delete(context.Background(), id) },
		"purge": func(db *gorm.DB, _ int) error { return NewStorageService(db).Delete(context.Background(), 2, true) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Chdir(t.TempDir())
			db := newServiceTestDB(t)
			if err := db.Create(&models.Buckets{Id: 2, Name: "local", Type: "default"}).Error; err != nil {
				t.Fatal(err)
			}
			writeAccountingFile(t, "uploads/a.png", []byte("local"))
			record := models.Image{Url: "/uploads/a.png", Thumbnail: " ", Poster: "\t", Storage: "default", BucketId: 2}
			if err := db.Create(&record).Error; err != nil {
				t.Fatal(err)
			}
			if err := remove(db, record.Id); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat("uploads/a.png"); !os.IsNotExist(err) {
				t.Fatalf("main object was kept: %v", err)
			}
		})
	}
}

func TestPurgeReusesOneFTPConnectionPerBatch(t *testing.T) {
	backend := ftpDeleteBackend(t)
	db := newServiceTestDB(t)
	if err := db.Create(&models.Buckets{Id: 2, Name: "ftp", Type: "ftp", Config: backend.config}).Error; err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"/a.png", "/b.png", "/c.png"} {
		backend.put(key)
		if err := db.Create(&models.Image{Url: key, Storage: "ftp", BucketId: 2}).Error; err != nil {
			t.Fatal(err)
		}
	}
	if err := NewStorageService(db).Delete(context.Background(), 2, true); err != nil {
		t.Fatal(err)
	}
	if got := backend.logins(); got != 1 {
		t.Fatalf("purge logged in %d times, want 1", got)
	}
}
