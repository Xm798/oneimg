package services

import (
	"bytes"
	"context"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"oneimg/backend/database"
	"oneimg/backend/models"
	"oneimg/backend/utils/images"
	"oneimg/backend/utils/storageobject"

	"github.com/gin-gonic/gin"
)

func buildMultipartFileHeader(t *testing.T, fieldName, fileName, contentType string, data []byte) *multipart.FileHeader {
	t.Helper()
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	h := make(textproto.MIMEHeader)
	h.Set("Content-Disposition", `form-data; name="`+fieldName+`"; filename="`+fileName+`"`)
	h.Set("Content-Type", contentType)
	part, err := writer.CreatePart(h)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := part.Write(data); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	form, err := multipart.NewReader(&body, writer.Boundary()).ReadForm(int64(len(data)) + 1024)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = form.RemoveAll() })
	return form.File[fieldName][0]
}

func TestAnimatedWebPUploadCDNAccountingAndDeleteLifecycle(t *testing.T) {
	origDir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	animPath := filepath.Join(origDir, "..", "utils", "images", "testdata", "animated.webp")
	animBytes, err := os.ReadFile(animPath)
	if err != nil {
		t.Fatal(err)
	}

	workDir := t.TempDir()
	if err := os.Chdir(workDir); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chdir(origDir) }()

	db := newServiceTestDB(t)
	origGlobalDB := database.GetDB()
	database.SetDB(&database.Database{DB: db})
	t.Cleanup(func() { database.SetDB(origGlobalDB) })
	images.InitImageService()

	setting := models.NewSettings()
	setting.DefaultStorage = 1
	setting.Thumbnail = true
	setting.AnimatedPoster = true
	setting.CDNDomain = "https://cdn.example.com"
	setting.MaxFileSize = 10 << 20
	setting.AllowedTypes = "image/jpeg,image/png,image/gif,image/webp"
	setting.DefaultPath = "/uploads/2026/12"
	if err := db.Create(&setting).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&models.Buckets{Id: 1, Name: "本地存储", Type: "default", Config: map[string]any{}}).Error; err != nil {
		t.Fatal(err)
	}
	user := models.User{ID: 1, Username: "admin", Role: models.RoleAdmin}
	if err := db.Create(&user).Error; err != nil {
		t.Fatal(err)
	}

	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/api/v1/images", nil)
	c.Set("user_id", user.ID)
	c.Set("user_role", user.Role)

	header := buildMultipartFileHeader(t, "images", "anim.webp", "image/webp", animBytes)
	results, err := NewUploadService(db).UploadBatch(c, user, []*multipart.FileHeader{header}, 1, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(results) != 1 || results[0].Error != nil {
		t.Fatalf("upload failed: %+v", results)
	}
	uploaded := results[0].Result
	if !uploaded.IsAnimated || uploaded.PosterURL == "" || uploaded.ThumbnailURL == "" {
		t.Fatalf("expected animated poster & thumb, got %+v", uploaded)
	}
	if !strings.HasPrefix(uploaded.PosterURL, "/uploads/2026/12/") || !strings.HasSuffix(uploaded.PosterURL, ".poster.webp") {
		t.Fatalf("unexpected poster key: %q", uploaded.PosterURL)
	}

	// Verify physical files exist on local disk
	mainDisk, _ := storageobject.SafeLocalPath(uploaded.URL)
	thumbDisk, _ := storageobject.SafeLocalPath(uploaded.ThumbnailURL)
	posterDisk, _ := storageobject.SafeLocalPath(uploaded.PosterURL)
	for _, p := range []string{mainDisk, thumbDisk, posterDisk} {
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("expected physical file %s: %v", p, err)
		}
	}

	// Verify CDN URL rewriting applies to both url and poster, while thumbnail remains proxy path
	got, err := NewImageService(db).Get(results[0].ImageID)
	if err != nil {
		t.Fatal(err)
	}
	if !got.Image.IsAnimated {
		t.Fatal("expected IsAnimated=true on fetched record")
	}
	if !strings.HasPrefix(got.Image.Url, "https://cdn.example.com/2026/12/") {
		t.Fatalf("expected CDN url, got %q", got.Image.Url)
	}
	if !strings.HasPrefix(got.Image.Poster, "https://cdn.example.com/2026/12/") || !strings.HasSuffix(got.Image.Poster, ".poster.webp") {
		t.Fatalf("expected CDN poster url, got %q", got.Image.Poster)
	}
	if !strings.HasPrefix(got.Image.Thumbnail, "/thumbnails/") {
		t.Fatalf("expected local thumbnail proxy path, got %q", got.Image.Thumbnail)
	}

	// Verify bucket usage includes main + thumb + poster
	var bucket models.Buckets
	db.First(&bucket, 1)
	expectedBytes := uint64(uploaded.FileSize + uploaded.ThumbnailSize + uploaded.PosterSize)
	if bucket.Usage != expectedBytes || uploaded.PosterSize <= 0 {
		t.Fatalf("bucket usage=%d, want %d (poster=%d)", bucket.Usage, expectedBytes, uploaded.PosterSize)
	}

	// Create a second record sharing the same poster to verify shared-object protection on delete
	sharedRow := models.Image{
		Url:      "/uploads/2026/12/other.webp",
		Poster:   uploaded.PosterURL,
		FileName: "other.webp",
		FileSize: 10,
		Storage:  "default",
		BucketId: 1,
		UserId:   1,
	}
	if err := db.Create(&sharedRow).Error; err != nil {
		t.Fatal(err)
	}

	if err := NewImageService(db).Delete(context.Background(), results[0].ImageID); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(mainDisk); !os.IsNotExist(err) {
		t.Fatalf("main file should be deleted")
	}
	if _, err := os.Stat(thumbDisk); !os.IsNotExist(err) {
		t.Fatalf("thumb file should be deleted")
	}
	if _, err := os.Stat(posterDisk); err != nil {
		t.Fatalf("shared poster file should be preserved while referenced by row %d: %v", sharedRow.Id, err)
	}

	// Deleting the last referencing row removes the poster physical file
	if err := NewImageService(db).Delete(context.Background(), sharedRow.Id); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(posterDisk); !os.IsNotExist(err) {
		t.Fatalf("poster file should be deleted once unreferenced")
	}
}
