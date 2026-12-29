package storage

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"oneimg/backend/models"
	"oneimg/backend/utils/s3"
	"oneimg/backend/utils/storageobject"

	"github.com/google/uuid"
)

var ErrUnsupportedStorageType = errors.New("unsupported storage type")

// UploadTimeout is how long storing one object may take. Slow gateways answer
// only after they have passed the whole object on.
const UploadTimeout = 10 * time.Minute

// MediaRequest describes a read-only public media fetch against a Store.
type MediaRequest struct {
	Key             string
	Method          string
	ByteRange       string
	IfRange         string
	IfNoneMatch     string
	IfModifiedSince string
}

// MediaResult carries either a local file handle (served via http.ServeContent)
// or a normalized remote HTTP-like media response.
type MediaResult struct {
	File     *os.File
	FileInfo os.FileInfo

	StatusCode    int
	ContentType   string
	ContentLength int64
	ContentRange  string
	AcceptRanges  string
	ETag          string
	LastModified  string
	Body          io.ReadCloser
	Detail        string

	// Err is why storage failed. It stays nil when the object is merely absent or
	// the range unsatisfiable. Its text can embed endpoints: log FailureCause(Err).
	Err error
}

// Store is the unified backend storage interface used across upload, delete,
// connection testing, and media proxy serving.
type Store interface {
	Type() string
	Create(ctx context.Context, key string, body io.ReadSeeker, contentType string) error
	// Delete returns storageobject.ErrNotFound for an object that is certainly gone and
	// storageobject.ErrAbsenceUnproven for one that may be gone.
	Delete(ctx context.Context, key string) error
	// Exists returns false only on evidence that would let Delete report the object
	// as gone, and an error when the storage does not tell.
	Exists(ctx context.Context, key string) (bool, error)
	TestConnection(ctx context.Context) (string, error)
	OpenMedia(ctx context.Context, req MediaRequest) (*MediaResult, error)
	Close() error
}

// Factory constructs a Store for a bucket configuration.
type Factory interface {
	Open(bucket models.Buckets) (Store, error)
}

type defaultFactory struct{}

// DefaultFactory opens concrete stores for all supported storage types.
var DefaultFactory Factory = defaultFactory{}

func (defaultFactory) Open(bucket models.Buckets) (Store, error) {
	switch bucket.Type {
	case "default":
		return NewLocalStore(), nil
	case "s3", "r2":
		return newS3Store(bucket)
	case "webdav":
		return newWebDAVStore(bucket)
	case "ftp":
		return newFTPStore(bucket)
	default:
		return nil, fmt.Errorf("%w: %q", ErrUnsupportedStorageType, bucket.Type)
	}
}

// Invalidate drops the cached clients of a bucket whose configuration changed.
func Invalidate(bucketID int) {
	s3.InvalidateClient(bucketID)
}

// BucketForImage returns bucket as the storage that holds image's objects. The
// record names where its file is: up to v4.5.2, import-local could register local
// images in a remote bucket.
func BucketForImage(bucket models.Buckets, image models.Image) models.Buckets {
	if image.Storage != "" {
		bucket.Type = image.Storage
	}
	return bucket
}

// DeleteIdempotent deletes key and treats storageobject.ErrNotFound as success.
func DeleteIdempotent(ctx context.Context, store Store, key string) error {
	err := store.Delete(ctx, key)
	if errors.Is(err, storageobject.ErrNotFound) {
		return nil
	}
	return err
}

// probe writes and deletes an object the way uploads do, so that a passing
// connection test means that uploads can store files. The key must be unique.
func probe(ctx context.Context, store Store, key string) error {
	err := store.Create(ctx, key, strings.NewReader("oneimg storage test"), "text/plain")
	if errors.Is(err, storageobject.ErrConditionalUnsupported) {
		// Such a server can have stored the object anyway.
		_ = store.Delete(ctx, key)
	}
	if err != nil {
		return err
	}
	return store.Delete(ctx, key)
}

// probeFileStore probes a store that keeps objects as files in directories.
func probeFileStore(ctx context.Context, store Store) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := probe(ctx, store, ".oneimg-connection-test-"+uuid.NewString()+".txt"); err != nil {
		return "", err
	}
	return "file write and delete succeeded", nil
}

// failureFor returns err unless status describes the request rather than a storage failure.
func failureFor(status int, err error) error {
	switch status {
	case http.StatusNotFound, http.StatusGone, http.StatusRequestedRangeNotSatisfiable:
		return nil
	}
	return err
}

// effectiveRange drops the range when If-Range does not match a validator of the
// object, so that the caller sends the full body instead of mixing versions.
func effectiveRange(req MediaRequest, etag, lastModified string) string {
	if req.IfRange != "" && req.IfRange != etag && req.IfRange != lastModified {
		return ""
	}
	return req.ByteRange
}

// SingleRange parses a single HTTP bytes range. Unsupported units or multi-range
// headers are ignored (partial=false); invalid byte ranges return an error.
func SingleRange(raw string, size int64) (start, length int64, partial bool, err error) {
	length = size
	if raw == "" || !strings.HasPrefix(raw, "bytes=") || strings.Contains(raw, ",") {
		return
	}
	parts := strings.Split(strings.TrimSpace(strings.TrimPrefix(raw, "bytes=")), "-")
	if len(parts) != 2 || size <= 0 {
		err = errors.New("invalid range")
		return
	}
	if parts[0] == "" {
		suffix, e := strconv.ParseInt(parts[1], 10, 64)
		if e != nil || suffix <= 0 {
			err = errors.New("invalid range")
			return
		}
		if suffix > size {
			suffix = size
		}
		start = size - suffix
		length = suffix
	} else {
		start, err = strconv.ParseInt(parts[0], 10, 64)
		if err != nil || start < 0 || start >= size {
			err = errors.New("invalid range")
			return
		}
		end := size - 1
		if parts[1] != "" {
			end, err = strconv.ParseInt(parts[1], 10, 64)
			if err != nil || end < start {
				err = errors.New("invalid range")
				return
			}
			if end >= size {
				end = size - 1
			}
		}
		length = end - start + 1
	}
	partial = true
	return
}

func validateObjectKey(raw string) (string, error) {
	if strings.TrimSpace(raw) == "" || strings.ContainsRune(raw, 0) {
		return "", storageobject.ErrInvalidPath
	}
	slashed := strings.ReplaceAll(raw, `\`, "/")
	for _, seg := range strings.Split(slashed, "/") {
		if seg == ".." {
			return "", storageobject.ErrInvalidPath
		}
	}
	trimmed := strings.TrimPrefix(raw, "/")
	if trimmed == "" || trimmed == "." {
		return "", storageobject.ErrInvalidPath
	}
	return trimmed, nil
}
