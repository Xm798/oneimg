package services

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"oneimg/backend/database"
	"oneimg/backend/models"
	"oneimg/backend/storage"
	"oneimg/backend/utils/storageobject"

	"gorm.io/gorm"
)

func TestSingleImageDeleteUsesBoundedIndexedQueries(t *testing.T) {
	measureDeleteQueries := func(t *testing.T, totalImages int) []string {
		t.Helper()
		t.Chdir(t.TempDir())
		db := newServiceTestDB(t)
		if err := db.Create(&models.Buckets{Id: 1, Name: "local", Type: "default", Usage: uint64(totalImages * 10)}).Error; err != nil {
			t.Fatal(err)
		}
		records := make([]models.Image, 0, totalImages)
		for i := 1; i <= totalImages; i++ {
			size := int64(10)
			records = append(records, models.Image{
				FileName:     fmt.Sprintf("img-%d.png", i),
				Url:          fmt.Sprintf("/uploads/img-%d.png", i),
				Thumbnail:    fmt.Sprintf("/thumbnails/img-%d.webp", i),
				Storage:      "default",
				BucketId:     1,
				UserId:       1,
				FileSize:     size,
				StorageBytes: &size,
			})
		}
		if err := db.CreateInBatches(&records, 100).Error; err != nil {
			t.Fatal(err)
		}
		writeAccountingFile(t, "uploads/img-1.png", []byte("main"))
		writeAccountingFile(t, "data/thumbnails/img-1.webp", []byte("thumb"))

		var mu sync.Mutex
		var imageQueries []string
		var lookups []string
		record := func(tx *gorm.DB) {
			sqlText := tx.Statement.SQL.String()
			if strings.Contains(sqlText, "images") && !strings.Contains(strings.ToUpper(sqlText), "EXPLAIN") {
				mu.Lock()
				imageQueries = append(imageQueries, sqlText)
				if strings.Contains(sqlText, " IN (") && !strings.Contains(sqlText, "WHERE id IN") {
					lookups = append(lookups, tx.Dialector.Explain(sqlText, tx.Statement.Vars...))
				}
				mu.Unlock()
			}
		}
		if err := db.Callback().Query().After("gorm:query").Register("test:record_image_queries", record); err != nil {
			t.Fatal(err)
		}
		if err := db.Callback().Row().After("gorm:row").Register("test:record_image_rows", record); err != nil {
			t.Fatal(err)
		}

		if err := NewImageService(db).Delete(context.Background(), records[0].Id); err != nil {
			t.Fatal(err)
		}

		requireNameIndexPlans(t, db, lookups)
		return imageQueries
	}

	smallQueries := measureDeleteQueries(t, 10)
	largeQueries := measureDeleteQueries(t, 100)

	if len(smallQueries) == 0 || len(smallQueries) != len(largeQueries) {
		t.Fatalf("query count should be O(1) across table sizes: 10 rows=%d queries, 100 rows=%d queries", len(smallQueries), len(largeQueries))
	}
	if len(largeQueries) > 8 {
		t.Fatalf("too many image queries (%d): %v", len(largeQueries), largeQueries)
	}

	for _, q := range largeQueries {
		upper := strings.ToUpper(q)
		if strings.Contains(upper, "SUM(") || strings.Contains(upper, "COUNT(") {
			t.Fatalf("delete aggregated the whole bucket: %s", q)
		}
	}
}

// requireNameIndexPlans checks that each column is looked up once and that the
// planner answers every lookup from the name index of its column.
func requireNameIndexPlans(t *testing.T, db *gorm.DB, lookups []string) {
	t.Helper()
	if len(lookups) != len(database.ObjectColumns()) {
		t.Fatalf("object name lookups = %d, want one per column: %v", len(lookups), lookups)
	}
	for i, index := range database.ObjectNameIndexes() {
		lines := make([]string, 1)
		err := db.Transaction(func(tx *gorm.DB) error {
			if tx.Dialector.Name() == "sqlite" {
				return tx.Raw("EXPLAIN QUERY PLAN "+lookups[i]).Row().Scan(new(int), new(int), new(int), &lines[0])
			}
			// The table is too small for the planner to bother with an index.
			if err := tx.Exec("SET LOCAL enable_seqscan = off").Error; err != nil {
				return err
			}
			return tx.Raw("EXPLAIN " + lookups[i]).Scan(&lines).Error
		})
		if err != nil {
			t.Fatal(err)
		}
		if plan := strings.Join(lines, " | "); !strings.Contains(plan, index) {
			t.Fatalf("lookup does not use %s: %s", index, plan)
		}
	}
}

func TestBatchedBucketPurgeSharedObjectsAndCrossBucketOverlap(t *testing.T) {
	db := newServiceTestDB(t)
	if err := db.Create(&models.Settings{DefaultStorage: 1}).Error; err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	deletedCounts := map[string]int{}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodDelete {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		mu.Lock()
		deletedCounts[r.URL.Path]++
		mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	}))
	defer upstream.Close()

	buckets := []models.Buckets{
		{Id: 1, Name: "local", Type: "default", Config: map[string]any{}},
		{Id: 2, Name: "dav-sub", Type: "webdav", Config: map[string]any{
			"webdav_url": upstream.URL + "/dav/sub", "webdav_user": "u", "webdav_pass": "p",
		}},
		{Id: 3, Name: "dav-root", Type: "webdav", Config: map[string]any{
			"webdav_url": upstream.URL + "/dav", "webdav_user": "u", "webdav_pass": "p",
		}},
		{Id: 4, Name: "s3-logical", Type: "s3", Config: map[string]any{
			"s3_endpoint": "https://obj.example.test:443", "s3_bucket": "shared-bucket",
		}},
		{Id: 5, Name: "r2-logical", Type: "r2", Config: map[string]any{
			"r2_endpoint": "https://obj.example.test", "r2_bucket": "shared-bucket",
		}},
	}
	if err := db.Create(&buckets).Error; err != nil {
		t.Fatal(err)
	}

	// Verify S3 <-> R2 cross-bucket reference with leading-slash variant and default port normalization.
	s3Img := models.Image{FileName: "s3.png", Url: "/same-obj.png", Storage: "s3", BucketId: 4, UserId: 1}
	r2Img := models.Image{FileName: "r2.png", Thumbnail: "same-obj.png", Storage: "r2", BucketId: 5, UserId: 1}
	if err := errors.Join(db.Create(&s3Img).Error, db.Create(&r2Img).Error); err != nil {
		t.Fatal(err)
	}
	references, err := findObjectReferences(db, buckets[3], []models.Image{s3Img})
	if err != nil {
		t.Fatal(err)
	}
	s3Key, err := storage.PhysicalIdentity(buckets[3], s3Img.Url)
	if err != nil || !references.used[s3Key] {
		t.Fatalf("expected s3/r2 cross-bucket reference to be detected: references=%v err=%v", references, err)
	}

	// Bucket 3 holds a live reference to /dav/sub/shared-b3.png via relative path without leading slash.
	b3Image := models.Image{FileName: "kept.png", Url: "sub/shared-b3.png", Storage: "webdav", BucketId: 3, UserId: 1}
	if err := db.Create(&b3Image).Error; err != nil {
		t.Fatal(err)
	}

	// Populate bucket 2 with 25 images across 5 batches of size 5.
	var b2Images []models.Image
	for i := 1; i <= 25; i++ {
		size := int64(50)
		img := models.Image{
			FileName:     fmt.Sprintf("b2-%d.png", i),
			Url:          fmt.Sprintf("/unique-%d.png", i),
			Thumbnail:    fmt.Sprintf("/thumb-%d.webp", i),
			Storage:      "webdav",
			BucketId:     2,
			UserId:       1,
			FileSize:     size,
			StorageBytes: &size,
		}
		switch i {
		case 1:
			img.Url = "/intra.png" // shared within batch 1 with image #3
		case 2:
			img.Url = "/cross-batch.png" // shared across batch 1 and batch 3 (#12)
		case 3:
			img.Url = "intra.png" // leading-slash variant in same batch
		case 4:
			img.Url = "/shared-b3.png" // shared with bucket 3 (WebDAV base-path overlap)
		case 5:
			img.Url = "/self-same.png"
			img.Thumbnail = "self-same.png" // same physical object on url and thumbnail
		case 12:
			img.Url = "cross-batch.png"
		}
		b2Images = append(b2Images, img)
	}
	if err := db.Create(&b2Images).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Model(&models.Buckets{}).Where("id = ?", 2).Update("usage", uint64(25*50)).Error; err != nil {
		t.Fatal(err)
	}

	tag := models.Tags{Name: "batch-tag"}
	if err := db.Create(&tag).Error; err != nil {
		t.Fatal(err)
	}
	for _, img := range b2Images {
		if err := db.Create(&models.ImageToTags{ImageId: img.Id, TagId: tag.Id}).Error; err != nil {
			t.Fatal(err)
		}
	}

	user := createServiceTestUser(t, db, "dav-user", "password", models.RoleUser)
	user.Permission.Buckets = []int{1, 2, 3}
	if err := db.Model(&user).Update("permission", user.Permission).Error; err != nil {
		t.Fatal(err)
	}

	svc := NewStorageService(db)
	svc.purgeBatchSize = 5
	if err := svc.Delete(context.Background(), 2, true); err != nil {
		t.Fatalf("batched Delete failed: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if got := deletedCounts["/dav/sub/shared-b3.png"]; got != 0 {
		t.Fatalf("cross-bucket shared object was deleted %d times, want 0", got)
	}
	if got := deletedCounts["/dav/sub/intra.png"]; got != 1 {
		t.Fatalf("intra-batch shared object delete count = %d, want 1", got)
	}
	if got := deletedCounts["/dav/sub/cross-batch.png"]; got != 1 {
		t.Fatalf("cross-batch shared object delete count = %d, want 1", got)
	}
	if got := deletedCounts["/dav/sub/self-same.png"]; got != 1 {
		t.Fatalf("self-same object delete count = %d, want 1", got)
	}

	var remainingImages, remainingTags, remainingBuckets int64
	db.Model(&models.Image{}).Where("bucket_id = ?", 2).Count(&remainingImages)
	db.Model(&models.ImageToTags{}).Where("tag_id = ?", tag.Id).Count(&remainingTags)
	db.Model(&models.Buckets{}).Where("id = ?", 2).Count(&remainingBuckets)
	if remainingImages != 0 || remainingTags != 0 || remainingBuckets != 0 {
		t.Fatalf("bucket 2 cleanup incomplete: images=%d tags=%d buckets=%d", remainingImages, remainingTags, remainingBuckets)
	}

	var b3Count int64
	db.Model(&models.Image{}).Where("id = ?", b3Image.Id).Count(&b3Count)
	if b3Count != 1 {
		t.Fatalf("bucket 3 image was unexpectedly removed")
	}

	var storedUser models.User
	if err := db.First(&storedUser, user.ID).Error; err != nil {
		t.Fatal(err)
	}
	if len(storedUser.Permission.Buckets) != 2 || storedUser.Permission.Buckets[0] != 1 || storedUser.Permission.Buckets[1] != 3 {
		t.Fatalf("user bucket permissions = %v, want [1 3]", storedUser.Permission.Buckets)
	}

	objectLocks.Lock()
	leaked := len(objectLocks.entries)
	objectLocks.Unlock()
	if leaked != 0 {
		t.Fatalf("object locks leaked: %d", leaked)
	}
}

func TestBatchedBucketPurgeLargeCountDefaultBatchSize(t *testing.T) {
	t.Chdir(t.TempDir())
	db := newServiceTestDB(t)
	if err := db.Create(&models.Settings{DefaultStorage: 1}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&[]models.Buckets{
		{Id: 1, Name: "local-1", Type: "default", Config: map[string]any{}},
		{Id: 2, Name: "local-2", Type: "default", Config: map[string]any{}, Usage: 6000},
	}).Error; err != nil {
		t.Fatal(err)
	}

	// Shared object referenced by bucket 1 (with leading slash) and bucket 2 (without leading slash).
	writeAccountingFile(t, "uploads/shared-large.png", []byte("shared"))
	if err := db.Create(&models.Image{
		FileName: "shared-large.png", Url: "/uploads/shared-large.png", Storage: "default", BucketId: 1, UserId: 1,
	}).Error; err != nil {
		t.Fatal(err)
	}

	const total = 600 // several batches of the default size
	images := make([]models.Image, 0, total)
	for i := 1; i <= total; i++ {
		size := int64(10)
		url := fmt.Sprintf("/uploads/large-%d.png", i)
		if i == 1 {
			url = "uploads/shared-large.png"
		} else {
			writeAccountingFile(t, fmt.Sprintf("uploads/large-%d.png", i), []byte("data"))
		}
		images = append(images, models.Image{
			FileName:     fmt.Sprintf("large-%d.png", i),
			Url:          url,
			Storage:      "default",
			BucketId:     2,
			UserId:       1,
			FileSize:     size,
			StorageBytes: &size,
		})
	}
	if err := db.CreateInBatches(&images, 100).Error; err != nil {
		t.Fatal(err)
	}

	if err := NewStorageService(db).Delete(context.Background(), 2, true); err != nil {
		t.Fatalf("large bucket purge failed: %v", err)
	}

	if _, err := os.Stat("uploads/shared-large.png"); err != nil {
		t.Fatalf("shared object was removed: %v", err)
	}
	if _, err := os.Stat("uploads/large-2.png"); !os.IsNotExist(err) {
		t.Fatalf("unique file large-2.png still exists: %v", err)
	}
	if _, err := os.Stat("uploads/large-600.png"); !os.IsNotExist(err) {
		t.Fatalf("unique file large-600.png still exists: %v", err)
	}
	var count int64
	db.Model(&models.Image{}).Where("bucket_id = ?", 2).Count(&count)
	if count != 0 {
		t.Fatalf("remaining bucket 2 images = %d, want 0", count)
	}
}

func TestBucketPurgeMidFailureIsResumableAndIdempotent(t *testing.T) {
	db := newServiceTestDB(t)
	if err := db.Create(&models.Settings{DefaultStorage: 1}).Error; err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	objects := map[string]bool{}
	deleteAttempts := map[string]int{}
	failImg7Once := true

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "PROPFIND" && r.URL.Path == "/dav/" {
			w.WriteHeader(http.StatusMultiStatus)
			return
		}
		if r.Method != http.MethodDelete {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		mu.Lock()
		defer mu.Unlock()
		p := r.URL.Path
		deleteAttempts[p]++

		if p == "/dav/img-7.png" && failImg7Once {
			failImg7Once = false
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		if p == "/dav/already-gone-9.png" {
			w.WriteHeader(http.StatusGone)
			return
		}
		if !objects[p] {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		delete(objects, p)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer upstream.Close()

	bucket := models.Buckets{
		Id: 2, Name: "resumable-dav", Type: "webdav", Usage: 1200,
		Config: map[string]any{"webdav_url": upstream.URL + "/dav", "webdav_user": "u", "webdav_pass": "p"},
	}
	if err := db.Create(&bucket).Error; err != nil {
		t.Fatal(err)
	}

	var records []models.Image
	for i := 1; i <= 12; i++ {
		size := int64(100)
		img := models.Image{
			FileName:     fmt.Sprintf("img-%d.png", i),
			Url:          fmt.Sprintf("/img-%d.png", i),
			Storage:      "webdav",
			BucketId:     2,
			UserId:       1,
			FileSize:     size,
			StorageBytes: &size,
		}
		switch i {
		case 6:
			img.Url = "/shared-6-8.png"
			objects["/dav/shared-6-8.png"] = true
		case 7:
			img.Url = "/img-7.png"
			img.Thumbnail = "/thumb-7.webp"
			objects["/dav/img-7.png"] = true
			objects["/dav/thumb-7.webp"] = true
		case 8:
			img.Url = "/shared-6-8.png"
		case 9:
			img.Url = "/already-gone-9.png"
		default:
			objects[fmt.Sprintf("/dav/img-%d.png", i)] = true
		}
		records = append(records, img)
	}
	if err := db.Create(&records).Error; err != nil {
		t.Fatal(err)
	}

	svc := NewStorageService(db)
	svc.purgeBatchSize = 5

	// First attempt: batch 1 (#1..#5) succeeds, image #6 succeeds (preserving shared-6-8),
	// image #7 deletes /thumb-7.webp then fails HTTP 500 on /img-7.png.
	err := svc.Delete(context.Background(), 2, true)
	if !errors.Is(err, ErrStorageDelete) {
		t.Fatalf("first attempt err = %v, want ErrStorageDelete", err)
	}

	var storedBucket models.Buckets
	if err := db.First(&storedBucket, 2).Error; err != nil {
		t.Fatalf("bucket 2 should still exist after partial failure: %v", err)
	}
	if !storedBucket.Disabled {
		t.Fatal("bucket 2 should be marked disabled after starting purge")
	}
	if storedBucket.Usage != 600 {
		t.Fatalf("bucket 2 usage after purging 6 of 12 items = %d, want 600", storedBucket.Usage)
	}

	var remaining []models.Image
	if err := db.Where("bucket_id = ?", 2).Order("id ASC").Find(&remaining).Error; err != nil {
		t.Fatal(err)
	}
	if len(remaining) != 6 || remaining[0].Id != records[6].Id {
		t.Fatalf("remaining images = %d (first=%v), want 6 starting at #7 (%d)", len(remaining), remaining, records[6].Id)
	}

	mu.Lock()
	sharedStillExists := objects["/dav/shared-6-8.png"]
	thumb7AlreadyDeleted := !objects["/dav/thumb-7.webp"]
	mu.Unlock()
	if !sharedStillExists {
		t.Fatal("shared-6-8.png was prematurely deleted while #8 still referenced it")
	}
	if !thumb7AlreadyDeleted {
		t.Fatal("expected /dav/thumb-7.webp to have been deleted before /dav/img-7.png failed")
	}

	// Second attempt (retry): /thumb-7.webp returns 404 (idempotent), /img-7.png succeeds,
	// /shared-6-8.png is deleted on #8, /already-gone-9.png returns 410 (idempotent).
	if err := svc.Delete(context.Background(), 2, true); err != nil {
		t.Fatalf("retry Delete failed: %v", err)
	}

	var finalImages, finalBuckets int64
	db.Model(&models.Image{}).Where("bucket_id = ?", 2).Count(&finalImages)
	db.Model(&models.Buckets{}).Where("id = ?", 2).Count(&finalBuckets)
	if finalImages != 0 || finalBuckets != 0 {
		t.Fatalf("retry left records behind: images=%d buckets=%d", finalImages, finalBuckets)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(objects) != 0 {
		t.Fatalf("remote objects left behind: %v", objects)
	}
	if got := deleteAttempts["/dav/shared-6-8.png"]; got != 1 {
		t.Fatalf("shared-6-8.png delete attempts = %d, want 1", got)
	}
	if got := deleteAttempts["/dav/thumb-7.webp"]; got != 2 {
		t.Fatalf("thumb-7.webp delete attempts = %d, want 2 (204 then 404)", got)
	}
}

func TestBucketPurgeContextDeadlineExceededPreservesPartialProgress(t *testing.T) {
	db := newServiceTestDB(t)
	if err := db.Create(&models.Settings{DefaultStorage: 1}).Error; err != nil {
		t.Fatal(err)
	}

	blockFourth := true
	var mu sync.Mutex
	unblock := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		shouldBlock := blockFourth && r.URL.Path == "/dav/item-4.png"
		mu.Unlock()
		if shouldBlock {
			select {
			case <-unblock:
			case <-r.Context().Done():
			}
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer func() {
		close(unblock)
		upstream.Close()
	}()

	bucket := models.Buckets{
		Id: 2, Name: "timeout-dav", Type: "webdav", Usage: 500,
		Config: map[string]any{"webdav_url": upstream.URL + "/dav", "webdav_user": "u", "webdav_pass": "p"},
	}
	if err := db.Create(&bucket).Error; err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 5; i++ {
		size := int64(100)
		if err := db.Create(&models.Image{
			FileName: fmt.Sprintf("item-%d.png", i), Url: fmt.Sprintf("/item-%d.png", i),
			Storage: "webdav", BucketId: 2, UserId: 1, FileSize: size, StorageBytes: &size,
		}).Error; err != nil {
			t.Fatal(err)
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	err := NewStorageService(db).Delete(ctx, 2, true)
	if !errors.Is(err, ErrStorageDelete) || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want both ErrStorageDelete and context.DeadlineExceeded", err)
	}

	// Partial progress (#1..#3) must have been committed even though ctx expired.
	var remaining int64
	db.Model(&models.Image{}).Where("bucket_id = ?", 2).Count(&remaining)
	if remaining != 2 {
		t.Fatalf("remaining images after timeout = %d, want 2", remaining)
	}
	var storedBucket models.Buckets
	if err := db.First(&storedBucket, 2).Error; err != nil {
		t.Fatal(err)
	}
	if !storedBucket.Disabled || storedBucket.Usage != 200 {
		t.Fatalf("bucket state = disabled:%v usage:%d, want disabled:true usage:200", storedBucket.Disabled, storedBucket.Usage)
	}

	mu.Lock()
	blockFourth = false
	mu.Unlock()
	if err := NewStorageService(db).Delete(context.Background(), 2, true); err != nil {
		t.Fatalf("retry after timeout failed: %v", err)
	}
}

// Each server says that the thumbnail is missing, but not that its location is available.
func TestDeleteNeedsProofOfAbsenceForTheMainObjectOnly(t *testing.T) {
	const main, thumbnail = "/uploads/2026/a.png", "/thumbnails/2026/a.webp"
	httpBackend := func(t *testing.T) (*remoteObjects, string) {
		objects := &remoteObjects{}
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			found, _ := objects.remove(strings.TrimPrefix(r.URL.Path, "/media/"))
			if r.Method == http.MethodDelete && found {
				w.WriteHeader(http.StatusNoContent)
				return
			}
			w.WriteHeader(http.StatusNotFound)
		}))
		t.Cleanup(server.Close)
		return objects, server.URL
	}
	for name, open := range map[string]func(*testing.T) deleteBackend{
		"local": localDeleteBackend,
		"ftp":   ftpDeleteBackend,
		"webdav": func(t *testing.T) deleteBackend {
			objects, url := httpBackend(t)
			return objects.backend("webdav", map[string]any{"webdav_url": url + "/media", "webdav_user": "test", "webdav_pass": "test-only"})
		},
		"s3": func(t *testing.T) deleteBackend {
			objects, url := httpBackend(t)
			return objects.backend("s3", map[string]any{"s3_endpoint": url, "s3_bucket": "media", "s3_access_key": "test", "s3_secret_key": "test-only"})
		},
	} {
		t.Run(name, func(t *testing.T) {
			backend := open(t)
			db := newServiceTestDB(t)
			if err := db.Create(&models.Buckets{Id: 2, Name: name, Type: backend.bucketType, Config: backend.config}).Error; err != nil {
				t.Fatal(err)
			}
			image := models.Image{Url: main, Thumbnail: thumbnail, Storage: backend.bucketType, BucketId: 2}
			if err := db.Create(&image).Error; err != nil {
				t.Fatal(err)
			}
			if err := NewImageService(db).Delete(context.Background(), image.Id); !errors.Is(err, storageobject.ErrAbsenceUnproven) {
				t.Fatalf("delete without the main object = %v, want ErrAbsenceUnproven", err)
			}
			requireImages(t, db, 2, image.Id)
			backend.put(main)
			if name == "local" || name == "ftp" {
				backend.fail(thumbnail)
				if err := NewImageService(db).Delete(context.Background(), image.Id); !errors.Is(err, ErrStorageDelete) || !backend.exists(main) {
					t.Fatalf("delete with a thumbnail that storage refuses to delete = %v, want ErrStorageDelete and the main object kept", err)
				}
				backend.heal(thumbnail)
				if name == "local" {
					if err := os.RemoveAll("data"); err != nil {
						t.Fatal(err)
					}
				}
			}
			if err := NewImageService(db).Delete(context.Background(), image.Id); err != nil {
				t.Fatal(err)
			}
			if backend.exists(main) {
				t.Fatal("main object left behind")
			}
			requireImages(t, db, 2)
		})
	}
}
