package routes

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"oneimg/backend/app"
	"oneimg/backend/config"
	"oneimg/backend/models"
	"oneimg/backend/utils/passkeys"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/securecookie"
	"golang.org/x/crypto/bcrypt"
)

const testSessionSecret = "test-session-secret"

func passkeyRouter(t *testing.T) (*gin.Engine, *app.System) {
	t.Helper()
	cfg := &config.Config{AppURL: "http://localhost:8080", SqlitePath: filepath.Join(t.TempDir(), "oneimg.db"), SessionSecret: testSessionSecret, ConfigSecret: "test-config-secret-with-enough-bytes", PasskeyRPName: "OneImg"}
	config.App = cfg
	if err := passkeys.Init(cfg); err != nil {
		t.Fatal(err)
	}
	router, system := setupTestRouter(t, cfg)
	hash, _ := bcrypt.GenerateFromPassword([]byte("correct-password"), bcrypt.MinCost)
	if err := system.Database.DB.Create(&models.User{Username: "tester", Password: string(hash), Role: models.RoleAdmin}).Error; err != nil {
		t.Fatal(err)
	}
	return router, system
}

func sessionCookies(w *httptest.ResponseRecorder) []*http.Cookie {
	var found []*http.Cookie
	for _, c := range w.Result().Cookies() {
		if c.Name == "oneimg-session" {
			found = append(found, c)
		}
	}
	return found
}

func sessionID(t *testing.T, c *http.Cookie) string {
	t.Helper()
	var id string
	if err := securecookie.DecodeMulti("oneimg-session", c.Value, &id, securecookie.CodecsFromPairs([]byte(testSessionSecret))...); err != nil {
		t.Fatal(err)
	}
	return id
}

func send(router *gin.Engine, method, path, body string, cookies ...*http.Cookie) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	for _, c := range cookies {
		req.AddCookie(c)
		if c.Name == "oneimg-csrf" {
			req.Header.Set("X-OneImg-CSRF", c.Value)
		}
	}
	router.ServeHTTP(w, req)
	return w
}

func TestLoginRegeneratesSessionID(t *testing.T) {
	router, _ := passkeyRouter(t)
	options := send(router, http.MethodPost, "/api/v1/auth/passkeys/login/options", "")
	ceremony := sessionCookies(options)
	if options.Code != http.StatusOK || len(ceremony) != 1 {
		t.Fatal(options.Code, options.Header())
	}
	login := send(router, http.MethodPost, "/api/v1/auth/login", `{"username":"tester","password":"correct-password"}`, ceremony[0])
	issued := sessionCookies(login)
	if login.Code != http.StatusOK || len(issued) != 1 {
		t.Fatalf("login %d, %d session cookies", login.Code, len(issued))
	}
	if sessionID(t, issued[0]) == sessionID(t, ceremony[0]) {
		t.Fatal("session ID survived login")
	}
	if w := send(router, http.MethodGet, "/api/v1/me", "", ceremony[0]); w.Code != http.StatusUnauthorized {
		t.Fatal("pre-login ID authenticated", w.Code)
	}
	if w := send(router, http.MethodPost, "/api/v1/auth/passkeys/login/verify", "{}", ceremony[0]); w.Code != http.StatusUnauthorized || !strings.Contains(w.Body.String(), "已过期") {
		t.Fatal("pre-login ceremony still usable", w.Code, w.Body.String())
	}
	if w := send(router, http.MethodGet, "/api/v1/me", "", issued[0]); w.Code != http.StatusOK {
		t.Fatal("new session rejected", w.Code)
	}
}

func TestFailedPasskeyVerifyWritesNoSessionCookie(t *testing.T) {
	router, _ := passkeyRouter(t)
	ceremony := sessionCookies(send(router, http.MethodPost, "/api/v1/auth/passkeys/login/options", ""))
	w := send(router, http.MethodPost, "/api/v1/auth/passkeys/login/verify", `{"id":"x"}`, ceremony[0])
	if w.Code != http.StatusUnauthorized || len(sessionCookies(w)) != 0 {
		t.Fatal(w.Code, w.Header())
	}
	again := send(router, http.MethodPost, "/api/v1/auth/passkeys/login/verify", `{"id":"x"}`, ceremony[0])
	if again.Code != http.StatusUnauthorized || !strings.Contains(again.Body.String(), "已过期") {
		t.Fatal("ceremony consumed more than once", again.Code, again.Body.String())
	}
}

func TestLogoutUnderFullAnonCap(t *testing.T) {
	router, _ := passkeyRouter(t)
	login := send(router, http.MethodPost, "/api/v1/auth/login", `{"username":"tester","password":"correct-password"}`)
	cookies := login.Result().Cookies()
	for i := range 10001 {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/passkeys/login/options", nil)
		req.RemoteAddr = fmt.Sprintf("10.%d.%d.1:1234", i/256, i%256)
		router.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("ceremony %d: %d", i, w.Code)
		}
	}
	if w := send(router, http.MethodPost, "/api/v1/auth/logout", "", cookies...); w.Code != http.StatusNoContent {
		t.Fatal("logout", w.Code, w.Body.String())
	}
	if w := send(router, http.MethodGet, "/api/v1/me", "", cookies...); w.Code != http.StatusUnauthorized {
		t.Fatal("session survived logout", w.Code)
	}
}

func TestCanceledRequestKeepsSession(t *testing.T) {
	router, _ := passkeyRouter(t)
	login := send(router, http.MethodPost, "/api/v1/auth/login", `{"username":"tester","password":"correct-password"}`)
	session := sessionCookies(login)
	if login.Code != http.StatusOK || len(session) != 1 {
		t.Fatal(login.Code, login.Header())
	}

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	canceled := httptest.NewRecorder()
	req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/api/v1/me", nil)
	req.AddCookie(session[0])
	router.ServeHTTP(canceled, req)
	if canceled.Code != http.StatusInternalServerError || len(sessionCookies(canceled)) != 0 {
		t.Fatal(canceled.Code, canceled.Header())
	}

	if w := send(router, http.MethodGet, "/api/v1/me", "", session[0]); w.Code != http.StatusOK {
		t.Fatal("session ended with the canceled request", w.Code, w.Body.String())
	}
}
