package services

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"oneimg/backend/config"
	"oneimg/backend/database"
	"oneimg/backend/models"
	"oneimg/backend/storage"
	"oneimg/backend/utils/secureconfig"
)

func TestStorageTestAuthorizationAndCredentialBoundary(t *testing.T) {
	db := newServiceTestDB(t)
	config.App = &config.Config{ConfigSecret: "test-secret"}
	var requests atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusCreated)
	}))
	defer upstream.Close()
	service := NewStorageService(db)
	if err := db.Create(&models.Buckets{Id: 1, Name: "default", Type: "default"}).Error; err != nil {
		t.Fatal(err)
	}
	input := StorageInput{Name: "test", Type: "webdav", Config: map[string]any{"webdav_url": upstream.URL, "webdav_user": "user", "webdav_pass": "secret"}}
	if err := database.SyncSequences(db, nil); err != nil {
		t.Fatal(err)
	}
	bucket, err := service.Create(input)
	if err != nil {
		t.Fatal(err)
	}
	actor := models.User{ID: 2, Role: models.RoleAdmin, Permission: models.Permission{Codes: []string{"storage:create"}}}
	for _, user := range []models.User{actor, {ID: 3, Role: models.RoleUser}} {
		_, err = service.TestConnection(context.Background(), user, input, &bucket.Id)
		if !errors.Is(err, ErrPermissionDenied) {
			t.Fatal(err)
		}
	}
	if requests.Load() != 0 {
		t.Fatal("unauthorized network request")
	}
	if _, err = service.TestConnection(context.Background(), actor, input, nil); err != nil {
		t.Fatal(err)
	}
	actor.Permission.Codes = []string{"storage:update"}
	if _, err = service.TestConnection(context.Background(), actor, StorageInput{}, &bucket.Id); err != nil {
		t.Fatal(err)
	}
	before := requests.Load()
	for _, change := range []map[string]any{{"webdav_url": upstream.URL + "/other"}, {"webdav_user": "other"}} {
		if _, err = service.TestConnection(context.Background(), actor, StorageInput{Config: change}, &bucket.Id); !errors.Is(err, ErrNewEndpointCredentials) {
			t.Fatal(err)
		}
		if _, err = service.Update(bucket.Id, StorageInput{Name: "new", Type: "webdav", Config: change}); !errors.Is(err, ErrNewEndpointCredentials) {
			t.Fatal(err)
		}
	}
	if _, err = service.TestConnection(context.Background(), actor, StorageInput{Type: "ftp"}, &bucket.Id); !errors.Is(err, ErrStorageTypeInvalid) {
		t.Fatal(err)
	}
	if requests.Load() != before {
		t.Fatal("invalid destination reached network")
	}
}

func TestStorageDecryptFailureNeverSendsCiphertextToRemote(t *testing.T) {
	original := config.App
	t.Cleanup(func() { config.App = original })

	db := newServiceTestDB(t)
	config.App = &config.Config{ConfigSecret: "original-secret"}
	var requests atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()

	if err := db.Create(&models.Buckets{Id: 1, Name: "default", Type: "default"}).Error; err != nil {
		t.Fatal(err)
	}
	if err := database.SyncSequences(db, nil); err != nil {
		t.Fatal(err)
	}
	service := NewStorageService(db)
	bucket, err := service.Create(StorageInput{
		Name: "dav", Type: "webdav",
		Config: map[string]any{"webdav_url": upstream.URL, "webdav_user": "alice", "webdav_pass": "real-pass"},
	})
	if err != nil {
		t.Fatal(err)
	}
	var stored models.Buckets
	if err := db.First(&stored, bucket.Id).Error; err != nil {
		t.Fatal(err)
	}

	// SessionSecret is set to detect a fallback to it.
	config.App = &config.Config{ConfigSecret: "", SessionSecret: "session-secret"}
	if _, err := service.Create(StorageInput{
		Name: "dav-empty", Type: "webdav",
		Config: map[string]any{"webdav_url": upstream.URL, "webdav_user": "alice", "webdav_pass": "real-pass"},
	}); !errors.Is(err, secureconfig.ErrConfigSecretRequired) {
		t.Fatalf("Create with empty CONFIG_SECRET err = %v, want ErrConfigSecretRequired", err)
	}
	if _, err := storage.DefaultFactory.Open(stored); !errors.Is(err, secureconfig.ErrConfigSecretRequired) {
		t.Fatalf("opening a WebDAV store with empty CONFIG_SECRET err = %v, want ErrConfigSecretRequired", err)
	}

	config.App = &config.Config{ConfigSecret: "wrong-secret"}
	actor := models.User{ID: models.SuperAdminID, Role: models.RoleAdmin}
	if _, err := service.TestConnection(context.Background(), actor, StorageInput{}, &stored.Id); err == nil {
		t.Fatal("TestConnection succeeded with wrong CONFIG_SECRET")
	}
	if err := deleteStoredImage(context.Background(), models.Image{Url: "/a.png", Storage: "webdav"}, stored); err == nil {
		t.Fatal("deleteStoredImage succeeded with wrong CONFIG_SECRET")
	}
	if _, err := storage.DefaultFactory.Open(models.Buckets{Type: "s3", Config: map[string]any{
		"s3_endpoint": upstream.URL, "s3_bucket": "b", "s3_access_key": "enc:v1:corrupted", "s3_secret_key": "enc:v1:corrupted",
	}}); err == nil {
		t.Fatal("opening an S3 store accepted corrupted ciphertext")
	}
	if _, err := storage.DefaultFactory.Open(models.Buckets{Type: "r2", Config: map[string]any{
		"r2_endpoint": upstream.URL, "r2_bucket": "b", "r2_access_key": "enc:v1:corrupted", "r2_secret_key": "enc:v1:corrupted",
	}}); err == nil {
		t.Fatal("opening an R2 store accepted corrupted ciphertext")
	}
	if _, err := storage.DefaultFactory.Open(models.Buckets{Type: "ftp", Config: map[string]any{
		"ftp_host": "127.0.0.1", "ftp_port": 21, "ftp_user": "enc:v1:corrupted", "ftp_pass": "enc:v1:corrupted",
	}}); err == nil {
		t.Fatal("opening an FTP store accepted corrupted ciphertext")
	}
	if requests.Load() != 0 {
		t.Fatalf("decrypt failure sent %d requests to upstream", requests.Load())
	}
}

func TestB2StorageKeepsItsCredentialsPrivateAndBoundToTheEndpoint(t *testing.T) {
	original := config.App
	t.Cleanup(func() { config.App = original })
	config.App = &config.Config{ConfigSecret: "test-secret"}
	db := newServiceTestDB(t)
	if err := db.Create(&models.Buckets{Id: 1, Name: "default", Type: "default"}).Error; err != nil {
		t.Fatal(err)
	}
	if err := database.SyncSequences(db, nil); err != nil {
		t.Fatal(err)
	}
	service := NewStorageService(db)
	bucket, err := service.Create(StorageInput{Name: "b2", Type: "b2", Config: map[string]any{
		"b2_endpoint": "https://s3.us-west-004.backblazeb2.com", "b2_bucket": "media",
		"b2_access_key": "key-id", "b2_secret_key": "application-key", "public_domain": "img.example.test",
	}})
	if err != nil {
		t.Fatal(err)
	}
	if bucket.Config["public_domain"] != "https://img.example.test" {
		t.Fatalf("public_domain = %v", bucket.Config["public_domain"])
	}
	var stored models.Buckets
	if err := db.First(&stored, bucket.Id).Error; err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"b2_access_key", "b2_secret_key"} {
		if value, _ := stored.Config[key].(string); !secureconfig.IsEncryptedValue(value) {
			t.Errorf("%s is stored in plain text", key)
		}
		if bucket.Config[key] != "" {
			t.Errorf("%s is returned to the client", key)
		}
	}
	for key, value := range map[string]string{"b2_endpoint": "https://other.example.test", "b2_bucket": "other", "b2_access_key": "other"} {
		if _, err := service.Update(bucket.Id, StorageInput{Name: "b2", Type: "b2", Config: map[string]any{key: value}}); !errors.Is(err, ErrNewEndpointCredentials) {
			t.Errorf("changing %s without the secret = %v, want ErrNewEndpointCredentials", key, err)
		}
	}
}
