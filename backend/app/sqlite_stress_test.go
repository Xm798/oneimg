package app

import (
	"bytes"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"oneimg/backend/config"
	"oneimg/backend/models"
	"oneimg/backend/services"
	"oneimg/backend/utils/images"

	"github.com/gin-gonic/gin"
)

func uploadRequest(t *testing.T, name string, shade color.Color) *http.Request {
	t.Helper()
	picture := image.NewRGBA(image.Rect(0, 0, 8, 8))
	for i := range 64 {
		picture.Set(i%8, i/8, shade)
	}
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	part, err := form.CreatePart(textproto.MIMEHeader{
		"Content-Disposition": {fmt.Sprintf(`form-data; name="images"; filename=%q`, name)},
		"Content-Type":        {"image/png"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := png.Encode(part, picture); err != nil {
		t.Fatal(err)
	}
	if err := form.Close(); err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(http.MethodPost, "/api/v1/images", &body)
	request.Header.Set("Content-Type", form.FormDataContentType())
	if err := request.ParseMultipartForm(1 << 20); err != nil {
		t.Fatal(err)
	}
	return request
}

func TestSQLiteConcurrentUploadsDeletesAndSettings(t *testing.T) {
	root := t.TempDir()
	t.Chdir(root)
	system, err := Initialize(&config.Config{
		SqlitePath: filepath.Join(root, "data", "data.db"), AppURL: "http://localhost:8080",
		DefaultUser: "admin", DefaultPass: "stress-password", ConfigSecret: "stress-secret",
		ImageMaxPixels: 40000000, ImageMaxDimension: 16384,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = system.Database.Close() })
	var admin models.User
	if err := system.Database.DB.First(&admin, models.SuperAdminID).Error; err != nil {
		t.Fatal(err)
	}

	const workers, uploadsPerWorker, settingsWrites = 6, 15, 60
	requests := make([][]*http.Request, workers)
	for worker := range requests {
		for i := range uploadsPerWorker {
			requests[worker] = append(requests[worker], uploadRequest(t, fmt.Sprintf("%d-%d.png", worker, i), color.RGBA{uint8(worker), uint8(i), 9, 255}))
		}
	}

	var wg sync.WaitGroup
	for worker := range workers {
		wg.Go(func() {
			for i, request := range requests[worker] {
				c, _ := gin.CreateTestContext(httptest.NewRecorder())
				c.Request = request
				upload := func() ([]services.UploadFileResult, error) {
					return system.Services.Uploads.UploadBatch(c, admin, request.MultipartForm.File["images"], 0, nil)
				}
				results, err := upload()
				// Decoding has a single global slot; clients retry when it is taken.
				for err == nil && len(results) == 1 && errors.Is(results[0].Error, images.ErrProcessingBusy) {
					time.Sleep(time.Millisecond)
					results, err = upload()
				}
				if err != nil || len(results) != 1 || results[0].Error != nil {
					t.Errorf("upload %d-%d: %v %+v", worker, i, err, results)
					return
				}
				// Every third image stays, so deletes interleave with a growing table.
				if i%3 == 0 {
					continue
				}
				if err := system.Services.Images.Delete(t.Context(), results[0].ImageID); err != nil {
					t.Errorf("delete %d-%d: %v", worker, i, err)
					return
				}
			}
		})
	}
	for worker := range 2 {
		wg.Go(func() {
			for i := range settingsWrites {
				title := fmt.Sprintf("title-%d-%d", worker, i)
				if _, err := system.Services.Settings.Update(services.SettingsPatch{SEOTitle: &title}); err != nil {
					t.Errorf("settings %d-%d: %v", worker, i, err)
					return
				}
				if _, err := system.Services.Stats.Dashboard(admin); err != nil {
					t.Errorf("dashboard %d-%d: %v", worker, i, err)
					return
				}
			}
		})
	}
	wg.Wait()

	var remaining, bytesUsed int64
	if err := system.Database.DB.Model(&models.Image{}).Count(&remaining).Error; err != nil {
		t.Fatal(err)
	}
	if want := int64(workers * uploadsPerWorker / 3); !t.Failed() && remaining != want {
		t.Fatalf("remaining images = %d, want %d", remaining, want)
	}
	if err := system.Database.DB.Model(&models.Image{}).Select("SUM(storage_bytes)").Scan(&bytesUsed).Error; err != nil {
		t.Fatal(err)
	}
	var bucket models.Buckets
	if err := system.Database.DB.First(&bucket, 1).Error; err != nil {
		t.Fatal(err)
	}
	if int64(bucket.Usage) != bytesUsed {
		t.Fatalf("bucket usage = %d, want %d", bucket.Usage, bytesUsed)
	}
}
