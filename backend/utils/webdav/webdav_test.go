package webdav

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"oneimg/backend/utils/storageobject"
	"sync/atomic"
	"testing"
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
	var status atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodDelete {
			t.Errorf("unexpected method %s", r.Method)
		}
		w.WriteHeader(int(status.Load()))
	}))
	defer upstream.Close()
	c := Client(Config{BaseURL: upstream.URL})

	for _, tc := range []struct {
		code        int
		wantNil     bool
		wantMissing bool
	}{
		{http.StatusOK, true, false},
		{http.StatusNoContent, true, false},
		{http.StatusNotFound, false, true},
		{http.StatusGone, false, true},
		{http.StatusUnauthorized, false, false},
		{http.StatusForbidden, false, false},
		{http.StatusInternalServerError, false, false},
	} {
		status.Store(int32(tc.code))
		err := c.WebDAVDelete(context.Background(), "/uploads/a.png")
		if tc.wantNil {
			if err != nil {
				t.Fatalf("status %d => err %v, want nil", tc.code, err)
			}
			continue
		}
		if err == nil {
			t.Fatalf("status %d => nil, want error", tc.code)
		}
		if gotMissing := errors.Is(err, storageobject.ErrNotFound); gotMissing != tc.wantMissing {
			t.Fatalf("status %d => ErrNotFound=%v (err=%v), want %v", tc.code, gotMissing, err, tc.wantMissing)
		}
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
