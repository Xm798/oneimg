package routes

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"oneimg/backend/config"
	"oneimg/backend/models"
	"oneimg/backend/services"
	"oneimg/backend/utils/passkeys"

	"golang.org/x/crypto/bcrypt"
)

func TestGlobalSecurityHeadersAndMediaPreservation(t *testing.T) {
	t.Chdir(t.TempDir())
	if err := os.MkdirAll("uploads", 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join("uploads", "sample.png"), []byte("pngdata"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join("uploads", "legacy.svg"), []byte(`<svg xmlns="http://www.w3.org/2000/svg"></svg>`), 0600); err != nil {
		t.Fatal(err)
	}

	stateDir := t.TempDir()
	cfg := &config.Config{
		SqlitePath:    filepath.Join(stateDir, "oneimg.db"),
		SessionSecret: "test-session-secret",
		ConfigSecret:  "test-config-secret-with-enough-bytes",
	}
	router, system := setupTestRouter(t, cfg)
	db := system.Database.DB

	bucket := models.Buckets{Id: 1, Name: "local", Type: "default", Config: map[string]any{}}
	if err := db.Create(&bucket).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&[]models.Image{
		{FileName: "sample.png", Url: "/uploads/sample.png", MimeType: "image/png", BucketId: bucket.Id, Storage: "default"},
		{FileName: "legacy.svg", Url: "/uploads/legacy.svg", MimeType: "image/svg+xml", BucketId: bucket.Id, Storage: "default"},
	}).Error; err != nil {
		t.Fatal(err)
	}

	// 1. API responses carry nosniff, DENY, Referrer-Policy, and frame-ancestors 'none'.
	for _, path := range []string{"/api/v1/public/config", "/api/nonexistent"} {
		w := httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
		if w.Header().Get("X-Content-Type-Options") != "nosniff" ||
			w.Header().Get("X-Frame-Options") != "DENY" ||
			w.Header().Get("Referrer-Policy") != "strict-origin-when-cross-origin" ||
			w.Header().Get("Content-Security-Policy") != "frame-ancestors 'none'" {
			t.Fatalf("%s unexpected headers: %v", path, w.Header())
		}
	}

	// 2. SPA HTML fallback carries frame-ancestors 'none' without blocking inline scripts.
	for _, path := range []string{"/", "/gallery"} {
		w := httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
		if w.Code != http.StatusOK {
			t.Fatalf("%s status = %d", path, w.Code)
		}
		if w.Header().Get("X-Content-Type-Options") != "nosniff" ||
			w.Header().Get("X-Frame-Options") != "DENY" ||
			w.Header().Get("Referrer-Policy") != "strict-origin-when-cross-origin" ||
			w.Header().Get("Content-Security-Policy") != "frame-ancestors 'none'" {
			t.Fatalf("SPA %s unexpected headers: %v", path, w.Header())
		}
	}

	// 3. Avatar endpoint keeps its stricter sandbox CSP without being clobbered.
	avatarFile := "0123456789abcdef0123456789abcdef.webp"
	avatarUser := models.User{Username: "avatar-owner", Password: "unused", Role: models.RoleUser, Avatar: &avatarFile}
	if err := db.Create(&avatarUser).Error; err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(stateDir, "avatars"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stateDir, "avatars", avatarFile), []byte("RIFF\x00\x00\x00\x00WEBP"), 0600); err != nil {
		t.Fatal(err)
	}
	tok, err := system.Services.Tokens.Create(avatarUser.ID, services.CreateTokenInput{AuthVersion: avatarUser.AuthVersion, Name: "av", Scopes: []string{"images:read"}})
	if err != nil {
		t.Fatal(err)
	}
	avRec := httptest.NewRecorder()
	avReq := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/api/v1/users/%d/avatar", avatarUser.ID), nil)
	avReq.Header.Set("Authorization", "Bearer "+tok.Plain)
	router.ServeHTTP(avRec, avReq)
	if avRec.Code != http.StatusOK {
		t.Fatalf("avatar status = %d, body = %s", avRec.Code, avRec.Body.String())
	}
	if avRec.Header().Get("Content-Security-Policy") != "sandbox; default-src 'none'" ||
		avRec.Header().Get("X-Content-Type-Options") != "nosniff" ||
		avRec.Header().Get("X-Frame-Options") != "DENY" {
		t.Fatalf("avatar headers = %v", avRec.Header())
	}

	// 4. Public non-SVG media has nosniff and does not set X-Frame-Options/frame-ancestors.
	mediaRec := httptest.NewRecorder()
	router.ServeHTTP(mediaRec, httptest.NewRequest(http.MethodGet, "/uploads/sample.png", nil))
	if mediaRec.Code != http.StatusOK {
		t.Fatalf("media status = %d, body = %s", mediaRec.Code, mediaRec.Body.String())
	}
	if mediaRec.Header().Get("X-Content-Type-Options") != "nosniff" ||
		mediaRec.Header().Get("Cache-Control") != "public, max-age=31536000" {
		t.Fatalf("media headers = %v", mediaRec.Header())
	}
	if mediaRec.Header().Get("X-Frame-Options") != "" || mediaRec.Header().Get("Content-Security-Policy") != "" {
		t.Fatalf("media should not carry framing restrictions: %v", mediaRec.Header())
	}

	// 5. Legacy SVG keeps its strict sandbox CSP and no-cache headers intact.
	svgRec := httptest.NewRecorder()
	router.ServeHTTP(svgRec, httptest.NewRequest(http.MethodGet, "/uploads/legacy.svg", nil))
	if svgRec.Code != http.StatusOK {
		t.Fatalf("svg status = %d, body = %s", svgRec.Code, svgRec.Body.String())
	}
	if !strings.HasPrefix(svgRec.Header().Get("Content-Security-Policy"), "sandbox; default-src 'none'") ||
		svgRec.Header().Get("X-Content-Type-Options") != "nosniff" ||
		svgRec.Header().Get("Cache-Control") != "no-cache, max-age=0, must-revalidate" {
		t.Fatalf("svg headers = %v", svgRec.Header())
	}
}

func TestSessionRegenerationOnLogin(t *testing.T) {
	cfg := &config.Config{
		AppURL:        "http://localhost:8080",
		SqlitePath:    filepath.Join(t.TempDir(), "oneimg.db"),
		SessionSecret: "test-session-secret",
		ConfigSecret:  "test-config-secret-with-enough-bytes",
		PasskeyRPName: "OneImg",
	}
	config.App = cfg
	if err := passkeys.Init(cfg); err != nil {
		t.Fatal(err)
	}
	router, system := setupTestRouter(t, cfg)
	hash, err := bcrypt.GenerateFromPassword([]byte("correct-password"), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	user := models.User{Username: "rotator", Password: string(hash), Role: models.RoleAdmin, Permission: models.Permission{Codes: models.AllPermissionCodes(), Buckets: []int{}}}
	if err := system.Database.DB.Create(&user).Error; err != nil {
		t.Fatal(err)
	}

	findSessionCookie := func(cookies []*http.Cookie) *http.Cookie {
		var matches []*http.Cookie
		for _, ck := range cookies {
			if ck.Name == "oneimg-session" {
				matches = append(matches, ck)
			}
		}
		if len(matches) != 1 {
			t.Fatalf("expected 1 oneimg-session cookie, got %d: %v", len(matches), matches)
		}
		return matches[0]
	}

	// Obtain an anonymous pre-login session cookie via Passkey login options.
	preRec := httptest.NewRecorder()
	router.ServeHTTP(preRec, httptest.NewRequest(http.MethodPost, "/api/v1/auth/passkeys/login/options", nil))
	if preRec.Code != http.StatusOK {
		t.Fatalf("pre-login status = %d, body = %s", preRec.Code, preRec.Body.String())
	}
	preCookie := findSessionCookie(preRec.Result().Cookies())

	// Log in while presenting the pre-login cookie.
	loginReq := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", strings.NewReader(`{"username":"rotator","password":"correct-password"}`))
	loginReq.Header.Set("Content-Type", "application/json")
	loginReq.Header.Set("Origin", cfg.AppURL)
	loginReq.AddCookie(preCookie)
	loginRec := httptest.NewRecorder()
	router.ServeHTTP(loginRec, loginReq)
	if loginRec.Code != http.StatusOK {
		t.Fatalf("login status = %d, body = %s", loginRec.Code, loginRec.Body.String())
	}
	firstAuthCookie := findSessionCookie(loginRec.Result().Cookies())
	if firstAuthCookie.Value == preCookie.Value {
		t.Fatal("session cookie did not change after login with anonymous pre-login cookie")
	}

	// Pre-login cookie must NOT be authenticated.
	mePre := httptest.NewRecorder()
	mePreReq := httptest.NewRequest(http.MethodGet, "/api/v1/me", nil)
	mePreReq.AddCookie(preCookie)
	router.ServeHTTP(mePre, mePreReq)
	if mePre.Code != http.StatusUnauthorized {
		t.Fatalf("pre-login cookie authenticated: status = %d", mePre.Code)
	}

	// New cookie MUST authenticate.
	meFirst := httptest.NewRecorder()
	meFirstReq := httptest.NewRequest(http.MethodGet, "/api/v1/me", nil)
	meFirstReq.AddCookie(firstAuthCookie)
	router.ServeHTTP(meFirst, meFirstReq)
	if meFirst.Code != http.StatusOK {
		t.Fatalf("new session cookie rejected: status = %d, body = %s", meFirst.Code, meFirst.Body.String())
	}

	// Re-authenticating while holding an existing authenticated cookie must rotate and invalidate the old cookie.
	reloginReq := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", strings.NewReader(`{"username":"rotator","password":"correct-password"}`))
	reloginReq.Header.Set("Content-Type", "application/json")
	reloginReq.Header.Set("Origin", cfg.AppURL)
	reloginReq.AddCookie(firstAuthCookie)
	reloginRec := httptest.NewRecorder()
	router.ServeHTTP(reloginRec, reloginReq)
	if reloginRec.Code != http.StatusOK {
		t.Fatalf("relogin status = %d, body = %s", reloginRec.Code, reloginRec.Body.String())
	}
	secondAuthCookie := findSessionCookie(reloginRec.Result().Cookies())
	if secondAuthCookie.Value == firstAuthCookie.Value {
		t.Fatal("session cookie did not rotate on re-login")
	}

	meOld := httptest.NewRecorder()
	meOldReq := httptest.NewRequest(http.MethodGet, "/api/v1/me", nil)
	meOldReq.AddCookie(firstAuthCookie)
	router.ServeHTTP(meOld, meOldReq)
	if meOld.Code != http.StatusUnauthorized {
		t.Fatalf("prior authenticated cookie remained valid after re-login: status = %d", meOld.Code)
	}

	meSecond := httptest.NewRecorder()
	meSecondReq := httptest.NewRequest(http.MethodGet, "/api/v1/me", nil)
	meSecondReq.AddCookie(secondAuthCookie)
	router.ServeHTTP(meSecond, meSecondReq)
	if meSecond.Code != http.StatusOK {
		t.Fatalf("rotated cookie failed: status = %d", meSecond.Code)
	}
}

func TestPasskeyPasswordCheckRateLimit(t *testing.T) {
	cfg := &config.Config{
		AppURL:        "http://localhost:8080",
		SqlitePath:    filepath.Join(t.TempDir(), "oneimg.db"),
		SessionSecret: "test-session-secret",
		ConfigSecret:  "test-config-secret-with-enough-bytes",
		PasskeyRPName: "OneImg",
	}
	config.App = cfg
	if err := passkeys.Init(cfg); err != nil {
		t.Fatal(err)
	}
	router, system := setupTestRouter(t, cfg)
	hash, err := bcrypt.GenerateFromPassword([]byte("correct-password"), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	user := models.User{Username: "pk-limit", Password: string(hash), Role: models.RoleUser, Permission: models.Permission{Codes: []string{}, Buckets: []int{}}}
	if err := system.Database.DB.Create(&user).Error; err != nil {
		t.Fatal(err)
	}

	loginRec := httptest.NewRecorder()
	loginReq := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", strings.NewReader(`{"username":"pk-limit","password":"correct-password"}`))
	loginReq.Header.Set("Content-Type", "application/json")
	loginReq.Header.Set("Origin", cfg.AppURL)
	router.ServeHTTP(loginRec, loginReq)
	if loginRec.Code != http.StatusOK {
		t.Fatalf("login status = %d, body = %s", loginRec.Code, loginRec.Body.String())
	}
	cookies := loginRec.Result().Cookies()
	csrf := ""
	for _, ck := range cookies {
		if ck.Name == "oneimg-csrf" {
			csrf = ck.Value
		}
	}

	post := func(path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Origin", cfg.AppURL)
		req.Header.Set("X-OneImg-CSRF", csrf)
		for _, ck := range cookies {
			req.AddCookie(ck)
		}
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec
	}

	// 3 attempts on registration options + 2 attempts on revoke = 5 allowed attempts.
	for i := 1; i <= 3; i++ {
		rec := post("/api/v1/me/passkeys/registration/options", `{"name":"macbook","current_password":"wrong"}`)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("reg attempt %d status = %d, want 401 (body=%s)", i, rec.Code, rec.Body.String())
		}
	}
	for i := 4; i <= 5; i++ {
		rec := post("/api/v1/me/passkeys/1/revoke", `{"current_password":"wrong"}`)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("revoke attempt %d status = %d, want 401 (body=%s)", i, rec.Code, rec.Body.String())
		}
	}
	// 6th attempt on either endpoint must be rate limited (429).
	for _, tc := range []struct{ path, body string }{
		{"/api/v1/me/passkeys/registration/options", `{"name":"macbook","current_password":"wrong"}`},
		{"/api/v1/me/passkeys/1/revoke", `{"current_password":"wrong"}`},
	} {
		rec := post(tc.path, tc.body)
		if rec.Code != http.StatusTooManyRequests || rec.Header().Get("Retry-After") == "" {
			t.Fatalf("%s expected 429 with Retry-After, got status=%d retry=%q body=%s", tc.path, rec.Code, rec.Header().Get("Retry-After"), rec.Body.String())
		}
	}
}

func TestLoginRateLimitIPv6Prefix56(t *testing.T) {
	cfg := &config.Config{
		SqlitePath:    filepath.Join(t.TempDir(), "oneimg.db"),
		SessionSecret: "test-session-secret",
		ConfigSecret:  "test-config-secret-with-enough-bytes",
	}
	router, _ := setupTestRouter(t, cfg)

	attemptFrom := func(remoteAddr, username string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		body := fmt.Sprintf(`{"username":%q,"password":"wrong"}`, username)
		req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.RemoteAddr = remoteAddr
		router.ServeHTTP(rec, req)
		return rec
	}

	for i := 0; i < 10; i++ {
		rec := attemptFrom(fmt.Sprintf("[2001:db8:abcd:12%02x::1]:54321", i), fmt.Sprintf("nobody-%d", i+1))
		if rec.Code == http.StatusTooManyRequests {
			t.Fatalf("attempt %d within /56 limited early", i+1)
		}
	}
	// 11th request from a brand-new address inside the same /56 must hit 429.
	limited := attemptFrom("[2001:db8:abcd:12ff:dead::99]:54321", "nobody-11")
	if limited.Code != http.StatusTooManyRequests || limited.Header().Get("Retry-After") == "" {
		t.Fatalf("same /56 11th attempt status = %d, retry-after = %q", limited.Code, limited.Header().Get("Retry-After"))
	}
	// Request from a different /56 must still be allowed.
	otherPrefix := attemptFrom("[2001:db8:abcd:1300::1]:54321", "nobody-12")
	if otherPrefix.Code == http.StatusTooManyRequests {
		t.Fatalf("different /56 prefix was incorrectly rate limited")
	}
}
