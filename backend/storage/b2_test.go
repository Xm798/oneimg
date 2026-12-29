package storage

import (
	"bytes"
	"context"
	"crypto/md5"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"oneimg/backend/models"
	"oneimg/backend/utils/storageobject"
)

type fakeB2Version struct {
	id     string
	data   string
	marker bool
}

// fakeB2 keeps versions oldest first and refuses the headers that B2 refuses.
type fakeB2 struct {
	mu          sync.Mutex
	versions    map[string][]fakeB2Version
	next        int
	unversioned bool
	loseWrite   bool
	readStatus  int
	pageSize    int
	// beforePut runs once, between the first listing of a Create and its write.
	beforePut func()
	// failList and failDelete return the status to fail a request with, or 0.
	failList, failDelete func() int
	deleted              []string
}

func (s *fakeB2) add(key, data string, marker bool) string {
	s.next++
	id := fmt.Sprintf("v%d", s.next)
	s.versions[key] = append(s.versions[key], fakeB2Version{id, data, marker})
	return id
}

func (s *fakeB2) ids(key string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var ids []string
	for _, version := range s.versions[key] {
		ids = append(ids, version.id)
	}
	return ids
}

func (s *fakeB2) list(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	var keys []string
	for key := range s.versions {
		if strings.HasPrefix(key, query.Get("prefix")) {
			keys = append(keys, key)
		}
	}
	slices.Sort(keys)
	type entry struct{ key, id, xml string }
	var entries []entry
	for _, key := range keys {
		for i, version := range slices.Backward(s.versions[key]) {
			tag := "Version"
			if version.marker {
				tag = "DeleteMarker"
			}
			entries = append(entries, entry{key, version.id, fmt.Sprintf("<%s><Key>%s</Key><VersionId>%s</VersionId><IsLatest>%t</IsLatest><ETag>&#34;%x&#34;</ETag><Size>%d</Size></%s>",
				tag, key, version.id, i == len(s.versions[key])-1, md5.Sum([]byte(version.data)), len(version.data), tag)})
		}
	}
	if marker := query.Get("version-id-marker"); marker != "" {
		at := slices.IndexFunc(entries, func(e entry) bool { return e.key == query.Get("key-marker") && e.id == marker })
		entries = entries[at+1:]
	}
	truncated := s.pageSize > 0 && len(entries) > s.pageSize
	if truncated {
		entries = entries[:s.pageSize]
	}
	var body strings.Builder
	fmt.Fprintf(&body, "<ListVersionsResult><IsTruncated>%t</IsTruncated>", truncated)
	for _, e := range entries {
		body.WriteString(e.xml)
	}
	if truncated {
		last := entries[len(entries)-1]
		fmt.Fprintf(&body, "<NextKeyMarker>%s</NextKeyMarker><NextVersionIdMarker>%s</NextVersionIdMarker>", last.key, last.id)
	}
	body.WriteString("</ListVersionsResult>")
	_, _ = io.WriteString(w, body.String())
}

func (s *fakeB2) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for name := range r.Header {
		name = strings.ToLower(name)
		if name == "if-none-match" || name == "x-amz-trailer" || strings.HasPrefix(name, "x-amz-checksum") || strings.HasPrefix(name, "x-amz-sdk-checksum") {
			w.WriteHeader(http.StatusNotImplemented)
			_, _ = io.WriteString(w, `<Error><Code>NotImplemented</Code></Error>`)
			return
		}
	}
	key := strings.TrimPrefix(strings.TrimPrefix(r.URL.Path, "/test-bucket"), "/")
	versions := s.versions[key]
	switch r.Method {
	case http.MethodPut:
		if s.beforePut != nil {
			s.beforePut()
			s.beforePut = nil
		}
		data, _ := io.ReadAll(r.Body)
		id := s.add(key, string(data), false)
		if s.loseWrite {
			s.loseWrite = false
			panic(http.ErrAbortHandler)
		}
		if !s.unversioned {
			w.Header().Set("x-amz-version-id", id)
		}
	case http.MethodDelete:
		id := r.URL.Query().Get("versionId")
		if s.failDelete != nil {
			if status := s.failDelete(); status != 0 {
				w.WriteHeader(status)
				return
			}
		}
		if id == "" {
			s.add(key, "", true)
		} else {
			s.deleted = append(s.deleted, id)
			s.versions[key] = slices.DeleteFunc(versions, func(v fakeB2Version) bool { return v.id == id })
		}
		w.WriteHeader(http.StatusNoContent)
	case http.MethodGet, http.MethodHead:
		if r.URL.Query().Has("versions") {
			if s.failList != nil {
				if status := s.failList(); status != 0 {
					w.WriteHeader(status)
					return
				}
			}
			s.list(w, r)
			return
		}
		if s.readStatus != 0 {
			w.WriteHeader(s.readStatus)
			return
		}
		if len(versions) == 0 || versions[len(versions)-1].marker {
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `<Error><Code>NoSuchKey</Code></Error>`)
			return
		}
		w.Header().Set("ETag", `"etag-1"`)
		w.Header().Set("Content-Type", "image/png")
		http.ServeContent(w, r, path.Base(key), time.Unix(1700000000, 0), bytes.NewReader([]byte(versions[len(versions)-1].data)))
	}
}

func startFakeB2(t *testing.T) (*fakeB2, models.Buckets) {
	t.Helper()
	server := &fakeB2{versions: map[string][]fakeB2Version{}}
	listener := httptest.NewServer(server)
	t.Cleanup(listener.Close)
	return server, models.Buckets{Type: "b2", Config: map[string]any{
		"b2_endpoint": listener.URL, "b2_bucket": "test-bucket", "b2_access_key": "ak", "b2_secret_key": "sk",
	}}
}

func openFakeB2(t *testing.T) (*fakeB2, Store) {
	t.Helper()
	server, bucket := startFakeB2(t)
	store, err := DefaultFactory.Open(bucket)
	if err != nil {
		t.Fatal(err)
	}
	return server, store
}

func TestB2StoreContract(t *testing.T) {
	server, bucket := startFakeB2(t)
	failReads := func(status int) func(*testing.T, string) {
		return func(*testing.T, string) {
			server.mu.Lock()
			defer server.mu.Unlock()
			server.readStatus = status
		}
	}
	runStoreContractSuite(t, contractBackend{
		bucket:            bucket,
		missingStatus:     http.StatusNotFound,
		deleteMissing:     storageobject.ErrNotFound,
		notModifiedStatus: http.StatusOK,
		readFailures: []readFailure{
			{"denied", failReads(http.StatusForbidden), http.StatusForbidden, "HTTP 403"},
			{"server error", failReads(http.StatusInternalServerError), http.StatusBadGateway, "HTTP 500"},
		},
	})
}

func TestB2CreateYieldsToAConcurrentWriter(t *testing.T) {
	server, store := openFakeB2(t)
	server.beforePut = func() { server.add("a.png", "theirs", false) }
	err := store.Create(context.Background(), "/a.png", strings.NewReader("ours"), "image/png")
	if !errors.Is(err, storageobject.ErrConflict) || errors.Is(err, storageobject.ErrOutcomeUncertain) {
		t.Fatalf("Create = %v, want only ErrConflict", err)
	}
	if _, body := fetchMedia(t, store, MediaRequest{Key: "a.png"}); body != "theirs" {
		t.Fatalf("current object = %q, want the other writer's", body)
	}
	if ids := server.ids("a.png"); !slices.Equal(ids, []string{"v1"}) {
		t.Fatalf("versions = %v, want only v1", ids)
	}
}

func TestB2CreateSucceedsWhenARetryRepeatsALostWrite(t *testing.T) {
	for name, tc := range map[string]struct {
		deleteStatus int
		want         []string
	}{
		"copy removed": {0, []string{"v2"}},
		"copy stays":   {http.StatusForbidden, []string{"v1", "v2"}},
	} {
		t.Run(name, func(t *testing.T) {
			server, store := openFakeB2(t)
			server.loseWrite = true
			server.failDelete = func() int { return tc.deleteStatus }
			if err := store.Create(context.Background(), "a.png", strings.NewReader("ours"), "image/png"); err != nil {
				t.Fatal(err)
			}
			if _, body := fetchMedia(t, store, MediaRequest{Key: "a.png"}); body != "ours" {
				t.Fatalf("current object = %q", body)
			}
			if ids := server.ids("a.png"); !slices.Equal(ids, tc.want) {
				t.Fatalf("versions = %v, want %v", ids, tc.want)
			}
		})
	}
}

func TestB2RetriedCreateKeepsAnotherWritersObject(t *testing.T) {
	server, store := openFakeB2(t)
	server.beforePut = func() { server.add("a.png", "them", false) }
	server.loseWrite = true
	err := store.Create(context.Background(), "a.png", strings.NewReader("ours"), "image/png")
	if !errors.Is(err, storageobject.ErrOutcomeUncertain) || errors.Is(err, storageobject.ErrConflict) {
		t.Fatalf("Create = %v, want only ErrOutcomeUncertain", err)
	}
	if ids := server.ids("a.png"); !slices.Contains(ids, "v1") {
		t.Fatalf("versions = %v, want v1 kept", ids)
	}
}

func TestB2CreateIsUncertainWhenItsWriteCannotBeUndone(t *testing.T) {
	server, store := openFakeB2(t)
	server.beforePut = func() { server.add("a.png", "theirs", false) }
	server.failDelete = func() int { return http.StatusForbidden }
	err := store.Create(context.Background(), "a.png", strings.NewReader("ours"), "image/png")
	if !errors.Is(err, storageobject.ErrOutcomeUncertain) || errors.Is(err, storageobject.ErrConflict) {
		t.Fatalf("Create = %v, want only ErrOutcomeUncertain", err)
	}
}

func TestB2CreateUndoesAWriteItCannotVerify(t *testing.T) {
	server, store := openFakeB2(t)
	lists := 0
	server.failList = func() int {
		if lists++; lists > 1 {
			return http.StatusForbidden
		}
		return 0
	}
	err := store.Create(context.Background(), "a.png", strings.NewReader("ours"), "image/png")
	if err == nil || errors.Is(err, storageobject.ErrOutcomeUncertain) {
		t.Fatalf("Create = %v, want a certain failure", err)
	}
	if ids := server.ids("a.png"); len(ids) != 0 {
		t.Fatalf("versions left behind: %v", ids)
	}
}

func TestB2CreateReusesAHiddenName(t *testing.T) {
	server, store := openFakeB2(t)
	server.add("a.png", "old", false)
	server.add("a.png", "", true)
	server.add("a.png.webp", "neighbour", false)
	if err := store.Create(context.Background(), "a.png", strings.NewReader("new"), "image/png"); err != nil {
		t.Fatal(err)
	}
	if _, body := fetchMedia(t, store, MediaRequest{Key: "a.png"}); body != "new" {
		t.Fatalf("current object = %q, want new", body)
	}
}

func TestB2DeleteRemovesEveryVersionAndTheCurrentOneLast(t *testing.T) {
	server, store := openFakeB2(t)
	server.pageSize = 2
	for _, data := range []string{"one", "two", "three"} {
		server.add("a.png", data, false)
	}
	server.add("a.png", "", true)
	server.add("a.png", "current", false)
	neighbour := server.add("a.png.webp", "neighbour", false)
	if err := store.Delete(context.Background(), "a.png"); err != nil {
		t.Fatal(err)
	}
	if ids := server.ids("a.png"); len(ids) != 0 {
		t.Fatalf("versions left behind: %v", ids)
	}
	if len(server.deleted) != 5 || server.deleted[4] != "v5" {
		t.Fatalf("deleted %v, want all five with v5 last", server.deleted)
	}
	if ids := server.ids("a.png.webp"); !slices.Equal(ids, []string{neighbour}) {
		t.Fatalf("neighbour versions = %v", ids)
	}
}

func TestB2ConnectionTestFailsWithoutVersions(t *testing.T) {
	server, store := openFakeB2(t)
	server.unversioned = true
	if _, err := store.TestConnection(context.Background()); !errors.Is(err, storageobject.ErrConditionalUnsupported) {
		t.Fatalf("TestConnection = %v, want ErrConditionalUnsupported", err)
	}
	for key, versions := range server.versions {
		if len(versions) != 0 {
			t.Fatalf("test object left behind: %s %v", key, versions)
		}
	}
}
