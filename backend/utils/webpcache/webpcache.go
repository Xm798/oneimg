// Package webpcache keeps the WebP copies made for ?format=webp requests. The
// directory holds nothing that cannot be generated again.
package webpcache

import (
	"cmp"
	"crypto/sha256"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	// minEntryBytes is the disk space an entry is charged at least, so that empty
	// entries count towards the limit.
	minEntryBytes = 4096
	// touchInterval limits how often reads update the modification time, which
	// orders the entries for eviction.
	touchInterval = time.Hour
	unknownSize   = -1
)

type Cache struct {
	dir      string
	maxBytes int64

	mu   sync.Mutex
	size int64
}

var current atomic.Pointer[Cache]

func New(dir string, maxBytes int64) *Cache {
	return &Cache{dir: dir, maxBytes: maxBytes, size: unknownSize}
}

// SetCurrent installs the cache of this process.
func SetCurrent(cache *Cache) { current.Store(cache) }

// Current returns nil before SetCurrent. A nil Cache holds nothing.
func Current() *Cache { return current.Load() }

// Name identifies the copy of one stored file at one quality.
func Name(imageID int, source string, quality int) string {
	sum := sha256.Sum256([]byte(source))
	return fmt.Sprintf("%d-%x-q%d.webp", imageID, sum[:8], quality)
}

// Open reports whether name is cached. The file is nil when the cached answer is
// to serve the original.
func (c *Cache) Open(name string) (*os.File, bool) {
	if c == nil {
		return nil, false
	}
	path := filepath.Join(c.dir, name)
	file, err := os.Open(path)
	if err != nil {
		return nil, false
	}
	info, err := file.Stat()
	if err != nil {
		_ = file.Close()
		return nil, false
	}
	if now := time.Now(); now.Sub(info.ModTime()) > touchInterval {
		_ = os.Chtimes(path, now, now)
	}
	if info.Size() == 0 {
		_ = file.Close()
		return nil, true
	}
	return file, true
}

// Put stores data under name and evicts the entries unused for longest once the
// cache exceeds its limit. Empty data records that the original is to be served.
func (c *Cache) Put(name string, data []byte) error {
	if c == nil || entryBytes(int64(len(data))) > c.maxBytes {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.write(name, data); err != nil {
		return err
	}
	if c.size != unknownSize {
		c.size += entryBytes(int64(len(data)))
		if c.size <= c.maxBytes {
			return nil
		}
	}
	return c.evict()
}

func (c *Cache) write(name string, data []byte) error {
	if err := os.MkdirAll(c.dir, 0700); err != nil {
		return err
	}
	temp, err := os.CreateTemp(c.dir, ".tmp-*")
	if err != nil {
		return err
	}
	_, err = temp.Write(data)
	if err = errors.Join(err, temp.Close()); err == nil {
		err = os.Rename(temp.Name(), filepath.Join(c.dir, name))
	}
	if err != nil {
		_ = os.Remove(temp.Name())
	}
	return err
}

func (c *Cache) evict() error {
	files, err := os.ReadDir(c.dir)
	if err != nil {
		return err
	}
	entries := make([]os.FileInfo, 0, len(files))
	c.size = 0
	for _, file := range files {
		if info, err := file.Info(); err == nil && info.Mode().IsRegular() {
			entries = append(entries, info)
			c.size += entryBytes(info.Size())
		}
	}
	if c.size <= c.maxBytes {
		return nil
	}
	slices.SortFunc(entries, func(a, b os.FileInfo) int {
		return cmp.Or(a.ModTime().Compare(b.ModTime()), strings.Compare(a.Name(), b.Name()))
	})
	// Going below the limit spares the next writes another scan.
	target := c.maxBytes / 10 * 9
	for _, info := range entries {
		if c.size <= target {
			break
		}
		if err := os.Remove(filepath.Join(c.dir, info.Name())); err == nil || errors.Is(err, os.ErrNotExist) {
			c.size -= entryBytes(info.Size())
		}
	}
	return nil
}

// RemoveImages drops every copy of the given images.
func (c *Cache) RemoveImages(ids ...int) {
	if c == nil || len(ids) == 0 {
		return
	}
	removed := make(map[string]bool, len(ids))
	for _, id := range ids {
		removed[strconv.Itoa(id)] = true
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	files, err := os.ReadDir(c.dir)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			log.Printf("webp_cache_error code=list cause=%q", err)
		}
		return
	}
	for _, file := range files {
		if id, _, ok := strings.Cut(file.Name(), "-"); !ok || !removed[id] {
			continue
		}
		if err := os.Remove(filepath.Join(c.dir, file.Name())); err != nil && !errors.Is(err, os.ErrNotExist) {
			log.Printf("webp_cache_error code=remove cause=%q", err)
		}
		c.size = unknownSize
	}
}

func entryBytes(size int64) int64 { return max(size, minEntryBytes) }
