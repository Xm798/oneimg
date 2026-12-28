package media

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"oneimg/backend/config"
	"oneimg/backend/database"
	"oneimg/backend/models"
	"oneimg/internal/testdb"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	awss3 "github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/gin-gonic/gin"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func TestLocalMediaNosniffEmptyMIMEAndErrorCaching(t *testing.T) {
	gin.SetMode(gin.TestMode)
	t.Chdir(t.TempDir())
	content := []byte("0123456789")
	if err := os.WriteFile("photo.bin", content, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir("subdir", 0700); err != nil {
		t.Fatal(err)
	}

	t.Run("empty MIME falls back to octet-stream with nosniff and long cache on 200", func(t *testing.T) {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodGet, "/photo.bin", nil)
		proxyLocalFile(c, "photo.bin", "   ")
		c.Writer.WriteHeaderNow()
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d", w.Code)
		}
		if got := w.Header().Get("Content-Type"); got != "application/octet-stream" {
			t.Fatalf("Content-Type = %q, want application/octet-stream", got)
		}
		if got := w.Header().Get("X-Content-Type-Options"); got != "nosniff" {
			t.Fatalf("X-Content-Type-Options = %q, want nosniff", got)
		}
		if got := w.Header().Get("Cache-Control"); got != "public, max-age=31536000" {
			t.Fatalf("Cache-Control = %q, want public, max-age=31536000", got)
		}
	})

	t.Run("non-SVG 206 and 304 include nosniff and long cache", func(t *testing.T) {
		w206 := httptest.NewRecorder()
		c206, _ := gin.CreateTestContext(w206)
		c206.Request = httptest.NewRequest(http.MethodGet, "/photo.bin", nil)
		c206.Request.Header.Set("Range", "bytes=0-3")
		proxyLocalFile(c206, "photo.bin", "image/png")
		c206.Writer.WriteHeaderNow()
		if w206.Code != http.StatusPartialContent || w206.Header().Get("X-Content-Type-Options") != "nosniff" || w206.Header().Get("Cache-Control") != "public, max-age=31536000" {
			t.Fatalf("206 status=%d headers=%v", w206.Code, w206.Header())
		}

		w304 := httptest.NewRecorder()
		c304, _ := gin.CreateTestContext(w304)
		c304.Request = httptest.NewRequest(http.MethodGet, "/photo.bin", nil)
		c304.Request.Header.Set("If-Modified-Since", time.Now().Add(time.Hour).UTC().Format(http.TimeFormat))
		proxyLocalFile(c304, "photo.bin", "image/png")
		c304.Writer.WriteHeaderNow()
		if w304.Code != http.StatusNotModified || w304.Header().Get("X-Content-Type-Options") != "nosniff" || w304.Header().Get("Cache-Control") != "public, max-age=31536000" {
			t.Fatalf("304 status=%d headers=%v", w304.Code, w304.Header())
		}
	})

	t.Run("404 403 416 never get long public cache", func(t *testing.T) {
		cases := []struct {
			name   string
			path   string
			rng    string
			status int
		}{
			{name: "404", path: "missing.png", status: http.StatusNotFound},
			{name: "403 dir", path: "subdir", status: http.StatusForbidden},
			{name: "416", path: "photo.bin", rng: "bytes=999-", status: http.StatusRequestedRangeNotSatisfiable},
		}
		for _, tc := range cases {
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			c.Request = httptest.NewRequest(http.MethodGet, "/"+tc.path, nil)
			if tc.rng != "" {
				c.Request.Header.Set("Range", tc.rng)
			}
			proxyLocalFile(c, tc.path, "image/png")
			c.Writer.WriteHeaderNow()
			if w.Code != tc.status {
				t.Fatalf("%s: status = %d, want %d", tc.name, w.Code, tc.status)
			}
			if w.Header().Get("X-Content-Type-Options") != "nosniff" {
				t.Fatalf("%s: missing nosniff: %v", tc.name, w.Header())
			}
			if strings.Contains(w.Header().Get("Cache-Control"), "max-age=31536000") {
				t.Fatalf("%s: error response must not be cached long-term: %q", tc.name, w.Header().Get("Cache-Control"))
			}
		}
	})
}

func TestS3ErrorsDoNotCacheLongTerm(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, tc := range []struct {
		name           string
		upstreamStatus int
		wantStatus     int
	}{
		{name: "not found", upstreamStatus: http.StatusNotFound, wantStatus: http.StatusNotFound},
		{name: "upstream 500", upstreamStatus: http.StatusInternalServerError, wantStatus: http.StatusBadGateway},
	} {
		t.Run(tc.name, func(t *testing.T) {
			httpClient := &http.Client{
				Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
					return &http.Response{
						StatusCode: tc.upstreamStatus,
						Header:     make(http.Header),
						Body:       io.NopCloser(strings.NewReader("upstream error")),
						Request:    r,
					}, nil
				}),
			}
			client := awss3.NewFromConfig(
				aws.Config{
					Region:      "us-east-1",
					Credentials: credentials.NewStaticCredentialsProvider("ak", "sk", ""),
					HTTPClient:  httpClient,
				},
				func(o *awss3.Options) {
					o.BaseEndpoint = aws.String("https://s3.invalid")
					o.UsePathStyle = true
				},
			)
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			c.Request = httptest.NewRequest(http.MethodGet, "/uploads/a.png", nil)
			proxyS3File(c, "uploads/a.png", "image/png", 0, models.Buckets{Type: "s3", Config: map[string]any{"s3_bucket": "bucket"}}, client)
			c.Writer.WriteHeaderNow()
			if w.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d", w.Code, tc.wantStatus)
			}
			if w.Header().Get("X-Content-Type-Options") != "nosniff" {
				t.Fatalf("missing nosniff: %v", w.Header())
			}
			if strings.Contains(w.Header().Get("Cache-Control"), "max-age=31536000") {
				t.Fatalf("error response cached long-term: %q", w.Header().Get("Cache-Control"))
			}
		})
	}
}

func TestWriteWebDAVMediaResponseErrorsAndSuccess(t *testing.T) {
	gin.SetMode(gin.TestMode)

	for _, tc := range []struct {
		name           string
		path           string
		storedMIME     string
		upstreamStatus int
		upstreamMIME   string
		upstreamBody   string
		wantStatus     int
		wantBody       string
		wantLongCache  bool
	}{
		{
			name: "200 empty mime falls back to octet-stream", path: "/uploads/file.bin", storedMIME: "",
			upstreamStatus: http.StatusOK, upstreamMIME: "text/html", upstreamBody: "rawbytes",
			wantStatus: http.StatusOK, wantBody: "rawbytes", wantLongCache: true,
		},
		{
			name: "304 keeps long cache and empty body", path: "/uploads/photo.png", storedMIME: "image/png",
			upstreamStatus: http.StatusNotModified, upstreamBody: "ignored",
			wantStatus: http.StatusNotModified, wantBody: "", wantLongCache: true,
		},
		{
			name: "403 drops html error body and cache", path: "/uploads/photo.png", storedMIME: "image/png",
			upstreamStatus: http.StatusForbidden, upstreamMIME: "text/html", upstreamBody: "<h1>Forbidden</h1>",
			wantStatus: http.StatusForbidden, wantBody: "",
		},
		{
			name: "404 drops html error body and cache", path: "/uploads/photo.png", storedMIME: "image/png",
			upstreamStatus: http.StatusNotFound, upstreamMIME: "text/html", upstreamBody: "<h1>Not Found</h1>",
			wantStatus: http.StatusNotFound, wantBody: "",
		},
		{
			name: "500 without body or cache", path: "/uploads/photo.png", storedMIME: "image/png",
			upstreamStatus: http.StatusInternalServerError, upstreamMIME: "text/html", upstreamBody: "stack trace",
			wantStatus: http.StatusInternalServerError, wantBody: "",
		},
		{
			name: "416 on legacy svg drops svg policy", path: "/uploads/legacy.svg", storedMIME: "image/webp",
			upstreamStatus: http.StatusRequestedRangeNotSatisfiable, upstreamMIME: "text/plain", upstreamBody: "invalid range",
			wantStatus: http.StatusRequestedRangeNotSatisfiable, wantBody: "",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			c.Request = httptest.NewRequest(http.MethodGet, tc.path, nil)
			hdr := make(http.Header)
			if tc.upstreamMIME != "" {
				hdr.Set("Content-Type", tc.upstreamMIME)
			}
			if tc.upstreamStatus == http.StatusRequestedRangeNotSatisfiable {
				hdr.Set("Content-Range", "bytes */10")
			}
			resp := &http.Response{
				StatusCode:    tc.upstreamStatus,
				Header:        hdr,
				ContentLength: int64(len(tc.upstreamBody)),
				Body:          io.NopCloser(strings.NewReader(tc.upstreamBody)),
			}
			writeWebDAVMediaResponse(c, resp, tc.storedMIME)
			c.Writer.WriteHeaderNow()

			if w.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d", w.Code, tc.wantStatus)
			}
			if w.Body.String() != tc.wantBody {
				t.Fatalf("body = %q, want %q", w.Body.String(), tc.wantBody)
			}
			if w.Header().Get("X-Content-Type-Options") != "nosniff" {
				t.Fatalf("missing nosniff: %v", w.Header())
			}
			hasLongCache := strings.Contains(w.Header().Get("Cache-Control"), "max-age=31536000")
			if hasLongCache != tc.wantLongCache {
				t.Fatalf("Cache-Control = %q, wantLongCache=%v", w.Header().Get("Cache-Control"), tc.wantLongCache)
			}
			if tc.wantStatus >= 400 && (w.Header().Get("Content-Type") != "" || w.Header().Get("Content-Security-Policy") != "" || w.Header().Get("Cache-Control") != "no-store") {
				t.Fatalf("error response keeps media headers: %v", w.Header())
			}
			if tc.storedMIME == "" && tc.wantStatus == http.StatusOK && w.Header().Get("Content-Type") != "application/octet-stream" {
				t.Fatalf("empty MIME Content-Type = %q, want application/octet-stream", w.Header().Get("Content-Type"))
			}
		})
	}
}

func TestWebDAVNonSuccessErrorsDoNotLeakBodyOrCache(t *testing.T) {
	gin.SetMode(gin.TestMode)
	cases := []struct {
		name           string
		upstreamStatus int
		wantStatus     int
	}{
		{name: "403", upstreamStatus: http.StatusForbidden, wantStatus: http.StatusForbidden},
		{name: "404", upstreamStatus: http.StatusNotFound, wantStatus: http.StatusNotFound},
		{name: "416", upstreamStatus: http.StatusRequestedRangeNotSatisfiable, wantStatus: http.StatusRequestedRangeNotSatisfiable},
		{name: "500", upstreamStatus: http.StatusInternalServerError, wantStatus: http.StatusInternalServerError},
		{name: "503", upstreamStatus: http.StatusServiceUnavailable, wantStatus: http.StatusServiceUnavailable},
		{name: "redirect mapped to 502", upstreamStatus: http.StatusFound, wantStatus: http.StatusBadGateway},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/html; charset=utf-8")
				if tc.upstreamStatus == http.StatusRequestedRangeNotSatisfiable {
					w.Header().Set("Content-Range", "bytes */10")
				}
				w.WriteHeader(tc.upstreamStatus)
				_, _ = io.WriteString(w, "<html><body>internal webdav error stack</body></html>")
			}))
			defer upstream.Close()

			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			c.Request = httptest.NewRequest(http.MethodGet, "/uploads/photo.png", nil)
			proxyWebDAVFile(c, "uploads/photo.png", "image/png", 10, models.Buckets{
				Type:   "webdav",
				Config: map[string]any{"webdav_url": upstream.URL},
			})
			c.Writer.WriteHeaderNow()

			if w.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d", w.Code, tc.wantStatus)
			}
			if w.Body.Len() != 0 {
				t.Fatalf("expected empty body on WebDAV error, got %q", w.Body.String())
			}
			if strings.Contains(w.Header().Get("Cache-Control"), "max-age=31536000") {
				t.Fatalf("WebDAV error cached long-term: %q", w.Header().Get("Cache-Control"))
			}
			if strings.HasPrefix(w.Header().Get("Content-Type"), "image/") {
				t.Fatalf("WebDAV error returned image Content-Type: %q", w.Header().Get("Content-Type"))
			}
			if w.Header().Get("X-Content-Type-Options") != "nosniff" {
				t.Fatalf("missing nosniff: %v", w.Header())
			}
		})
	}
}

func TestSelfDomainsAndCheckReferer(t *testing.T) {
	gin.SetMode(gin.TestMode)
	origCfg := config.App
	t.Cleanup(func() { config.App = origCfg })

	request := func(host, forwardedHost string) *gin.Context {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodGet, "/uploads/a.png", nil)
		c.Request.Host = host
		c.Request.Header.Set("X-Forwarded-Host", forwardedHost)
		return c
	}

	t.Run("accepts APP_URL and request host but not X-Forwarded-Host", func(t *testing.T) {
		config.App = &config.Config{AppURL: "https://Images.Example.COM:8443/sub"}
		self := selfDomains(request("internal.local:8080", "attacker.example"))
		for _, referer := range []string{"https://images.example.com/gallery", "http://internal.local:8080/gallery"} {
			if !checkReferer(referer, "allowed.example", self) {
				t.Fatalf("own page %s was rejected", referer)
			}
		}
		if checkReferer("https://attacker.example/page", "allowed.example", self) {
			t.Fatal("X-Forwarded-Host bypassed referer whitelist")
		}
	})

	t.Run("default APP_URL does not lock out the deployed host", func(t *testing.T) {
		config.App = &config.Config{AppURL: "http://localhost:8080"}
		if !checkReferer("https://img.example.org/gallery", "allowed.example", selfDomains(request("img.example.org", ""))) {
			t.Fatal("own gallery was rejected")
		}
	})

	t.Run("normalizes the request host", func(t *testing.T) {
		config.App = &config.Config{AppURL: ""}
		for host, want := range map[string]string{
			"Media.Example.ORG:8080": "media.example.org",
			"[::1]:8080":             "::1",
			"[2001:db8::1]":          "2001:db8::1",
		} {
			if got := selfDomains(request(host, "evil.example")); !slices.Equal(got, []string{want}) {
				t.Fatalf("host %q: selfDomains = %q, want %q", host, got, want)
			}
		}
	})

	t.Run("uppercase whitelist entries match case-insensitively", func(t *testing.T) {
		if !checkReferer("https://example.com/post", "EXAMPLE.COM, Blog.Allowed.ORG", []string{"self.local"}) {
			t.Fatal("uppercase whitelist domain did not match")
		}
		if !checkReferer("https://sub.blog.allowed.org/a", "EXAMPLE.COM, Blog.Allowed.ORG", []string{"self.local"}) {
			t.Fatal("subdomain of uppercase whitelist entry did not match")
		}
		if checkReferer("https://evil-example.com/a", "EXAMPLE.COM", []string{"self.local"}) {
			t.Fatal("suffix spoofing domain matched")
		}
	})
}

func TestImageProxyErrorSafetyAndRefererEnforcement(t *testing.T) {
	gin.SetMode(gin.TestMode)
	origCfg := config.App
	origDB := database.GetDB()
	t.Cleanup(func() {
		config.App = origCfg
		database.SetDB(origDB)
	})

	config.App = &config.Config{
		AppURL:       "https://img.example.com",
		ConfigSecret: "test-config-secret-with-enough-bytes",
	}
	db := testdb.New(t)
	database.SetDB(db)

	if err := db.DB.Create(&models.Settings{
		RefererWhiteEnable: true,
		RefererWhiteList:   "TRUSTED.EXAMPLE",
	}).Error; err != nil {
		t.Fatal(err)
	}

	r2Bucket := models.Buckets{
		Name:   "broken-r2",
		Type:   "r2",
		Config: map[string]any{"r2_endpoint": "https://r2.invalid", "r2_bucket": "b", "r2_access_key": "ak", "r2_secret_key": "enc:v1:corrupted"},
	}
	if err := db.DB.Create(&r2Bucket).Error; err != nil {
		t.Fatal(err)
	}
	images := []models.Image{
		{FileName: "missing-bucket.png", Url: "/uploads/missing-bucket.png", MimeType: "image/png", BucketId: 9999, Storage: "default"},
		{FileName: "broken-r2.png", Url: "/uploads/broken-r2.png", MimeType: "image/png", BucketId: r2Bucket.Id, Storage: "r2"},
		{FileName: "unknown.png", Url: "/uploads/unknown.png", MimeType: "image/png", BucketId: r2Bucket.Id, Storage: "mystery"},
	}
	if err := db.DB.Create(&images).Error; err != nil {
		t.Fatal(err)
	}

	call := func(path, referer, forwardedHost string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodGet, path, nil)
		c.Request.Host = "img.example.com"
		if referer != "" {
			c.Request.Header.Set("Referer", referer)
		}
		if forwardedHost != "" {
			c.Request.Header.Set("X-Forwarded-Host", forwardedHost)
		}
		if !ImageProxy(c) {
			t.Fatalf("expected ImageProxy to handle %s", path)
		}
		return w
	}

	// X-Forwarded-Host must NOT bypass Referer whitelist.
	blocked := call("/uploads/missing-bucket.png", "https://attacker.example/leak", "attacker.example")
	if blocked.Code != http.StatusForbidden {
		t.Fatalf("blocked status = %d, body = %s", blocked.Code, blocked.Body.String())
	}

	// Uppercase whitelist entry allows referer and reaches the missing bucket.
	missingBucket := call("/uploads/missing-bucket.png", "https://trusted.example/page", "")
	if missingBucket.Code != http.StatusInternalServerError {
		t.Fatalf("missing bucket status = %d, body = %s", missingBucket.Code, missingBucket.Body.String())
	}
	var payload mediaProxyError
	if err := json.Unmarshal(missingBucket.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if payload.Status != http.StatusInternalServerError {
		t.Fatalf("missing bucket JSON status = %d, want 500", payload.Status)
	}
	if strings.Contains(missingBucket.Header().Get("Cache-Control"), "max-age=31536000") {
		t.Fatalf("missing bucket cached long-term: %q", missingBucket.Header().Get("Cache-Control"))
	}

	// R2 client init failure must return 500 without leaking raw decrypt/cipher error strings.
	r2Fail := call("/uploads/broken-r2.png", "https://trusted.example/page", "")
	if r2Fail.Code != http.StatusInternalServerError {
		t.Fatalf("r2 fail status = %d, body = %s", r2Fail.Code, r2Fail.Body.String())
	}
	if bytes.Contains(r2Fail.Body.Bytes(), []byte("corrupted")) || bytes.Contains(r2Fail.Body.Bytes(), []byte("base64")) || bytes.Contains(r2Fail.Body.Bytes(), []byte("cipher")) || bytes.Contains(r2Fail.Body.Bytes(), []byte("解密")) {
		t.Fatalf("r2 error leaked internal detail: %s", r2Fail.Body.String())
	}
	if strings.Contains(r2Fail.Header().Get("Cache-Control"), "max-age=31536000") {
		t.Fatalf("r2 fail cached long-term: %q", r2Fail.Header().Get("Cache-Control"))
	}

	// Unsupported storage returns 500 without leaking raw storage type string.
	unsupported := call("/uploads/unknown.png", "https://trusted.example/page", "")
	if unsupported.Code != http.StatusInternalServerError || strings.Contains(unsupported.Body.String(), "mystery") {
		t.Fatalf("unsupported status = %d, body = %s", unsupported.Code, unsupported.Body.String())
	}

	// Dropped buckets table returns 500 without raw DB error.
	if err := db.DB.Migrator().DropTable(&models.Buckets{}); err != nil {
		t.Fatal(err)
	}
	bucketDBErr := call("/uploads/missing-bucket.png", "https://trusted.example/page", "")
	if bucketDBErr.Code != http.StatusInternalServerError || strings.Contains(bucketDBErr.Body.String(), "no such table") {
		t.Fatalf("bucket DB error status = %d, body = %s", bucketDBErr.Code, bucketDBErr.Body.String())
	}

	// Dropped settings table returns 500 without raw DB error.
	if err := db.DB.Migrator().DropTable(&models.Settings{}); err != nil {
		t.Fatal(err)
	}
	settingsDBErr := call("/uploads/missing-bucket.png", "https://trusted.example/page", "")
	if settingsDBErr.Code != http.StatusInternalServerError || strings.Contains(settingsDBErr.Body.String(), "no such table") || strings.Contains(settingsDBErr.Body.String(), "settings") {
		t.Fatalf("settings DB error status = %d, body = %s", settingsDBErr.Code, settingsDBErr.Body.String())
	}
}
