package localimport

import (
	"bytes"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"log"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/chai2010/webp"
	"gorm.io/gorm"

	"oneimg/backend/models"
	"oneimg/backend/utils/images"
	"oneimg/internal/testdb"
)

func testDB(t *testing.T) *gorm.DB {
	t.Helper()

	db := testdb.New(t).DB
	if err := db.Create(&models.Buckets{Id: 1, Name: "local", Type: "default", Config: map[string]any{}}).Error; err != nil {
		t.Fatalf("create default bucket: %v", err)
	}
	if err := db.Create(&models.Settings{}).Error; err != nil {
		t.Fatal(err)
	}
	return db
}

func solidImage() image.Image {
	img := image.NewRGBA(image.Rect(0, 0, 24, 18))
	for y := 0; y < 18; y++ {
		for x := 0; x < 24; x++ {
			img.Set(x, y, color.RGBA{R: 100, G: 150, B: 200, A: 255})
		}
	}
	return img
}

func encodePNG(t *testing.T) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := png.Encode(&buf, solidImage()); err != nil {
		t.Fatalf("png.Encode() error = %v", err)
	}
	return buf.Bytes()
}

func encodeJPEG(t *testing.T) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, solidImage(), &jpeg.Options{Quality: 90}); err != nil {
		t.Fatalf("jpeg.Encode() error = %v", err)
	}
	return buf.Bytes()
}

func encodeWebP(t *testing.T) []byte {
	t.Helper()
	data, err := webp.EncodeRGBA(solidImage(), 80)
	if err != nil {
		t.Fatalf("webp.EncodeRGBA() error = %v", err)
	}
	return data
}

func writeFile(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		t.Fatalf("MkdirAll() error = %v", err)
	}
	if err := os.WriteFile(path, data, 0644); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}
}

func quietOptions(root, dataRoot string) Options {
	return Options{
		Root:     root,
		DataRoot: dataRoot,
		BucketID: 1,
		UserID:   1,
		Logger:   log.New(ioDiscard{}, "", 0),
	}
}

type ioDiscard struct{}

func (ioDiscard) Write(p []byte) (int, error) {
	return len(p), nil
}

func TestImageURLFromPath(t *testing.T) {
	root := filepath.Join(t.TempDir(), "uploads")
	path := filepath.Join(root, "2026", "07", "a.jpg")

	got, err := imageURLFromPath(root, path)
	if err != nil {
		t.Fatalf("imageURLFromPath() error = %v", err)
	}
	if got != "/uploads/2026/07/a.jpg" {
		t.Fatalf("imageURLFromPath() = %q, want /uploads/2026/07/a.jpg", got)
	}
}

func TestSameStemThumbnailsAndRollbackDoNotTouchOtherObjects(t *testing.T) {
	tmp := t.TempDir()
	root, dataRoot := filepath.Join(tmp, "uploads"), filepath.Join(tmp, "data")
	writeFile(t, filepath.Join(root, "same.png"), encodePNG(t))
	writeFile(t, filepath.Join(root, "same.jpg"), encodeJPEG(t))
	legacyThumbnail := filepath.Join(dataRoot, "thumbnails", "same.webp")
	writeFile(t, legacyThumbnail, []byte("historical thumbnail"))
	db := testDB(t)
	summary, err := NewImporter(db, quietOptions(root, dataRoot)).Run()
	if err != nil || summary.Imported != 2 {
		t.Fatal(summary, err)
	}
	var records []models.Image
	if err := db.Find(&records).Error; err != nil {
		t.Fatal(err)
	}
	if records[0].Thumbnail == records[1].Thumbnail {
		t.Fatal("same stem reused a thumbnail key")
	}
	for _, record := range records {
		if _, err := os.Stat(filepath.Join(dataRoot, record.Thumbnail)); err != nil {
			t.Fatal(err)
		}
	}
	testdb.RejectWrites(t, db, "images", "INSERT")
	writeFile(t, filepath.Join(root, "failed.png"), encodePNG(t))
	summary, err = NewImporter(db, quietOptions(root, dataRoot)).Run()
	if err != nil || summary.Failed != 1 {
		t.Fatal(summary, err)
	}
	data, err := os.ReadFile(legacyThumbnail)
	if err != nil || string(data) != "historical thumbnail" {
		t.Fatal("historical thumbnail changed", err)
	}
	files, err := filepath.Glob(filepath.Join(dataRoot, "thumbnails", "failed*.webp"))
	if err != nil || len(files) != 0 {
		t.Fatal("failed import left a new thumbnail", files, err)
	}
	for _, record := range records {
		if _, err := os.Stat(filepath.Join(dataRoot, record.Thumbnail)); err != nil {
			t.Fatal("rollback removed another image's thumbnail", err)
		}
	}
}

func TestCreatedAtFromImageURL(t *testing.T) {
	tests := []struct {
		name string
		url  string
		want time.Time
		ok   bool
	}{
		{
			name: "year month day",
			url:  "/uploads/2026/07/05/a.jpg",
			want: time.Date(2026, 7, 5, 0, 0, 0, 0, time.Local),
			ok:   true,
		},
		{
			name: "year month",
			url:  "/uploads/2026/07/a.jpg",
			want: time.Date(2026, 7, 1, 0, 0, 0, 0, time.Local),
			ok:   true,
		},
		{
			name: "invalid date",
			url:  "/uploads/2026/13/a.jpg",
			ok:   false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := createdAtFromImageURL(tt.url)
			if ok != tt.ok {
				t.Fatalf("createdAtFromImageURL() ok = %v, want %v", ok, tt.ok)
			}
			if ok && !got.Equal(tt.want) {
				t.Fatalf("createdAtFromImageURL() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestImportUsesModTimeAsCreatedAtByDefault(t *testing.T) {
	tmp := t.TempDir()
	root := filepath.Join(tmp, "uploads")
	path := filepath.Join(root, "2026", "07", "05", "a.png")
	writeFile(t, path, encodePNG(t))
	want := time.Date(2024, 3, 2, 1, 2, 3, 0, time.Local)
	if err := os.Chtimes(path, want, want); err != nil {
		t.Fatalf("Chtimes() error = %v", err)
	}

	db := testDB(t)
	summary, err := NewImporter(db, quietOptions(root, filepath.Join(tmp, "data"))).Run()
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if summary.Imported != 1 {
		t.Fatalf("summary = %+v, want one imported", summary)
	}

	var imageModel models.Image
	if err := db.First(&imageModel).Error; err != nil {
		t.Fatalf("First() error = %v", err)
	}
	if !imageModel.CreatedAt.Equal(want) {
		t.Fatalf("CreatedAt = %v, want %v", imageModel.CreatedAt, want)
	}
}

func TestImportCanUsePathDateWhenConfigured(t *testing.T) {
	tmp := t.TempDir()
	root := filepath.Join(tmp, "uploads")
	path := filepath.Join(root, "2026", "07", "05", "a.png")
	writeFile(t, path, encodePNG(t))

	db := testDB(t)
	options := quietOptions(root, filepath.Join(tmp, "data"))
	options.DateSource = "path"
	summary, err := NewImporter(db, options).Run()
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if summary.Imported != 1 {
		t.Fatalf("summary = %+v, want one imported", summary)
	}

	var imageModel models.Image
	if err := db.First(&imageModel).Error; err != nil {
		t.Fatalf("First() error = %v", err)
	}
	want := time.Date(2026, 7, 5, 0, 0, 0, 0, time.Local)
	if !imageModel.CreatedAt.Equal(want) {
		t.Fatalf("CreatedAt = %v, want %v", imageModel.CreatedAt, want)
	}
}

func TestImportSkipsExistingImageURL(t *testing.T) {
	tmp := t.TempDir()
	root := filepath.Join(tmp, "uploads")
	path := filepath.Join(root, "2026", "07", "a.jpg")
	fileBytes := []byte("existing local image")
	writeFile(t, path, fileBytes)

	db := testDB(t)
	if err := db.Create(&models.Image{
		Url:              "/uploads/2026/07/a.jpg",
		FileName:         "a.jpg",
		OriginalFileName: "a.jpg",
		OriginalFileSize: 0,
		FileSize:         1,
		BucketId:         1,
		UserId:           1,
		Storage:          "default",
		ContentHash:      "existing-hash",
	}).Error; err != nil {
		t.Fatalf("Create() error = %v", err)
	}

	summary, err := NewImporter(db, quietOptions(root, filepath.Join(tmp, "data"))).Run()
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if summary.Updated != 1 || summary.Imported != 0 {
		t.Fatalf("summary = %+v, want original size backfill only", summary)
	}

	var count int64
	db.Model(&models.Image{}).Count(&count)
	if count != 1 {
		t.Fatalf("image count = %d, want 1", count)
	}
	var imageModel models.Image
	if err := db.First(&imageModel).Error; err != nil {
		t.Fatal(err)
	}
	if imageModel.OriginalFileSize != int64(len(fileBytes)) {
		t.Fatalf("original_file_size = %d, want %d", imageModel.OriginalFileSize, len(fileBytes))
	}
}

func TestImportBackfillsExistingContentHash(t *testing.T) {
	tmp := t.TempDir()
	root := filepath.Join(tmp, "uploads")
	path := filepath.Join(root, "2026", "07", "a.jpg")
	fileBytes := encodeJPEG(t)
	writeFile(t, path, fileBytes)

	db := testDB(t)
	if err := db.Create(&models.Image{
		Url:      "/uploads/2026/07/a.jpg",
		FileName: "a.jpg",
		FileSize: 1,
		BucketId: 1,
		UserId:   1,
		Storage:  "default",
	}).Error; err != nil {
		t.Fatalf("Create() error = %v", err)
	}

	summary, err := NewImporter(db, quietOptions(root, filepath.Join(tmp, "data"))).Run()
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if summary.Updated != 1 || summary.Imported != 0 || summary.SkippedExisting != 0 {
		t.Fatalf("summary = %+v, want one updated", summary)
	}

	var imageModel models.Image
	if err := db.First(&imageModel).Error; err != nil {
		t.Fatalf("First() error = %v", err)
	}
	if imageModel.ContentHash != images.HashBytes(fileBytes) {
		t.Fatalf("ContentHash = %q, want %q", imageModel.ContentHash, images.HashBytes(fileBytes))
	}
	if imageModel.OriginalFileName != "a.jpg" {
		t.Fatalf("OriginalFileName = %q, want a.jpg", imageModel.OriginalFileName)
	}
	if imageModel.OriginalFileSize != int64(len(fileBytes)) {
		t.Fatalf("OriginalFileSize = %d, want %d", imageModel.OriginalFileSize, len(fileBytes))
	}
}

func TestImportUpdatesExistingDateWhenEnabled(t *testing.T) {
	tmp := t.TempDir()
	root := filepath.Join(tmp, "uploads")
	path := filepath.Join(root, "2026", "07", "05", "a.jpg")
	writeFile(t, path, encodeJPEG(t))

	oldTime := time.Date(2026, 7, 10, 9, 0, 0, 0, time.Local)
	db := testDB(t)
	if err := db.Create(&models.Image{
		Url:       "/uploads/2026/07/05/a.jpg",
		FileName:  "a.jpg",
		FileSize:  1,
		BucketId:  1,
		UserId:    1,
		Storage:   "default",
		CreatedAt: oldTime,
	}).Error; err != nil {
		t.Fatalf("Create() error = %v", err)
	}

	options := quietOptions(root, filepath.Join(tmp, "data"))
	options.UpdateExistingDate = true
	options.DateSource = "path"
	summary, err := NewImporter(db, options).Run()
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if summary.Updated != 1 || summary.Imported != 0 {
		t.Fatalf("summary = %+v, want one updated", summary)
	}

	var imageModel models.Image
	if err := db.First(&imageModel).Error; err != nil {
		t.Fatalf("First() error = %v", err)
	}
	want := time.Date(2026, 7, 5, 0, 0, 0, 0, time.Local)
	if !imageModel.CreatedAt.Equal(want) {
		t.Fatalf("CreatedAt = %v, want %v", imageModel.CreatedAt, want)
	}
}

func TestImportOrdinaryImagesGenerateWebPThumbnails(t *testing.T) {
	tests := []struct {
		name string
		file string
		data []byte
	}{
		{name: "png", file: "a.png", data: encodePNG(t)},
		{name: "jpeg", file: "b.jpg", data: encodeJPEG(t)},
		{name: "webp", file: "c.webp", data: encodeWebP(t)},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tmp := t.TempDir()
			root := filepath.Join(tmp, "uploads")
			dataRoot := filepath.Join(tmp, "data")
			writeFile(t, filepath.Join(root, "2026", "07", tt.file), tt.data)

			db := testDB(t)
			summary, err := NewImporter(db, quietOptions(root, dataRoot)).Run()
			if err != nil {
				t.Fatalf("Run() error = %v", err)
			}
			if summary.Imported != 1 || summary.Failed != 0 {
				t.Fatalf("summary = %+v, want one imported", summary)
			}

			var imageModel models.Image
			if err := db.First(&imageModel).Error; err != nil {
				t.Fatalf("First() error = %v", err)
			}
			if imageModel.Thumbnail == "" {
				t.Fatal("thumbnail should not be empty")
			}
			if imageModel.ContentHash == "" {
				t.Fatal("content_hash should not be empty")
			}
			if imageModel.OriginalFileName != tt.file {
				t.Fatalf("original_filename = %q, want %q", imageModel.OriginalFileName, tt.file)
			}
			if imageModel.OriginalFileSize != int64(len(tt.data)) {
				t.Fatalf("original_file_size = %d, want %d", imageModel.OriginalFileSize, len(tt.data))
			}
			thumbPath := filepath.Join(dataRoot, filepath.FromSlash(imageModel.Thumbnail))
			thumbBytes, err := os.ReadFile(thumbPath)
			if err != nil {
				t.Fatalf("ReadFile(thumbnail) error = %v", err)
			}
			wantStorageBytes := int64(len(tt.data) + len(thumbBytes))
			if imageModel.StorageBytes == nil || *imageModel.StorageBytes != wantStorageBytes {
				t.Fatalf("storage_bytes = %v, want %d", imageModel.StorageBytes, wantStorageBytes)
			}
			var bucket models.Buckets
			if err := db.First(&bucket, 1).Error; err != nil {
				t.Fatalf("read bucket: %v", err)
			}
			if bucket.Usage != uint64(wantStorageBytes) {
				t.Fatalf("bucket usage = %d, want %d", bucket.Usage, wantStorageBytes)
			}
			if _, err := webp.Decode(bytes.NewReader(thumbBytes)); err != nil {
				t.Fatalf("thumbnail should be webp: %v", err)
			}
		})
	}
}

func TestImportRejectsSVGAndUndecodableWebP(t *testing.T) {
	tmp := t.TempDir()
	root := filepath.Join(tmp, "uploads")
	writeFile(t, filepath.Join(root, "bad.svg"), []byte(`<svg/>`))
	writeFile(t, filepath.Join(root, "bad.webp"), []byte("not a webp"))
	db := testDB(t)
	summary, err := NewImporter(db, quietOptions(root, filepath.Join(tmp, "data"))).Run()
	if err != nil {
		t.Fatal(err)
	}
	if summary.Imported != 0 || summary.Failed != 1 || summary.SkippedIgnored != 1 {
		t.Fatal(summary)
	}
	var count int64
	db.Model(&models.Image{}).Count(&count)
	if count != 0 {
		t.Fatal("invalid input imported")
	}
}

func TestImportIgnoresThumbnailDirectories(t *testing.T) {
	tmp := t.TempDir()
	root := filepath.Join(tmp, "uploads")
	writeFile(t, filepath.Join(root, "2026", "07", "thumbnails", "a.png"), encodePNG(t))

	db := testDB(t)
	summary, err := NewImporter(db, quietOptions(root, filepath.Join(tmp, "data"))).Run()
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if summary.Scanned != 0 || summary.Imported != 0 || summary.SkippedIgnored != 1 {
		t.Fatalf("summary = %+v, want ignored thumbnail directory", summary)
	}
}

func TestImportSkipsSymlinks(t *testing.T) {
	tmp := t.TempDir()
	root := filepath.Join(tmp, "uploads")
	outside := filepath.Join(tmp, "outside")
	outsideFile := filepath.Join(outside, "secret.png")
	outsideDir := filepath.Join(outside, "nested")
	writeFile(t, outsideFile, encodePNG(t))
	writeFile(t, filepath.Join(outsideDir, "nested.png"), encodePNG(t))
	writeFile(t, filepath.Join(root, "2026", "07", "real.png"), encodePNG(t))

	if err := os.Symlink(outsideFile, filepath.Join(root, "2026", "07", "link.png")); err != nil {
		t.Fatalf("symlink file: %v", err)
	}
	if err := os.Symlink(outsideDir, filepath.Join(root, "2026", "07", "linked-dir")); err != nil {
		t.Fatalf("symlink dir: %v", err)
	}

	db := testDB(t)
	summary, err := NewImporter(db, quietOptions(root, filepath.Join(tmp, "data"))).Run()
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if summary.Imported != 1 || summary.Scanned != 1 || summary.SkippedIgnored != 2 || summary.Failed != 0 {
		t.Fatalf("summary = %+v, want 1 imported and 2 symlinks skipped", summary)
	}

	var records []models.Image
	if err := db.Find(&records).Error; err != nil {
		t.Fatal(err)
	}
	if len(records) != 1 || records[0].Url != "/uploads/2026/07/real.png" {
		t.Fatalf("imported records = %+v, want only real.png", records)
	}
}

func TestImportRejectsMissingOrNonDefaultBucket(t *testing.T) {
	tmp := t.TempDir()
	root := filepath.Join(tmp, "uploads")
	writeFile(t, filepath.Join(root, "a.png"), encodePNG(t))

	db := testDB(t)
	if err := db.Create(&models.Buckets{Id: 2, Name: "remote-s3", Type: "s3", Config: map[string]any{}}).Error; err != nil {
		t.Fatalf("create s3 bucket: %v", err)
	}

	t.Run("missing bucket", func(t *testing.T) {
		opts := quietOptions(root, filepath.Join(tmp, "data"))
		opts.BucketID = 999
		if _, err := NewImporter(db, opts).Run(); err == nil {
			t.Fatal("Run() succeeded for non-existent bucket, want error")
		}
	})

	t.Run("non-default bucket", func(t *testing.T) {
		opts := quietOptions(root, filepath.Join(tmp, "data"))
		opts.BucketID = 2
		if _, err := NewImporter(db, opts).Run(); err == nil {
			t.Fatal("Run() succeeded for s3 bucket, want error")
		}
	})

	var count int64
	db.Model(&models.Image{}).Count(&count)
	if count != 0 {
		t.Fatalf("image count = %d, want 0", count)
	}
}

func TestImportDuplicateCheckScopedToBucket(t *testing.T) {
	tmp := t.TempDir()
	root := filepath.Join(tmp, "uploads")
	writeFile(t, filepath.Join(root, "2026", "07", "a.png"), encodePNG(t))

	db := testDB(t)
	if err := db.Create(&models.Buckets{Id: 2, Name: "other-s3", Type: "s3", Config: map[string]any{}}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&models.Image{
		Url:              "/uploads/2026/07/a.png",
		FileName:         "a.png",
		OriginalFileName: "a.png",
		OriginalFileSize: 10,
		FileSize:         10,
		BucketId:         2,
		UserId:           1,
		Storage:          "s3",
		ContentHash:      "other-bucket-hash",
	}).Error; err != nil {
		t.Fatal(err)
	}

	summary, err := NewImporter(db, quietOptions(root, filepath.Join(tmp, "data"))).Run()
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if summary.Imported != 1 || summary.SkippedExisting != 0 || summary.Updated != 0 {
		t.Fatalf("summary = %+v, want import into bucket 1 without colliding with bucket 2", summary)
	}

	var count int64
	if err := db.Model(&models.Image{}).Where("url = ? AND bucket_id = ?", "/uploads/2026/07/a.png", 1).Count(&count).Error; err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("bucket 1 image count = %d, want 1", count)
	}
}

func TestImportSkipsLocalFileRegisteredInRemoteBucket(t *testing.T) {
	tmp := t.TempDir()
	root := filepath.Join(tmp, "uploads")
	writeFile(t, filepath.Join(root, "2026", "07", "a.png"), encodePNG(t))
	db := testDB(t)
	if err := db.Create(&models.Buckets{Id: 2, Name: "other-s3", Type: "s3", Config: map[string]any{}}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&models.Image{
		Url: "/uploads/2026/07/a.png", FileName: "a.png", OriginalFileName: "a.png", OriginalFileSize: 10, FileSize: 10,
		BucketId: 2, UserId: 1, Storage: "default", ContentHash: "known",
	}).Error; err != nil {
		t.Fatal(err)
	}

	summary, err := NewImporter(db, quietOptions(root, filepath.Join(tmp, "data"))).Run()
	if err != nil {
		t.Fatal(err)
	}
	if summary.Imported != 0 || summary.SkippedExisting != 1 {
		t.Fatalf("summary = %+v, want the registered file skipped", summary)
	}
}

func TestImportAllowedTypesSemantics(t *testing.T) {
	tests := []struct {
		name         string
		allowedTypes string
		wantImported int
		wantFailed   int
	}{
		{
			name:         "spaces and mixed case match",
			allowedTypes: " image/JPEG , IMAGE/PNG ",
			wantImported: 1,
			wantFailed:   0,
		},
		{
			name:         "empty allowed types accepts valid raster image",
			allowedTypes: "",
			wantImported: 1,
			wantFailed:   0,
		},
		{
			name:         "whitespace only allowed types accepts valid raster image",
			allowedTypes: "   ",
			wantImported: 1,
			wantFailed:   0,
		},
		{
			name:         "disallowed mime type rejected",
			allowedTypes: "image/jpeg, image/webp",
			wantImported: 0,
			wantFailed:   1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tmp := t.TempDir()
			root := filepath.Join(tmp, "uploads")
			writeFile(t, filepath.Join(root, "sample.png"), encodePNG(t))

			db := testDB(t)
			if err := db.Model(&models.Settings{}).Where("1 = 1").Update("allowed_types", tt.allowedTypes).Error; err != nil {
				t.Fatal(err)
			}

			summary, err := NewImporter(db, quietOptions(root, filepath.Join(tmp, "data"))).Run()
			if err != nil {
				t.Fatalf("Run() error = %v", err)
			}
			if summary.Imported != tt.wantImported || summary.Failed != tt.wantFailed {
				t.Fatalf("summary = %+v, want imported=%d failed=%d", summary, tt.wantImported, tt.wantFailed)
			}
		})
	}
}

func TestImportSkipsPosterFilesAndMarksAnimatedWebP(t *testing.T) {
	animBytes, err := os.ReadFile(filepath.Join("..", "images", "testdata", "animated.webp"))
	if err != nil {
		t.Fatal(err)
	}
	tmp := t.TempDir()
	root := filepath.Join(tmp, "uploads")
	dataRoot := filepath.Join(tmp, "data")
	writeFile(t, filepath.Join(root, "2026", "12", "clip-1.webp"), animBytes)
	writeFile(t, filepath.Join(root, "2026", "12", "clip-1.poster.webp"), encodeWebP(t))

	db := testDB(t)
	summary, err := NewImporter(db, quietOptions(root, dataRoot)).Run()
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if summary.Imported != 1 || summary.SkippedIgnored != 1 || summary.Failed != 0 {
		t.Fatalf("summary = %+v, want imported=1 skipped_ignored=1 failed=0", summary)
	}

	var imageModel models.Image
	if err := db.First(&imageModel).Error; err != nil {
		t.Fatal(err)
	}
	if !imageModel.IsAnimated || imageModel.Thumbnail == "" {
		t.Fatalf("expected animated webp to have is_animated=true and thumbnail, got %+v", imageModel)
	}
}
