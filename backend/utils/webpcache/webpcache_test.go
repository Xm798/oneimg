package webpcache

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func put(t *testing.T, cache *Cache, name string, size int) {
	t.Helper()
	if err := cache.Put(name, bytes.Repeat([]byte("x"), size)); err != nil {
		t.Fatal(err)
	}
}

func requireCached(t *testing.T, cache *Cache, name string, want bool) {
	t.Helper()
	file, found := cache.Open(name)
	if file != nil {
		_ = file.Close()
	}
	if found != want {
		t.Fatalf("%s cached = %v, want %v", name, found, want)
	}
}

func TestCacheStoresCopiesAndKeepOriginalMarkers(t *testing.T) {
	cache := New(filepath.Join(t.TempDir(), "cache"), 1<<20)
	name := Name(1, "/uploads/a.png", 85)
	requireCached(t, cache, name, false)
	if err := cache.Put(name, []byte("webp")); err != nil {
		t.Fatal(err)
	}
	file, found := cache.Open(name)
	if !found || file == nil {
		t.Fatal("stored copy not found")
	}
	defer file.Close()
	if data, err := io.ReadAll(file); err != nil || string(data) != "webp" {
		t.Fatalf("stored copy = %q, %v", data, err)
	}

	marker := Name(2, "/uploads/b.png", 85)
	put(t, cache, marker, 0)
	if file, found := cache.Open(marker); !found || file != nil {
		t.Fatalf("marker = %v, %v", file, found)
	}
	if Name(1, "/uploads/a.png", 70) == name || Name(1, "/uploads/c.png", 85) == name {
		t.Fatal("quality and source must be part of the name")
	}
}

func TestCacheEvictsEntriesUnusedForLongest(t *testing.T) {
	dir := t.TempDir()
	cache := New(dir, 100_000)
	old, used, fresh := Name(1, "a", 85), Name(2, "b", 85), Name(3, "c", 85)
	put(t, cache, old, 40_000)
	put(t, cache, used, 40_000)
	for i, name := range []string{used, old} {
		stamp := time.Now().Add(-time.Duration(48-i) * time.Hour)
		if err := os.Chtimes(filepath.Join(dir, name), stamp, stamp); err != nil {
			t.Fatal(err)
		}
	}
	requireCached(t, cache, used, true)
	put(t, cache, fresh, 40_000)
	requireCached(t, cache, old, false)
	requireCached(t, cache, used, true)
	requireCached(t, cache, fresh, true)

	// A restarted process counts what is already there.
	restarted := New(dir, 100_000)
	put(t, restarted, Name(4, "d", 85), 40_000)
	if files, err := os.ReadDir(dir); err != nil || len(files) != 2 {
		t.Fatalf("%d files after restart, %v", len(files), err)
	}
	put(t, restarted, Name(5, "e", 85), 100_001)
	requireCached(t, restarted, Name(5, "e", 85), false)
}

func TestCacheRemovesOnlyTheCopiesOfDeletedImages(t *testing.T) {
	cache := New(t.TempDir(), 1<<20)
	cache.RemoveImages(1)
	put(t, cache, Name(1, "a", 85), 10)
	put(t, cache, Name(1, "a", 70), 0)
	put(t, cache, Name(11, "a", 85), 10)
	cache.RemoveImages(1)
	requireCached(t, cache, Name(1, "a", 85), false)
	requireCached(t, cache, Name(1, "a", 70), false)
	requireCached(t, cache, Name(11, "a", 85), true)

	var none *Cache
	none.RemoveImages(1)
	requireCached(t, none, Name(1, "a", 85), false)
	if err := none.Put("x", nil); err != nil {
		t.Fatal(err)
	}
}
