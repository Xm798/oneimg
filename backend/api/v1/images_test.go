package v1

import (
	"bytes"
	"encoding/json"
	"image"
	"image/png"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/textproto"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"oneimg/backend/config"
	"oneimg/backend/database"
	"oneimg/backend/models"
	"oneimg/backend/services"
	"oneimg/backend/utils/images"
	"oneimg/internal/testdb"

	"github.com/gin-gonic/gin"
)

func testPNGBytes(t *testing.T, w, h int) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := png.Encode(&buf, image.NewRGBA(image.Rect(0, 0, w, h))); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func setupTestServer(t *testing.T, bucketCapacity uint64) (*Server, models.User) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	t.Chdir(t.TempDir())
	images.InitImageService()

	db := testdb.New(t)
	origDB := database.GetDB()
	database.SetDB(db)
	t.Cleanup(func() { database.SetDB(origDB) })
	cfg := &config.Config{
		SqlitePath:    filepath.Join(t.TempDir(), "test.db"),
		SessionSecret: "test-session",
		ConfigSecret:  "test-config",
	}
	if err := db.DB.Create(&models.Settings{
		ID:             1,
		DefaultStorage: 1,
		AllowedTypes:   "image/png,image/jpeg,image/webp,image/gif",
		MaxFileSize:    10 << 20,
		Thumbnail:      false,
		OriginalImage:  true,
	}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.DB.Create(&models.Buckets{
		Id:       1,
		Name:     "local",
		Type:     "default",
		Capacity: bucketCapacity,
		Config:   map[string]any{},
	}).Error; err != nil {
		t.Fatal(err)
	}
	user := models.User{Username: "tester", Role: models.RoleAdmin}
	if err := db.DB.Create(&user).Error; err != nil {
		t.Fatal(err)
	}
	svc := services.New(db, cfg)
	return NewServer(svc), user
}

func TestUploadErrorMapsStorageCapacityExceeded(t *testing.T) {
	code, detail, status := uploadError(services.ErrStorageCapacityExceeded)
	if status != http.StatusConflict || code != "storage_capacity_exceeded" || detail == "" {
		t.Fatalf("uploadError(ErrStorageCapacityExceeded) = (%q, %q, %d), want (storage_capacity_exceeded, non-empty, 409)", code, detail, status)
	}
}

func TestUploadErrorMapsStorageDisabledAndConfigChanged(t *testing.T) {
	code, detail, status := uploadError(services.ErrStorageDisabled)
	if status != http.StatusConflict || code != "storage_disabled" || detail != "目标存储已停用，无法上传新文件" {
		t.Fatalf("uploadError(ErrStorageDisabled) = (%q, %q, %d), want (storage_disabled, 目标存储已停用，无法上传新文件, 409)", code, detail, status)
	}
	code, detail, status = uploadError(services.ErrStorageConfigChanged)
	if status != http.StatusConflict || code != "storage_config_changed" || detail != "存储配置已变更或存储桶已删除，请重试上传" {
		t.Fatalf("uploadError(ErrStorageConfigChanged) = (%q, %q, %d), want (storage_config_changed, 存储配置已变更或存储桶已删除，请重试上传, 409)", code, detail, status)
	}
}

func TestUploadImagesAndImportImageReturnStorageCapacityExceeded(t *testing.T) {
	server, user := setupTestServer(t, 1)
	pngData := testPNGBytes(t, 8, 8)

	t.Run("multipart upload", func(t *testing.T) {
		var body bytes.Buffer
		writer := multipart.NewWriter(&body)
		part, err := writer.CreatePart(textproto.MIMEHeader{
			"Content-Disposition": {`form-data; name="images"; filename="over.png"`},
			"Content-Type":        {"image/png"},
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := part.Write(pngData); err != nil {
			t.Fatal(err)
		}
		if err := writer.Close(); err != nil {
			t.Fatal(err)
		}

		recorder := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(recorder)
		c.Request = httptest.NewRequest(http.MethodPost, "/api/v1/images", bytes.NewReader(body.Bytes()))
		c.Request.Header.Set("Content-Type", writer.FormDataContentType())
		setPrincipal(c, &Principal{User: &user, AuthMethod: "session"})
		server.uploadImages(c)

		if recorder.Code != http.StatusOK {
			t.Fatalf("uploadImages status = %d, body = %s", recorder.Code, recorder.Body.String())
		}
		var batch struct {
			Data struct {
				Files []struct {
					Success bool `json:"success"`
					Error   *struct {
						Code   string `json:"code"`
						Detail string `json:"detail"`
					} `json:"error"`
				} `json:"files"`
			} `json:"data"`
		}
		if err := json.Unmarshal(recorder.Body.Bytes(), &batch); err != nil {
			t.Fatal(err)
		}
		if len(batch.Data.Files) != 1 || batch.Data.Files[0].Success || batch.Data.Files[0].Error == nil || batch.Data.Files[0].Error.Code != "storage_capacity_exceeded" {
			t.Fatalf("uploadImages response = %s, want error code storage_capacity_exceeded", recorder.Body.String())
		}
	})

	t.Run("remote import", func(t *testing.T) {
		remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(pngData)
		}))
		defer remote.Close()
		spoolDir := t.TempDir()
		t.Setenv("TMPDIR", spoolDir)
		server.services.Imports = services.NewRemoteImporter(services.ImportConfig{Policy: func(addr netip.Addr) bool { return addr.Unmap().IsLoopback() }})
		impRecorder := httptest.NewRecorder()
		impCtx, _ := gin.CreateTestContext(impRecorder)
		impCtx.Request = httptest.NewRequest(http.MethodPost, "/api/v1/image-imports", strings.NewReader(`{"url":"`+remote.URL+`/remote.png"}`))
		impCtx.Request.Header.Set("Content-Type", "application/json")
		setPrincipal(impCtx, &Principal{User: &user, AuthMethod: "session"})
		server.importImage(impCtx)

		if impRecorder.Code != http.StatusConflict {
			t.Fatalf("importImage status = %d, want 409, body = %s", impRecorder.Code, impRecorder.Body.String())
		}
		var problem struct {
			Code string `json:"code"`
		}
		if err := json.Unmarshal(impRecorder.Body.Bytes(), &problem); err != nil {
			t.Fatal(err)
		}
		if problem.Code != "storage_capacity_exceeded" {
			t.Fatalf("importImage code = %q, want storage_capacity_exceeded", problem.Code)
		}
		if left, err := os.ReadDir(spoolDir); err != nil || len(left) != 0 {
			t.Fatalf("importImage left temp files after a capacity error: %v, %v", left, err)
		}
	})
}
