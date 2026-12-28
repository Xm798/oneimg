package routes

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"oneimg/backend/app"
	"oneimg/backend/config"
	"oneimg/backend/models"
	"oneimg/backend/utils/passkeys"
	"oneimg/internal/testdb"

	"github.com/gin-gonic/gin"
	"github.com/go-webauthn/webauthn/webauthn"
	"github.com/gorilla/securecookie"
	"golang.org/x/crypto/bcrypt"
	"gorm.io/gorm"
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

// passkeyAssertion signs a login challenge as a software authenticator would.
func passkeyAssertion(t *testing.T, key *ecdsa.PrivateKey, credentialID, userHandle []byte, challenge string) string {
	t.Helper()
	clientData, err := json.Marshal(map[string]any{"type": "webauthn.get", "challenge": challenge, "origin": "http://localhost:8080"})
	if err != nil {
		t.Fatal(err)
	}
	const userPresentAndVerified = 0x05
	rpHash := sha256.Sum256([]byte("localhost"))
	authData := append(rpHash[:], userPresentAndVerified, 0, 0, 0, 1)
	clientHash := sha256.Sum256(clientData)
	digest := sha256.Sum256(append(slices.Clone(authData), clientHash[:]...))
	signature, err := ecdsa.SignASN1(rand.Reader, key, digest[:])
	if err != nil {
		t.Fatal(err)
	}
	encode := base64.RawURLEncoding.EncodeToString
	body, err := json.Marshal(map[string]any{
		"id": encode(credentialID), "rawId": encode(credentialID), "type": "public-key",
		"response": map[string]any{
			"authenticatorData": encode(authData), "clientDataJSON": encode(clientData),
			"signature": encode(signature), "userHandle": encode(userHandle),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return string(body)
}

// startPasskeyLogin registers a passkey for the test user and answers a login
// challenge with it.
func startPasskeyLogin(t *testing.T, router *gin.Engine, system *app.System) (ceremony *http.Cookie, assertion string) {
	t.Helper()
	var user models.User
	if err := system.Database.DB.Where("username = ?", "tester").First(&user).Error; err != nil {
		t.Fatal(err)
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	point, err := key.PublicKey.Bytes()
	if err != nil {
		t.Fatal(err)
	}
	// COSE_Key (RFC 9053): EC2, ES256, P-256, then the x and y coordinates.
	cose := append([]byte{0xa5, 0x01, 0x02, 0x03, 0x26, 0x20, 0x01, 0x21, 0x58, 0x20}, point[1:33]...)
	cose = append(append(cose, 0x22, 0x58, 0x20), point[33:]...)
	credentialID := []byte("software-authenticator")
	if _, err := system.Services.Passkeys.Create(user.ID, "key", &webauthn.Credential{ID: credentialID, PublicKey: cose}); err != nil {
		t.Fatal(err)
	}

	options := send(router, http.MethodPost, "/api/v1/auth/passkeys/login/options", "")
	cookies := sessionCookies(options)
	var payload struct {
		Data struct {
			Options struct {
				Challenge string `json:"challenge"`
			} `json:"options"`
		} `json:"data"`
	}
	if err := json.Unmarshal(options.Body.Bytes(), &payload); err != nil || len(cookies) != 1 {
		t.Fatal(err, options.Code, options.Body.String())
	}
	return cookies[0], passkeyAssertion(t, key, credentialID, passkeys.UserHandle(user.ID), payload.Data.Options.Challenge)
}

func TestPasskeyLoginSeparatesRejectionFromDatabaseFailure(t *testing.T) {
	for _, tc := range []struct {
		name   string
		inject func(t *testing.T, db *gorm.DB) error
		status int
	}{
		{"credential removed", func(_ *testing.T, db *gorm.DB) error {
			return db.Where("1 = 1").Delete(&models.PasskeyCredential{}).Error
		}, http.StatusUnauthorized},
		{"credential cannot be decrypted", func(_ *testing.T, db *gorm.DB) error {
			return db.Model(&models.PasskeyCredential{}).Where("1 = 1").Update("credential_data", "corrupted").Error
		}, http.StatusUnauthorized},
		{"credential lookup fails", func(_ *testing.T, db *gorm.DB) error {
			return db.Migrator().DropTable(&models.PasskeyCredential{})
		}, http.StatusInternalServerError},
		{"account lookup fails", func(_ *testing.T, db *gorm.DB) error {
			return db.Migrator().RenameColumn(&models.User{}, "id", "renamed_id")
		}, http.StatusInternalServerError},
		{"credential update fails", func(t *testing.T, db *gorm.DB) error {
			testdb.RejectWrites(t, db, "passkey_credentials", "UPDATE")
			return nil
		}, http.StatusInternalServerError},
	} {
		t.Run(tc.name, func(t *testing.T) {
			router, system := passkeyRouter(t)
			ceremony, assertion := startPasskeyLogin(t, router, system)
			if err := tc.inject(t, system.Database.DB); err != nil {
				t.Fatal(err)
			}
			login := send(router, http.MethodPost, "/api/v1/auth/passkeys/login/verify", assertion, ceremony)
			if login.Code != tc.status || len(sessionCookies(login)) != 0 {
				t.Fatalf("login %d, %d session cookies: %s", login.Code, len(sessionCookies(login)), login.Body.String())
			}
		})
	}
}

func TestPasskeyLoginRegeneratesSessionID(t *testing.T) {
	router, system := passkeyRouter(t)
	ceremony, assertion := startPasskeyLogin(t, router, system)
	login := send(router, http.MethodPost, "/api/v1/auth/passkeys/login/verify", assertion, ceremony)
	issued := sessionCookies(login)
	if login.Code != http.StatusOK || len(issued) != 1 {
		t.Fatalf("login %d, %d session cookies: %s", login.Code, len(issued), login.Body.String())
	}
	if sessionID(t, issued[0]) == sessionID(t, ceremony) {
		t.Fatal("session ID survived passkey login")
	}
	if w := send(router, http.MethodGet, "/api/v1/me", "", ceremony); w.Code != http.StatusUnauthorized {
		t.Fatal("pre-login ID authenticated", w.Code)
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
	if canceled.Code != 499 || len(sessionCookies(canceled)) != 0 {
		t.Fatal(canceled.Code, canceled.Header())
	}

	if w := send(router, http.MethodGet, "/api/v1/me", "", session[0]); w.Code != http.StatusOK {
		t.Fatal("session ended with the canceled request", w.Code, w.Body.String())
	}
}
