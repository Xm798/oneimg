package services

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"oneimg/backend/config"
	"oneimg/backend/models"
	"oneimg/internal/testdb"
)

func TestServicesWithContextCancelsDBQueriesAndSharesAvatarMutex(t *testing.T) {
	db := testdb.New(t)
	cfg := &config.Config{
		SqlitePath:    filepath.Join(t.TempDir(), "test.db"),
		SessionSecret: "test-session",
		ConfigSecret:  "test-config",
	}
	svc := New(db, cfg)

	canceled, cancel := context.WithCancel(context.Background())
	cancel()

	bound := svc.WithContext(canceled)

	if bound.Avatars.mu != svc.Avatars.mu {
		t.Fatal("AvatarService.WithContext did not share mutex pointer")
	}
	if bound.Users.avatars == nil || bound.Users.avatars.mu != svc.Avatars.mu {
		t.Fatal("UserService.WithContext did not bind avatars with shared mutex pointer")
	}
	if bound.Passkeys.accounts == nil {
		t.Fatal("PasskeyService.WithContext lost accounts reference")
	}

	admin := models.User{ID: 1, Role: models.RoleAdmin}

	if _, _, err := bound.Images.List(ImageListQuery{Page: 1, PageSize: 20, User: admin}); !errors.Is(err, context.Canceled) {
		t.Fatalf("Images.WithContext(canceled).List() err = %v, want context.Canceled", err)
	}
	if _, err := bound.Settings.Get(); !errors.Is(err, context.Canceled) {
		t.Fatalf("Settings.WithContext(canceled).Get() err = %v, want context.Canceled", err)
	}
	if _, err := bound.Tags.List(); !errors.Is(err, context.Canceled) {
		t.Fatalf("Tags.WithContext(canceled).List() err = %v, want context.Canceled", err)
	}
	if _, err := bound.Storage.List(); !errors.Is(err, context.Canceled) {
		t.Fatalf("Storage.WithContext(canceled).List() err = %v, want context.Canceled", err)
	}
	if _, err := bound.Stats.Dashboard(admin); !errors.Is(err, context.Canceled) {
		t.Fatalf("Stats.WithContext(canceled).Dashboard() err = %v, want context.Canceled", err)
	}
	if _, _, err := bound.Users.List(UserListQuery{Page: 1, PageSize: 20, Sort: "id", Order: "desc"}); !errors.Is(err, context.Canceled) {
		t.Fatalf("Users.WithContext(canceled).List() err = %v, want context.Canceled", err)
	}
	if _, err := bound.Accounts.Get(1); !errors.Is(err, context.Canceled) {
		t.Fatalf("Accounts.WithContext(canceled).Get() err = %v, want context.Canceled", err)
	}
	if _, err := bound.Passkeys.List(1); !errors.Is(err, context.Canceled) {
		t.Fatalf("Passkeys.WithContext(canceled).List() err = %v, want context.Canceled", err)
	}
	if _, err := bound.Tokens.List(1); !errors.Is(err, context.Canceled) {
		t.Fatalf("Tokens.WithContext(canceled).List() err = %v, want context.Canceled", err)
	}
	if _, _, err := bound.Avatars.Open(1); !errors.Is(err, context.Canceled) {
		t.Fatalf("Avatars.WithContext(canceled).Open() err = %v, want context.Canceled", err)
	}
	if err := svc.Images.Delete(canceled, 1); !errors.Is(err, context.Canceled) {
		t.Fatalf("Images.Delete(canceled) err = %v, want context.Canceled", err)
	}
	if err := svc.Storage.Delete(canceled, 2, false); !errors.Is(err, context.Canceled) {
		t.Fatalf("Storage.Delete(canceled) err = %v, want context.Canceled", err)
	}
	id := 2
	if _, err := svc.Storage.TestConnection(canceled, admin, StorageInput{}, &id); !errors.Is(err, context.Canceled) {
		t.Fatalf("Storage.TestConnection(canceled) err = %v, want context.Canceled", err)
	}
}
