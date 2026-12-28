package uploads

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"oneimg/backend/database"
	"oneimg/backend/models"
	"oneimg/backend/storage"
	"oneimg/backend/utils/images"
	"oneimg/backend/utils/storageobject"
	"oneimg/internal/testdb"
)

// stubStore implements the Store calls an upload makes.
type stubStore struct {
	storage.Store
	create func(context.Context, string, io.ReadSeeker, string) error
	remove func(context.Context, string) error
}

func (s stubStore) Create(ctx context.Context, key string, body io.ReadSeeker, contentType string) error {
	return s.create(ctx, key, body, contentType)
}

func (s stubStore) Delete(ctx context.Context, key string) error { return s.remove(ctx, key) }

func TestS3AndR2ConditionalCreation(t *testing.T) {
	for _, kind := range []string{"s3", "r2"} {
		t.Run(kind, func(t *testing.T) {
			var stored []byte
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPut || r.Header.Get("If-None-Match") != "*" {
					t.Error("missing conditional PUT", r.Method, r.Header)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				if strings.HasSuffix(r.URL.Path, "/unsupported") {
					w.WriteHeader(http.StatusNotImplemented)
					_, _ = w.Write([]byte(`<Error><Code>NotImplemented</Code></Error>`))
					return
				}
				if stored != nil {
					w.WriteHeader(http.StatusPreconditionFailed)
					_, _ = w.Write([]byte(`<Error><Code>PreconditionFailed</Code></Error>`))
					return
				}
				stored, _ = io.ReadAll(r.Body)
				w.WriteHeader(http.StatusOK)
			}))
			defer upstream.Close()
			cfg := map[string]any{
				kind + "_endpoint": upstream.URL, kind + "_bucket": "test-bucket",
				kind + "_access_key": "test-only-access-key", kind + "_secret_key": "test-only-secret-key",
			}
			store, err := storage.DefaultFactory.Open(models.Buckets{Type: kind, Config: cfg})
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			if err := store.Create(context.Background(), "/object", bytes.NewReader([]byte("original")), "image/png"); err != nil {
				t.Fatal(err)
			}
			if err := store.Create(context.Background(), "/object", bytes.NewReader([]byte("replacement")), "image/png"); !errors.Is(err, storageobject.ErrConflict) {
				t.Fatal("collision was not rejected", err)
			}
			if string(stored) != "original" {
				t.Fatal("original object changed")
			}
			if err := store.Create(context.Background(), "/unsupported", bytes.NewReader([]byte("replacement")), "image/png"); !errors.Is(err, storageobject.ErrOutcomeUncertain) {
				t.Fatal("unsupported conditional creation did not fail closed", err)
			}
		})
	}
}

func TestCollisionRetriesAreBoundedAndUseNewKeys(t *testing.T) {
	images.InitImageService()
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/", nil)
	header := uploadHeader(t, "same.png", "image/png", []byte("test-only"))
	setting := &models.Settings{SaveOriginalName: true}
	processed := &preparedUpload{
		ProcessedImage: &images.ProcessedImage{UniqueFileName: images.ImageSvc.BuildOutputFileName(header.Filename, ".png", *setting, 1), OutputExt: ".png"},
		Body:           bytes.NewReader([]byte("test-only")),
	}
	seen := map[string]bool{}
	store := stubStore{create: func(_ context.Context, key string, _ io.ReadSeeker, _ string) error {
		if seen[key] {
			t.Error("retry reused a conflicting key")
		}
		seen[key] = true
		return storageobject.ErrConflict
	}, remove: func(context.Context, string) error {
		t.Error("deleted an existing conflicting object")
		return nil
	}}
	_, err := createProcessedUpload(c, setting, &models.Buckets{Type: "default"}, header, processed, store)
	if !errors.Is(err, storageobject.ErrConflict) || len(seen) != 3 {
		t.Fatal("retry count is not three", len(seen), err)
	}
}

func TestUploadKeysFollowStorageType(t *testing.T) {
	images.InitImageService()
	header := uploadHeader(t, "photo.png", "image/png", []byte("test-only"))
	setting := &models.Settings{DefaultPath: "/img/../{role}"}
	for storageType, want := range map[string]string{"default": "/uploads/img/user/", "s3": "/img/user/", "ftp": "/img/user/"} {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, "/", nil)
		c.Set("user_role", models.RoleUser)
		processed := &preparedUpload{
			ProcessedImage: &images.ProcessedImage{UniqueFileName: "photo.png", OutputExt: ".png", MimeType: "image/png"},
			Body:           bytes.NewReader([]byte("test-only")),
		}
		var key string
		store := stubStore{create: func(_ context.Context, k string, _ io.ReadSeeker, _ string) error {
			key = k
			return nil
		}, remove: func(context.Context, string) error { return nil }}
		if _, err := createProcessedUpload(c, setting, &models.Buckets{Type: storageType}, header, processed, store); err != nil {
			t.Fatal(storageType, err)
		}
		if key != want+"photo.png" {
			t.Errorf("%s key = %q, want %q", storageType, key, want+"photo.png")
		}
	}
}

func TestLocalUploadOutsideUploadsPathStaysInUploadsDirectory(t *testing.T) {
	t.Chdir(t.TempDir())
	db := testdb.New(t)
	origDB := database.GetDB()
	database.SetDB(db)
	t.Cleanup(func() { database.SetDB(origDB) })
	images.InitImageService()
	var buf bytes.Buffer
	if err := png.Encode(&buf, image.NewRGBA(image.Rect(0, 0, 2, 2))); err != nil {
		t.Fatal(err)
	}
	setting := models.Settings{AllowedTypes: "image/png", MaxFileSize: 1024, DefaultPath: "/data/{year}"}
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/", nil)
	c.Set("user_id", 1)
	result, err := UploadWithStore(c, &setting, &models.Buckets{Id: 1, Type: "default"}, uploadHeader(t, "photo.png", "image/png", buf.Bytes()), storage.NewLocalStore())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(result.URL, "/uploads/data/") {
		t.Fatalf("local key = %q, want it under /uploads/data/", result.URL)
	}
	if _, err := os.Stat(strings.TrimPrefix(result.URL, "/")); err != nil {
		t.Fatal("file not written under uploads", err)
	}
	if entries, _ := os.ReadDir("data"); len(entries) != 0 {
		t.Fatalf("media written into data directory: %v", entries)
	}
}

func TestPreparedImageSpoolsToDiskAndReleasesSlotBeforeStorage(t *testing.T) {
	temp := t.TempDir()
	t.Setenv("TMPDIR", temp)
	images.InitImageService()
	var data bytes.Buffer
	if err := png.Encode(&data, image.NewRGBA(image.Rect(0, 0, 2, 2))); err != nil {
		t.Fatal(err)
	}
	setting := &models.Settings{AllowedTypes: "image/png", MaxFileSize: 1024, Thumbnail: false}
	prepared, err := prepareUpload(context.Background(), uploadHeader(t, "photo.png", "image/png", data.Bytes()), setting, 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(prepared.OriginalBytes) != 0 || len(prepared.CompressedBytes) != 0 {
		prepared.Close()
		t.Fatalf("full image buffers outlived processing slot: original=%d compressed=%d", len(prepared.OriginalBytes), len(prepared.CompressedBytes))
	}
	if len(prepared.ThumbnailBytes) != 0 {
		prepared.Close()
		t.Fatalf("thumbnail generated when disabled: %d bytes", len(prepared.ThumbnailBytes))
	}
	if prepared.OriginalSize != int64(data.Len()) || prepared.FileSize != int64(data.Len()) {
		prepared.Close()
		t.Fatalf("sizes = (%d, %d), want (%d, %d)", prepared.OriginalSize, prepared.FileSize, data.Len(), data.Len())
	}
	spools, err := filepath.Glob(filepath.Join(temp, "oneimg-upload-*"))
	if err != nil || len(spools) != 1 {
		prepared.Close()
		t.Fatalf("expected 1 spool file before Close, got %v (err=%v)", spools, err)
	}
	// Slot must already be released so slow remote storage I/O does not block other uploads/avatars.
	_, release, err := images.AcquireProcessing(context.Background())
	if err != nil {
		prepared.Close()
		t.Fatalf("slot was not released before storage I/O: %v", err)
	}
	release()

	body, err := io.ReadAll(prepared.Body)
	if err != nil || !bytes.Equal(body, data.Bytes()) {
		prepared.Close()
		t.Fatalf("spooled body mismatch: err=%v len=%d", err, len(body))
	}
	prepared.Close()
	prepared.Close() // idempotent
	spools, _ = filepath.Glob(filepath.Join(temp, "oneimg-upload-*"))
	if len(spools) != 0 {
		t.Fatalf("spool files were not cleaned on Close: %v", spools)
	}
}

func TestSlowStorageWriteDoesNotHoldProcessingSlotAndCleansSpool(t *testing.T) {
	for _, tc := range []struct {
		name     string
		writeErr error
	}{
		{name: "success", writeErr: nil},
		{name: "error", writeErr: storageobject.ErrOutcomeUncertain},
	} {
		t.Run(tc.name, func(t *testing.T) {
			temp := t.TempDir()
			t.Setenv("TMPDIR", temp)
			images.InitImageService()
			var data bytes.Buffer
			if err := png.Encode(&data, image.NewRGBA(image.Rect(0, 0, 4, 4))); err != nil {
				t.Fatal(err)
			}
			header := uploadHeader(t, "slow.png", "image/png", data.Bytes())
			setting := &models.Settings{AllowedTypes: "image/png", MaxFileSize: 4096}
			prepared, err := prepareUpload(context.Background(), header, setting, 1)
			if err != nil {
				t.Fatal(err)
			}

			entered := make(chan struct{})
			unblock := make(chan struct{})
			store := stubStore{
				create: func(_ context.Context, _ string, body io.ReadSeeker, _ string) error {
					close(entered)
					<-unblock
					if tc.writeErr != nil {
						return tc.writeErr
					}
					got, err := io.ReadAll(body)
					if err != nil || !bytes.Equal(got, data.Bytes()) {
						return errors.New("spooled body mismatch during storage write")
					}
					return nil
				},
				remove: func(context.Context, string) error { return nil },
			}

			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodPost, "/", nil)
			errCh := make(chan error, 1)
			go func() {
				var err error
				defer func() {
					prepared.Close()
					errCh <- err
				}()
				_, err = createProcessedUpload(c, setting, &models.Buckets{Id: 2, Type: "s3"}, header, prepared, store)
			}()

			<-entered
			// While remote upload is blocked in writer.create, another upload/avatar must acquire the slot immediately.
			_, release, err := images.AcquireProcessing(context.Background())
			if err != nil {
				close(unblock)
				<-errCh
				t.Fatalf("processing slot blocked during remote storage write: %v", err)
			}
			release()
			close(unblock)

			gotErr := <-errCh
			if !errors.Is(gotErr, tc.writeErr) {
				t.Fatalf("createProcessedUpload() err = %v, want %v", gotErr, tc.writeErr)
			}
			spools, _ := filepath.Glob(filepath.Join(temp, "oneimg-upload-*"))
			if len(spools) != 0 {
				t.Fatalf("spool file leaked after %s path: %v", tc.name, spools)
			}
		})
	}
}

func TestExclusiveLocalCreationAndSameNameAcrossUsers(t *testing.T) {
	t.Chdir(t.TempDir())
	db := testdb.New(t)
	origDB := database.GetDB()
	database.SetDB(db)
	t.Cleanup(func() { database.SetDB(origDB) })
	store := storage.NewLocalStore()
	images.InitImageService()
	var buf bytes.Buffer
	if err := png.Encode(&buf, image.NewRGBA(image.Rect(0, 0, 2, 2))); err != nil {
		t.Fatal(err)
	}
	header := uploadHeader(t, "same.png", "image/png", buf.Bytes())
	setting := models.Settings{AllowedTypes: "image/png", MaxFileSize: 1024, SaveOriginalName: true, Thumbnail: true, DefaultPath: "uploads/{filename}"}
	bucket := models.Buckets{Id: 1, Type: "default"}
	var keys []string
	for _, user := range []int{1, 2} {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest("POST", "/", nil)
		c.Set("user_id", user)
		result, err := UploadWithStore(c, &setting, &bucket, header, store)
		if err != nil {
			t.Fatal(err)
		}
		if len(result.CreatedObjects) != 2 {
			t.Fatal("missing cleanup capabilities")
		}
		keys = append(keys, result.URL)
		body, err := os.ReadFile(strings.TrimPrefix(result.URL, "/"))
		if err != nil || !bytes.Equal(body, buf.Bytes()) {
			t.Fatal(err)
		}
		if filepath.Base(result.URL) == filepath.Base(result.ThumbnailURL) {
			t.Fatal("unexpected same extension check")
		}
	}
	if keys[0] == keys[1] {
		t.Fatal("cross-user object reuse")
	}
	if err := store.Create(context.Background(), keys[0], strings.NewReader("overwrite"), "image/png"); !errors.Is(err, storageobject.ErrConflict) {
		t.Fatal(err)
	}
	if body, err := os.ReadFile(strings.TrimPrefix(keys[0], "/")); err != nil || !bytes.Equal(body, buf.Bytes()) {
		t.Fatal("existing object changed", err)
	}
}
