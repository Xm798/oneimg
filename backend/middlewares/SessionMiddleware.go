package middlewares

import (
	"net/http"
	"oneimg/backend/config"
	"oneimg/backend/middlewares/sessionstore"
	passkeyutil "oneimg/backend/utils/passkeys"

	"github.com/gin-contrib/sessions"
	"github.com/gin-gonic/gin"
)

// maxAnonymousSessions bounds pending passkey ceremonies; a full table evicts the oldest.
const maxAnonymousSessions = 10000

func SessionMiddleware(cfg *config.Config) gin.HandlerFunc {
	store := sessionstore.NewStore([]byte(cfg.SessionSecret), passkeyutil.CeremonyTimeout, maxAnonymousSessions)

	store.Options(sessions.Options{
		MaxAge:   24 * 60 * 60, // seconds
		HttpOnly: true,
		Secure:   cfg.SecureCookies(),
		SameSite: http.SameSiteStrictMode,
		Path:     "/",
	})

	return sessions.Sessions("oneimg-session", store)
}
