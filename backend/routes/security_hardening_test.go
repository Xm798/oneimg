package routes

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"oneimg/backend/config"
	"oneimg/backend/models"
	"oneimg/backend/services"

	"golang.org/x/crypto/bcrypt"
)

func TestPassword72ByteLimitAPI(t *testing.T) {
	cfg := &config.Config{
		SqlitePath:    filepath.Join(t.TempDir(), "oneimg.db"),
		SessionSecret: "test-session-secret",
		ConfigSecret:  "test-config-secret-with-enough-bytes",
	}
	router, system := setupTestRouter(t, cfg)
	db := system.Database.DB
	if err := db.Model(&models.Settings{}).Where("id > 0").Update("start_register", true).Error; err != nil {
		t.Fatal(err)
	}

	adminHash, err := bcrypt.GenerateFromPassword([]byte("admin-pass-123"), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	admin := models.User{Username: "admin-pwd", Password: string(adminHash), Role: models.RoleAdmin}
	if err := db.Create(&admin).Error; err != nil {
		t.Fatal(err)
	}
	adminToken, err := system.Services.Tokens.Create(admin.ID, services.CreateTokenInput{
		AuthVersion: admin.AuthVersion, Name: "users", Scopes: []string{"users:write"},
	})
	if err != nil {
		t.Fatal(err)
	}

	pass72 := strings.Repeat("p", 72)
	pass73 := strings.Repeat("p", 73)
	pass72UTF8 := strings.Repeat("密", 24)
	pass75UTF8 := strings.Repeat("密", 25)

	postJSON := func(path, body, bearer string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}
		router.ServeHTTP(w, req)
		return w
	}

	// Register: 73 bytes -> 422 validation_error (not 500), 72 bytes -> 201.
	w := postJSON("/api/v1/auth/register", `{"username":"reg73","password":"`+pass73+`"}`, "")
	if w.Code != http.StatusUnprocessableEntity || !strings.Contains(w.Body.String(), `"code":"validation_error"`) {
		t.Fatalf("register 73 bytes = %d %s", w.Code, w.Body.String())
	}
	w = postJSON("/api/v1/auth/register", `{"username":"reg75utf8","password":"`+pass75UTF8+`"}`, "")
	if w.Code != http.StatusUnprocessableEntity || !strings.Contains(w.Body.String(), `"code":"validation_error"`) {
		t.Fatalf("register 75 UTF-8 bytes = %d %s", w.Code, w.Body.String())
	}
	w = postJSON("/api/v1/auth/register", `{"username":"reg72","password":"`+pass72+`"}`, "")
	if w.Code != http.StatusCreated {
		t.Fatalf("register 72 bytes = %d %s", w.Code, w.Body.String())
	}

	// Admin create user: 73 bytes -> 422, 72 bytes -> 201.
	w = postJSON("/api/v1/users", `{"username":"usr73","password":"`+pass73+`","role":3}`, adminToken.Plain)
	if w.Code != http.StatusUnprocessableEntity || !strings.Contains(w.Body.String(), `"code":"validation_error"`) {
		t.Fatalf("create user 73 bytes = %d %s", w.Code, w.Body.String())
	}
	w = postJSON("/api/v1/users", `{"username":"usr72","password":"`+pass72+`","role":3}`, adminToken.Plain)
	if w.Code != http.StatusCreated {
		t.Fatalf("create user 72 bytes = %d %s", w.Code, w.Body.String())
	}

	// Account update (/api/v1/me): login as reg72, try 73 bytes -> 422, then 72 UTF-8 bytes -> 200.
	loginResp := postJSON("/api/v1/auth/login", `{"username":"reg72","password":"`+pass72+`"}`, "")
	if loginResp.Code != http.StatusOK {
		t.Fatalf("login reg72 = %d %s", loginResp.Code, loginResp.Body.String())
	}
	cookies := loginResp.Result().Cookies()
	patchMe := func(body string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPatch, "/api/v1/me", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		for _, cookie := range cookies {
			req.AddCookie(cookie)
			if cookie.Name == "oneimg-csrf" {
				req.Header.Set("X-OneImg-CSRF", cookie.Value)
			}
		}
		router.ServeHTTP(rec, req)
		return rec
	}

	w = patchMe(`{"current_password":"` + pass72 + `","password":"` + pass73 + `"}`)
	if w.Code != http.StatusUnprocessableEntity || !strings.Contains(w.Body.String(), `"code":"validation_error"`) {
		t.Fatalf("updateMe 73 bytes = %d %s", w.Code, w.Body.String())
	}
	w = patchMe(`{"current_password":"` + pass72 + `","password":"` + pass72UTF8 + `"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("updateMe 72 UTF-8 bytes = %d %s", w.Code, w.Body.String())
	}
}

func TestEmptyConfigSecretRejectsTokenCreationAndBearerAuthAPI(t *testing.T) {
	cfg := &config.Config{
		SqlitePath:    filepath.Join(t.TempDir(), "oneimg.db"),
		SessionSecret: "test-session-secret",
		ConfigSecret:  "",
	}
	router, system := setupTestRouter(t, cfg)
	hash, err := bcrypt.GenerateFromPassword([]byte("admin-pass-123"), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	admin := models.User{Username: "nosecret-admin", Password: string(hash), Role: models.RoleAdmin}
	if err := system.Database.DB.Create(&admin).Error; err != nil {
		t.Fatal(err)
	}

	loginW := httptest.NewRecorder()
	loginReq := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", strings.NewReader(`{"username":"nosecret-admin","password":"admin-pass-123"}`))
	loginReq.Header.Set("Content-Type", "application/json")
	router.ServeHTTP(loginW, loginReq)
	if loginW.Code != http.StatusOK {
		t.Fatalf("login = %d %s", loginW.Code, loginW.Body.String())
	}

	createW := httptest.NewRecorder()
	createReq := httptest.NewRequest(http.MethodPost, "/api/v1/me/tokens", strings.NewReader(`{"name":"test","scopes":["images:read"]}`))
	createReq.Header.Set("Content-Type", "application/json")
	for _, cookie := range loginW.Result().Cookies() {
		createReq.AddCookie(cookie)
		if cookie.Name == "oneimg-csrf" {
			createReq.Header.Set("X-OneImg-CSRF", cookie.Value)
		}
	}
	router.ServeHTTP(createW, createReq)
	if createW.Code != http.StatusServiceUnavailable || !strings.Contains(createW.Body.String(), `"code":"config_secret_required"`) {
		t.Fatalf("create token with empty CONFIG_SECRET = %d %s", createW.Code, createW.Body.String())
	}

	bearerW := httptest.NewRecorder()
	bearerReq := httptest.NewRequest(http.MethodGet, "/api/v1/me", nil)
	bearerReq.Header.Set("Authorization", "Bearer oneimg_pat_123456789012_"+strings.Repeat("a", 43))
	router.ServeHTTP(bearerW, bearerReq)
	if bearerW.Code != http.StatusUnauthorized {
		t.Fatalf("bearer auth with empty CONFIG_SECRET = %d %s", bearerW.Code, bearerW.Body.String())
	}
}
