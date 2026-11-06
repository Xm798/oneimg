package routes

import (
	"crypto/sha256"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"oneimg/backend/config"
)

func getAPIDocs(t *testing.T) *httptest.ResponseRecorder {
	t.Helper()
	router, _ := setupTestRouter(t, &config.Config{SqlitePath: filepath.Join(t.TempDir(), "oneimg.db"), SessionSecret: "test", ConfigSecret: "test"})
	w := httptest.NewRecorder()
	router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/docs", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("status %d", w.Code)
	}
	return w
}

func TestAPIDocsPinnedWithIntegrity(t *testing.T) {
	body := getAPIDocs(t).Body.String()
	for _, banned := range []string{"@5/", "unpkg.com", "persistAuthorization"} {
		if strings.Contains(body, banned) {
			t.Fatalf("docs page contains %q", banned)
		}
	}
	if !strings.Contains(body, "validatorUrl:null") {
		t.Fatal("validator not disabled")
	}
	external := regexp.MustCompile(`<(script|link)[^>]*(src|href)="https://[^"]+"[^>]*>`).FindAllString(body, -1)
	if len(external) != 2 {
		t.Fatalf("external resources: %q", external)
	}
	pinned := regexp.MustCompile(`@\d+\.\d+\.\d+/`)
	for _, tag := range external {
		if !pinned.MatchString(tag) || !strings.Contains(tag, `integrity="sha384-`) || !strings.Contains(tag, `crossorigin="anonymous"`) {
			t.Fatalf("unpinned resource: %s", tag)
		}
	}
}

func TestAPIDocsCSPHashMatchesInlineScript(t *testing.T) {
	w := getAPIDocs(t)
	inline := regexp.MustCompile(`<script>(.*?)</script>`).FindStringSubmatch(w.Body.String())
	if inline == nil {
		t.Fatal("no inline script")
	}
	sum := sha256.Sum256([]byte(inline[1]))
	csp := w.Header().Get("Content-Security-Policy")
	for _, want := range []string{"'sha256-" + base64.StdEncoding.EncodeToString(sum[:]) + "'", "default-src 'none'", "frame-ancestors 'none'", "base-uri 'none'", "connect-src 'self'"} {
		if !strings.Contains(csp, want) {
			t.Fatalf("CSP lacks %s: %s", want, csp)
		}
	}
	if strings.Contains(csp, "unsafe-eval") || strings.Contains(csp, "unsafe-inline") || strings.Contains(csp, "script-src 'self'") {
		t.Fatalf("CSP too broad: %s", csp)
	}
	h := w.Header()
	if h.Get("Cache-Control") != "no-store" || h.Get("X-Content-Type-Options") != "nosniff" || h.Get("Referrer-Policy") != "no-referrer" {
		t.Fatal(h)
	}
}
