package routes

import (
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
)

// pageSecurityHeaders applies to documents and API responses. Media is excluded:
// frame headers do nothing for <img>/<video> and would break sites that iframe direct links.
func pageSecurityHeaders(h http.Header) {
	h.Set("X-Frame-Options", "DENY")
	h.Set("Content-Security-Policy", "frame-ancestors 'none'")
	h.Set("X-Content-Type-Options", "nosniff")
	// External buckets and CDNs with hotlink protection need the origin in Referer.
	h.Set("Referrer-Policy", "strict-origin-when-cross-origin")
}

// securityHeaders must be registered before any route: gin copies group handlers
// at registration time. The SPA fallback sets page headers itself, after the media
// proxy has declined the path.
func securityHeaders() gin.HandlerFunc {
	return func(c *gin.Context) {
		path := c.Request.URL.Path
		switch {
		case strings.HasPrefix(path, "/api"):
			pageSecurityHeaders(c.Writer.Header())
		case strings.HasPrefix(path, "/assets/") || path == "/favicon.ico":
			c.Header("X-Content-Type-Options", "nosniff")
		}
		c.Next()
	}
}
