// Package webpcache keeps the WebP copies made for ?format=webp requests. The
// directory holds nothing that cannot be generated again.
package webpcache

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strconv"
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

// Cache keeps the copies of each image in a directory named after its ID.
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

// Name identifies the copy of one stored file at one quality. It is a relative path.
func Name(imageID int, source string, quality int) string {
	sum := sha256.Sum256([]byte(source))
	return filepath.Join(strconv.Itoa(imageID), fmt.Sprintf("%x-q%d.webp", sum[:8], quality))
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
	path := filepath.Join(c.dir, name)
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	temp, err := os.CreateTemp(filepath.Dir(path), ".tmp-*")
	if err != nil {
		return err
	}
	_, err = temp.Write(data)
	if err = errors.Join(err, temp.Close()); err == nil {
		err = os.Rename(temp.Name(), path)
	}
	if err != nil {
		_ = os.Remove(temp.Name())
	}
	return err
}

type entry struct {
	path string
	info os.FileInfo
}

func (c *Cache) evict() error {
	var entries []entry
	c.size = 0
	err := filepath.WalkDir(c.dir, func(path string, item os.DirEntry, err error) error {
		if err != nil || !item.Type().IsRegular() {
			return err
		}
		info, err := item.Info()
		if err != nil {
			return err
		}
		entries = append(entries, entry{path, info})
		c.size += entryBytes(info.Size())
		return nil
	})
	if err != nil {
		c.size = unknownSize
		return err
	}
	if c.size <= c.maxBytes {
		return nil
	}
	slices.SortStableFunc(entries, func(a, b entry) int { return a.info.ModTime().Compare(b.info.ModTime()) })
	// Going below the limit spares the next writes another scan.
	target := c.maxBytes / 10 * 9
	for _, item := range entries {
		if c.size <= target {
			break
		}
		if err := os.Remove(item.path); err == nil {
			c.size -= entryBytes(item.info.Size())
			_ = os.Remove(filepath.Dir(item.path)) // Fails while the image has other copies
		}
	}
	return nil
}

// RemoveImages drops every copy of the given images.
func (c *Cache) RemoveImages(ids ...int) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, id := range ids {
		dir := filepath.Join(c.dir, strconv.Itoa(id))
		files, err := os.ReadDir(dir)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		var freed int64
		for _, file := range files {
			if info, err := file.Info(); err == nil {
				freed += entryBytes(info.Size())
			}
		}
		if err := errors.Join(err, os.RemoveAll(dir)); err != nil {
			log.Printf("webp_cache_error code=remove cause=%q", err)
			c.size = unknownSize
		} else if c.size != unknownSize {
			c.size -= freed
		}
	}
}

func entryBytes(size int64) int64 { return max(size, minEntryBytes) }
