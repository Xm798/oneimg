package uploads

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/png"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"oneimg/backend/database"
	"oneimg/backend/models"
	"oneimg/backend/utils/images"
	"oneimg/backend/utils/storageobject"
	"oneimg/internal/testdb"

	"github.com/gin-gonic/gin"
)

func TestBuildThumbnailPathUsesIndependentPrefix(t *testing.T) {
	tests := []struct {
		name     string
		subDir   string
		fileName string
		want     string
	}{
		{
			name:     "uploads path strips uploads prefix",
			subDir:   "uploads/2026/07",
			fileName: "photo.png",
			want:     "thumbnails/2026/07/photo.webp",
		},
		{
			name:     "leading slash path",
			subDir:   "/uploads/2026/07",
			fileName: "photo.webp",
			want:     "thumbnails/2026/07/photo.webp",
		},
		{
			name:     "custom path stays under thumbnails",
			subDir:   "custom/dir",
			fileName: "photo",
			want:     "thumbnails/custom/dir/photo.webp",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := buildThumbnailPath(tt.subDir, tt.fileName); got != tt.want {
				t.Fatalf("buildThumbnailPath() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestLocalThumbnailFilePathUsesDataDirectory(t *testing.T) {
	got := localThumbnailFilePath("/thumbnails/2026/07/photo.webp")
	want := "data/thumbnails/2026/07/photo.webp"
	if got != want && got != "./"+want {
		t.Fatalf("localThumbnailFilePath() = %q, want %q", got, want)
	}
}

func TestObjectDirKeepsLocalUploadsUnderUploadsAndDropsDotSegments(t *testing.T) {
	tests := []struct {
		dir, storage, want string
	}{
		{"/uploads/2026/10", "default", "uploads/2026/10"},
		{"uploads", "default", "uploads"},
		{"", "default", "uploads"},
		{"/img/2026", "default", "uploads/img/2026"},
		{"/data/2026", "default", "uploads/data/2026"},
		{"/uploadsx/2026", "default", "uploads/uploadsx/2026"},
		{"/uploads/../../etc", "default", "uploads/etc"},
		{`uploads\..\2026`, "default", "uploads/2026"},
		{"/img/2026", "s3", "img/2026"},
		{"/2026/10", "r2", "2026/10"},
		{"", "r2", ""},
		{"/uploads/../../2026", "ftp", "uploads/2026"},
		{"/./a/../b", "webdav", "a/b"},
		{"uploads//2026///{month}", "default", "uploads/2026/{month}"},
		{"/uploads//2026///08/", "default", "uploads/2026/08"},
		{"///", "default", "uploads"},
		{"img//2026///08", "s3", "img/2026/08"},
		{"///", "r2", ""},
	}
	for _, tt := range tests {
		if got := objectDir(tt.dir, tt.storage); got != tt.want {
			t.Errorf("objectDir(%q, %q) = %q, want %q", tt.dir, tt.storage, got, tt.want)
		}
	}
}

func TestGetStorageUploaderSelectsByStorageType(t *testing.T) {
	for _, storageType := range []string{"default", "r2", "s3", "webdav", "ftp"} {
		uploader, err := GetStorageUploader(&models.Buckets{Type: storageType})
		if err != nil || uploader == nil {
			t.Fatalf("GetStorageUploader(%q) = %v, %v; want uploader", storageType, uploader, err)
		}
	}
	for _, storageType := range []string{"telegram", "gcs"} {
		if uploader, err := GetStorageUploader(&models.Buckets{Type: storageType}); err == nil || uploader != nil {
			t.Fatalf("GetStorageUploader(%q) = %v, %v; want error", storageType, uploader, err)
		}
	}
}

func TestDedupLookupFailureRejectsUploadWithoutWritingObject(t *testing.T) {
	gin.SetMode(gin.TestMode)
	t.Chdir(t.TempDir())
	images.InitImageService()

	var buf bytes.Buffer
	if err := png.Encode(&buf, image.NewRGBA(image.Rect(0, 0, 4, 4))); err != nil {
		t.Fatal(err)
	}
	setting := models.Settings{AllowedTypes: "image/png", MaxFileSize: 4096, DefaultPath: "uploads/{year}"}
	bucket := models.Buckets{Id: 1, Type: "default"}

	t.Run("dropped images table rejects upload and writes no file", func(t *testing.T) {
		db := testdb.New(t)
		origDB := database.GetDB()
		database.SetDB(db)
		t.Cleanup(func() { database.SetDB(origDB) })

		if err := db.DB.Migrator().DropTable(&models.Image{}); err != nil {
			t.Fatal(err)
		}

		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, "/", nil)
		c.Set("user_id", 1)

		res, err := uploadCreated(c, &setting, &bucket, uploadHeader(t, "dup.png", "image/png", buf.Bytes()))
		if err == nil || res != nil {
			t.Fatalf("uploadCreated() = (%+v, %v), want (nil, non-nil error)", res, err)
		}
		if entries, readErr := os.ReadDir("uploads"); readErr == nil && len(entries) > 0 {
			t.Fatalf("object was written to uploads despite dedup lookup failure: %v", entries)
		}
	})

	t.Run("nil database rejects dedup lookup", func(t *testing.T) {
		origDB := database.GetDB()
		database.SetDB(nil)
		t.Cleanup(func() { database.SetDB(origDB) })

		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, "/", nil)
		c.Set("user_id", 1)

		res, err := findDuplicateUploadResult(c, &bucket, "deadbeef")
		if err == nil || res != nil {
			t.Fatalf("findDuplicateUploadResult(nil db) = (%+v, %v), want error", res, err)
		}
	})

	t.Run("canceled context cancels dedup lookup", func(t *testing.T) {
		db := testdb.New(t)
		origDB := database.GetDB()
		database.SetDB(db)
		t.Cleanup(func() { database.SetDB(origDB) })

		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, "/", nil).WithContext(ctx)
		c.Set("user_id", 1)

		_, err := findDuplicateUploadResult(c, &bucket, "deadbeef")
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("findDuplicateUploadResult(canceled) err = %v, want context.Canceled", err)
		}
	})
}

func TestThumbnailWriteFailureLogsErrorAndKeepsMainUpload(t *testing.T) {
	gin.SetMode(gin.TestMode)
	images.InitImageService()

	var logBuf bytes.Buffer
	origOut := log.Writer()
	origFlags := log.Flags()
	log.SetOutput(&logBuf)
	log.SetFlags(0)
	t.Cleanup(func() {
		log.SetOutput(origOut)
		log.SetFlags(origFlags)
	})

	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/", nil)
	header := uploadHeader(t, "photo.png", "image/png", []byte("main-body"))
	setting := &models.Settings{DefaultPath: "uploads/2026/08", Thumbnail: true}
	bucket := &models.Buckets{Id: 7, Type: "default"}
	processed := &preparedUpload{
		ProcessedImage: &images.ProcessedImage{
			UniqueFileName: "photo.png",
			OutputExt:      ".png",
			MimeType:       "image/png",
			ThumbnailBytes: []byte("thumb-webp"),
		},
		Body: bytes.NewReader([]byte("main-body")),
	}

	writer := objectWriter{
		create: func(_ context.Context, key string, _ io.ReadSeeker, _ string) error {
			if strings.Contains(key, "thumbnails/") {
				return errors.New("disk full https://user:secretpass@dav.example.com/thumb")
			}
			return nil
		},
		remove: func(context.Context, string) error { return nil },
	}

	result, err := createProcessedUpload(c, setting, bucket, header, processed, writer)
	if err != nil {
		t.Fatalf("createProcessedUpload() err = %v, want main upload to succeed", err)
	}
	if !result.Success || result.ThumbnailURL != "" || len(result.CreatedObjects) != 1 {
		t.Fatalf("result = %+v, want main success with empty ThumbnailURL", result)
	}

	logged := logBuf.String()
	for _, want := range []string{"缩略图写入失败", "bucket=7", "/thumbnails/2026/08/photo.webp", "disk full"} {
		if !strings.Contains(logged, want) {
			t.Fatalf("thumbnail failure log %q missing %q", logged, want)
		}
	}
	if strings.Contains(logged, "secretpass") {
		t.Fatalf("thumbnail failure log leaked credential: %q", logged)
	}

	// Verify ErrOutcomeUncertain still logs uncertain warning without duplicate generic error.
	logBuf.Reset()
	processed.Body = bytes.NewReader([]byte("main-body"))
	uncertainWriter := objectWriter{
		create: func(_ context.Context, key string, _ io.ReadSeeker, _ string) error {
			if strings.Contains(key, "thumbnails/") {
				return storageobject.ErrOutcomeUncertain
			}
			return nil
		},
		remove: func(context.Context, string) error { return nil },
	}
	result, err = createProcessedUpload(c, setting, bucket, header, processed, uncertainWriter)
	if err != nil || !result.Success || result.ThumbnailURL != "" {
		t.Fatalf("uncertain thumbnail result = (%+v, %v)", result, err)
	}
	if !strings.Contains(logBuf.String(), "写入结果不确定") || !strings.Contains(logBuf.String(), "bucket=7") {
		t.Fatalf("uncertain thumbnail log = %q", logBuf.String())
	}
}
