package media

import (
	"bytes"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"oneimg/backend/database"
	"oneimg/backend/models"
	"oneimg/backend/utils/images"
	"oneimg/backend/utils/webpcache"
)

type webpFixture struct {
	t        *testing.T
	db       *database.Database
	cacheDir string
	image    models.Image
	original []byte
}

func noisyPNG(t *testing.T, size int) []byte {
	t.Helper()
	img := image.NewNRGBA(image.Rect(0, 0, size, size))
	state := uint32(1)
	for y := range size {
		for x := range size {
			state = state*1664525 + 1013904223
			noise := uint8(state >> 28)
			img.SetNRGBA(x, y, color.NRGBA{uint8(x/2) + noise, uint8(y/2) + noise, noise, 255})
		}
	}
	var out bytes.Buffer
	if err := png.Encode(&out, img); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

func newWebPFixture(t *testing.T, enabled bool, original []byte) *webpFixture {
	t.Helper()
	images.InitImageService()
	db := mediaDB(t)
	previous := webpcache.Current()
	cacheDir := filepath.Join(t.TempDir(), "webp-cache")
	webpcache.SetCurrent(webpcache.New(cacheDir, 64<<20))
	t.Cleanup(func() { webpcache.SetCurrent(previous) })
	if err := db.DB.Model(&models.Settings{}).Where("1 = 1").Update("webp_on_request", enabled).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.DB.Create(&models.Buckets{Id: 1, Name: "local", Type: "default", Config: map[string]any{}}).Error; err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll("uploads", 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile("uploads/a.png", original, 0o644); err != nil {
		t.Fatal(err)
	}
	item := models.Image{Url: "/uploads/a.png", FileName: "a.png", FileSize: int64(len(original)), MimeType: "image/png", Width: 1, Height: 1, Storage: "default", BucketId: 1, UserId: 1}
	if err := db.DB.Create(&item).Error; err != nil {
		t.Fatal(err)
	}
	return &webpFixture{t: t, db: db, cacheDir: cacheDir, image: item, original: original}
}

func (f *webpFixture) requireOriginal(res *httptest.ResponseRecorder, cacheControl string) {
	f.t.Helper()
	if res.Code != http.StatusOK || res.Header().Get("Content-Type") != "image/png" || !bytes.Equal(res.Body.Bytes(), f.original) {
		f.t.Fatalf("got %d %s (%d bytes), want the original", res.Code, res.Header().Get("Content-Type"), res.Body.Len())
	}
	if got := res.Header().Get("Cache-Control"); !strings.Contains(got, cacheControl) {
		f.t.Fatalf("Cache-Control = %q, want %q", got, cacheControl)
	}
}

func (f *webpFixture) requireWebP(res *httptest.ResponseRecorder) {
	f.t.Helper()
	body := res.Body.Bytes()
	if res.Code != http.StatusOK || res.Header().Get("Content-Type") != "image/webp" || len(body) < 12 || string(body[8:12]) != "WEBP" || len(body) >= len(f.original) {
		f.t.Fatalf("got %d %s (%d bytes), want WebP", res.Code, res.Header().Get("Content-Type"), len(body))
	}
	if got := res.Header().Get("Cache-Control"); !strings.Contains(got, "max-age=31536000") {
		f.t.Fatalf("Cache-Control = %q", got)
	}
}

const webpTarget = "/uploads/a.png?format=webp"

func TestWebPOnRequestConvertsOnceAndKeepsTheOriginal(t *testing.T) {
	f := newWebPFixture(t, true, noisyPNG(t, 400))
	first := serveProxy(t, webpTarget, nil)
	f.requireWebP(first)
	f.requireOriginal(serveProxy(t, "/uploads/a.png", nil), "max-age")
	f.requireOriginal(serveProxy(t, "/uploads/a.png?format=avif", nil), "max-age")

	// Only the cache can answer once the stored file is gone.
	if err := os.Remove("uploads/a.png"); err != nil {
		t.Fatal(err)
	}
	second := serveProxy(t, webpTarget, nil)
	f.requireWebP(second)
	etag := second.Header().Get("ETag")
	if !bytes.Equal(first.Body.Bytes(), second.Body.Bytes()) || etag == "" || etag != first.Header().Get("ETag") {
		t.Fatal("cached response differs from the first one")
	}
	if res := serveProxyMethod(t, http.MethodHead, webpTarget, nil); res.Code != http.StatusOK || res.Body.Len() != 0 || res.Header().Get("Content-Type") != "image/webp" {
		t.Fatalf("HEAD = %d, %d bytes", res.Code, res.Body.Len())
	}
	if res := serveProxy(t, webpTarget, http.Header{"If-None-Match": {etag}}); res.Code != http.StatusNotModified {
		t.Fatalf("If-None-Match = %d", res.Code)
	}
	if res := serveProxy(t, webpTarget, http.Header{"Range": {"bytes=8-11"}}); res.Code != http.StatusPartialContent || res.Body.String() != "WEBP" {
		t.Fatalf("Range = %d %q", res.Code, res.Body)
	}
}

func TestWebPOnRequestServesTheOriginalWhenItDoesNotApply(t *testing.T) {
	large := noisyPNG(t, 400)
	for name, tt := range map[string]struct {
		disabled bool
		original []byte
		animated bool
		skip     string
	}{
		"setting off":   {disabled: true, original: large},
		"animated":      {original: large, animated: true},
		"skipped":       {original: large, skip: "png"},
		"small savings": {original: noisyPNG(t, 20)},
		"undecodable":   {original: []byte("not an image")},
	} {
		t.Run(name, func(t *testing.T) {
			f := newWebPFixture(t, !tt.disabled, tt.original)
			if err := f.db.DB.Model(&f.image).Update("is_animated", tt.animated).Error; err != nil {
				t.Fatal(err)
			}
			if err := f.db.DB.Model(&models.Settings{}).Where("1 = 1").Update("skip_compress_formats", tt.skip).Error; err != nil {
				t.Fatal(err)
			}
			for range 2 {
				f.requireOriginal(serveProxy(t, webpTarget, nil), "max-age=31536000")
			}
		})
	}
}

func TestWebPOnRequestFallsBackTemporarilyWhileBusy(t *testing.T) {
	f := newWebPFixture(t, true, noisyPNG(t, 400))
	_, release, err := images.AcquireProcessing(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	f.requireOriginal(serveProxy(t, webpTarget, nil), "no-store")
	release()
	webpConversion.Lock()
	f.requireOriginal(serveProxy(t, webpTarget, nil), "no-store")
	webpConversion.Unlock()
	f.requireWebP(serveProxy(t, webpTarget, nil))
}

func TestWebPOnRequestReportsAMissingFile(t *testing.T) {
	newWebPFixture(t, true, noisyPNG(t, 400))
	if err := os.Remove("uploads/a.png"); err != nil {
		t.Fatal(err)
	}
	res := serveProxy(t, webpTarget, nil)
	if res.Code != http.StatusNotFound || res.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("got %d, Cache-Control %q", res.Code, res.Header().Get("Cache-Control"))
	}
}

func TestWebPOnRequestLeavesNoCopyOfAnImageDeletedMeanwhile(t *testing.T) {
	f := newWebPFixture(t, true, noisyPNG(t, 400))
	request := &webpRequest{image: f.image, name: webpcache.Name(f.image.Id, f.image.Url, 85)}
	if err := f.db.DB.Delete(&f.image).Error; err != nil {
		t.Fatal(err)
	}
	request.store([]byte("webp"), f.db.DB)
	if files, err := os.ReadDir(f.cacheDir); err != nil || len(files) != 0 {
		t.Fatalf("%d cached files, %v", len(files), err)
	}
}
