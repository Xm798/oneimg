package storageobject

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/iotest"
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

func TestWriteNewFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "a", "b.txt")
	broken := errors.New("broken body")
	if err := WriteNewFile(path, io.MultiReader(strings.NewReader("part"), iotest.ErrReader(broken))); !errors.Is(err, broken) {
		t.Fatalf("interrupted write: %v", err)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("interrupted write left a file: %v", err)
	}
	if err := WriteNewFile(path, strings.NewReader("first")); err != nil {
		t.Fatal(err)
	}
	if err := WriteNewFile(path, strings.NewReader("second")); !errors.Is(err, ErrConflict) {
		t.Fatalf("existing file: %v, want ErrConflict", err)
	}
	if got, err := os.ReadFile(path); err != nil || string(got) != "first" {
		t.Fatalf("existing file = %q, %v", got, err)
	}
}
