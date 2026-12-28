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
	"path"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"oneimg/backend/models"
	"oneimg/backend/utils/storageobject"
)

func runStoreContractSuite(t *testing.T, store Store, key string) {
	t.Helper()
	ctx := context.Background()
	payload := []byte("0123456789abcdefghij")

	if msg, err := store.TestConnection(ctx); err != nil || msg == "" {
		t.Fatalf("TestConnection() = (%q, %v), want non-empty message and nil error", msg, err)
	}

	if err := store.Create(ctx, key, bytes.NewReader(payload), "image/png"); err != nil {
		t.Fatalf("Create(%q) failed: %v", key, err)
	}

	if err := store.Create(ctx, key, bytes.NewReader([]byte("overwrite-attempt")), "image/png"); !errors.Is(err, storageobject.ErrConflict) {
		t.Fatalf("duplicate Create(%q) = %v, want ErrConflict", key, err)
	}

	// OpenMedia GET
	res, err := store.OpenMedia(ctx, MediaRequest{Key: key, Method: http.MethodGet})
	if err != nil {
		t.Fatalf("OpenMedia GET failed: %v", err)
	}
	var gotBody []byte
	if res.File != nil {
		gotBody, err = io.ReadAll(res.File)
		_ = res.File.Close()
		if err != nil {
			t.Fatalf("read local file: %v", err)
		}
	} else {
		if res.StatusCode != http.StatusOK {
			if res.Body != nil {
				_ = res.Body.Close()
			}
			t.Fatalf("OpenMedia GET status = %d, want 200", res.StatusCode)
		}
		gotBody, err = io.ReadAll(res.Body)
		_ = res.Body.Close()
		if err != nil {
			t.Fatalf("read remote body: %v", err)
		}
	}
	if !bytes.Equal(gotBody, payload) {
		t.Fatalf("OpenMedia GET body = %q, want %q", string(gotBody), string(payload))
	}

	// OpenMedia HEAD
	headRes, err := store.OpenMedia(ctx, MediaRequest{Key: key, Method: http.MethodHead})
	if err != nil {
		t.Fatalf("OpenMedia HEAD failed: %v", err)
	}
	if headRes.File != nil {
		if headRes.FileInfo.Size() != int64(len(payload)) {
			_ = headRes.File.Close()
			t.Fatalf("HEAD FileInfo.Size = %d, want %d", headRes.FileInfo.Size(), len(payload))
		}
		_ = headRes.File.Close()
	} else {
		if headRes.Body != nil {
			_ = headRes.Body.Close()
		}
		if headRes.StatusCode != http.StatusOK || headRes.ContentLength != int64(len(payload)) {
			t.Fatalf("OpenMedia HEAD = (status=%d, len=%d), want (200, %d)", headRes.StatusCode, headRes.ContentLength, len(payload))
		}
	}

	// OpenMedia Range (remote backends return 206 directly; local returns File for ServeContent)
	rangeRes, err := store.OpenMedia(ctx, MediaRequest{Key: key, Method: http.MethodGet, ByteRange: "bytes=3-7"})
	if err != nil {
		t.Fatalf("OpenMedia Range failed: %v", err)
	}
	if rangeRes.File != nil {
		_ = rangeRes.File.Close()
	} else {
		body, readErr := io.ReadAll(rangeRes.Body)
		_ = rangeRes.Body.Close()
		if readErr != nil {
			t.Fatalf("read range body: %v", readErr)
		}
		if rangeRes.StatusCode != http.StatusPartialContent || string(body) != "34567" {
			t.Fatalf("Range = (status=%d, body=%q), want (206, %q)", rangeRes.StatusCode, string(body), "34567")
		}
	}

	// OpenMedia invalid range -> 416
	badRangeRes, err := store.OpenMedia(ctx, MediaRequest{Key: key, Method: http.MethodGet, ByteRange: "bytes=999-"})
	if err != nil {
		t.Fatalf("OpenMedia invalid Range returned error: %v", err)
	}
	if badRangeRes.File != nil {
		_ = badRangeRes.File.Close()
		t.Fatal("expected 416 without file handle")
	}
	if badRangeRes.Body != nil {
		_ = badRangeRes.Body.Close()
	}
	if badRangeRes.StatusCode != http.StatusRequestedRangeNotSatisfiable {
		t.Fatalf("invalid range status = %d, want 416", badRangeRes.StatusCode)
	}

	// PhysicalIdentity succeeds for valid key
	if id, err := store.PhysicalIdentity(key); err != nil || id == "" {
		t.Fatalf("PhysicalIdentity(%q) = (%q, %v), want non-empty", key, id, err)
	}

	// Delete existing -> nil
	if err := store.Delete(ctx, key); err != nil {
		t.Fatalf("Delete(%q) failed: %v", key, err)
	}
	// Delete missing -> ErrNotFound
	if err := store.Delete(ctx, key); !errors.Is(err, storageobject.ErrNotFound) {
		t.Fatalf("second Delete(%q) = %v, want ErrNotFound", key, err)
	}
	// DeleteIdempotent missing -> nil
	if err := DeleteIdempotent(ctx, store, key); err != nil {
		t.Fatalf("DeleteIdempotent(%q) on missing = %v, want nil", key, err)
	}

	// Path traversal rejection on all operations
	badKeys := []string{
		"",
		"/",
		"../etc/passwd",
		"uploads/../../etc/passwd",
		`a\..\b`,
		"uploads/a\x00.png",
	}
	for _, bad := range badKeys {
		if err := store.Create(ctx, bad, bytes.NewReader([]byte("x")), "image/png"); !errors.Is(err, storageobject.ErrInvalidPath) {
			t.Fatalf("Create(%q) = %v, want ErrInvalidPath", bad, err)
		}
		if err := store.Delete(ctx, bad); !errors.Is(err, storageobject.ErrInvalidPath) {
			t.Fatalf("Delete(%q) = %v, want ErrInvalidPath", bad, err)
		}
		if _, err := store.OpenMedia(ctx, MediaRequest{Key: bad, Method: http.MethodGet}); !errors.Is(err, storageobject.ErrInvalidPath) {
			t.Fatalf("OpenMedia(%q) = %v, want ErrInvalidPath", bad, err)
		}
		if _, err := store.PhysicalIdentity(bad); !errors.Is(err, storageobject.ErrInvalidPath) {
			t.Fatalf("PhysicalIdentity(%q) = %v, want ErrInvalidPath", bad, err)
		}
	}
}

func TestLocalStoreContract(t *testing.T) {
	t.Chdir(t.TempDir())
	store, err := DefaultFactory.Open(models.Buckets{Id: 1, Type: "default"})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	runStoreContractSuite(t, store, "/uploads/2026/contract.png")
}

func TestS3StoreContractAndPutErrorClassification(t *testing.T) {
	var mu sync.Mutex
	objects := map[string][]byte{}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := strings.TrimPrefix(r.URL.Path, "/test-bucket/")
		mu.Lock()
		defer mu.Unlock()
		switch r.Method {
		case http.MethodPut:
			if key == "err/forbidden" {
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte(`<Error><Code>AccessDenied</Code></Error>`))
				return
			}
			if key == "err/nobucket" {
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`<Error><Code>NoSuchBucket</Code></Error>`))
				return
			}
			if key == "err/server" {
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte(`<Error><Code>InternalError</Code></Error>`))
				return
			}
			if r.Header.Get("If-None-Match") == "*" {
				if _, exists := objects[key]; exists {
					w.WriteHeader(http.StatusPreconditionFailed)
					_, _ = w.Write([]byte(`<Error><Code>PreconditionFailed</Code></Error>`))
					return
				}
			}
			data, _ := io.ReadAll(r.Body)
			objects[key] = data
			w.WriteHeader(http.StatusOK)
		case http.MethodHead, http.MethodGet:
			data, exists := objects[key]
			if !exists {
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`<Error><Code>NoSuchKey</Code></Error>`))
				return
			}
			w.Header().Set("ETag", `"etag-1"`)
			w.Header().Set("Content-Type", "image/png")
			http.ServeContent(w, r, path.Base(key), time.Unix(1700000000, 0), bytes.NewReader(data))
		case http.MethodDelete:
			if _, exists := objects[key]; !exists {
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`<Error><Code>NoSuchKey</Code></Error>`))
				return
			}
			delete(objects, key)
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	defer srv.Close()

	bucket := models.Buckets{
		Id:   0,
		Type: "s3",
		Config: map[string]any{
			"s3_endpoint":   srv.URL,
			"s3_bucket":     "test-bucket",
			"s3_access_key": "ak",
			"s3_secret_key": "sk",
		},
	}
	store, err := DefaultFactory.Open(bucket)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	runStoreContractSuite(t, store, "/uploads/2026/contract.png")

	// Verify 4xx explicit non-write errors are NOT classified as ErrOutcomeUncertain.
	for _, key := range []string{"/err/forbidden", "/err/nobucket"} {
		err := store.Create(context.Background(), key, bytes.NewReader([]byte("x")), "image/png")
		if err == nil {
			t.Fatalf("Create(%q) succeeded, want error", key)
		}
		if errors.Is(err, storageobject.ErrOutcomeUncertain) || errors.Is(err, storageobject.ErrConflict) {
			t.Fatalf("Create(%q) = %v, want regular error (not uncertain/conflict)", key, err)
		}
	}
	// Verify 500 IS classified as ErrOutcomeUncertain.
	if err := store.Create(context.Background(), "/err/server", bytes.NewReader([]byte("x")), "image/png"); !errors.Is(err, storageobject.ErrOutcomeUncertain) {
		t.Fatalf("Create(/err/server) = %v, want ErrOutcomeUncertain", err)
	}
}

func TestWebDAVStoreContract(t *testing.T) {
	var mu sync.Mutex
	objects := map[string][]byte{}
	dirs := map[string]bool{"": true}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := strings.TrimPrefix(r.URL.Path, "/")
		mu.Lock()
		defer mu.Unlock()
		switch r.Method {
		case "PROPFIND":
			if dirs[key] {
				w.WriteHeader(http.StatusMultiStatus)
				return
			}
			if _, ok := objects[key]; ok {
				w.WriteHeader(http.StatusMultiStatus)
				return
			}
			w.WriteHeader(http.StatusNotFound)
		case "MKCOL":
			dirs[key] = true
			w.WriteHeader(http.StatusCreated)
		case http.MethodPut:
			if r.Header.Get("If-None-Match") == "*" {
				if _, exists := objects[key]; exists {
					w.WriteHeader(http.StatusPreconditionFailed)
					return
				}
			}
			data, _ := io.ReadAll(r.Body)
			objects[key] = data
			w.WriteHeader(http.StatusCreated)
		case http.MethodGet, http.MethodHead:
			data, exists := objects[key]
			if !exists {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.Header().Set("Content-Type", "image/png")
			http.ServeContent(w, r, path.Base(key), time.Unix(1700000000, 0), bytes.NewReader(data))
		case http.MethodDelete:
			if _, exists := objects[key]; !exists {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			delete(objects, key)
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	defer srv.Close()

	store, err := DefaultFactory.Open(models.Buckets{
		Id:   0,
		Type: "webdav",
		Config: map[string]any{
			"webdav_url":  srv.URL,
			"webdav_user": "alice",
			"webdav_pass": "secret",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	runStoreContractSuite(t, store, "/uploads/2026/contract.png")
}

func startContractFTPServer(t *testing.T) (string, int, func()) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	files := map[string][]byte{}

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
	return host, port, func() { _ = listener.Close() }
}

func TestFTPStoreContract(t *testing.T) {
	host, port, stop := startContractFTPServer(t)
	defer stop()

	store, err := DefaultFactory.Open(models.Buckets{
		Id:   0,
		Type: "ftp",
		Config: map[string]any{
			"ftp_host": host,
			"ftp_port": port,
			"ftp_user": "test",
			"ftp_pass": "test-only",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	runStoreContractSuite(t, store, "/uploads/2026/contract.png")
}

func TestDefaultFactoryRejectsUnsupportedType(t *testing.T) {
	_, err := DefaultFactory.Open(models.Buckets{Type: "unknown-storage"})
	if !errors.Is(err, ErrUnsupportedStorageType) {
		t.Fatalf("Open(unknown) = %v, want ErrUnsupportedStorageType", err)
	}
}
