package routes

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"oneimg/backend/config"
	"oneimg/backend/models"
)

func TestSPAAndAPISecurityHeaders(t *testing.T) {
	router, _ := setupTestRouter(t, &config.Config{SqlitePath: filepath.Join(t.TempDir(), "oneimg.db"), SessionSecret: "test", ConfigSecret: "test"})
	for _, tt := range []struct {
		path   string
		status int
	}{
		{"/", 200}, {"/dashboard/images", 200}, {"/api/v1/me", 401}, {"/api/v1/no-such-route", 404}, {"/api/openapi.yaml", 200},
	} {
		w := httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, tt.path, nil))
		h := w.Header()
		if w.Code != tt.status || h.Get("X-Frame-Options") != "DENY" || h.Get("Content-Security-Policy") != "frame-ancestors 'none'" || h.Get("X-Content-Type-Options") != "nosniff" || h.Get("Referrer-Policy") != "strict-origin-when-cross-origin" {
			t.Fatalf("%s: %d %v", tt.path, w.Code, h)
		}
	}
}

func TestAssetsNosniffOnly(t *testing.T) {
	router, _ := setupTestRouter(t, &config.Config{SqlitePath: filepath.Join(t.TempDir(), "oneimg.db"), SessionSecret: "test", ConfigSecret: "test"})
	w := httptest.NewRecorder()
	router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/assets/app.js", nil))
	if w.Code != 200 || w.Header().Get("X-Content-Type-Options") != "nosniff" || w.Header().Get("X-Frame-Options") != "" {
		t.Fatal(w.Code, w.Header())
	}
}

func TestMediaHasNoFrameHeaders(t *testing.T) {
	router, system := setupTestRouter(t, &config.Config{SqlitePath: filepath.Join(t.TempDir(), "oneimg.db"), SessionSecret: "test", ConfigSecret: "test"})
	t.Chdir(t.TempDir())
	db := system.Database.DB
	if err := db.Create(&models.Buckets{Id: 1, Name: "local", Type: "default"}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&models.Image{Url: "/uploads/a.png", FileName: "a.png", MimeType: "image/png", Storage: "default", BucketId: 1}).Error; err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll("uploads", 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile("uploads/a.png", []byte("png"), 0o600); err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/uploads/a.png", nil))
	h := w.Header()
	if w.Code != 200 || h.Get("X-Frame-Options") != "" || h.Get("Content-Security-Policy") != "" || h.Get("X-Content-Type-Options") != "nosniff" {
		t.Fatal(w.Code, h)
	}
}
