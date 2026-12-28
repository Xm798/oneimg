package storage

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"oneimg/backend/utils/storageobject"
)

// localThumbnailRoot is where storageobject.SafeLocalPath puts thumbnails.
var localThumbnailRoot = filepath.Join("data", "thumbnails") + string(filepath.Separator)

type localStore struct{}

// NewLocalStore returns a Store backed by the local filesystem.
func NewLocalStore() Store {
	return localStore{}
}

func (localStore) Type() string { return "default" }

type contextReader struct {
	r   io.Reader
	ctx context.Context
}

func (c contextReader) Read(p []byte) (int, error) {
	if c.ctx != nil {
		if err := c.ctx.Err(); err != nil {
			return 0, err
		}
	}
	return c.r.Read(p)
}

func (localStore) Create(ctx context.Context, key string, body io.ReadSeeker, _ string) (err error) {
	fullPath, err := storageobject.SafeLocalPath(key)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(fullPath), 0755); err != nil {
		return err
	}
	file, err := os.OpenFile(fullPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0644)
	if err != nil {
		if errors.Is(err, os.ErrExist) {
			return storageobject.ErrConflict
		}
		return err
	}
	defer func() {
		if closeErr := file.Close(); err == nil {
			err = closeErr
		}
		if err != nil {
			_ = os.Remove(fullPath)
		}
	}()
	_, err = io.Copy(file, contextReader{r: body, ctx: ctx})
	return err
}

func (localStore) Delete(_ context.Context, key string) error {
	fullPath, err := storageobject.SafeLocalPath(key)
	if err != nil {
		return err
	}
	err = os.Remove(fullPath)
	if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := verifyLocalRoot(fullPath); err != nil {
		return err
	}
	return storageobject.ErrNotFound
}

func (localStore) Exists(_ context.Context, key string) (bool, error) {
	fullPath, err := storageobject.SafeLocalPath(key)
	if err != nil {
		return false, err
	}
	_, err = os.Stat(fullPath)
	if !errors.Is(err, os.ErrNotExist) {
		return err == nil, err
	}
	return false, verifyLocalRoot(fullPath)
}

// verifyLocalRoot tells a missing file from a volume that is not mounted, which
// leaves the top directory of fullPath missing or empty. Thumbnails need no such
// proof: a restored backup can lack them, and they are derived from the main file.
func verifyLocalRoot(fullPath string) error {
	if strings.HasPrefix(fullPath, localThumbnailRoot) {
		return nil
	}
	root, _, nested := strings.Cut(fullPath, string(filepath.Separator))
	if !nested {
		root = "."
	}
	dir, err := os.Open(root)
	if err != nil {
		return fmt.Errorf("storage directory is unavailable: %w", err)
	}
	defer dir.Close()
	if _, err := dir.Readdirnames(1); err != nil {
		return fmt.Errorf("storage directory is empty or unreadable: %w", err)
	}
	return nil
}

func (localStore) TestConnection(_ context.Context) (string, error) {
	if err := os.MkdirAll("uploads", 0755); err != nil {
		return "", err
	}
	file, err := os.CreateTemp("uploads", ".oneimg-storage-test-*")
	if err != nil {
		return "", err
	}
	name := file.Name()
	defer os.Remove(name)
	if _, err := file.WriteString("oneimg storage test"); err != nil {
		_ = file.Close()
		return "", err
	}
	if err := file.Close(); err != nil {
		return "", err
	}
	return "local storage is writable", nil
}

func (localStore) OpenMedia(_ context.Context, req MediaRequest) (*MediaResult, error) {
	fullPath, err := storageobject.SafeLocalPath(req.Key)
	if err != nil {
		return nil, err
	}

	file, err := os.Open(fullPath)
	if os.IsNotExist(err) {
		return &MediaResult{StatusCode: http.StatusNotFound, ContentLength: -1, Detail: "文件不存在"}, nil
	} else if os.IsPermission(err) {
		return &MediaResult{StatusCode: http.StatusForbidden, ContentLength: -1, Detail: "文件不可访问", Err: err}, nil
	} else if err != nil {
		return &MediaResult{StatusCode: http.StatusInternalServerError, ContentLength: -1, Detail: "文件状态验证失败", Err: err}, nil
	}

	fileInfo, err := file.Stat()
	if err != nil {
		_ = file.Close()
		return &MediaResult{StatusCode: http.StatusInternalServerError, ContentLength: -1, Detail: "文件状态验证失败", Err: err}, nil
	}
	if fileInfo.IsDir() {
		_ = file.Close()
		return &MediaResult{StatusCode: http.StatusForbidden, ContentLength: -1, Detail: "文件不可访问", Err: syscall.EISDIR}, nil
	}

	raw := effectiveRange(req, "", fileInfo.ModTime().UTC().Format(http.TimeFormat))
	if _, _, _, err := SingleRange(raw, fileInfo.Size()); err != nil {
		_ = file.Close()
		return &MediaResult{
			StatusCode:    http.StatusRequestedRangeNotSatisfiable,
			ContentLength: -1,
			ContentRange:  fmt.Sprintf("bytes */%d", fileInfo.Size()),
		}, nil
	}

	return &MediaResult{
		File:          file,
		FileInfo:      fileInfo,
		StatusCode:    http.StatusOK,
		ContentLength: fileInfo.Size(),
	}, nil
}

func (localStore) Close() error { return nil }
