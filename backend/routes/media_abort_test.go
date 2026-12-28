package routes

import (
	"bytes"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"

	"oneimg/backend/models"

	"github.com/gin-gonic/gin"
)

type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestTruncatedStorageReadIsAnIncompleteResponse(t *testing.T) {
	logs := &lockedBuffer{}
	ginOut, ginErr := gin.DefaultWriter, gin.DefaultErrorWriter
	gin.DefaultWriter, gin.DefaultErrorWriter = logs, logs
	log.SetOutput(logs)
	t.Cleanup(func() {
		gin.DefaultWriter, gin.DefaultErrorWriter = ginOut, ginErr
		log.SetOutput(os.Stderr)
	})
	router, system := passkeyRouter(t)

	partial := strings.Repeat("x", 8<<10)
	storage := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "sized.png") {
			w.Header().Set("Content-Length", "20000")
		}
		if r.Method == http.MethodHead {
			return
		}
		_, _ = io.WriteString(w, partial)
		w.(http.Flusher).Flush()
		if !strings.HasSuffix(r.URL.Path, "whole.png") {
			panic(http.ErrAbortHandler)
		}
	}))
	defer storage.Close()
	buckets := []models.Buckets{
		{Id: 101, Name: "dav", Type: "webdav", Config: map[string]any{"webdav_url": storage.URL}},
		{Id: 102, Name: "s3", Type: "s3", Config: map[string]any{"s3_endpoint": storage.URL, "s3_bucket": "b", "s3_access_key": "ak", "s3_secret_key": "sk"}},
	}
	for _, bucket := range buckets {
		if err := system.Database.DB.Create(&bucket).Error; err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{"chunked.png", "sized.png", "whole.png"} {
			url := "/uploads/" + bucket.Type + "/" + name
			if err := system.Database.DB.Create(&models.Image{Url: url, FileName: name, MimeType: "image/png", Storage: bucket.Type, BucketId: bucket.Id, Width: 1, Height: 1}).Error; err != nil {
				t.Fatal(err)
			}
		}
	}

	for _, major := range []int{1, 2} {
		server := httptest.NewUnstartedServer(router)
		server.EnableHTTP2 = major == 2
		server.Config.ErrorLog = log.New(logs, "", 0)
		server.StartTLS()
		defer server.Close()
		for _, bucket := range buckets {
			for _, name := range []string{"chunked.png", "sized.png", "whole.png"} {
				path := "/uploads/" + bucket.Type + "/" + name
				t.Run(strings.Join([]string{"http", string(rune('0' + major)), path}, " "), func(t *testing.T) {
					req, _ := http.NewRequest(http.MethodGet, server.URL+path, nil)
					req.Header.Set("Cookie", "private=cookie-value")
					res, err := server.Client().Do(req)
					if err != nil {
						t.Fatal(err)
					}
					body, readErr := io.ReadAll(res.Body)
					_ = res.Body.Close()
					if res.StatusCode != http.StatusOK || res.ProtoMajor != major {
						t.Fatalf("status %d over %s", res.StatusCode, res.Proto)
					}
					complete := name == "whole.png"
					if (readErr == nil) != complete {
						t.Fatalf("read %d bytes with error %v, want complete=%v", len(body), readErr, complete)
					}
				})
			}
		}
		// Close waits for the handlers, so their log lines are complete below.
		server.Close()
	}

	output := logs.String()
	for text, want := range map[string]int{"media_error": 8, `"/uploads/`: 12, "goroutine": 0, "panic": 0, "abort Handler": 0, "cookie-value": 0} {
		if got := strings.Count(output, text); got != want {
			t.Errorf("log contains %q %d times, want %d:\n%s", text, got, want, output)
		}
	}
}
