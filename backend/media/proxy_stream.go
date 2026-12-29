package media

import (
	"errors"
	"io"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"oneimg/backend/storage"
	"oneimg/backend/utils/storageobject"

	"github.com/gin-gonic/gin"
)

// AllowReadMethod runs before any lookup or storage access, including unknown SPA paths.
func AllowReadMethod(c *gin.Context) bool {
	if c.Request.Method == http.MethodGet || c.Request.Method == http.MethodHead {
		return true
	}
	c.Header("Allow", "GET, HEAD")
	c.Header("Cache-Control", "no-store")
	c.AbortWithStatus(http.StatusMethodNotAllowed)
	return false
}

func mediaHeaders(c *gin.Context, mime, storage string) {
	if isSVGMIME(mime) || strings.EqualFold(filepath.Ext(c.Request.URL.Path), ".svg") {
		mime = "image/svg+xml"
		svgHeaders(c.Writer.Header())
		if _, wrapped := c.Writer.(*svgPolicyWriter); !wrapped {
			c.Writer = &svgPolicyWriter{c.Writer}
		}
	} else {
		if c.Writer.Header().Get("Cache-Control") == "" {
			c.Header("Cache-Control", "public, max-age=31536000")
		}
		// An empty Content-Type lets net/http sniff stored bytes into text/html or text/xml on the app origin.
		if mime = strings.TrimSpace(mime); mime == "" {
			mime = "application/octet-stream"
		}
	}
	c.Header("Content-Type", mime)
	c.Header("X-Content-Type-Options", "nosniff")
	c.Header("X-Storage-Type", storage)
	c.Header("Access-Control-Allow-Origin", "*")
	c.Header("Access-Control-Expose-Headers", "Content-Range, Accept-Ranges, Content-Length")
}

func isSVGMIME(mime string) bool {
	return strings.EqualFold(strings.TrimSpace(strings.SplitN(mime, ";", 2)[0]), "image/svg+xml")
}

func svgHeaders(header http.Header) {
	header.Set("Content-Type", "image/svg+xml")
	header.Set("X-Content-Type-Options", "nosniff")
	header.Set("Content-Security-Policy", "sandbox; default-src 'none'; script-src 'none'; style-src 'unsafe-inline'; img-src data:; object-src 'none'; base-uri 'none'; form-action 'none'")
	header.Set("Cache-Control", "no-cache, max-age=0, must-revalidate")
}

// ServeContent removes Content-Type on 304. Reinstate the policy at the final write boundary.
type svgPolicyWriter struct{ gin.ResponseWriter }

func (w *svgPolicyWriter) WriteHeader(code int) {
	svgHeaders(w.Header())
	w.ResponseWriter.WriteHeader(code)
}
func (w *svgPolicyWriter) WriteHeaderNow() { svgHeaders(w.Header()); w.ResponseWriter.WriteHeaderNow() }
func (w *svgPolicyWriter) Write(data []byte) (int, error) {
	svgHeaders(w.Header())
	return w.ResponseWriter.Write(data)
}

func requestedRange(c *gin.Context) string {
	if c.Request.Method != http.MethodGet {
		return ""
	}
	raw := c.GetHeader("Range")
	if strings.Contains(raw, ",") || !strings.HasPrefix(raw, "bytes=") {
		return ""
	}
	return raw
}

func serveMediaStore(c *gin.Context, store storage.Store, bucketID int, key, mime string) {
	res, err := store.OpenMedia(c.Request.Context(), storage.MediaRequest{
		Key:             key,
		Method:          c.Request.Method,
		ByteRange:       requestedRange(c),
		IfRange:         c.GetHeader("If-Range"),
		IfNoneMatch:     c.GetHeader("If-None-Match"),
		IfModifiedSince: c.GetHeader("If-Modified-Since"),
	})
	if errors.Is(err, storageobject.ErrInvalidPath) {
		writeStatus(c, http.StatusForbidden, nil)
		return
	}
	if err != nil {
		writeStatus(c, http.StatusBadGateway, readFailure(store.Type(), bucketID, err))
		return
	}
	writeMediaResult(c, store.Type(), bucketID, res, mime)
}

// trackedReader separates storage read errors from errors writing to the client.
type trackedReader struct {
	io.Reader
	err error
}

func (r *trackedReader) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	if err != nil && err != io.EOF {
		r.err = err
	}
	return n, err
}

// serveSeekable requires mediaHeaders to have run.
func serveSeekable(c *gin.Context, name string, modTime time.Time, content io.ReadSeeker) {
	if requestedRange(c) == "" {
		c.Request.Header.Del("Range")
	}
	http.ServeContent(c.Writer, c.Request, name, modTime, content)
	if status := c.Writer.Status(); status >= http.StatusBadRequest && !c.Writer.Written() {
		// A failed If-Match or If-Unmodified-Since leaves the long-lived media headers in place.
		writeStatus(c, status, nil)
	}
}

func writeMediaResult(c *gin.Context, storageType string, bucketID int, res *storage.MediaResult, mime string) {
	if res.File != nil {
		defer res.File.Close()
		mediaHeaders(c, mime, storageType)
		src := &trackedReader{Reader: res.File}
		serveSeekable(c, res.FileInfo.Name(), res.FileInfo.ModTime(), struct {
			io.Reader
			io.Seeker
		}{src, res.File})
		if src.err != nil {
			abortTruncated(c, readFailure(storageType, bucketID, src.err))
		}
		return
	}
	if res.Body != nil {
		defer res.Body.Close()
	}
	switch res.StatusCode {
	case http.StatusOK, http.StatusPartialContent, http.StatusNotModified:
	default:
		writeMediaFailure(c, storageType, bucketID, res)
		return
	}
	if isSVGMIME(res.ContentType) {
		mime = "image/svg+xml"
	}
	mediaHeaders(c, mime, storageType)
	for key, value := range map[string]string{
		"Accept-Ranges": res.AcceptRanges, "ETag": res.ETag, "Last-Modified": res.LastModified, "Content-Range": res.ContentRange,
	} {
		if value != "" {
			c.Header(key, value)
		}
	}
	if res.ContentLength >= 0 {
		c.Header("Content-Length", strconv.FormatInt(res.ContentLength, 10))
	}
	c.Status(res.StatusCode)
	if c.Request.Method != http.MethodHead && res.StatusCode != http.StatusNotModified && res.Body != nil {
		src := &trackedReader{Reader: res.Body}
		n, err := io.Copy(c.Writer, src)
		if err == nil && n < res.ContentLength {
			src.err = io.ErrUnexpectedEOF
		}
		if src.err != nil {
			abortTruncated(c, readFailure(storageType, bucketID, src.err))
		}
	}
}

func writeMediaFailure(c *gin.Context, storageType string, bucketID int, res *storage.MediaResult) {
	if res.StatusCode == http.StatusRequestedRangeNotSatisfiable && res.ContentRange != "" {
		c.Header("Content-Range", res.ContentRange)
	}
	var failure *mediaFailure
	if res.Err != nil {
		failure = readFailure(storageType, bucketID, res.Err)
	}
	if res.Detail != "" {
		writeError(c, res.StatusCode, res.Detail, failure)
		return
	}
	writeStatus(c, res.StatusCode, failure)
}
