package routes

import (
	"bytes"
	"context"
	"encoding/json"
	"io/fs"
	"log"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/fstest"

	"oneimg/backend/app"
	"oneimg/backend/config"
	"oneimg/backend/database"
	"oneimg/backend/models"
	"oneimg/backend/services"
	"oneimg/internal/testdb"
)

func TestHTTPRequestContextCancellationAnd500Logging(t *testing.T) {
	cfg := &config.Config{
		SqlitePath:    filepath.Join(t.TempDir(), "oneimg.db"),
		SessionSecret: "test-session-secret",
		ConfigSecret:  "test-config-secret-with-enough-bytes",
	}
	router, system := setupTestRouter(t, cfg)

	user := models.User{Username: "runtime-admin", Role: models.RoleAdmin}
	if err := system.Database.DB.Create(&user).Error; err != nil {
		t.Fatal(err)
	}
	token, err := system.Services.Tokens.Create(user.ID, services.CreateTokenInput{
		AuthVersion: user.AuthVersion,
		Name:        "runtime-pat",
		Scopes:      []string{"images:read"},
	})
	if err != nil {
		t.Fatal(err)
	}

	t.Run("canceled request", func(t *testing.T) {
		canceledCtx, cancel := context.WithCancel(context.Background())
		cancel()
		req := httptest.NewRequest(http.MethodGet, "/api/v1/images", nil).WithContext(canceledCtx)
		req.Header.Set("Authorization", "Bearer "+token.Plain)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code == http.StatusOK {
			t.Fatalf("GET /api/v1/images with canceled context succeeded with 200: %s", rec.Body.String())
		}
	})

	t.Run("database failure is logged without the token", func(t *testing.T) {
		var logBuf bytes.Buffer
		origOut := log.Writer()
		origFlags := log.Flags()
		log.SetOutput(&logBuf)
		log.SetFlags(0)
		t.Cleanup(func() {
			log.SetOutput(origOut)
			log.SetFlags(origFlags)
		})

		if err := system.Database.DB.Migrator().DropTable(&models.Image{}); err != nil {
			t.Fatal(err)
		}
		req500 := httptest.NewRequest(http.MethodGet, "/api/v1/images", nil)
		req500.Header.Set("Authorization", "Bearer "+token.Plain)
		req500.Header.Set("X-Request-ID", "req-500-test")
		rec500 := httptest.NewRecorder()
		router.ServeHTTP(rec500, req500)

		if rec500.Code != http.StatusInternalServerError {
			t.Fatalf("GET /api/v1/images on dropped table status = %d, want 500, body = %s", rec500.Code, rec500.Body.String())
		}
		logged := logBuf.String()
		if !strings.Contains(logged, "req-500-test") || !strings.Contains(logged, "image_list_failed") {
			t.Fatalf("500 log = %q, want req-500-test and image_list_failed", logged)
		}
		if strings.Contains(logged, token.Plain) {
			t.Fatalf("500 log leaked PAT: %q", logged)
		}
	})
}

func TestHealthzEndpoint(t *testing.T) {
	cfg := &config.Config{
		SqlitePath:    filepath.Join(t.TempDir(), "oneimg.db"),
		SessionSecret: "test-session-secret",
		ConfigSecret:  "test-config-secret-with-enough-bytes",
	}
	router, system := setupTestRouter(t, cfg)

	for _, method := range []string{http.MethodGet, http.MethodHead} {
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, httptest.NewRequest(method, "/healthz", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("%s /healthz status = %d, want 200, body = %s", method, rec.Code, rec.Body.String())
		}
		if rec.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("%s /healthz Cache-Control = %q, want no-store", method, rec.Header().Get("Cache-Control"))
		}
		if method == http.MethodGet {
			var payload map[string]string
			if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
				t.Fatalf("GET /healthz invalid json: %v", err)
			}
			if payload["status"] != "ok" {
				t.Fatalf("GET /healthz payload = %v, want status=ok", payload)
			}
		}
	}

	if err := system.Database.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}

	for _, method := range []string{http.MethodGet, http.MethodHead} {
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, httptest.NewRequest(method, "/healthz", nil))
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("%s /healthz after DB close status = %d, want 503, body = %s", method, rec.Code, rec.Body.String())
		}
		if rec.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("%s /healthz after DB close Cache-Control = %q, want no-store", method, rec.Header().Get("Cache-Control"))
		}
		if method == http.MethodGet {
			var payload map[string]string
			if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
				t.Fatalf("GET /healthz unavailable invalid json: %v", err)
			}
			if payload["status"] != "unavailable" {
				t.Fatalf("GET /healthz unavailable payload = %v, want status=unavailable", payload)
			}
		}
	}
}

func TestAssetsDirectoryListingDisabled(t *testing.T) {
	cfg := &config.Config{
		SqlitePath:    filepath.Join(t.TempDir(), "oneimg.db"),
		SessionSecret: "test-session-secret",
		ConfigSecret:  "test-config-secret-with-enough-bytes",
	}
	router, _ := setupTestRouter(t, cfg)

	dirRec := httptest.NewRecorder()
	router.ServeHTTP(dirRec, httptest.NewRequest(http.MethodGet, "/assets/", nil))
	if dirRec.Code != http.StatusNotFound {
		t.Fatalf("GET /assets/ status = %d, want 404, body = %s", dirRec.Code, dirRec.Body.String())
	}
	if strings.Contains(dirRec.Body.String(), "app.js") {
		t.Fatalf("GET /assets/ leaked directory listing: %s", dirRec.Body.String())
	}

	fileRec := httptest.NewRecorder()
	router.ServeHTTP(fileRec, httptest.NewRequest(http.MethodGet, "/assets/app.js", nil))
	if fileRec.Code != http.StatusOK || fileRec.Body.String() != "void 0" {
		t.Fatalf("GET /assets/app.js = %d %q, want 200 %q", fileRec.Code, fileRec.Body.String(), "void 0")
	}
	if got := fileRec.Header().Get("Cache-Control"); got != "public, max-age=31536000, immutable" {
		t.Fatalf("GET /assets/app.js Cache-Control = %q", got)
	}
	for _, path := range []string{"/assets/", "/assets/old-12345678.js"} {
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusNotFound || rec.Header().Get("Cache-Control") != "" {
			t.Fatalf("GET %s = %d with Cache-Control %q, want an uncached 404", path, rec.Code, rec.Header().Get("Cache-Control"))
		}
	}
}

func TestFaviconFromEmbeddedDistFS(t *testing.T) {
	setupWithFS := func(t *testing.T, frontend fs.FS) http.Handler {
		t.Helper()
		cfg := &config.Config{
			AppURL:        "http://localhost:8080",
			SqlitePath:    filepath.Join(t.TempDir(), "oneimg.db"),
			SessionSecret: "test-session-secret",
			ConfigSecret:  "test-config-secret-with-enough-bytes",
		}
		config.App = cfg
		db := testdb.New(t)
		database.SetDB(db)
		if err := db.DB.Create(&models.Settings{}).Error; err != nil {
			t.Fatal(err)
		}
		system := &app.System{Config: cfg, Database: db, Services: services.New(db, cfg)}
		return SetupRoutes(frontend, system)
	}

	t.Run("present in distFS", func(t *testing.T) {
		iconBytes := []byte{0x00, 0x00, 0x01, 0x00, 0x01, 0x00}
		frontend := fstest.MapFS{
			"frontend/dist/index.html":    &fstest.MapFile{Data: []byte("<!doctype html>")},
			"frontend/dist/assets/app.js": &fstest.MapFile{Data: []byte("void 0")},
			"frontend/dist/favicon.ico":   &fstest.MapFile{Data: iconBytes},
			"api/openapi.yaml":            &fstest.MapFile{Data: []byte("openapi: 3.1.0")},
		}
		router := setupWithFS(t, frontend)

		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/favicon.ico", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("GET /favicon.ico status = %d, want 200", rec.Code)
		}
		if rec.Header().Get("Content-Type") != "image/x-icon" {
			t.Fatalf("Content-Type = %q, want image/x-icon", rec.Header().Get("Content-Type"))
		}
		if !bytes.Equal(rec.Body.Bytes(), iconBytes) {
			t.Fatalf("favicon body = %x, want %x", rec.Body.Bytes(), iconBytes)
		}

		head := httptest.NewRecorder()
		router.ServeHTTP(head, httptest.NewRequest(http.MethodHead, "/favicon.ico", nil))
		if head.Code != http.StatusOK || head.Header().Get("Content-Type") != "image/x-icon" || head.Header().Get("Content-Length") != "6" || head.Body.Len() != 0 {
			t.Fatalf("HEAD /favicon.ico = %d %v, %d body bytes", head.Code, head.Header(), head.Body.Len())
		}
	})

	t.Run("absent from distFS returns 204", func(t *testing.T) {
		router := setupWithFS(t, testFrontend)

		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/favicon.ico", nil))
		if rec.Code != http.StatusNoContent {
			t.Fatalf("GET /favicon.ico when absent status = %d, want 204, body = %s", rec.Code, rec.Body.String())
		}
		if rec.Body.Len() != 0 {
			t.Fatalf("GET /favicon.ico when absent body = %q, want empty", rec.Body.String())
		}
	})
}

type countingOpenAPIFS struct {
	fs.FS
	openAPIReads atomic.Int32
}

func (c *countingOpenAPIFS) Open(name string) (fs.File, error) {
	if name == "api/openapi.yaml" {
		c.openAPIReads.Add(1)
	}
	return c.FS.Open(name)
}

func TestOpenAPIJSONCachedAcrossCalls(t *testing.T) {
	cfg := &config.Config{
		AppURL:        "http://localhost:8080",
		SqlitePath:    filepath.Join(t.TempDir(), "oneimg.db"),
		SessionSecret: "test-session-secret",
		ConfigSecret:  "test-config-secret-with-enough-bytes",
	}
	config.App = cfg
	db := testdb.New(t)
	database.SetDB(db)
	if err := db.DB.Create(&models.Settings{}).Error; err != nil {
		t.Fatal(err)
	}
	system := &app.System{Config: cfg, Database: db, Services: services.New(db, cfg)}
	countedFS := &countingOpenAPIFS{FS: testFrontend}
	router := SetupRoutes(countedFS, system)

	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/openapi.json", nil))
			if rec.Code != http.StatusOK {
				t.Errorf("GET /api/openapi.json status = %d", rec.Code)
				return
			}
			var doc map[string]any
			if err := json.Unmarshal(rec.Body.Bytes(), &doc); err != nil {
				t.Errorf("invalid json: %v", err)
				return
			}
			if doc["openapi"] != "3.1.0" {
				t.Errorf("openapi = %#v, want 3.1.0", doc["openapi"])
			}
		}()
	}
	wg.Wait()

	if reads := countedFS.openAPIReads.Load(); reads != 1 {
		t.Fatalf("api/openapi.yaml read %d times for /api/openapi.json, want 1", reads)
	}
}

func TestAPIPrefixDoesNotMatchNonAPIPaths(t *testing.T) {
	cfg := &config.Config{
		SqlitePath:    filepath.Join(t.TempDir(), "oneimg.db"),
		SessionSecret: "test-session-secret",
		ConfigSecret:  "test-config-secret-with-enough-bytes",
	}
	router, _ := setupTestRouter(t, cfg)

	nonAPI := httptest.NewRecorder()
	router.ServeHTTP(nonAPI, httptest.NewRequest(http.MethodGet, "/api-not-an-endpoint", nil))
	if nonAPI.Code != http.StatusOK {
		t.Fatalf("GET /api-not-an-endpoint status = %d, want 200 SPA fallback, body = %s", nonAPI.Code, nonAPI.Body.String())
	}
	if strings.Contains(nonAPI.Header().Get("Content-Type"), "application/problem+json") {
		t.Fatalf("GET /api-not-an-endpoint unexpectedly returned problem+json: %s", nonAPI.Body.String())
	}

	for _, apiPath := range []string{"/api", "/api/nonexistent"} {
		apiRec := httptest.NewRecorder()
		router.ServeHTTP(apiRec, httptest.NewRequest(http.MethodGet, apiPath, nil))
		if apiRec.Code != http.StatusNotFound {
			t.Fatalf("GET %s status = %d, want 404", apiPath, apiRec.Code)
		}
		if !strings.Contains(apiRec.Header().Get("Content-Type"), "application/problem+json") {
			t.Fatalf("GET %s Content-Type = %q, want problem+json", apiPath, apiRec.Header().Get("Content-Type"))
		}
	}
}
