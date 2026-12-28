package media

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"oneimg/backend/models"
	"oneimg/backend/storage"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

const logSecret = "never-log-this"

func serveBucket(t *testing.T, ctx context.Context, bucket models.Buckets) *httptest.ResponseRecorder {
	t.Helper()
	gin.SetMode(gin.TestMode)
	store, err := storage.DefaultFactory.Open(bucket)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, "/uploads/a.png", nil).WithContext(ctx)
	serveMediaStore(c, store, 7, "/uploads/a.png", "image/png")
	c.Writer.WriteHeaderNow()
	return w
}

func httpBuckets(endpoint string) []models.Buckets {
	return []models.Buckets{
		{Type: "s3", Config: map[string]any{"s3_endpoint": endpoint, "s3_bucket": logSecret, "s3_access_key": logSecret, "s3_secret_key": logSecret}},
		{Type: "webdav", Config: map[string]any{"webdav_url": strings.Replace(endpoint, "://", "://user:"+logSecret+"@", 1) + "/?token=" + logSecret, "webdav_user": "user", "webdav_pass": logSecret}},
	}
}

func assertFailureLog(t *testing.T, line, backend, cause string) {
	t.Helper()
	for _, want := range []string{"media_error code=media_read", "backend=" + backend, "bucket_id=7", "cause=", cause} {
		if !strings.Contains(line, want) {
			t.Fatalf("log lacks %q: %q", want, line)
		}
	}
	for _, leak := range []string{logSecret, "127.0.0.1", "://"} {
		if strings.Contains(line, leak) {
			t.Fatalf("log contains %q: %q", leak, line)
		}
	}
}

func TestStorageReadFailureCauseIsLoggedNotServed(t *testing.T) {
	denied := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = io.WriteString(w, "<Error><Code>AccessDenied</Code><Message>"+logSecret+"</Message></Error>")
	}))
	defer denied.Close()
	gone := httptest.NewServer(http.NotFoundHandler())
	gone.Close()
	for _, tc := range []struct {
		name, endpoint, cause string
		status                int
	}{
		{"denied", denied.URL, "HTTP 403", http.StatusForbidden},
		{"unreachable", gone.URL, "connection refused", http.StatusBadGateway},
	} {
		for _, bucket := range httpBuckets(tc.endpoint) {
			t.Run(tc.name+" "+bucket.Type, func(t *testing.T) {
				logs := captureLog(t)
				w := serveBucket(t, context.Background(), bucket)
				if w.Code != tc.status || w.Body.Len() != 0 || w.Header().Get("Cache-Control") != "no-store" {
					t.Fatalf("got %d %v %q", w.Code, w.Header(), w.Body.String())
				}
				assertFailureLog(t, logs.String(), bucket.Type, tc.cause)
			})
		}
	}
}

func TestMissingObjectIsNotLoggedAsStorageFailure(t *testing.T) {
	upstream := httptest.NewServer(http.NotFoundHandler())
	defer upstream.Close()
	for _, bucket := range httpBuckets(upstream.URL) {
		logs := captureLog(t)
		if w := serveBucket(t, context.Background(), bucket); w.Code != http.StatusNotFound || logs.Len() != 0 {
			t.Fatalf("%s: status %d, log %q", bucket.Type, w.Code, logs.String())
		}
	}
}

func TestReadFailureAfterHeadersIsLogged(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", "10")
		_, _ = io.WriteString(w, "01234")
	}))
	defer upstream.Close()
	for _, bucket := range httpBuckets(upstream.URL) {
		t.Run(bucket.Type, func(t *testing.T) {
			logs := captureLog(t)
			if w := serveBucket(t, context.Background(), bucket); w.Code != http.StatusOK {
				t.Fatalf("status = %d", w.Code)
			}
			assertFailureLog(t, logs.String(), bucket.Type, "unexpected EOF")
		})
	}
}

func stallingFTPBucket(t *testing.T, stalled chan<- struct{}) models.Buckets {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		reply := func(line string) { _, _ = fmt.Fprintf(conn, "%s\r\n", line) }
		reply("220 ready")
		for scanner := bufio.NewScanner(conn); scanner.Scan(); {
			switch command, _, _ := strings.Cut(scanner.Text(), " "); command {
			case "USER":
				reply("331 password required")
			case "PASS":
				reply("230 logged in")
			case "SIZE":
				stalled <- struct{}{}
			default:
				reply("200 OK")
			}
		}
	}()
	return models.Buckets{Type: "ftp", Config: map[string]any{
		"ftp_host": "127.0.0.1", "ftp_port": listener.Addr().(*net.TCPAddr).Port, "ftp_user": "test", "ftp_pass": logSecret,
	}}
}

func TestClientDisconnectIsNotLoggedAsStorageFailure(t *testing.T) {
	stalled := make(chan struct{}, 8)
	beforeHeaders := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		stalled <- struct{}{}
		<-r.Context().Done()
	}))
	defer beforeHeaders.Close()
	midBody := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "10")
		if r.Method == http.MethodHead {
			return
		}
		_, _ = io.WriteString(w, "01234")
		w.(http.Flusher).Flush()
		stalled <- struct{}{}
		<-r.Context().Done()
	}))
	defer midBody.Close()

	cases := map[string]models.Buckets{"before headers ftp": stallingFTPBucket(t, stalled)}
	for name, server := range map[string]*httptest.Server{"before headers ": beforeHeaders, "mid body ": midBody} {
		for _, bucket := range httpBuckets(server.URL) {
			cases[name+bucket.Type] = bucket
		}
	}
	for name, bucket := range cases {
		t.Run(name, func(t *testing.T) {
			logs := captureLog(t)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan struct{})
			go func() { defer close(done); serveBucket(t, ctx, bucket) }()
			<-stalled
			cancel()
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("request did not end after the client disconnected")
			}
			if logs.Len() != 0 {
				t.Fatalf("disconnect logged as a failure: %q", logs.String())
			}
		})
	}
}

func TestErrorsWithoutBodyAreNoStore(t *testing.T) {
	gin.SetMode(gin.TestMode)
	t.Chdir(t.TempDir())
	for _, name := range []string{"a.png", "a.svg"} {
		if err := os.WriteFile(name, []byte("0123456789"), 0o600); err != nil {
			t.Fatal(err)
		}
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodGet, "/"+name, nil)
		c.Request.Header.Set("If-Match", `"other"`)
		proxyLocalFile(c, name, "image/png")
		c.Writer.WriteHeaderNow()
		if w.Code != http.StatusPreconditionFailed || w.Header().Get("Cache-Control") != "no-store" || w.Header().Get("Content-Security-Policy") != "" {
			t.Fatalf("%s: %d %v", name, w.Code, w.Header())
		}
	}

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/a.png", nil)
	if AllowReadMethod(c) {
		t.Fatal("POST accepted")
	}
	c.Writer.WriteHeaderNow()
	if w.Code != http.StatusMethodNotAllowed || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("405: %d %v", w.Code, w.Header())
	}
}

func TestLocalReadFailureAbortsConnection(t *testing.T) {
	gin.SetMode(gin.TestMode)
	name := filepath.Join(t.TempDir(), "a.png")
	if err := os.WriteFile(name, []byte("0123456789"), 0o600); err != nil {
		t.Fatal(err)
	}
	router := gin.New()
	router.Use(AbortTruncated(), gin.RecoveryWithWriter(io.Discard))
	router.GET("/a.png", func(c *gin.Context) {
		// Reading a write-only descriptor fails.
		file, err := os.OpenFile(name, os.O_WRONLY, 0)
		if err != nil {
			t.Error(err)
			return
		}
		info, _ := file.Stat()
		writeMediaResult(c, "default", 7, &storage.MediaResult{File: file, FileInfo: info, StatusCode: http.StatusOK}, "image/png")
	})
	logs := captureLog(t)
	server := httptest.NewServer(router)
	defer server.Close()
	res, err := http.Get(server.URL + "/a.png")
	if err == nil {
		_, err = io.ReadAll(res.Body)
		_ = res.Body.Close()
	}
	server.Close()
	if err == nil {
		t.Fatal("failed read reached the client as a complete response")
	}
	assertFailureLog(t, logs.String(), "default", "bad file descriptor")
}

func TestDisconnectDuringLookupIsNotLoggedAsFailure(t *testing.T) {
	for _, table := range []string{"settings", "buckets"} {
		t.Run(table, func(t *testing.T) {
			db := mediaDB(t)
			for _, row := range []any{
				&models.Buckets{Id: 7, Name: "local", Type: "default"},
				&models.Image{Url: "/uploads/a.png", FileName: "a", MimeType: "image/png", Storage: "default", BucketId: 7, Width: 1, Height: 1},
			} {
				if err := db.DB.Create(row).Error; err != nil {
					t.Fatal(err)
				}
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if err := db.DB.Callback().Query().Before("gorm:query").Register("disconnect", func(tx *gorm.DB) {
				if tx.Statement.Table == table {
					cancel()
				}
			}); err != nil {
				t.Fatal(err)
			}
			logs := captureLog(t)
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			c.Request = httptest.NewRequest(http.MethodGet, "/uploads/a.png", nil).WithContext(ctx)
			if !ImageProxy(c) {
				t.Fatal("request not handled")
			}
			c.Writer.WriteHeaderNow()
			if ctx.Err() == nil {
				t.Fatal("lookup did not run")
			}
			if w.Code != statusClientClosedRequest || w.Body.Len() != 0 || logs.Len() != 0 {
				t.Fatalf("status %d, body %q, log %q", w.Code, w.Body.String(), logs.String())
			}
		})
	}
}
