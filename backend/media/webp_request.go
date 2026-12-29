package media

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"

	"oneimg/backend/models"
	"oneimg/backend/storage"
	"oneimg/backend/utils/images"
	"oneimg/backend/utils/webpcache"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

const (
	// temporaryKey marks a response that a later request to the same URL replaces.
	temporaryKey = "media_temporary"

	webpSourceTimeout = 30 * time.Second
)

// webpConversion admits one conversion at a time, which bounds the source files
// held in memory. It is separate from the processing slot of uploads, so that slow
// storage does not block them.
var webpConversion sync.Mutex

// webpRequest answers ?format=webp. It is nil when the original is to be served.
type webpRequest struct {
	image     models.Image
	quality   int
	maxSource int64
	name      string
	settled   bool // The cache says that the original is to be served
}

func newWebPRequest(c *gin.Context, image models.Image, setting models.Settings) *webpRequest {
	if !setting.WebpOnRequest || c.Query("format") != "webp" || c.Request.URL.Path != image.Url || !images.CanConvertOnRequest(image, setting) {
		return nil
	}
	return &webpRequest{
		image:   image,
		quality: setting.MainImageQuality,
		// The upload limit may have been lowered since the image was stored.
		maxSource: max(int64(setting.MaxFileSize), image.FileSize),
		name:      webpcache.Name(image.Id, image.Url+"\n"+image.ContentHash, setting.MainImageQuality),
	}
}

func (r *webpRequest) serveCached(c *gin.Context) bool {
	if r == nil {
		return false
	}
	file, found := webpcache.Current().Open(r.name)
	if file == nil {
		r.settled = found
		return false
	}
	defer file.Close()
	r.serve(c, file)
	return true
}

// convertAndServe returns false when the original is to be served instead, and
// marks that response as temporary unless a retry would end the same way.
func (r *webpRequest) convertAndServe(c *gin.Context, store storage.Store, db *gorm.DB) bool {
	if r == nil || r.settled {
		return false
	}
	encoded, err := r.convert(c.Request.Context(), store)
	switch {
	case errors.Is(err, images.ErrUnsupportedFormat), errors.Is(err, images.ErrDimensionsExceeded):
		encoded = nil
	case err != nil:
		if !errors.Is(err, images.ErrProcessingBusy) && !clientDisconnected(c) {
			log.Printf("webp_request_error image_id=%d request_id=%s cause=%q", r.image.Id, RequestID(c), storage.FailureCause(err))
		}
		c.Set(temporaryKey, true)
		return false
	}
	r.store(encoded, db)
	if encoded == nil {
		return false
	}
	r.serve(c, bytes.NewReader(encoded))
	return true
}

func (r *webpRequest) convert(ctx context.Context, store storage.Store) ([]byte, error) {
	if !webpConversion.TryLock() {
		return nil, images.ErrProcessingBusy
	}
	defer webpConversion.Unlock()
	data, err := r.readSource(ctx, store)
	if err != nil {
		return nil, err
	}
	return images.ImageSvc.EncodeOnRequest(ctx, data, r.quality)
}

func (r *webpRequest) readSource(ctx context.Context, store storage.Store) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, webpSourceTimeout)
	defer cancel()
	res, err := store.OpenMedia(ctx, storage.MediaRequest{Key: r.image.Url, Method: http.MethodGet})
	if err != nil {
		return nil, err
	}
	if res.File != nil {
		defer res.File.Close()
		return images.ReadBounded(ctx, res.File, r.maxSource)
	}
	if res.Body != nil {
		defer res.Body.Close()
	}
	if res.StatusCode != http.StatusOK || res.Body == nil {
		return nil, errors.Join(fmt.Errorf("storage answered %d", res.StatusCode), res.Err)
	}
	data, err := images.ReadBounded(ctx, res.Body, r.maxSource)
	if err == nil && res.ContentLength >= 0 && int64(len(data)) != res.ContentLength {
		err = io.ErrUnexpectedEOF
	}
	return data, err
}

func (r *webpRequest) store(encoded []byte, db *gorm.DB) {
	cache := webpcache.Current()
	if err := cache.Put(r.name, encoded); err != nil {
		log.Printf("webp_cache_error code=write cause=%q", err)
		return
	}
	// Deletion clears the cache after its commit, which may have been before Put.
	var count int64
	if err := db.Model(&models.Image{}).Where("id = ?", r.image.Id).Count(&count).Error; err == nil && count == 0 {
		cache.RemoveImages(r.image.Id)
	}
}

func (r *webpRequest) serve(c *gin.Context, content io.ReadSeeker) {
	mediaHeaders(c, "image/webp", r.image.Storage)
	if requestedRange(c) == "" {
		c.Request.Header.Del("Range")
	}
	// The zero time leaves out Last-Modified: the original and its WebP version
	// share the URL when the setting changes, and only the ETag tells them apart.
	c.Header("ETag", `"`+strings.TrimSuffix(r.name, ".webp")+`"`)
	http.ServeContent(c.Writer, c.Request, "", time.Time{}, content)
	if status := c.Writer.Status(); status >= http.StatusBadRequest && !c.Writer.Written() {
		writeStatus(c, status, nil)
	}
}
