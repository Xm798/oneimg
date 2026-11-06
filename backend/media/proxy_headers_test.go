package media

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	awss3 "github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/gin-gonic/gin"
	"oneimg/backend/models"
)

func fakeS3(t *testing.T, handler http.HandlerFunc) *awss3.Client {
	t.Helper()
	upstream := httptest.NewServer(handler)
	t.Cleanup(upstream.Close)
	return awss3.NewFromConfig(aws.Config{Region: "us-east-1", Credentials: credentials.NewStaticCredentialsProvider("test", "test-only", "")}, func(o *awss3.Options) {
		o.BaseEndpoint, o.UsePathStyle = aws.String(upstream.URL), true
	})
}

func serveBytes(name string, data []byte) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(w, r, name, time.Time{}, bytes.NewReader(data))
	}
}

func TestMediaEmptyMIMEServedAsOctetStream(t *testing.T) {
	t.Chdir(t.TempDir())
	for _, body := range []string{"<html><script>alert(1)</script></html>", `<?xml version="1.0"?><x:script xmlns:x="http://www.w3.org/1999/xhtml">alert(1)</x:script>`} {
		if err := os.WriteFile("legacy", []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		client := fakeS3(t, serveBytes("legacy", []byte(body)))
		for _, storage := range []string{"default", "s3"} {
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			c.Request = httptest.NewRequest(http.MethodGet, "/legacy", nil)
			if storage == "default" {
				proxyLocalFile(c, "legacy", "")
			} else {
				proxyS3File(c, "legacy", "", 0, models.Buckets{Type: "s3", Config: map[string]any{"s3_bucket": "test"}}, client)
			}
			c.Writer.WriteHeaderNow()
			if w.Code != http.StatusOK || w.Header().Get("Content-Type") != "application/octet-stream" || w.Header().Get("X-Content-Type-Options") != "nosniff" {
				t.Fatalf("%s %q: %d %v", storage, body[:6], w.Code, w.Header())
			}
		}
	}
}

func TestMediaEmptyMIMESVGStillSVG(t *testing.T) {
	t.Chdir(t.TempDir())
	svg := []byte(`<svg xmlns="http://www.w3.org/2000/svg"/>`)
	if err := os.WriteFile("legacy.svg", svg, 0o600); err != nil {
		t.Fatal(err)
	}
	client := fakeS3(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/svg+xml")
		serveBytes("legacy", svg)(w, r)
	})
	for _, storage := range []string{"default", "s3"} {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		if storage == "default" {
			c.Request = httptest.NewRequest(http.MethodGet, "/legacy.svg", nil)
			proxyLocalFile(c, "legacy.svg", "")
		} else {
			c.Request = httptest.NewRequest(http.MethodGet, "/legacy", nil)
			proxyS3File(c, "legacy", "", 0, models.Buckets{Type: "s3", Config: map[string]any{"s3_bucket": "test"}}, client)
		}
		c.Writer.WriteHeaderNow()
		if w.Code != http.StatusOK || w.Header().Get("Content-Type") != "image/svg+xml" || w.Header().Get("Content-Security-Policy") == "" {
			t.Fatalf("%s: %d %v", storage, w.Code, w.Header())
		}
	}
}

func TestMediaNosniffOnAllTypes(t *testing.T) {
	t.Chdir(t.TempDir())
	data := []byte("0123456789")
	for _, tt := range []struct {
		file, mime, byteRange string
		status                int
	}{
		{"a.png", "image/png", "", 200},
		{"a.webp", "image/webp", "", 200},
		{"a.mp4", "video/mp4", "", 200},
		{"a.mp4", "video/mp4", "bytes=2-5", 206},
	} {
		if err := os.WriteFile(tt.file, data, 0o600); err != nil {
			t.Fatal(err)
		}
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodGet, "/"+tt.file, nil)
		c.Request.Header.Set("Range", tt.byteRange)
		proxyLocalFile(c, tt.file, tt.mime)
		c.Writer.WriteHeaderNow()
		if w.Code != tt.status || w.Header().Get("X-Content-Type-Options") != "nosniff" || w.Header().Get("Content-Type") != tt.mime {
			t.Fatalf("%+v: %d %v", tt, w.Code, w.Header())
		}
	}
}
