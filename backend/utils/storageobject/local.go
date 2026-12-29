package storageobject

import (
	"errors"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
)

// SafeLocalPath validates a storage object key and resolves it to a safe relative path
// inside the working directory, rejecting traversal segments, NUL bytes, and drive letters.
func SafeLocalPath(key string) (string, error) {
	if strings.TrimSpace(key) == "" || strings.ContainsRune(key, 0) {
		return "", ErrInvalidPath
	}
	if strings.HasPrefix(key, `\\`) || filepath.VolumeName(key) != "" {
		return "", ErrInvalidPath
	}
	slashed := strings.ReplaceAll(key, `\`, "/")
	if hasWindowsDrivePrefix(slashed) {
		return "", ErrInvalidPath
	}
	for _, seg := range strings.Split(slashed, "/") {
		if seg == ".." {
			return "", ErrInvalidPath
		}
	}
	trimmed := strings.TrimLeft(slashed, "/")
	if trimmed == "" || hasWindowsDrivePrefix(trimmed) {
		return "", ErrInvalidPath
	}
	clean := path.Clean(trimmed)
	if clean == "" || clean == "." || clean == ".." || strings.HasPrefix(clean, "../") {
		return "", ErrInvalidPath
	}

	var rel string
	if strings.HasPrefix(clean, "thumbnails/") {
		rel = filepath.Join("data", filepath.FromSlash(clean))
	} else {
		rel = filepath.FromSlash(clean)
	}

	if !filepath.IsLocal(rel) {
		return "", ErrInvalidPath
	}
	return rel, nil
}

// WriteNewFile creates path and its directories. It returns ErrConflict and leaves
// the file alone when path exists, and removes a file that it could not complete.
func WriteNewFile(path string, body io.Reader) error {
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return err
	}
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0644)
	if errors.Is(err, os.ErrExist) {
		return ErrConflict
	}
	if err != nil {
		return err
	}
	_, err = io.Copy(file, body)
	if closeErr := file.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		_ = os.Remove(path)
	}
	return err
}

func hasWindowsDrivePrefix(s string) bool {
	if len(s) < 2 || s[1] != ':' {
		return false
	}
	c := s[0]
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
}
