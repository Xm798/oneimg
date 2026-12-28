package storageobject

import (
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

	absBase, err := filepath.Abs(".")
	if err != nil {
		return "", err
	}
	absTarget, err := filepath.Abs(rel)
	if err != nil {
		return "", ErrInvalidPath
	}
	relCheck, err := filepath.Rel(absBase, absTarget)
	if err != nil || relCheck == "." || relCheck == ".." || strings.HasPrefix(relCheck, ".."+string(filepath.Separator)) {
		return "", ErrInvalidPath
	}
	return rel, nil
}

func hasWindowsDrivePrefix(s string) bool {
	if len(s) < 2 || s[1] != ':' {
		return false
	}
	c := s[0]
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
}
