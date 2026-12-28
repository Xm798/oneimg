package storage

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"time"

	"oneimg/backend/models"
	utilsBuckets "oneimg/backend/utils/buckets"
	"oneimg/backend/utils/storageobject"
	"oneimg/backend/utils/webdav"

	"github.com/google/uuid"
)

type webdavStore struct {
	baseURL string
	client  *webdav.WebDAVClient
}

func newWebDAVStore(bucket models.Buckets) (Store, error) {
	cfg, err := utilsBuckets.ConvertToWebDavBucket(bucket.Config)
	if err != nil {
		return nil, err
	}
	if cfg.WebdavURL == "" {
		return nil, errors.New("WebDAV URL is empty")
	}
	client := webdav.Client(webdav.Config{
		BaseURL:  cfg.WebdavURL,
		Username: cfg.WebdavUser,
		Password: cfg.WebdavPass,
		Timeout:  10 * time.Minute,
	})
	return &webdavStore{
		baseURL: cfg.WebdavURL,
		client:  client,
	}, nil
}

func (s *webdavStore) Type() string { return "webdav" }

func (s *webdavStore) Create(ctx context.Context, key string, body io.ReadSeeker, _ string) error {
	return s.client.WebDAVCreate(ctx, key, body)
}

func (s *webdavStore) Delete(ctx context.Context, key string) error {
	return s.client.WebDAVDelete(ctx, key)
}

func (s *webdavStore) TestConnection(ctx context.Context) (string, error) {
	testCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	testPath := "/.oneimg-connection-test-" + uuid.NewString() + ".txt"
	if err := s.client.WebDAVUpload(testCtx, testPath, bytes.NewReader([]byte("oneimg storage test"))); err != nil {
		return "", err
	}
	if err := s.client.WebDAVDelete(testCtx, testPath); err != nil {
		return "", err
	}
	return "file write and delete succeeded", nil
}

func (s *webdavStore) OpenMedia(ctx context.Context, req MediaRequest) (*MediaResult, error) {
	resp, err := s.client.WebDAVMedia(ctx, req.Key, req.Method, req.ByteRange, req.IfRange, req.IfNoneMatch, req.IfModifiedSince)
	if err != nil {
		if errors.Is(err, storageobject.ErrInvalidPath) {
			return nil, err
		}
		return &MediaResult{StatusCode: http.StatusBadGateway, ContentLength: -1, Err: err}, nil
	}
	return WebDAVMediaResult(resp, req.Method), nil
}

// WebDAVMediaResult converts an upstream WebDAV HTTP response into a MediaResult,
// closing non-streamed or error bodies so upstream error HTML is never leaked.
func WebDAVMediaResult(resp *http.Response, method string) *MediaResult {
	contentType := resp.Header.Get("Content-Type")
	switch resp.StatusCode {
	case http.StatusOK, http.StatusPartialContent, http.StatusNotModified:
		var body io.ReadCloser
		if method != http.MethodHead && resp.StatusCode != http.StatusNotModified {
			body = resp.Body
		} else {
			drainAndCloseBody(resp.Body)
		}
		return &MediaResult{
			StatusCode:    resp.StatusCode,
			ContentType:   contentType,
			ContentLength: resp.ContentLength,
			ContentRange:  resp.Header.Get("Content-Range"),
			AcceptRanges:  resp.Header.Get("Accept-Ranges"),
			ETag:          resp.Header.Get("ETag"),
			LastModified:  resp.Header.Get("Last-Modified"),
			Body:          body,
		}
	default:
		drainAndCloseBody(resp.Body)
		status := resp.StatusCode
		if status < http.StatusBadRequest {
			status = http.StatusBadGateway
		}
		contentRange := ""
		if status == http.StatusRequestedRangeNotSatisfiable {
			contentRange = resp.Header.Get("Content-Range")
		}
		return &MediaResult{
			StatusCode:    status,
			ContentType:   contentType,
			ContentLength: -1,
			ContentRange:  contentRange,
			Err:           failureFor(status, upstreamStatusError(resp.StatusCode)),
		}
	}
}

func drainAndCloseBody(body io.ReadCloser) {
	if body == nil {
		return
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(body, 64*1024))
	_ = body.Close()
}

func (s *webdavStore) PhysicalIdentity(key string) (string, error) {
	return webdavPhysicalIdentity(s.baseURL, key)
}

func (s *webdavStore) Close() error { return nil }
