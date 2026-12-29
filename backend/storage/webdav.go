package storage

import (
	"context"
	"errors"
	"io"
	"net/http"

	"oneimg/backend/models"
	"oneimg/backend/utils/secureconfig"
	"oneimg/backend/utils/storageobject"
	"oneimg/backend/utils/webdav"
)

type webdavStore struct {
	client *webdav.WebDAVClient
}

func newWebDAVStore(bucket models.Buckets) (Store, error) {
	baseURL, err := secureconfig.GetStringValue(bucket.Config, "webdav_url")
	if err != nil {
		return nil, err
	}
	user, err := secureconfig.GetStringValue(bucket.Config, "webdav_user")
	if err != nil {
		return nil, err
	}
	pass, err := secureconfig.GetStringValue(bucket.Config, "webdav_pass")
	if err != nil {
		return nil, err
	}
	if baseURL == "" {
		return nil, errors.New("WebDAV URL is empty")
	}
	client := webdav.Client(webdav.Config{
		BaseURL:  baseURL,
		Username: user,
		Password: pass,
		Timeout:  UploadTimeout,
	})
	return &webdavStore{client: client}, nil
}

func (s *webdavStore) Type() string { return "webdav" }

func (s *webdavStore) Create(ctx context.Context, key string, body io.ReadSeeker, _ string) error {
	return s.client.WebDAVCreate(ctx, key, body)
}

func (s *webdavStore) Delete(ctx context.Context, key string) error {
	return s.client.WebDAVDelete(ctx, key)
}

func (s *webdavStore) Exists(ctx context.Context, key string) (bool, error) {
	return s.client.WebDAVExists(ctx, key)
}

func (s *webdavStore) TestConnection(ctx context.Context) (string, error) {
	return probeFileStore(ctx, s)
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
			webdav.DrainAndClose(resp.Body)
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
		webdav.DrainAndClose(resp.Body)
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
			Err:           failureFor(status, webdav.StatusError(resp.StatusCode)),
		}
	}
}

func (s *webdavStore) Close() error { return nil }
