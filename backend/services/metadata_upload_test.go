package services

import (
	"bytes"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"oneimg/backend/database"
	"oneimg/backend/models"
	"oneimg/backend/utils/images"
	"oneimg/backend/utils/storageobject"

	"github.com/gin-gonic/gin"
)

func TestUploadStripsMetadataAndMetersStoredBytes(t *testing.T) {
	fixtures := map[string][]byte{}
	for _, name := range []string{"gps-orientation-icc.jpg", "mpf-motion-photo.jpg", "exif-xmp.png", "exif-xmp.webp", "xmp-animated.gif"} {
		data, err := os.ReadFile(filepath.Join("..", "utils", "images", "testdata", name))
		if err != nil {
			t.Fatal(err)
		}
		fixtures[name] = data
	}
	t.Chdir(t.TempDir())
	db := newServiceTestDB(t)
	previous := database.GetDB()
	database.SetDB(&database.Database{DB: db})
	t.Cleanup(func() { database.SetDB(previous) })
	images.InitImageService()
	gin.SetMode(gin.TestMode)

	setting := models.NewSettings()
	setting.OriginalImage = true
	if err := db.Create(&setting).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&models.Buckets{Id: 1, Name: "local", Type: "default", Config: map[string]any{}}).Error; err != nil {
		t.Fatal(err)
	}
	user := models.User{ID: 1, Username: "admin", Role: models.RoleAdmin}
	if err := db.Create(&user).Error; err != nil {
		t.Fatal(err)
	}
	upload := func(name string, data []byte) UploadFileResult {
		t.Helper()
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, "/api/v1/images", nil)
		c.Set("user_id", user.ID)
		results, err := NewUploadService(db).UploadBatch(c, user, []*multipart.FileHeader{buildMultipartFileHeader(t, "images", name, http.DetectContentType(data), data)}, 1, nil)
		if err != nil || len(results) != 1 || results[0].Error != nil {
			t.Fatalf("%s: %+v, %v", name, results, err)
		}
		return results[0]
	}
	read := func(url string) []byte {
		t.Helper()
		path, err := storageobject.SafeLocalPath(url)
		if err != nil {
			t.Fatal(err)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return data
	}

	var used uint64
	for name, data := range fixtures {
		result := upload(name, data)
		var row models.Image
		if err := db.First(&row, result.ImageID).Error; err != nil {
			t.Fatal(err)
		}
		stored := int64(0)
		for _, url := range []string{row.Url, row.Thumbnail, row.Poster} {
			if url == "" {
				continue
			}
			object := read(url)
			stored += int64(len(object))
			if bytes.Contains(object, []byte("SECRET-")) || bytes.Contains(object, []byte("35.6762")) {
				t.Fatalf("%s: %s contains metadata", name, url)
			}
		}
		main := read(row.Url)
		if row.FileSize != int64(len(main)) || row.OriginalFileSize != int64(len(data)) || row.ContentHash != images.HashBytes(main) || row.StorageBytes == nil || *row.StorageBytes != stored {
			t.Fatalf("%s: row does not describe the stored bytes: %+v", name, row)
		}
		used += uint64(stored)
		if again := upload(name, data); again.ImageID != result.ImageID {
			t.Fatalf("%s: second upload was not recognized as a duplicate", name)
		}
	}
	var bucket models.Buckets
	if err := db.First(&bucket, 1).Error; err != nil || bucket.Usage != used {
		t.Fatalf("bucket usage = %d, want %d, %v", bucket.Usage, used, err)
	}

	if err := db.Model(&setting).Update("strip_metadata", false).Error; err != nil {
		t.Fatal(err)
	}
	for name, data := range fixtures {
		var row models.Image
		if err := db.First(&row, upload(name, data).ImageID).Error; err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(read(row.Url), data) || row.ContentHash != images.HashBytes(data) {
			t.Fatalf("%s: stored bytes differ from the upload", name)
		}
	}
}
