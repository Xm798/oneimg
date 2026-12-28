package webdav

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"oneimg/backend/utils/storageobject"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestPublicMediaReadOnlyAndNoRedirect(t *testing.T) {
	var requests atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		http.Redirect(w, r, "/redirected", http.StatusTemporaryRedirect)
	}))
	defer upstream.Close()
	c := Client(Config{BaseURL: upstream.URL, Username: "private", Password: "secret"})
	for _, method := range []string{"DELETE", "PUT", "POST", "PATCH", "PROPFIND", "OPTIONS"} {
		if _, err := c.WebDAVMedia(context.Background(), "file", method, "", "", "", ""); err == nil {
			t.Fatal(method)
		}
	}
	if requests.Load() != 0 {
		t.Fatal("write reached upstream")
	}
	for _, method := range []string{"GET", "HEAD"} {
		resp, err := c.WebDAVMedia(context.Background(), "file", method, "", "", "", "")
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != 307 {
			t.Fatal("redirect followed")
		}
	}
	if requests.Load() != 2 {
		t.Fatal("unexpected upstream count")
	}
}

func TestConditionalCreateAndEncodedHistoricalPaths(t *testing.T) {
	status := 201
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("If-None-Match") != "*" || r.Method != "PUT" {
			t.Error("missing conditional create")
		}
		if r.URL.Path != `/name"#?%2F.png` || r.URL.RawQuery != "" {
			t.Error("path reinterpreted", r.URL)
		}
		w.WriteHeader(status)
	}))
	defer upstream.Close()
	c := Client(Config{BaseURL: upstream.URL})
	for _, test := range []struct {
		status int
		err    error
	}{{201, nil}, {412, storageobject.ErrConflict}, {204, storageobject.ErrConditionalUnsupported}, {504, storageobject.ErrOutcomeUncertain}} {
		status = test.status
		err := c.WebDAVCreate(context.Background(), `/name"#?%2F.png`, bytes.NewReader([]byte("data")))
		if !errors.Is(err, test.err) {
			t.Fatal(test.status, err)
		}
	}
}

func TestWebDAVDeleteStatusClassification(t *testing.T) {
	const ok = http.StatusMultiStatus
	for _, tc := range []struct {
		name         string
		status, root int
		wantNil      bool
		wantMissing  bool
		wantProbes   int
	}{
		{"deleted with a body", http.StatusOK, ok, true, false, 0},
		{"deleted", http.StatusNoContent, ok, true, false, 0},
		{"missing", http.StatusNotFound, ok, false, true, 1},
		{"gone", http.StatusGone, ok, false, true, 1},
		{"wrong base URL", http.StatusNotFound, http.StatusNotFound, false, false, 2},
		{"wrong base URL gone", http.StatusGone, http.StatusGone, false, false, 2},
		{"base URL of an ordinary website", http.StatusNotFound, http.StatusOK, false, false, 2},
		{"root denied", http.StatusNotFound, http.StatusForbidden, false, false, 2},
		{"unauthorized", http.StatusUnauthorized, ok, false, false, 0},
		{"forbidden", http.StatusForbidden, ok, false, false, 0},
		{"server error", http.StatusInternalServerError, ok, false, false, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			probes := 0
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == http.MethodDelete:
					w.WriteHeader(tc.status)
				case r.Method == "PROPFIND" && r.URL.Path == "/dav/" && r.Header.Get("Depth") == "0":
					probes++
					w.WriteHeader(tc.root)
				default:
					t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
				}
			}))
			defer upstream.Close()
			c := Client(Config{BaseURL: upstream.URL + "/dav"})
			// A purge can meet many missing objects in one batch.
			for range 2 {
				err := c.WebDAVDelete(context.Background(), "/uploads/a.png")
				if (err == nil) != tc.wantNil || errors.Is(err, storageobject.ErrNotFound) != tc.wantMissing {
					t.Fatalf("WebDAVDelete = %v, want nil=%v missing=%v", err, tc.wantNil, tc.wantMissing)
				}
			}
			if probes != tc.wantProbes {
				t.Fatalf("root checked %d times, want %d", probes, tc.wantProbes)
			}
		})
	}
}

func TestWebDAVRedirectDisabledAllMethods(t *testing.T) {
	var targetHits atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer target.Close()

	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "PROPFIND" && r.URL.Path == "/dir" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		http.Redirect(w, r, target.URL+"/stolen", http.StatusFound)
	}))
	defer redirector.Close()

	c := Client(Config{BaseURL: redirector.URL, Username: "alice", Password: "secret"})
	ctx := context.Background()

	if _, err := c.WebDAVStat(ctx, "file.png"); err == nil {
		t.Fatal("WebDAVStat should fail on 302 redirect")
	}
	if err := c.WebDAVMkdirAll(ctx, "dir"); err == nil {
		t.Fatal("WebDAVMkdirAll should fail on 302 redirect")
	}
	if err := c.WebDAVCreate(ctx, "file.png", bytes.NewReader([]byte("data"))); err == nil {
		t.Fatal("WebDAVCreate should fail on 302 redirect")
	}
	if err := c.WebDAVDelete(ctx, "file.png"); err == nil {
		t.Fatal("WebDAVDelete should fail on 302 redirect")
	}
	resp, err := c.WebDAVMedia(ctx, "file.png", http.MethodGet, "", "", "", "")
	if err != nil {
		t.Fatalf("WebDAVMedia err = %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusFound {
		t.Fatalf("WebDAVMedia followed redirect: status = %d", resp.StatusCode)
	}
	if targetHits.Load() != 0 {
		t.Fatalf("redirect target received %d requests, want 0", targetHits.Load())
	}
}

func TestWebDAVMediaOmitsEmptyValidatorsAndSendsBasicAuthWithEmptyPassword(t *testing.T) {
	var sawINM, sawIMS bool
	var gotUser, gotPass string
	var hasAuth bool
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, sawINM = r.Header["If-None-Match"]
		_, sawIMS = r.Header["If-Modified-Since"]
		gotUser, gotPass, hasAuth = r.BasicAuth()
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()

	c := Client(Config{BaseURL: upstream.URL, Username: "token-user", Password: ""})
	resp, err := c.WebDAVMedia(context.Background(), "/uploads/a.png", http.MethodGet, "", "", "", "")
	if err != nil {
		t.Fatalf("WebDAVMedia: %v", err)
	}
	resp.Body.Close()

	if sawINM || sawIMS {
		t.Fatalf("empty validators were sent as headers: If-None-Match=%v If-Modified-Since=%v", sawINM, sawIMS)
	}
	if !hasAuth || gotUser != "token-user" || gotPass != "" {
		t.Fatalf("BasicAuth = (%q, %q, %v), want (token-user, \"\", true)", gotUser, gotPass, hasAuth)
	}

	// Verify BasicAuth with empty password on PROPFIND / DELETE / PUT too.
	for _, fn := range []struct {
		name string
		call func() error
	}{
		{"stat", func() error { _, err := c.WebDAVStat(context.Background(), "/a.png"); return err }},
		{"delete", func() error { return c.WebDAVDelete(context.Background(), "/a.png") }},
		{"upload", func() error { return c.WebDAVCreate(context.Background(), "/a.png", bytes.NewReader([]byte("x"))) }},
	} {
		hasAuth = false
		gotUser, gotPass = "", ""
		_ = fn.call()
		if !hasAuth || gotUser != "token-user" || gotPass != "" {
			t.Fatalf("%s BasicAuth = (%q, %q, %v), want (token-user, \"\", true)", fn.name, gotUser, gotPass, hasAuth)
		}
	}
}

func TestWebDAVPathTraversalRejectedBeforeNetwork(t *testing.T) {
	var hits atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()

	c := Client(Config{BaseURL: upstream.URL})
	ctx := context.Background()

	badPaths := []string{"../etc/passwd", "uploads/../../secret", `a\..\b`, "uploads/a\x00.png"}
	for _, p := range badPaths {
		if _, err := c.WebDAVStat(ctx, p); !errors.Is(err, storageobject.ErrInvalidPath) {
			t.Fatalf("WebDAVStat(%q) = %v, want ErrInvalidPath", p, err)
		}
		if err := c.WebDAVMkdirAll(ctx, p); !errors.Is(err, storageobject.ErrInvalidPath) {
			t.Fatalf("WebDAVMkdirAll(%q) = %v, want ErrInvalidPath", p, err)
		}
		if err := c.WebDAVCreate(ctx, p, bytes.NewReader([]byte("x"))); !errors.Is(err, storageobject.ErrInvalidPath) {
			t.Fatalf("WebDAVCreate(%q) = %v, want ErrInvalidPath", p, err)
		}
		if err := c.WebDAVDelete(ctx, p); !errors.Is(err, storageobject.ErrInvalidPath) {
			t.Fatalf("WebDAVDelete(%q) = %v, want ErrInvalidPath", p, err)
		}
		if _, err := c.WebDAVMedia(ctx, p, http.MethodGet, "", "", "", ""); !errors.Is(err, storageobject.ErrInvalidPath) {
			t.Fatalf("WebDAVMedia(%q) = %v, want ErrInvalidPath", p, err)
		}
	}

	// Empty object paths are rejected on object methods.
	for _, p := range []string{"", "/", "."} {
		if err := c.WebDAVCreate(ctx, p, bytes.NewReader([]byte("x"))); !errors.Is(err, storageobject.ErrInvalidPath) {
			t.Fatalf("WebDAVCreate(%q) = %v, want ErrInvalidPath", p, err)
		}
		if err := c.WebDAVDelete(ctx, p); !errors.Is(err, storageobject.ErrInvalidPath) {
			t.Fatalf("WebDAVDelete(%q) = %v, want ErrInvalidPath", p, err)
		}
		if _, err := c.WebDAVMedia(ctx, p, http.MethodGet, "", "", "", ""); !errors.Is(err, storageobject.ErrInvalidPath) {
			t.Fatalf("WebDAVMedia(%q) = %v, want ErrInvalidPath", p, err)
		}
	}

	if hits.Load() != 0 {
		t.Fatalf("invalid paths sent %d requests to upstream, want 0", hits.Load())
	}
}

func TestWebDAVMkdirAllClosesBodiesPerIteration(t *testing.T) {
	var mkcolCount atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case "PROPFIND":
			w.WriteHeader(http.StatusNotFound)
		case "MKCOL":
			mkcolCount.Add(1)
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte("created"))
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	defer upstream.Close()

	c := Client(Config{BaseURL: upstream.URL})
	if err := c.WebDAVMkdirAll(context.Background(), "/a/b/c/d"); err != nil {
		t.Fatalf("WebDAVMkdirAll: %v", err)
	}
	if mkcolCount.Load() != 4 {
		t.Fatalf("MKCOL count = %d, want 4", mkcolCount.Load())
	}
}

func TestWebDAVChecksEachDirectoryOncePerClient(t *testing.T) {
	var checks atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "PROPFIND" {
			checks.Add(1)
			w.WriteHeader(http.StatusMultiStatus)
			return
		}
		w.WriteHeader(http.StatusCreated)
	}))
	defer upstream.Close()
	c := Client(Config{BaseURL: upstream.URL})
	for _, key := range []string{"/uploads/2026/a.png", "/uploads/2026/b.png"} {
		if err := c.WebDAVCreate(context.Background(), key, bytes.NewReader([]byte("x"))); err != nil {
			t.Fatal(err)
		}
	}
	if checks.Load() != 2 {
		t.Fatalf("PROPFIND count = %d, want one for each of the 2 directories", checks.Load())
	}
}

func TestOnlyUploadsWaitForSlowAnswers(t *testing.T) {
	previous := defaultTransport.ResponseHeaderTimeout
	defaultTransport.ResponseHeaderTimeout = 50 * time.Millisecond
	t.Cleanup(func() { defaultTransport.ResponseHeaderTimeout = previous })
	var slow atomic.Value
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		if r.Method == slow.Load() {
			time.Sleep(300 * time.Millisecond)
		}
		if r.Method == "PROPFIND" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.WriteHeader(http.StatusCreated)
	}))
	defer upstream.Close()
	ctx := context.Background()
	c := Client(Config{BaseURL: upstream.URL, Timeout: 10 * time.Second})
	for method, request := range map[string]func() error{
		http.MethodPut:    func() error { return c.WebDAVCreate(ctx, "/a.png", strings.NewReader("x")) },
		http.MethodDelete: func() error { return c.WebDAVDelete(ctx, "/a.png") },
		"PROPFIND":        func() error { _, err := c.WebDAVStat(ctx, "/a.png"); return err },
		"MKCOL":           func() error { return c.WebDAVMkdirAll(ctx, "/dir") },
		http.MethodGet: func() error {
			response, err := c.WebDAVMedia(ctx, "/a.png", http.MethodGet, "", "", "", "")
			if err == nil {
				_ = response.Body.Close()
			}
			return err
		},
	} {
		slow.Store(method)
		var timeout net.Error
		err := request()
		if method == http.MethodPut && err != nil || method != http.MethodPut && !(errors.As(err, &timeout) && timeout.Timeout()) {
			t.Errorf("slow %s = %v", method, err)
		}
	}
	if uploadTransport.ResponseHeaderTimeout != 0 || previous <= 0 {
		t.Fatalf("response timeouts = %v for uploads, %v for others", uploadTransport.ResponseHeaderTimeout, previous)
	}
}
