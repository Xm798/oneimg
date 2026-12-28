package services

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"oneimg/backend/models"
)

// deleteBackend is a storage backend whose deletes can be made to fail per key.
type deleteBackend struct {
	bucketType string
	config     map[string]any
	put        func(key string)
	fail       func(key string)
	heal       func(key string)
	exists     func(key string) bool
	logins     func() int
}

type remoteObjects struct {
	mu      sync.Mutex
	keys    map[string]bool
	failing map[string]bool
}

func (o *remoteObjects) set(target *map[string]bool, value bool) func(string) {
	return func(key string) {
		o.mu.Lock()
		defer o.mu.Unlock()
		if *target == nil {
			*target = map[string]bool{}
		}
		(*target)[strings.TrimPrefix(key, "/")] = value
	}
}

func (o *remoteObjects) exists(key string) bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.keys[strings.TrimPrefix(key, "/")]
}

func (o *remoteObjects) remove(key string) (found, failed bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.failing[key] {
		return true, true
	}
	found = o.keys[key]
	delete(o.keys, key)
	return found, false
}

func (o *remoteObjects) names(dir string) (names []string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	for key, exists := range o.keys {
		if exists && path.Dir(key) == dir {
			names = append(names, path.Base(key))
		}
	}
	return names
}

func (o *remoteObjects) backend(bucketType string, config map[string]any) deleteBackend {
	return deleteBackend{
		bucketType: bucketType,
		config:     config,
		put:        o.set(&o.keys, true),
		fail:       o.set(&o.failing, true),
		heal:       o.set(&o.failing, false),
		exists:     o.exists,
	}
}

func localDeleteBackend(t *testing.T) deleteBackend {
	t.Chdir(t.TempDir())
	file := func(key string) string {
		if strings.HasPrefix(key, "/thumbnails/") {
			return "data" + key
		}
		return strings.TrimPrefix(key, "/")
	}
	put := func(key string) { writeAccountingFile(t, file(key), []byte("object")) }
	remove := func(key string) {
		if err := os.RemoveAll(file(key)); err != nil {
			t.Fatal(err)
		}
	}
	return deleteBackend{
		bucketType: "default",
		config:     map[string]any{},
		put:        put,
		// A non-empty directory in place of the file cannot be removed.
		fail: func(key string) { remove(key); writeAccountingFile(t, file(key)+"/child", nil) },
		heal: func(key string) { remove(key); put(key) },
		exists: func(key string) bool {
			_, err := os.Stat(file(key))
			return err == nil
		},
	}
}

func s3DeleteBackend(t *testing.T) deleteBackend {
	objects := &remoteObjects{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key, ok := strings.CutPrefix(r.URL.Path, "/media/")
		if r.Method != http.MethodDelete || !ok {
			t.Errorf("unexpected S3 request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if _, failed := objects.remove(key); failed {
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`<Error><Code>AccessDenied</Code></Error>`))
			return
		}
		// S3 reports success for missing keys too.
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(server.Close)
	return objects.backend("s3", map[string]any{
		"s3_endpoint": server.URL, "s3_bucket": "media", "s3_access_key": "test", "s3_secret_key": "test-only",
	})
}

func webdavDeleteBackend(t *testing.T) deleteBackend {
	objects := &remoteObjects{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "PROPFIND" && r.URL.Path == "/" {
			w.WriteHeader(http.StatusMultiStatus)
			return
		}
		if r.Method != http.MethodDelete {
			t.Errorf("unexpected WebDAV method %s", r.Method)
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		switch found, failed := objects.remove(strings.TrimPrefix(r.URL.Path, "/")); {
		case failed:
			w.WriteHeader(http.StatusInternalServerError)
		case !found:
			w.WriteHeader(http.StatusNotFound)
		default:
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	t.Cleanup(server.Close)
	return objects.backend("webdav", map[string]any{
		"webdav_url": server.URL, "webdav_user": "test", "webdav_pass": "test-only",
	})
}

func ftpDeleteBackend(t *testing.T) deleteBackend {
	objects := &remoteObjects{}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	var logins atomic.Int32
	serve := func(conn net.Conn) {
		defer conn.Close()
		reply := func(line string) { _, _ = fmt.Fprintf(conn, "%s\r\n", line) }
		data, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			return
		}
		defer data.Close()
		reply("220 ready")
		scanner := bufio.NewScanner(conn)
		for scanner.Scan() {
			command, argument, _ := strings.Cut(scanner.Text(), " ")
			switch command {
			case "USER":
				reply("331 password required")
			case "PASS":
				logins.Add(1)
				reply("230 logged in")
			case "TYPE", "NOOP", "OPTS":
				reply("200 OK")
			case "EPSV":
				reply(fmt.Sprintf("229 Entering Extended Passive Mode (|||%d|)", data.Addr().(*net.TCPAddr).Port))
			case "LIST":
				reply("150 listing")
				listing, err := data.Accept()
				if err != nil {
					return
				}
				for _, name := range objects.names(argument) {
					_, _ = fmt.Fprintf(listing, "-rw-r--r-- 1 owner group 6 Jan 01 00:00 %s\r\n", name)
				}
				_ = listing.Close()
				reply("226 complete")
			case "SIZE":
				if objects.exists(argument) {
					reply("213 6")
				} else {
					reply("550 unavailable")
				}
			case "DELE":
				switch found, failed := objects.remove(argument); {
				case failed:
					reply("450 file busy")
				case !found:
					reply("550 unavailable")
				default:
					reply("250 deleted")
				}
			case "QUIT":
				reply("221 goodbye")
				return
			default:
				reply("502 unsupported")
			}
		}
	}
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go serve(conn)
		}
	}()
	backend := objects.backend("ftp", map[string]any{
		"ftp_host": "127.0.0.1", "ftp_port": listener.Addr().(*net.TCPAddr).Port, "ftp_user": "test", "ftp_pass": "test-only",
	})
	backend.logins = func() int { return int(logins.Load()) }
	return backend
}

func TestInterruptedDeleteAndPurgeCanBeRetriedOnEveryBackend(t *testing.T) {
	for name, open := range map[string]func(*testing.T) deleteBackend{
		"local": localDeleteBackend, "s3": s3DeleteBackend, "webdav": webdavDeleteBackend, "ftp": ftpDeleteBackend,
	} {
		t.Run(name, func(t *testing.T) {
			backend := open(t)
			db := newServiceTestDB(t)
			const count, size = 4, int64(100)
			if err := db.Create(&models.Buckets{
				Id: 2, Name: name, Type: backend.bucketType, Config: backend.config, Usage: uint64(count * size),
			}).Error; err != nil {
				t.Fatal(err)
			}
			var records []models.Image
			for i := 1; i <= count; i++ {
				bytes := size
				record := models.Image{
					Url: fmt.Sprintf("/uploads/%d.png", i), Thumbnail: fmt.Sprintf("/thumbnails/%d.webp", i),
					Storage: backend.bucketType, BucketId: 2, FileSize: size, StorageBytes: &bytes,
				}
				backend.put(record.Url)
				backend.put(record.Thumbnail)
				records = append(records, record)
			}
			if err := db.Create(&records).Error; err != nil {
				t.Fatal(err)
			}
			requireRemaining := func(want ...int) {
				t.Helper()
				var ids []int
				if err := db.Model(&models.Image{}).Order("id").Pluck("id", &ids).Error; err != nil {
					t.Fatal(err)
				}
				var bucket models.Buckets
				if err := db.First(&bucket, 2).Error; err != nil {
					t.Fatal(err)
				}
				if !slices.Equal(ids, want) || bucket.Usage != uint64(len(want))*uint64(size) {
					t.Fatalf("records = %v, usage = %d, want records %v", ids, bucket.Usage, want)
				}
			}

			backend.fail(records[0].Url)
			if err := NewImageService(db).Delete(context.Background(), records[0].Id); !errors.Is(err, ErrStorageDelete) {
				t.Fatalf("interrupted delete error = %v, want ErrStorageDelete", err)
			}
			if backend.exists(records[0].Thumbnail) || !backend.exists(records[0].Url) {
				t.Fatal("want the thumbnail gone, which the retry then misses, and the main object kept")
			}
			requireRemaining(records[0].Id, records[1].Id, records[2].Id, records[3].Id)
			backend.heal(records[0].Url)
			if err := NewImageService(db).Delete(context.Background(), records[0].Id); err != nil {
				t.Fatalf("retried delete: %v", err)
			}
			requireRemaining(records[1].Id, records[2].Id, records[3].Id)

			backend.fail(records[2].Url)
			if err := NewStorageService(db).Delete(context.Background(), 2, true); !errors.Is(err, ErrStorageDelete) {
				t.Fatalf("interrupted purge error = %v, want ErrStorageDelete", err)
			}
			requireRemaining(records[2].Id, records[3].Id)
			backend.heal(records[2].Url)
			if err := NewStorageService(db).Delete(context.Background(), 2, true); err != nil {
				t.Fatalf("retried purge: %v", err)
			}

			var images, buckets int64
			if err := errors.Join(
				db.Model(&models.Image{}).Count(&images).Error,
				db.Model(&models.Buckets{}).Where("id = ?", 2).Count(&buckets).Error,
			); err != nil {
				t.Fatal(err)
			}
			if images != 0 || buckets != 0 {
				t.Fatalf("images = %d, buckets = %d, want none", images, buckets)
			}
			for _, record := range records {
				if backend.exists(record.Url) || backend.exists(record.Thumbnail) {
					t.Fatalf("objects of image %d left behind", record.Id)
				}
			}
		})
	}
}

func TestBucketDeleteHandlesMoreRecordsThanSQLiteVariables(t *testing.T) {
	for _, purge := range []bool{true, false} {
		t.Run(fmt.Sprintf("purge=%v", purge), func(t *testing.T) {
			t.Chdir(t.TempDir())
			db := newServiceTestDB(t)
			const total = 32766 + 234
			if err := db.Create(&[]models.Buckets{
				{Id: 1, Name: "local", Type: "default", Usage: 7},
				{Id: 2, Name: "large", Type: "default", Usage: total},
			}).Error; err != nil {
				t.Fatal(err)
			}
			writeAccountingFile(t, "uploads/shared.png", []byte("shared"))
			writeAccountingFile(t, "uploads/last.png", []byte("last"))
			sharedSize, size := int64(7), int64(1)
			images := make([]models.Image, 0, total+1)
			images = append(images, models.Image{Url: "/uploads/shared.png", Storage: "default", BucketId: 1, StorageBytes: &sharedSize})
			for i := 1; i <= total; i++ {
				url := fmt.Sprintf("/uploads/missing-%d.png", i)
				switch i {
				case 1:
					url = "uploads/shared.png"
				case total:
					url = "/uploads/last.png"
				}
				images = append(images, models.Image{Url: url, Storage: "default", BucketId: 2, FileSize: size, StorageBytes: &size})
			}
			if err := db.CreateInBatches(&images, 500).Error; err != nil {
				t.Fatal(err)
			}
			if err := db.Exec("INSERT INTO image_to_tags (image_id, tag_id) SELECT id, 1 FROM images").Error; err != nil {
				t.Fatal(err)
			}

			if err := NewStorageService(db).Delete(context.Background(), 2, purge); err != nil {
				t.Fatal(err)
			}

			var remaining, links, buckets int64
			if err := errors.Join(
				db.Model(&models.Image{}).Count(&remaining).Error,
				db.Model(&models.ImageToTags{}).Count(&links).Error,
				db.Model(&models.Buckets{}).Where("id = ?", 2).Count(&buckets).Error,
			); err != nil {
				t.Fatal(err)
			}
			if remaining != 1 || links != 1 || buckets != 0 {
				t.Fatalf("images = %d, tag links = %d, large buckets = %d, want 1, 1, 0", remaining, links, buckets)
			}
			var local models.Buckets
			if err := db.First(&local, 1).Error; err != nil || local.Usage != 7 {
				t.Fatalf("other bucket usage = %d, err = %v, want 7", local.Usage, err)
			}
			if _, err := os.Stat("uploads/shared.png"); err != nil {
				t.Fatal("shared object was removed", err)
			}
			if _, err := os.Stat("uploads/last.png"); os.IsNotExist(err) != purge {
				t.Fatalf("last object stat = %v with purge=%v", err, purge)
			}
		})
	}
}
