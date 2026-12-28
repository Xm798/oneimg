package storageobject

import (
	"errors"
	"path/filepath"
	"testing"
)

func TestSafeLocalPath(t *testing.T) {
	t.Chdir(t.TempDir())

	validCases := []struct {
		key  string
		want string
	}{
		{key: "uploads/2026/a.png", want: filepath.Join("uploads", "2026", "a.png")},
		{key: "/uploads/2026/a.png", want: filepath.Join("uploads", "2026", "a.png")},
		{key: "/thumbnails/a.webp", want: filepath.Join("data", "thumbnails", "a.webp")},
		{key: "thumbnails/2026/07/a.webp", want: filepath.Join("data", "thumbnails", "2026", "07", "a.webp")},
		{key: "/custom/photo.png", want: filepath.Join("custom", "photo.png")},
		{key: "sample.mp4", want: "sample.mp4"},
		{key: "///uploads//2026//a.png", want: filepath.Join("uploads", "2026", "a.png")},
	}
	for _, tc := range validCases {
		got, err := SafeLocalPath(tc.key)
		if err != nil {
			t.Fatalf("SafeLocalPath(%q) unexpected error: %v", tc.key, err)
		}
		if got != tc.want {
			t.Fatalf("SafeLocalPath(%q) = %q, want %q", tc.key, got, tc.want)
		}
	}

	invalidKeys := []string{
		"",
		"   ",
		"/",
		"///",
		".",
		"/.",
		"./",
		"..",
		"/..",
		"../etc/passwd",
		"/../etc/passwd",
		"uploads/../../etc/passwd",
		"uploads/../uploads/a.png",
		`a\..\b`,
		`..\secret.txt`,
		"uploads/a\x00.png",
		"C:\\Windows\\win.ini",
		"C:/Windows/win.ini",
		"/C:/Windows/win.ini",
		"c:relative.png",
		`\\server\share\file.png`,
	}
	for _, key := range invalidKeys {
		got, err := SafeLocalPath(key)
		if !errors.Is(err, ErrInvalidPath) {
			t.Fatalf("SafeLocalPath(%q) = (%q, %v), want ErrInvalidPath", key, got, err)
		}
	}
}
