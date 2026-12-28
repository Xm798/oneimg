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

	"oneimg/backend/models"
	"oneimg/backend/storage"
	"oneimg/backend/utils/s3"

	"github.com/aws/smithy-go"
	smithyhttp "github.com/aws/smithy-go/transport/http"
	"gorm.io/gorm"
)

func TestSingleImageDeleteUsesBoundedIndexedQueries(t *testing.T) {
	measureDeleteQueries := func(t *testing.T, totalImages int) ([]string, []string) {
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
		var explainPlans []string
		record := func(tx *gorm.DB) {
			sqlText := tx.Statement.SQL.String()
			if strings.Contains(sqlText, "images") && !strings.Contains(strings.ToUpper(sqlText), "EXPLAIN") {
				mu.Lock()
				imageQueries = append(imageQueries, sqlText)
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

		// Verify query planner uses idx_images_url / idx_images_thumbnail on both SQLite and PostgreSQL.
		for _, tc := range []struct {
			col   string
			index string
		}{
			{"url", "idx_images_url"},
			{"thumbnail", "idx_images_thumbnail"},
		} {
			var joined string
			switch db.Dialector.Name() {
			case "sqlite":
				var rows []struct {
					Detail string `gorm:"column:detail"`
				}
				planSQL := fmt.Sprintf(
					"EXPLAIN QUERY PLAN SELECT id, bucket_id, url, thumbnail FROM images WHERE %s IN (?, ?) AND id NOT IN (?)",
					tc.col,
				)
				if err := db.Raw(planSQL, "/uploads/img-2.png", "uploads/img-2.png", 2).Scan(&rows).Error; err != nil {
					t.Fatal(err)
				}
				details := make([]string, 0, len(rows))
				for _, row := range rows {
					details = append(details, row.Detail)
				}
				joined = strings.Join(details, " | ")
			case "postgres":
				var lines []string
				if err := db.Transaction(func(tx *gorm.DB) error {
					if err := tx.Exec("SET LOCAL enable_seqscan = off").Error; err != nil {
						return err
					}
					planSQL := fmt.Sprintf(
						"EXPLAIN SELECT id, bucket_id, url, thumbnail FROM images WHERE %s IN (?, ?) AND id NOT IN (?)",
						tc.col,
					)
					return tx.Raw(planSQL, "/uploads/img-2.png", "uploads/img-2.png", 2).Scan(&lines).Error
				}); err != nil {
					t.Fatal(err)
				}
				joined = strings.Join(lines, " | ")
			}
			if joined != "" {
				explainPlans = append(explainPlans, joined)
				if !strings.Contains(joined, tc.index) {
					t.Fatalf("expected %s plan for %s lookup to use %s, got: %s", db.Dialector.Name(), tc.col, tc.index, joined)
				}
			}
		}

		return imageQueries, explainPlans
	}

	smallQueries, _ := measureDeleteQueries(t, 10)
	largeQueries, _ := measureDeleteQueries(t, 100)

	if len(smallQueries) == 0 || len(smallQueries) != len(largeQueries) {
		t.Fatalf("query count should be O(1) across table sizes: 10 rows=%d queries, 100 rows=%d queries", len(smallQueries), len(largeQueries))
	}
	if len(largeQueries) > 8 {
		t.Fatalf("too many image queries (%d): %v", len(largeQueries), largeQueries)
	}

	sawURLIn := false
	sawThumbIn := false
	for _, q := range largeQueries {
		upper := strings.ToUpper(q)
		if strings.Contains(upper, "URL IN") {
			sawURLIn = true
		}
		if strings.Contains(upper, "THUMBNAIL IN") {
			sawThumbIn = true
		}
		if strings.Contains(upper, "SUM(") || strings.Contains(upper, "COUNT(") {
			t.Fatalf("delete aggregated the whole bucket: %s", q)
		}
		// Never run an unbounded full-table scan like `SELECT * FROM images WHERE id NOT IN (...)`.
		if strings.Contains(upper, "SELECT * FROM") && strings.Contains(upper, "NOT IN") && !strings.Contains(upper, "URL IN") && !strings.Contains(upper, "THUMBNAIL IN") {
			t.Fatalf("unexpected unbounded full-table scan query: %s", q)
		}
	}
	if !sawURLIn || !sawThumbIn {
		t.Fatalf("expected indexed url IN and thumbnail IN queries, got: %v", largeQueries)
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
	if err := db.Create(&[]models.Image{s3Img, r2Img}).Error; err != nil {
		t.Fatal(err)
	}
	referenced, err := findReferencedPhysicalKeys(db, buckets[3], []models.Image{s3Img}, []int{s3Img.Id}, buckets)
	if err != nil {
		t.Fatal(err)
	}
	s3Key, err := storage.PhysicalIdentity(buckets[3], s3Img.Url)
	if err != nil || !referenced[s3Key] {
		t.Fatalf("expected s3/r2 cross-bucket reference to be detected: referenced=%v err=%v", referenced, err)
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

	const total = 600 // 3 batches with default purgeBatchSize=200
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
	failThumb7Once := true

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodDelete {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		mu.Lock()
		defer mu.Unlock()
		p := r.URL.Path
		deleteAttempts[p]++

		if p == "/dav/thumb-7.webp" && failThumb7Once {
			failThumb7Once = false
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
	// image #7 deletes /img-7.png then fails HTTP 500 on /thumb-7.webp.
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
	img7AlreadyDeleted := !objects["/dav/img-7.png"]
	mu.Unlock()
	if !sharedStillExists {
		t.Fatal("shared-6-8.png was prematurely deleted while #8 still referenced it")
	}
	if !img7AlreadyDeleted {
		t.Fatal("expected /dav/img-7.png to have been deleted before /dav/thumb-7.webp failed")
	}

	// Second attempt (retry): /img-7.png returns 404 (idempotent), /thumb-7.webp succeeds,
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
	if got := deleteAttempts["/dav/img-7.png"]; got != 2 {
		t.Fatalf("img-7.png delete attempts = %d, want 2 (204 then 404)", got)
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

func TestIsS3NotFound(t *testing.T) {
	notFoundResp := &smithyhttp.ResponseError{
		Response: &smithyhttp.Response{Response: &http.Response{StatusCode: http.StatusNotFound}},
		Err:      errors.New("404"),
	}
	serverErrResp := &smithyhttp.ResponseError{
		Response: &smithyhttp.Response{Response: &http.Response{StatusCode: http.StatusInternalServerError}},
		Err:      errors.New("500"),
	}
	noSuchBucket404 := &smithyhttp.ResponseError{
		Response: &smithyhttp.Response{Response: &http.Response{StatusCode: http.StatusNotFound}},
		Err:      &smithy.GenericAPIError{Code: "NoSuchBucket", Message: "bucket missing"},
	}

	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{"NoSuchKey", &smithy.GenericAPIError{Code: "NoSuchKey"}, true},
		{"NotFound", &smithy.GenericAPIError{Code: "NotFound"}, true},
		{"AccessDenied", &smithy.GenericAPIError{Code: "AccessDenied"}, false},
		{"NoSuchBucket with 404", noSuchBucket404, false},
		{"bare HTTP 404", notFoundResp, true},
		{"HTTP 500", serverErrResp, false},
	} {
		if got := s3.IsNotFound(tc.err); got != tc.want {
			t.Fatalf("%s: s3.IsNotFound=%v, want %v", tc.name, got, tc.want)
		}
	}
}
