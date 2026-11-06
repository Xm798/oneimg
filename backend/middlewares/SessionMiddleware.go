package middlewares

import (
	"net/http"
	"oneimg/backend/config"
	"oneimg/backend/middlewares/sessionstore"
	passkeyutil "oneimg/backend/utils/passkeys"
	"strings"

	"github.com/gin-contrib/sessions"
	"github.com/gin-gonic/gin"
)

// maxAnonymousSessions bounds pending passkey ceremonies; a full table evicts the oldest.
const maxAnonymousSessions = 10000

// SessionMiddleware 配置session中间件
func SessionMiddleware(cfg *config.Config) gin.HandlerFunc {
	store := sessionstore.NewStore([]byte(cfg.SessionSecret), passkeyutil.CeremonyTimeout, maxAnonymousSessions)

	store.Options(sessions.Options{
		MaxAge:   24 * 60 * 60, // 24小时，单位秒
		HttpOnly: true,         // 防止XSS攻击
		Secure:   isHTTPS(cfg.AppURL),
		SameSite: http.SameSiteStrictMode,
		Path:     "/", // cookie路径
	})

	return sessions.Sessions("oneimg-session", store)
}

func isHTTPS(rawURL string) bool {
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(rawURL)), "https://")
}
