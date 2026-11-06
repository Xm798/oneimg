package routes

import (
	"net/http"
	"testing"
)

func TestPasswordVerifyLimiterShared(t *testing.T) {
	router, _ := passkeyRouter(t)
	login := send(router, http.MethodPost, "/api/v1/auth/login", `{"username":"tester","password":"correct-password"}`)
	cookies := login.Result().Cookies()
	wrong := `{"current_password":"wrong-password","password":"new-password-1","name":"key"}`
	attempts := []struct{ method, path string }{
		{http.MethodPatch, "/api/v1/me"},
		{http.MethodPatch, "/api/v1/me"},
		{http.MethodPost, "/api/v1/me/passkeys/registration/options"},
		{http.MethodPost, "/api/v1/me/passkeys/registration/options"},
		{http.MethodPost, "/api/v1/me/passkeys/1/revoke"},
	}
	for _, a := range attempts {
		if w := send(router, a.method, a.path, wrong, cookies...); w.Code == http.StatusTooManyRequests || w.Code/100 == 2 {
			t.Fatalf("%s %s: %d %s", a.method, a.path, w.Code, w.Body.String())
		}
	}
	for _, a := range attempts[1:] {
		if w := send(router, a.method, a.path, wrong, cookies...); w.Code != http.StatusTooManyRequests {
			t.Fatalf("%s %s not limited: %d", a.method, a.path, w.Code)
		}
	}
}
