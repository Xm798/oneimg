package storage

import (
	"errors"
	"path/filepath"
	"testing"

	"oneimg/backend/models"
	"oneimg/backend/utils/storageobject"
)

func TestPhysicalIdentityStrings(t *testing.T) {
	t.Chdir(t.TempDir())
	cwd, err := filepath.Abs(".")
	if err != nil {
		t.Fatal(err)
	}
	s3 := map[string]any{"s3_endpoint": " HTTPS://Obj.Example.test:443/base/ ", "s3_bucket": "Media"}
	r2 := map[string]any{"r2_endpoint": "http://[2001:DB8::1]:80", "r2_bucket": "media"}
	for _, tc := range []struct {
		storageType string
		config      map[string]any
		key, want   string
	}{
		{"default", nil, "/uploads//2026/./a.png", "local:" + cwd + "/uploads/2026/a.png"},
		{"default", nil, `thumbnails\a.webp`, "local:" + cwd + "/data/thumbnails/a.webp"},
		{"s3", s3, "/uploads/a.png", "object:https://obj.example.test/base/Media/uploads/a.png"},
		{"s3", s3, "//a//./b.png", "object:https://obj.example.test/base/Media//a//./b.png"},
		{"r2", r2, "a.png", "object:http://[2001:db8::1]/media/a.png"},
		{"b2", map[string]any{"b2_endpoint": "https://s3.us-west-004.backblazeb2.com", "b2_bucket": "media"}, "a.png", "object:https://s3.us-west-004.backblazeb2.com/media/a.png"},
		{"webdav", map[string]any{"webdav_url": "https://Dav.example.test:8443//dav//sub/"}, `\a//b.png`, "webdav:https://dav.example.test:8443/dav/sub/a/b.png"},
		{"webdav", map[string]any{"webdav_url": "http://dav.example.test"}, "/a.png", "webdav:http://dav.example.test/a.png"},
		{"ftp", map[string]any{"ftp_host": "FTP.example.test"}, "/uploads/a.png", "ftp:ftp.example.test:21/uploads/a.png"},
		{"ftp", map[string]any{"ftp_host": "[2001:DB8::1]", "ftp_port": 2121}, `a\b.png`, "ftp:[2001:db8::1]:2121/a/b.png"},
	} {
		got, err := PhysicalIdentity(models.Buckets{Type: tc.storageType, Config: tc.config}, tc.key)
		if err != nil || got != tc.want {
			t.Errorf("%s %q = (%q, %v), want %q", tc.storageType, tc.key, got, err, tc.want)
		}
	}
	for _, bucket := range []models.Buckets{
		{Type: "s3", Config: map[string]any{"s3_endpoint": "https://obj.example.test"}},
		{Type: "r2", Config: map[string]any{"r2_bucket": "media"}},
		{Type: "webdav"}, {Type: "ftp"}, {Type: "telegram"},
	} {
		if got, err := PhysicalIdentity(bucket, "/a.png"); err == nil {
			t.Errorf("%s without a location = %q, want an error", bucket.Type, got)
		}
	}
}

// Keys come from records of every past version, so each backend has to keep
// accepting exactly these.
func TestObjectKeyValidationPerBackend(t *testing.T) {
	configs := map[string]map[string]any{
		"default": nil,
		"s3":      {"s3_endpoint": "https://x.test", "s3_bucket": "b"},
		"webdav":  {"webdav_url": "https://x.test"},
		"ftp":     {"ftp_host": "x.test"},
	}
	all := []string{"default", "s3", "webdav", "ftp"}
	for _, tc := range []struct {
		key      string
		accepted []string
	}{
		{"a.png", all}, {"/a.png", all}, {`\a.png`, all}, {"a//b.png", all}, {"./a.png", all}, {"a/", all}, {" a.png", all}, {"a..b.png", all},
		{"", nil}, {"/", nil}, {".", nil}, {"/.", nil}, {"..", nil}, {"a/../b", nil}, {`a\..\b`, nil}, {"a\x00", nil},
		{"   ", []string{"webdav"}},
		{"//", []string{"s3"}}, {"./", []string{"s3"}}, {"/./", []string{"s3"}}, {`\`, []string{"s3"}},
		{"C:/a.png", []string{"s3", "webdav", "ftp"}}, {`\\host\a.png`, []string{"s3", "webdav", "ftp"}},
	} {
		for _, storageType := range all {
			_, err := PhysicalIdentity(models.Buckets{Type: storageType, Config: configs[storageType]}, tc.key)
			want := false
			for _, accepted := range tc.accepted {
				want = want || accepted == storageType
			}
			if (err == nil) != want || (err != nil && !errors.Is(err, storageobject.ErrInvalidPath)) {
				t.Errorf("%s key %q: err = %v, want accepted=%v", storageType, tc.key, err, want)
			}
		}
	}
}
