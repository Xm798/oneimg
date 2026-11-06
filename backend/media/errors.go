package media

import (
	"log"

	"oneimg/backend/models"

	"github.com/gin-gonic/gin"
)

// RequestID is installed by routes so media does not import api/v1.
var RequestID = func(*gin.Context) string { return "" }

// mediaFailure classifies a server-side failure for the log. It carries no
// error text: storage client errors embed bucket names and endpoints.
type mediaFailure struct {
	code     string
	backend  string
	bucketID int
}

func bucketFailure(code string, bucket models.Buckets) *mediaFailure {
	return &mediaFailure{code: code, backend: bucket.Type, bucketID: bucket.Id}
}

func writeError(c *gin.Context, status int, detail string, failure *mediaFailure) {
	resetErrorHeaders(c, failure)
	c.AbortWithStatusJSON(status, mediaError(status, detail))
}

func writeStatus(c *gin.Context, status int, failure *mediaFailure) {
	resetErrorHeaders(c, failure)
	c.AbortWithStatus(status)
}

// resetErrorHeaders requires that no status has been written; gin writes headers
// lazily. Unwrapping svgPolicyWriter keeps it from re-applying SVG headers on flush.
func resetErrorHeaders(c *gin.Context, failure *mediaFailure) {
	if w, ok := c.Writer.(*svgPolicyWriter); ok {
		c.Writer = w.ResponseWriter
	}
	h := c.Writer.Header()
	for _, key := range []string{"Content-Type", "Content-Security-Policy", "ETag", "Last-Modified", "Accept-Ranges", "Content-Length", "X-Storage-Type"} {
		h.Del(key)
	}
	h.Set("Cache-Control", "no-store")
	h.Set("X-Content-Type-Options", "nosniff")
	if failure != nil {
		log.Printf("media_error code=%s backend=%s bucket_id=%d request_id=%s", failure.code, failure.backend, failure.bucketID, RequestID(c))
	}
}
