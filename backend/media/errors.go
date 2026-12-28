package media

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"

	"oneimg/backend/models"
	"oneimg/backend/storage"

	"github.com/gin-gonic/gin"
)

// RequestID is installed by routes so media does not import api/v1.
var RequestID = func(*gin.Context) string { return "" }

// statusClientClosedRequest is nginx's code for a client that left before the
// response. Only the access log sees it.
const statusClientClosedRequest = 499

const truncatedKey = "media_truncated"

// AbortTruncated drops the connection after a media body ended early, so that
// clients and caches do not take it for a complete file. It must run outside
// gin.Recovery, which swallows http.ErrAbortHandler and logs the request with
// its cookies.
func AbortTruncated() gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Next()
		if c.GetBool(truncatedKey) {
			panic(http.ErrAbortHandler)
		}
	}
}

func abortTruncated(c *gin.Context, failure *mediaFailure) {
	logFailure(c, failure)
	c.Set(truncatedKey, true)
}

// mediaFailure classifies a server-side failure for the log. Only
// storage.FailureCause may turn err into text: storage client errors embed
// bucket names and endpoints.
type mediaFailure struct {
	code     string
	backend  string
	bucketID int
	err      error
}

func bucketFailure(code string, bucket models.Buckets) *mediaFailure {
	return &mediaFailure{code: code, backend: bucket.Type, bucketID: bucket.Id}
}

func writeError(c *gin.Context, status int, detail string, failure *mediaFailure) {
	if failure != nil && clientDisconnected(c) {
		writeStatus(c, status, failure)
		return
	}
	resetErrorHeaders(c, failure)
	c.AbortWithStatusJSON(status, mediaError(status, detail))
}

func writeStatus(c *gin.Context, status int, failure *mediaFailure) {
	if failure != nil && clientDisconnected(c) {
		status = statusClientClosedRequest
	}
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
		logFailure(c, failure)
	}
}

func clientDisconnected(c *gin.Context) bool {
	return errors.Is(c.Request.Context().Err(), context.Canceled)
}

// logFailure stays silent once the client has disconnected: the cancellation
// aborts lookups and storage calls, and their errors then say nothing about either.
func logFailure(c *gin.Context, failure *mediaFailure) {
	if clientDisconnected(c) {
		return
	}
	cause := ""
	if failure.err != nil {
		cause = fmt.Sprintf(" cause=%q", storage.FailureCause(failure.err))
	}
	log.Printf("media_error code=%s backend=%s bucket_id=%d request_id=%s%s", failure.code, failure.backend, failure.bucketID, RequestID(c), cause)
}
