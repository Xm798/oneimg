package storage

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"oneimg/backend/models"
	"oneimg/backend/utils/storageobject"
)

const (
	contractKey     = "/uploads/2026/contract.png"
	contractPayload = "0123456789abcdefghij"
)

type readFailure struct {
	name   string
	inject func(t *testing.T, key string)
	status int
	cause  string
}

// contractBackend describes one storage type and the behavior in which it
// legitimately differs from the others.
type contractBackend struct {
	bucket            models.Buckets
	missingStatus     int
	deleteMissing     error
	notModifiedStatus int
	// loseWriteResponse makes the next write take effect without an answer.
	loseWriteResponse func()
	readFailures      []readFailure
}

// fetchMedia returns what a client would receive; local files go through
// http.ServeContent exactly as the media proxy serves them.
func fetchMedia(t *testing.T, store Store, req MediaRequest) (*MediaResult, string) {
	t.Helper()
	if req.Method == "" {
		req.Method = http.MethodGet
	}
	res, err := store.OpenMedia(context.Background(), req)
	if err != nil {
		t.Fatalf("OpenMedia(%+v): %v", req, err)
	}
	if res.File != nil {
		defer res.File.Close()
		r := httptest.NewRequest(req.Method, "/media", nil)
		for name, value := range map[string]string{"Range": req.ByteRange, "If-Range": req.IfRange, "If-None-Match": req.IfNoneMatch} {
			if value != "" {
				r.Header.Set(name, value)
			}
		}
		w := httptest.NewRecorder()
		http.ServeContent(w, r, "media.png", res.FileInfo.ModTime(), res.File)
		length, _ := strconv.ParseInt(w.Header().Get("Content-Length"), 10, 64)
		return &MediaResult{StatusCode: w.Code, ContentLength: length, ContentRange: w.Header().Get("Content-Range"), LastModified: w.Header().Get("Last-Modified")}, w.Body.String()
	}
	if res.Body == nil {
		return res, ""
	}
	body, err := io.ReadAll(res.Body)
	if closeErr := res.Body.Close(); err != nil || closeErr != nil {
		t.Fatalf("read body: %v, close: %v", err, closeErr)
	}
	return res, string(body)
}

func runStoreContractSuite(t *testing.T, backend contractBackend) {
	t.Helper()
	ctx := context.Background()
	store, err := DefaultFactory.Open(backend.bucket)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	key, size := contractKey, int64(len(contractPayload))

	if msg, err := store.TestConnection(ctx); err != nil || msg == "" {
		t.Fatalf("TestConnection() = (%q, %v), want non-empty message and nil error", msg, err)
	}
	if err := store.Create(ctx, key, strings.NewReader(contractPayload), "image/png"); err != nil {
		t.Fatalf("Create: %v", err)
	}
	if err := store.Create(ctx, key, strings.NewReader("overwrite-attempt"), "image/png"); !errors.Is(err, storageobject.ErrConflict) || errors.Is(err, storageobject.ErrOutcomeUncertain) {
		t.Fatalf("duplicate Create = %v, want only ErrConflict", err)
	}

	full, body := fetchMedia(t, store, MediaRequest{Key: key})
	if full.StatusCode != http.StatusOK || body != contractPayload || full.ContentLength != size || full.Err != nil {
		t.Fatalf("GET = %+v body %q", full, body)
	}
	validator := full.ETag
	if validator == "" {
		validator = full.LastModified
	}
	matchedStatus, matchedBody := http.StatusPartialContent, "34567"
	if validator == "" {
		validator = `"unverifiable"`
		matchedStatus, matchedBody = http.StatusOK, contractPayload
	}
	const stale = `"stale"`
	for _, tc := range []struct {
		name         string
		req          MediaRequest
		status       int
		body         string
		contentRange string
		length       int64
	}{
		{"head", MediaRequest{Method: http.MethodHead}, 200, "", "", size},
		{"range", MediaRequest{ByteRange: "bytes=3-7"}, 206, "34567", "bytes 3-7/20", 5},
		{"suffix range", MediaRequest{ByteRange: "bytes=-4"}, 206, "ghij", "bytes 16-19/20", 4},
		{"unsatisfiable range", MediaRequest{ByteRange: "bytes=999-"}, 416, "", "bytes */20", -1},
		{"If-Range matches", MediaRequest{ByteRange: "bytes=3-7", IfRange: validator}, matchedStatus, matchedBody, "", int64(len(matchedBody))},
		{"If-Range is stale", MediaRequest{ByteRange: "bytes=3-7", IfRange: stale}, 200, contractPayload, "", size},
		{"If-Range is stale and range unsatisfiable", MediaRequest{ByteRange: "bytes=999-", IfRange: stale}, 200, contractPayload, "", size},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.req.Key = key
			res, body := fetchMedia(t, store, tc.req)
			if res.StatusCode != tc.status || body != tc.body || res.ContentLength != tc.length || res.Err != nil {
				t.Fatalf("got %+v body %q", res, body)
			}
			if tc.contentRange != "" && res.ContentRange != tc.contentRange {
				t.Fatalf("Content-Range = %q, want %q", res.ContentRange, tc.contentRange)
			}
			if tc.status == http.StatusOK && res.ContentRange != "" {
				t.Fatalf("full response has Content-Range %q", res.ContentRange)
			}
		})
	}
	t.Run("If-None-Match", func(t *testing.T) {
		res, body := fetchMedia(t, store, MediaRequest{Key: key, IfNoneMatch: validator})
		wantBody := contractPayload
		if backend.notModifiedStatus == http.StatusNotModified {
			wantBody = ""
		}
		if res.StatusCode != backend.notModifiedStatus || body != wantBody || res.Err != nil {
			t.Fatalf("got %+v body %q", res, body)
		}
	})

	if id, err := PhysicalIdentity(backend.bucket, key); err != nil || id == "" {
		t.Fatalf("PhysicalIdentity = (%q, %v), want non-empty", id, err)
	}

	if exists, err := store.Exists(ctx, key); !exists || err != nil {
		t.Fatalf("Exists = %v, %v, want true", exists, err)
	}
	if err := store.Delete(ctx, key); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if exists, err := store.Exists(ctx, key); exists || err != nil {
		t.Fatalf("Exists of a missing object = %v, %v, want false", exists, err)
	}
	if err := store.Delete(ctx, key); !errors.Is(err, backend.deleteMissing) {
		t.Fatalf("Delete of a missing object = %v, want %v", err, backend.deleteMissing)
	}
	if err := DeleteIdempotent(ctx, store, key); err != nil {
		t.Fatalf("DeleteIdempotent of a missing object = %v, want nil", err)
	}
	if res, _ := fetchMedia(t, store, MediaRequest{Key: key}); res.StatusCode != backend.missingStatus {
		t.Fatalf("GET of a missing object = %+v, want %d", res, backend.missingStatus)
	}

	if backend.loseWriteResponse != nil {
		t.Run("uncertain write", func(t *testing.T) {
			lost := "/uploads/2026/lost.png"
			backend.loseWriteResponse()
			err := store.Create(ctx, lost, strings.NewReader(contractPayload), "image/png")
			if !errors.Is(err, storageobject.ErrOutcomeUncertain) || errors.Is(err, storageobject.ErrConflict) {
				t.Fatalf("Create without an answer = %v, want only ErrOutcomeUncertain", err)
			}
			if res, body := fetchMedia(t, store, MediaRequest{Key: lost}); res.StatusCode != http.StatusOK || body != contractPayload {
				t.Fatalf("object of an uncertain write = %+v body %q, want it kept", res, body)
			}
		})
	}

	for _, bad := range []string{"", "/", "../etc/passwd", "uploads/../../etc/passwd", `a\..\b`, "uploads/a\x00.png"} {
		if err := store.Create(ctx, bad, strings.NewReader("x"), "image/png"); !errors.Is(err, storageobject.ErrInvalidPath) {
			t.Fatalf("Create(%q) = %v, want ErrInvalidPath", bad, err)
		}
		if err := store.Delete(ctx, bad); !errors.Is(err, storageobject.ErrInvalidPath) {
			t.Fatalf("Delete(%q) = %v, want ErrInvalidPath", bad, err)
		}
		if _, err := store.OpenMedia(ctx, MediaRequest{Key: bad, Method: http.MethodGet}); !errors.Is(err, storageobject.ErrInvalidPath) {
			t.Fatalf("OpenMedia(%q) = %v, want ErrInvalidPath", bad, err)
		}
		if _, err := PhysicalIdentity(backend.bucket, bad); !errors.Is(err, storageobject.ErrInvalidPath) {
			t.Fatalf("PhysicalIdentity(%q) = %v, want ErrInvalidPath", bad, err)
		}
	}

	for _, failure := range backend.readFailures {
		t.Run("read failure "+failure.name, func(t *testing.T) {
			broken := "/uploads/2026/broken.png"
			failure.inject(t, broken)
			res, _ := fetchMedia(t, store, MediaRequest{Key: broken})
			if res.StatusCode != failure.status || res.Err == nil {
				t.Fatalf("got %+v, want status %d with Err", res, failure.status)
			}
			if cause := FailureCause(res.Err); !strings.Contains(cause, failure.cause) {
				t.Fatalf("cause = %q, want it to contain %q", cause, failure.cause)
			}
		})
	}
}

func TestLocalStoreContract(t *testing.T) {
	t.Chdir(t.TempDir())
	runStoreContractSuite(t, contractBackend{
		bucket:            models.Buckets{Id: 1, Type: "default"},
		missingStatus:     http.StatusNotFound,
		deleteMissing:     storageobject.ErrNotFound,
		notModifiedStatus: http.StatusOK,
		readFailures: []readFailure{{"directory", func(t *testing.T, key string) {
			if err := os.MkdirAll(strings.TrimPrefix(key, "/"), 0o755); err != nil {
				t.Fatal(err)
			}
		}, http.StatusForbidden, "is a directory"}},
	})
}

func TestLocalCreateLeavesNothingWhenInterrupted(t *testing.T) {
	t.Chdir(t.TempDir())
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	store := NewLocalStore()
	if err := store.Create(ctx, contractKey, strings.NewReader(contractPayload), "image/png"); !errors.Is(err, context.Canceled) {
		t.Fatalf("Create = %v, want context.Canceled", err)
	}
	if res, _ := fetchMedia(t, store, MediaRequest{Key: contractKey}); res.StatusCode != http.StatusNotFound {
		t.Fatalf("interrupted object = %+v, want 404", res)
	}
}

func TestLocalDeleteOfAMissingFileNeedsAMountedRoot(t *testing.T) {
	for _, tc := range []struct {
		name, key string
		file      string
		dir       string
		missing   bool
	}{
		{name: "missing root", key: "/uploads/2026/12/a.png"},
		{name: "empty root", key: "/uploads/2026/12/a.png", dir: "uploads"},
		{name: "empty root of a flat layout", key: "/uploads/a.png", dir: "uploads"},
		{name: "empty directory", key: "/uploads/2026/12/a.png", dir: "uploads/2026/12", missing: true},
		{name: "missing directory", key: "/uploads/2026/12/a.png", file: "uploads/2025/b.png", missing: true},
		{name: "missing root of a custom directory", key: "/custom/a.png", file: "uploads/b.png"},
		{name: "missing thumbnail directory", key: "/thumbnails/2026/12/a.webp"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Chdir(t.TempDir())
			dir := tc.dir
			if tc.file != "" {
				dir = path.Dir(tc.file)
			}
			if err := os.MkdirAll(dir, 0o755); dir != "" && err != nil {
				t.Fatal(err)
			}
			if tc.file != "" {
				if err := os.WriteFile(tc.file, []byte("x"), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			want := storageobject.ErrAbsenceUnproven
			if tc.missing {
				want = storageobject.ErrNotFound
			}
			if err := NewLocalStore().Delete(context.Background(), tc.key); !errors.Is(err, want) {
				t.Fatalf("Delete = %v, want %v", err, want)
			}
		})
	}
}

// contractHTTPServer is an object server for the S3 and WebDAV suites.
type contractHTTPServer struct {
	mu         sync.Mutex
	prefix     string
	objects    map[string][]byte
	dirs       map[string]bool
	loseWrite  bool
	readStatus int
	// deleteMissing is the status for deleting an absent key: S3 reports success.
	deleteMissing int
}

func (s *contractHTTPServer) loseWriteResponse() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.loseWrite = true
}

func (s *contractHTTPServer) failReads(status int) func(*testing.T, string) {
	return func(*testing.T, string) {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.readStatus = status
	}
}

func (s *contractHTTPServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	key := strings.TrimPrefix(r.URL.Path, s.prefix)
	s.mu.Lock()
	defer s.mu.Unlock()
	data, exists := s.objects[key]
	switch r.Method {
	case "PROPFIND":
		if exists || s.dirs[key] {
			w.WriteHeader(http.StatusMultiStatus)
		} else {
			w.WriteHeader(http.StatusNotFound)
		}
	case "MKCOL":
		s.dirs[key] = true
		w.WriteHeader(http.StatusCreated)
	case http.MethodPut:
		if exists && r.Header.Get("If-None-Match") == "*" {
			w.WriteHeader(http.StatusPreconditionFailed)
			_, _ = io.WriteString(w, `<Error><Code>PreconditionFailed</Code></Error>`)
			return
		}
		s.objects[key], _ = io.ReadAll(r.Body)
		if s.loseWrite {
			s.loseWrite = false
			panic(http.ErrAbortHandler)
		}
		w.WriteHeader(http.StatusCreated)
	case http.MethodHead, http.MethodGet:
		if s.readStatus != 0 {
			w.WriteHeader(s.readStatus)
			return
		}
		if !exists {
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `<Error><Code>NoSuchKey</Code></Error>`)
			return
		}
		w.Header().Set("ETag", `"etag-1"`)
		w.Header().Set("Content-Type", "image/png")
		http.ServeContent(w, r, path.Base(key), time.Unix(1700000000, 0), bytes.NewReader(data))
	case http.MethodDelete:
		if !exists {
			w.WriteHeader(s.deleteMissing)
			return
		}
		delete(s.objects, key)
		w.WriteHeader(http.StatusNoContent)
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func startContractHTTPServer(t *testing.T, prefix string, deleteMissing int) (*contractHTTPServer, string) {
	t.Helper()
	server := &contractHTTPServer{prefix: prefix, objects: map[string][]byte{}, dirs: map[string]bool{"": true}, deleteMissing: deleteMissing}
	listener := httptest.NewServer(server)
	t.Cleanup(listener.Close)
	return server, listener.URL
}

func s3TestBucket(endpoint string) models.Buckets {
	return models.Buckets{Type: "s3", Config: map[string]any{
		"s3_endpoint": endpoint, "s3_bucket": "test-bucket", "s3_access_key": "ak", "s3_secret_key": "sk",
	}}
}

func TestS3StoreContract(t *testing.T) {
	server, endpoint := startContractHTTPServer(t, "/test-bucket/", http.StatusNoContent)
	runStoreContractSuite(t, contractBackend{
		bucket:            s3TestBucket(endpoint),
		missingStatus:     http.StatusNotFound,
		deleteMissing:     nil,
		notModifiedStatus: http.StatusOK,
		loseWriteResponse: server.loseWriteResponse,
		readFailures: []readFailure{
			{"denied", server.failReads(http.StatusForbidden), http.StatusForbidden, "HTTP 403"},
			{"server error", server.failReads(http.StatusInternalServerError), http.StatusBadGateway, "HTTP 500"},
		},
	})
}

func TestS3MediaSendsHeadOnlyWhenNeeded(t *testing.T) {
	server, _ := startContractHTTPServer(t, "/test-bucket/", http.StatusNoContent)
	server.objects["a.png"] = []byte("0123456789")
	var methods []string
	counting := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		methods = append(methods, r.Method)
		server.ServeHTTP(w, r)
	}))
	defer counting.Close()
	store, err := DefaultFactory.Open(s3TestBucket(counting.URL))
	if err != nil {
		t.Fatal(err)
	}
	modified := time.Unix(1700000000, 0).UTC().Format(http.TimeFormat)
	whole := MediaResult{StatusCode: http.StatusOK, ContentType: "image/png", ContentLength: 10, AcceptRanges: "bytes", ETag: `"etag-1"`, LastModified: modified}
	partial := whole
	partial.StatusCode, partial.ContentLength, partial.ContentRange = http.StatusPartialContent, 3, "bytes 2-4/10"
	missing := MediaResult{StatusCode: http.StatusNotFound, ContentLength: -1}
	for name, tc := range map[string]struct {
		req     MediaRequest
		methods []string
		want    MediaResult
		body    string
	}{
		"whole":            {MediaRequest{Key: "a.png"}, []string{"GET"}, whole, "0123456789"},
		"head":             {MediaRequest{Key: "a.png", Method: http.MethodHead}, []string{"HEAD"}, whole, ""},
		"range":            {MediaRequest{Key: "a.png", ByteRange: "bytes=2-4"}, []string{"HEAD", "GET"}, partial, "234"},
		"stale if-range":   {MediaRequest{Key: "a.png", ByteRange: "bytes=2-4", IfRange: `"old"`}, []string{"HEAD", "GET"}, whole, "0123456789"},
		"missing":          {MediaRequest{Key: "b.png"}, []string{"GET"}, missing, ""},
		"missing on range": {MediaRequest{Key: "b.png", ByteRange: "bytes=2-4"}, []string{"HEAD"}, missing, ""},
	} {
		t.Run(name, func(t *testing.T) {
			methods = nil
			res, body := fetchMedia(t, store, tc.req)
			if !slices.Equal(methods, tc.methods) {
				t.Errorf("requests = %v, want %v", methods, tc.methods)
			}
			res.Body = nil
			if *res != tc.want || body != tc.body {
				t.Errorf("got %+v %q, want %+v %q", *res, body, tc.want, tc.body)
			}
		})
	}
}

func TestS3CreateErrorClassification(t *testing.T) {
	status := map[string]int{"/test-bucket/forbidden": 403, "/test-bucket/nobucket": 404, "/test-bucket/server": 500}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(status[r.URL.Path])
	}))
	defer srv.Close()
	store, err := DefaultFactory.Open(s3TestBucket(srv.URL))
	if err != nil {
		t.Fatal(err)
	}
	for key, uncertain := range map[string]bool{"/forbidden": false, "/nobucket": false, "/server": true} {
		err := store.Create(context.Background(), key, strings.NewReader("x"), "image/png")
		if err == nil || errors.Is(err, storageobject.ErrConflict) || errors.Is(err, storageobject.ErrOutcomeUncertain) != uncertain {
			t.Fatalf("Create(%q) = %v, want uncertain=%v", key, err, uncertain)
		}
	}
}

func TestS3DeleteOfAMissingObjectNeedsItsErrorCode(t *testing.T) {
	const missing = `<?xml version="1.0"?><Error><Code>NoSuchKey</Code><Message>gone</Message></Error>`
	for _, tc := range []struct {
		name, body string
		status     int
		missing    bool
	}{
		{"S3 error", missing, http.StatusNotFound, true},
		{"empty body", "", http.StatusNotFound, false},
		{"HTML page", "<html><body>404 not found</body></html>", http.StatusNotFound, false},
		{"text", "404 page not found\n", http.StatusNotFound, false},
		{"generic code", "<Error><Code>NotFound</Code></Error>", http.StatusNotFound, false},
		{"missing bucket", "<Error><Code>NoSuchBucket</Code></Error>", http.StatusNotFound, false},
		{"denied", "<Error><Code>AccessDenied</Code></Error>", http.StatusForbidden, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			}))
			defer srv.Close()
			store, err := DefaultFactory.Open(s3TestBucket(srv.URL))
			if err != nil {
				t.Fatal(err)
			}
			err = store.Delete(context.Background(), contractKey)
			unproven := tc.status == http.StatusNotFound && !tc.missing
			if err == nil || errors.Is(err, storageobject.ErrNotFound) != tc.missing || errors.Is(err, storageobject.ErrAbsenceUnproven) != unproven {
				t.Fatalf("Delete = %v, want missing = %v, unproven = %v", err, tc.missing, unproven)
			}
		})
	}
}

func TestWebDAVStoreContract(t *testing.T) {
	server, endpoint := startContractHTTPServer(t, "/", http.StatusNotFound)
	runStoreContractSuite(t, contractBackend{
		bucket: models.Buckets{Type: "webdav", Config: map[string]any{
			"webdav_url": endpoint, "webdav_user": "alice", "webdav_pass": "secret",
		}},
		missingStatus:     http.StatusNotFound,
		deleteMissing:     storageobject.ErrNotFound,
		notModifiedStatus: http.StatusNotModified,
		loseWriteResponse: server.loseWriteResponse,
		readFailures: []readFailure{
			{"denied", server.failReads(http.StatusForbidden), http.StatusForbidden, "HTTP 403"},
			{"server error", server.failReads(http.StatusInternalServerError), http.StatusInternalServerError, "HTTP 500"},
			{"redirect", server.failReads(http.StatusFound), http.StatusBadGateway, "HTTP 302"},
		},
	})
}

// ftpFaults maps an FTP command to the reply that replaces its normal one.
// An empty reply for STOR stores the file and drops the connection.
type ftpFaults struct{ sync.Map }

func (f *ftpFaults) reply(command string) (string, bool) {
	value, ok := f.Load(command)
	if !ok {
		return "", false
	}
	return value.(string), true
}

func startContractFTPServer(t *testing.T) (string, int, *ftpFaults) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	files, dirs := map[string][]byte{}, map[string]bool{}
	faults := &ftpFaults{}
	t.Cleanup(func() { _ = listener.Close() })

	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				_ = c.SetDeadline(time.Now().Add(15 * time.Second))
				reply := func(v string) { _, _ = fmt.Fprintf(c, "%s\r\n", v) }
				reply("220 contract FTP")
				var passive net.Listener
				var restartOffset uint64
				defer func() {
					if passive != nil {
						_ = passive.Close()
					}
				}()
				scanner := bufio.NewScanner(c)
				for scanner.Scan() {
					cmd, arg, _ := strings.Cut(scanner.Text(), " ")
					if fault, ok := faults.reply(cmd); ok && fault != "" {
						reply(fault)
						continue
					}
					switch cmd {
					case "USER":
						reply("331 password required")
					case "PASS":
						reply("230 logged in")
					case "FEAT":
						reply("211-Features\r\n SIZE\r\n REST STREAM\r\n211 End")
					case "TYPE", "OPTS", "NOOP":
						reply("200 OK")
					case "PWD":
						reply(`257 "/home/test"`)
					case "MKD":
						mu.Lock()
						dirs[arg] = true
						mu.Unlock()
						reply(`257 "created"`)
					case "REST":
						restartOffset, _ = strconv.ParseUint(arg, 10, 64)
						reply("350 Restarting")
					case "SIZE":
						mu.Lock()
						data, ok := files[arg]
						mu.Unlock()
						if !ok {
							reply("550 No such file")
						} else {
							reply(fmt.Sprintf("213 %d", len(data)))
						}
					case "DELE":
						mu.Lock()
						_, ok := files[arg]
						if ok {
							delete(files, arg)
						}
						mu.Unlock()
						if !ok {
							reply("550 No such file or directory")
						} else {
							reply("250 deleted")
						}
					case "EPSV", "PASV":
						if passive != nil {
							_ = passive.Close()
						}
						passive, err = net.Listen("tcp", "127.0.0.1:0")
						if err != nil {
							return
						}
						port := passive.Addr().(*net.TCPAddr).Port
						if cmd == "EPSV" {
							reply(fmt.Sprintf("229 Entering Extended Passive Mode (|||%d|)", port))
						} else {
							reply(fmt.Sprintf("227 Entering Passive Mode (127,0,0,1,%d,%d)", port/256, port%256))
						}
					case "LIST", "STOR", "RETR":
						if passive == nil {
							reply("425 no passive")
							continue
						}
						reply("150 transferring")
						dataConn, err := passive.Accept()
						if err != nil {
							return
						}
						_ = dataConn.SetDeadline(time.Now().Add(5 * time.Second))
						switch cmd {
						case "LIST":
							mu.Lock()
							for dir := range dirs {
								if path.Dir(dir) == arg {
									_, _ = fmt.Fprintf(dataConn, "drwxr-xr-x 2 owner group 6 Jan 01 00:00 %s\r\n", path.Base(dir))
								}
							}
							for k, v := range files {
								if path.Dir(k) == arg {
									_, _ = fmt.Fprintf(dataConn, "-rw-r--r-- 1 owner group %d Jan 01 00:00 %s\r\n", len(v), path.Base(k))
								}
							}
							mu.Unlock()
						case "STOR":
							body, _ := io.ReadAll(dataConn)
							mu.Lock()
							files[arg] = body
							mu.Unlock()
						case "RETR":
							mu.Lock()
							body := files[arg]
							mu.Unlock()
							offset := int(restartOffset)
							restartOffset = 0
							if offset > len(body) {
								offset = len(body)
							}
							_, _ = dataConn.Write(body[offset:])
						}
						_ = dataConn.Close()
						_ = passive.Close()
						passive = nil
						if _, lost := faults.reply(cmd); lost {
							return
						}
						reply("226 complete")
					case "QUIT":
						reply("221 goodbye")
						return
					default:
						reply("502 unsupported")
					}
				}
			}(conn)
		}
	}()

	host, portStr, _ := net.SplitHostPort(listener.Addr().String())
	port, _ := strconv.Atoi(portStr)
	return host, port, faults
}

func ftpTestBucket(host string, port int) models.Buckets {
	return models.Buckets{Type: "ftp", Config: map[string]any{
		"ftp_host": host, "ftp_port": port, "ftp_user": "test", "ftp_pass": "test-only",
	}}
}

func TestFTPStoreContract(t *testing.T) {
	host, port, faults := startContractFTPServer(t)
	runStoreContractSuite(t, contractBackend{
		bucket: ftpTestBucket(host, port),
		// A 550 reply covers absent and forbidden files alike.
		missingStatus:     http.StatusBadGateway,
		deleteMissing:     storageobject.ErrNotFound,
		notModifiedStatus: http.StatusOK,
		loseWriteResponse: func() { faults.Store("STOR", "") },
		readFailures: []readFailure{
			{"denied", func(*testing.T, string) { faults.Store("SIZE", "550 Permission denied") }, http.StatusBadGateway, "FTP 550"},
		},
	})
}

func TestFTPServesFullBodyWhenRestartFails(t *testing.T) {
	host, port, faults := startContractFTPServer(t)
	store, err := DefaultFactory.Open(ftpTestBucket(host, port))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if err := store.Create(context.Background(), contractKey, strings.NewReader(contractPayload), ""); err != nil {
		t.Fatal(err)
	}
	faults.Store("REST", "502 REST not implemented")
	res, body := fetchMedia(t, store, MediaRequest{Key: contractKey, ByteRange: "bytes=3-7"})
	if res.StatusCode != http.StatusOK || body != contractPayload || res.ContentLength != int64(len(contractPayload)) || res.ContentRange != "" || res.Err != nil {
		t.Fatalf("got %+v body %q, want the full object", res, body)
	}
}

func TestDefaultFactoryRejectsUnsupportedType(t *testing.T) {
	_, err := DefaultFactory.Open(models.Buckets{Type: "unknown-storage"})
	if !errors.Is(err, ErrUnsupportedStorageType) {
		t.Fatalf("Open(unknown) = %v, want ErrUnsupportedStorageType", err)
	}
}

func TestConnectionTestFailsWithoutCreateOnlyWrites(t *testing.T) {
	for name, tc := range map[string]struct {
		bucket func(endpoint string) models.Buckets
		put    func(w http.ResponseWriter, store func())
	}{
		"webdav ignores the condition": {
			func(endpoint string) models.Buckets {
				return models.Buckets{Type: "webdav", Config: map[string]any{"webdav_url": endpoint}}
			},
			func(w http.ResponseWriter, store func()) { store(); w.WriteHeader(http.StatusNoContent) },
		},
		"s3 refuses the condition": {
			s3TestBucket,
			func(w http.ResponseWriter, _ func()) {
				w.WriteHeader(http.StatusNotImplemented)
				_, _ = io.WriteString(w, `<Error><Code>NotImplemented</Code></Error>`)
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			objects := map[string]bool{}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.Method {
				case http.MethodPut:
					tc.put(w, func() { objects[r.URL.Path] = true })
				case http.MethodDelete:
					delete(objects, r.URL.Path)
					w.WriteHeader(http.StatusNoContent)
				}
			}))
			defer server.Close()
			store, err := DefaultFactory.Open(tc.bucket(server.URL))
			if err != nil {
				t.Fatal(err)
			}
			if _, err := store.TestConnection(context.Background()); !errors.Is(err, storageobject.ErrConditionalUnsupported) {
				t.Fatalf("TestConnection = %v, want ErrConditionalUnsupported", err)
			}
			if len(objects) != 0 {
				t.Fatalf("test object left behind: %v", objects)
			}
		})
	}
}

func TestFTPConnectionTestNeedsListing(t *testing.T) {
	host, port, faults := startContractFTPServer(t)
	faults.Store("LIST", "550 Permission denied")
	store, err := DefaultFactory.Open(ftpTestBucket(host, port))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if _, err := store.TestConnection(context.Background()); err == nil || FailureCause(err) != "FTP 550" {
		t.Fatalf("TestConnection = %v, want the refused listing", err)
	}
}
