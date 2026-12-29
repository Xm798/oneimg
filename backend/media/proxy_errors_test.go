package media

import (
	"bytes"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"testing"

	"oneimg/backend/database"
	"oneimg/backend/models"
	"oneimg/internal/testdb"

	"github.com/gin-gonic/gin"
)

func mediaDB(t *testing.T) *database.Database {
	t.Helper()
	gin.SetMode(gin.TestMode)
	db := testdb.New(t)
	previous := database.GetDB()
	database.SetDB(db)
	t.Cleanup(func() { database.SetDB(previous) })
	t.Chdir(t.TempDir())
	if err := db.DB.Create(&models.Settings{}).Error; err != nil {
		t.Fatal(err)
	}
	return db
}

func captureLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	return &buf
}

func serveProxy(t *testing.T, path string, header http.Header) *httptest.ResponseRecorder {
	t.Helper()
	return serveProxyMethod(t, http.MethodGet, path, header)
}

func serveProxyMethod(t *testing.T, method, path string, header http.Header) *httptest.ResponseRecorder {
	t.Helper()
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(method, path, nil)
	for key, values := range header {
		c.Request.Header[key] = values
	}
	if !ImageProxy(c) {
		t.Fatalf("%s not handled", path)
	}
	c.Writer.WriteHeaderNow()
	return w
}

func assertMediaErrorJSON(t *testing.T, w *httptest.ResponseRecorder, status int) mediaProxyError {
	t.Helper()
	h := w.Header()
	if w.Code != status || !strings.HasPrefix(h.Get("Content-Type"), "application/json") || h.Get("Cache-Control") != "no-store" || h.Get("X-Storage-Type") != "" || h.Get("Content-Security-Policy") != "" || h.Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("want %d JSON no-store: got %d %v %s", status, w.Code, h, w.Body.String())
	}
	var body mediaProxyError
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil || body.Status != status {
		t.Fatalf("body %q: %v", w.Body.String(), err)
	}
	return body
}

func TestMediaErrorsAreJSONAndNoStore(t *testing.T) {
	db := mediaDB(t)
	rows := []any{
		&models.Buckets{Id: 1, Name: "local", Type: "default"},
		&models.Buckets{Id: 2, Name: "odd", Type: "odd"},
		&models.Image{Url: "/uploads/no-bucket.png", FileName: "a", MimeType: "image/png", Storage: "default", BucketId: 99},
		&models.Image{Url: "/uploads/odd.png", FileName: "b", MimeType: "image/png", Storage: "odd", BucketId: 2},
		&models.Image{Url: "/uploads/missing.png", FileName: "c", MimeType: "image/png", Storage: "default", BucketId: 1},
		&models.Image{Url: "/uploads/missing.svg", FileName: "d", MimeType: "image/svg+xml", Storage: "default", BucketId: 1},
	}
	for _, row := range rows {
		if err := db.DB.Create(row).Error; err != nil {
			t.Fatal(err)
		}
	}
	for path, status := range map[string]int{"/uploads/no-bucket.png": 500, "/uploads/odd.png": 500, "/uploads/missing.png": 404, "/uploads/missing.svg": 404} {
		body := assertMediaErrorJSON(t, serveProxy(t, path, nil), status)
		if strings.Contains(body.Detail, "odd") {
			t.Fatalf("%s names the storage type: %q", path, body.Detail)
		}
	}
}

func TestMediaErrorsHideInternals(t *testing.T) {
	db := mediaDB(t)
	logs := captureLog(t)
	previous := RequestID
	RequestID = func(*gin.Context) string { return "req-7f3a" }
	t.Cleanup(func() { RequestID = previous })
	bucket := models.Buckets{Id: 3, Name: "remote", Type: "s3", Config: map[string]any{"s3_bucket": "secret-bucket-name", "s3_access_key": "ak", "s3_secret_key": "sk"}}
	if err := db.DB.Create(&bucket).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.DB.Create(&models.Image{Url: "/uploads/remote.png", FileName: "r", MimeType: "image/png", Storage: "s3", BucketId: 3}).Error; err != nil {
		t.Fatal(err)
	}
	w := serveProxy(t, "/uploads/remote.png", nil)
	body := assertMediaErrorJSON(t, w, http.StatusInternalServerError)
	for _, leak := range []string{"secret-bucket-name", "endpoint", "s3", "S3"} {
		if strings.Contains(body.Detail, leak) {
			t.Fatalf("body leaks %q: %q", leak, body.Detail)
		}
	}
	line := logs.String()
	for _, want := range []string{"req-7f3a", "media_store_open", "backend=s3", "bucket_id=3"} {
		if !strings.Contains(line, want) {
			t.Fatalf("log lacks %q: %q", want, line)
		}
	}
	for _, leak := range []string{"secret-bucket-name", "endpoint", "配置缺失"} {
		if strings.Contains(line, leak) {
			t.Fatalf("log leaks %q: %q", leak, line)
		}
	}
}

func TestMediaSVGRangeErrorNoStore(t *testing.T) {
	t.Chdir(t.TempDir())
	svg := []byte(`<svg xmlns="http://www.w3.org/2000/svg"/>`)
	if err := os.WriteFile("legacy.svg", svg, 0o600); err != nil {
		t.Fatal(err)
	}
	client := fakeS3(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/svg+xml")
		serveBytes("legacy", svg)(w, r)
	})
	for _, storage := range []string{"default", "s3"} {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodGet, "/legacy.svg", nil)
		c.Request.Header.Set("Range", "bytes=999999-")
		if storage == "default" {
			proxyLocalFile(c, "legacy.svg", "image/svg+xml")
		} else {
			proxyS3File(c, "legacy.svg", "image/svg+xml", 0, models.Buckets{Type: "s3", Config: map[string]any{"s3_bucket": "test"}}, client)
		}
		c.Writer.WriteHeaderNow()
		h := w.Header()
		if w.Code != http.StatusRequestedRangeNotSatisfiable || h.Get("Content-Range") != "bytes */"+strconv.Itoa(len(svg)) || h.Get("Cache-Control") != "no-store" || h.Get("Content-Security-Policy") != "" || h.Get("Content-Type") != "" {
			t.Fatalf("%s: %d %v", storage, w.Code, h)
		}
	}
}

func TestMediaStorageErrorNotCached(t *testing.T) {
	for _, status := range []int{http.StatusNotFound, http.StatusInternalServerError} {
		client := fakeS3(t, func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(status) })
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodGet, "/a.png", nil)
		mediaHeaders(c, "image/png", "s3")
		proxyS3File(c, "a.png", "image/png", 0, models.Buckets{Type: "s3", Config: map[string]any{"s3_bucket": "test"}}, client)
		c.Writer.WriteHeaderNow()
		want := map[int]int{404: 404, 500: 502}[status]
		if w.Code != want || w.Header().Get("Cache-Control") != "no-store" || w.Header().Get("X-Storage-Type") != "" || w.Body.Len() != 0 {
			t.Fatalf("upstream %d: %d %v", status, w.Code, w.Header())
		}
	}
}

func TestWebDAVUpstreamErrorBodyNotStreamed(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		w.WriteHeader(http.StatusNotFound)
		io.WriteString(w, "<html>upstream internals</html>")
	}))
	defer upstream.Close()
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, "/a.png", nil)
	proxyWebDAVFile(c, "a.png", "image/png", 0, models.Buckets{Type: "webdav", Config: map[string]any{"webdav_url": upstream.URL}})
	c.Writer.WriteHeaderNow()
	if w.Code != http.StatusNotFound || w.Body.Len() != 0 || w.Header().Get("Cache-Control") != "no-store" || w.Header().Get("Content-Type") != "" {
		t.Fatalf("%d %v %q", w.Code, w.Header(), w.Body.String())
	}
}

func TestProxyServesLocalFileRegisteredInRemoteBucket(t *testing.T) {
	db := mediaDB(t)
	remote := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		t.Errorf("remote storage received %s %s", r.Method, r.URL.Path)
	}))
	defer remote.Close()
	if err := os.MkdirAll("uploads", 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile("uploads/imported.png", []byte("local"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, row := range []any{
		&models.Buckets{Id: 2, Name: "dav", Type: "webdav", Config: map[string]any{"webdav_url": remote.URL}},
		&models.Image{Url: "/uploads/imported.png", FileName: "imported.png", MimeType: "image/png", Storage: "default", BucketId: 2},
	} {
		if err := db.DB.Create(row).Error; err != nil {
			t.Fatal(err)
		}
	}
	if w := serveProxy(t, "/uploads/imported.png", nil); w.Code != http.StatusOK || w.Body.String() != "local" {
		t.Fatalf("got %d %q, want the local file", w.Code, w.Body.String())
	}
}
