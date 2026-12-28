package app

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/bcrypt"
	"gorm.io/gorm"

	"oneimg/backend/config"
	"oneimg/backend/database"
	"oneimg/backend/models"
	"oneimg/backend/services"
	"oneimg/backend/utils/localsecret"
	"oneimg/backend/utils/publicurl"
	"oneimg/internal/testdb"
)

func startupTestConfig(root, dbType string) *config.Config {
	return &config.Config{
		DBType:            dbType,
		SqlitePath:        filepath.Join(root, "database", "oneimg.db"),
		StateDir:          filepath.Join(root, "state"),
		DefaultUser:       "admin",
		AppURL:            "http://localhost:8080",
		ConfigSecret:      "startup-runner-test-secret",
		ImageMaxPixels:    40000000,
		ImageMaxDimension: 16384,
	}
}

func isUnfilteredImagesFullScan(sql string) bool {
	cleaned := strings.NewReplacer("`", "", `"`, "").Replace(strings.ToLower(sql))
	normalized := strings.Join(strings.Fields(cleaned), " ")
	if !strings.HasPrefix(normalized, "select * from images") {
		return false
	}
	return !strings.Contains(normalized, " where ") &&
		!strings.Contains(normalized, " limit ") &&
		!strings.Contains(normalized, " group by ")
}

func TestInitializeDatabaseSkipsSharedPhysicalObjectFullScan(t *testing.T) {
	root := t.TempDir()
	t.Chdir(root)

	cfg := startupTestConfig(root, "sqlite")
	db, err := database.Open(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	if _, err := InitializeDatabase(cfg, db); err != nil {
		t.Fatal(err)
	}

	// Seed two images sharing the same physical object, with storage_bytes and
	// search keys populated so the second boot represents a normal steady-state restart.
	storedBytes := int64(256)
	for _, name := range []string{"shared-a.png", "shared-b.png"} {
		image := models.Image{
			Url:              "/uploads/shared/object.png",
			FileName:         name,
			OriginalFileName: name,
			Storage:          "default",
			BucketId:         1,
			UserId:           models.SuperAdminID,
			FileSize:         storedBytes,
			StorageBytes:     &storedBytes,
			ContentHash:      "abc123",
		}
		if err := db.DB.Create(&image).Error; err != nil {
			t.Fatal(err)
		}
	}

	var mu sync.Mutex
	var recordedSQL []string
	record := func(tx *gorm.DB) {
		if tx.Statement == nil {
			return
		}
		sql := tx.Statement.SQL.String()
		if sql == "" {
			return
		}
		mu.Lock()
		recordedSQL = append(recordedSQL, sql)
		mu.Unlock()
	}
	if err := db.DB.Callback().Query().After("gorm:query").Register("test:observe_startup_query", record); err != nil {
		t.Fatal(err)
	}
	if err := db.DB.Callback().Raw().After("gorm:raw").Register("test:observe_startup_raw", record); err != nil {
		t.Fatal(err)
	}
	if err := db.DB.Callback().Row().After("gorm:row").Register("test:observe_startup_row", record); err != nil {
		t.Fatal(err)
	}

	if _, err := InitializeDatabase(cfg, db); err != nil {
		t.Fatal(err)
	}

	mu.Lock()
	bootQueries := append([]string(nil), recordedSQL...)
	recordedSQL = nil
	mu.Unlock()

	if len(bootQueries) == 0 {
		t.Fatal("query observer captured zero SQL statements during InitializeDatabase")
	}
	for _, sql := range bootQueries {
		if isUnfilteredImagesFullScan(sql) {
			t.Fatalf("InitializeDatabase executed unfiltered full-table images scan: %s", sql)
		}
	}

	// Verify schema migration markers remain untouched.
	var markers []database.SchemaMigration
	if err := db.DB.Order("id").Find(&markers).Error; err != nil {
		t.Fatal(err)
	}
	if len(markers) != 2 {
		t.Fatalf("schema migration markers = %+v, want 2", markers)
	}

	// Prove the observer catches CountSharedPhysicalObjects when invoked explicitly.
	count, err := services.CountSharedPhysicalObjects(db.DB)
	if err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("CountSharedPhysicalObjects() = %d, want 1", count)
	}
	mu.Lock()
	scanQueries := append([]string(nil), recordedSQL...)
	mu.Unlock()

	fullScans := 0
	for _, sql := range scanQueries {
		if isUnfilteredImagesFullScan(sql) {
			fullScans++
		}
	}
	if fullScans != 1 {
		t.Fatalf("expected CountSharedPhysicalObjects to execute 1 unfiltered images scan, got %d (%v)", fullScans, scanQueries)
	}
}

func TestInitializeDatabaseRepairsOldBuildRegressions(t *testing.T) {
	root := t.TempDir()
	t.Chdir(root)

	db, cleanup, err := testdb.Open(filepath.Join(root, "database", "oneimg.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()

	cfg := startupTestConfig(root, db.DB.Dialector.Name())
	if _, err := InitializeDatabase(cfg, db); err != nil {
		t.Fatal(err)
	}

	// Add a normal user, a second admin, an S3 bucket, and a removed telegram bucket.
	strongHash, err := bcrypt.GenerateFromPassword([]byte("strong-non-default-pass"), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	normalUser := models.User{
		Username:    "member",
		Password:    string(strongHash),
		Role:        models.RoleUser,
		AuthVersion: 3,
		Permission:  models.Permission{Codes: []string{"setting:api", "image:read"}, Buckets: []int{1}},
	}
	if err := db.DB.Create(&normalUser).Error; err != nil {
		t.Fatal(err)
	}
	secondAdmin := models.User{
		Username:    "co-admin",
		Password:    string(strongHash),
		Role:        models.RoleAdmin,
		AuthVersion: 2,
		Permission:  models.Permission{Codes: []string{}, Buckets: []int{1}},
	}
	if err := db.DB.Create(&secondAdmin).Error; err != nil {
		t.Fatal(err)
	}

	s3Bucket := models.Buckets{
		Name:   "s3-direct",
		Type:   "s3",
		Config: map[string]any{"s3_bucket": "media"},
	}
	if err := db.DB.Create(&s3Bucket).Error; err != nil {
		t.Fatal(err)
	}
	telegramBucket := models.Buckets{
		Name:   "legacy-telegram",
		Type:   "telegram",
		Config: map[string]any{},
	}
	if err := db.DB.Create(&telegramBucket).Error; err != nil {
		t.Fatal(err)
	}

	// Simulate old-build writes after a rollback.
	weakHash, err := bcrypt.GenerateFromPassword([]byte("123456"), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.DB.Exec(
		"UPDATE users SET password = ?, password_change_required = ?, bootstrap_code_hash = NULL, auth_version = ?, permission = ?, username_search = ? WHERE id = ?",
		string(weakHash), false, 5, `{"buckets":[1]}`, "stale-key", models.SuperAdminID,
	).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.DB.Exec("UPDATE users SET permission = ? WHERE id = ?", `{"buckets":[1]}`, secondAdmin.ID).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.DB.Exec(
		"UPDATE settings SET start_api = ?, api_token = ?, api_token_hash = ?, default_storage = ?, public_image_domain = ?, allowed_types = ?",
		true, "legacy-plain-token", "legacy-token-hash", telegramBucket.Id, "https://ineffective.example.com", "image/svg+xml,image/png",
	).Error; err != nil {
		t.Fatal(err)
	}

	tokens := services.NewTokenService(db.DB, cfg.ConfigSecret)
	adminPAT, err := tokens.Create(models.SuperAdminID, services.CreateTokenInput{
		AuthVersion: 5,
		Name:        "admin-legacy",
		Scopes:      []string{"images:read"},
	})
	if err != nil {
		t.Fatal(err)
	}
	memberPAT, err := tokens.Create(normalUser.ID, services.CreateTokenInput{
		AuthVersion: 3,
		Name:        "member-legacy",
		Scopes:      []string{"images:read"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.DB.Model(&models.PersonalAccessToken{}).Where("id = ?", memberPAT.Token.ID).UpdateColumn("auth_version", 0).Error; err != nil {
		t.Fatal(err)
	}

	// Re-run full startup sequence and assert every invariant is repaired.
	if _, err := InitializeDatabase(cfg, db); err != nil {
		t.Fatal(err)
	}

	var admin models.User
	if err := db.DB.First(&admin, models.SuperAdminID).Error; err != nil {
		t.Fatal(err)
	}
	recoveryPath := filepath.Join(cfg.StateDirectory(), ".admin_recovery_code")
	recoveryCode, err := localsecret.Read(recoveryPath)
	if err != nil {
		t.Fatalf("expected recovery code at %s: %v", recoveryPath, err)
	}
	if !admin.PasswordChangeRequired || admin.BootstrapCodeHash == nil || !localsecret.Matches(recoveryCode, *admin.BootstrapCodeHash) || admin.AuthVersion != 6 {
		t.Fatalf("admin auth state not repaired: required=%v hash=%v auth_version=%d", admin.PasswordChangeRequired, admin.BootstrapCodeHash != nil, admin.AuthVersion)
	}
	if !reflect.DeepEqual(admin.Permission.Codes, models.AllPermissionCodes()) || !reflect.DeepEqual(admin.Permission.Buckets, []int{1}) {
		t.Fatalf("admin legacy permissions not repaired: %+v", admin.Permission)
	}
	if admin.UsernameSearch != models.SearchKey(admin.Username) {
		t.Fatalf("admin search key = %q, want %q", admin.UsernameSearch, models.SearchKey(admin.Username))
	}

	var reloadedAdminPAT models.PersonalAccessToken
	if err := db.DB.First(&reloadedAdminPAT, adminPAT.Token.ID).Error; err != nil {
		t.Fatal(err)
	}
	if reloadedAdminPAT.RevokedAt == nil {
		t.Fatal("default-password admin PAT was not revoked")
	}

	var reloadedMember models.User
	if err := db.DB.First(&reloadedMember, normalUser.ID).Error; err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(reloadedMember.Permission.Codes, []string{"image:read"}) {
		t.Fatalf("setting:api not removed from member permissions: %+v", reloadedMember.Permission.Codes)
	}
	if _, authUser, err := tokens.Authenticate(memberPAT.Plain); err != nil || authUser.ID != normalUser.ID {
		t.Fatalf("normal legacy PAT not preserved after backfill: %v", err)
	}

	var reloadedCoAdmin models.User
	if err := db.DB.First(&reloadedCoAdmin, secondAdmin.ID).Error; err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(reloadedCoAdmin.Permission.Codes, models.AllPermissionCodes()) || !reflect.DeepEqual(reloadedCoAdmin.Permission.Buckets, []int{1}) {
		t.Fatalf("co-admin legacy permissions not repaired: %+v", reloadedCoAdmin.Permission)
	}

	var setting models.Settings
	if err := db.DB.First(&setting).Error; err != nil {
		t.Fatal(err)
	}
	if setting.StartAPI || setting.APIToken != "" || setting.APITokenHash != "" {
		t.Fatalf("legacy API access not cleared: start_api=%v token=%q hash=%q", setting.StartAPI, setting.APIToken, setting.APITokenHash)
	}
	if setting.DefaultStorage != 1 {
		t.Fatalf("removed default storage not reset: got %d, want 1", setting.DefaultStorage)
	}
	if setting.PublicImageDomain != "" {
		t.Fatalf("ineffective public_image_domain not cleared: %q", setting.PublicImageDomain)
	}
	if setting.AllowedTypes != "image/png" {
		t.Fatalf("allowed_types = %q, want image/png", setting.AllowedTypes)
	}
	var telegramCount int64
	if err := db.DB.Model(&models.Buckets{}).Where("id = ?", telegramBucket.Id).Count(&telegramCount).Error; err != nil || telegramCount != 1 {
		t.Fatalf("legacy telegram bucket should be preserved, count=%d err=%v", telegramCount, err)
	}

	// Simulate an S3 default with legacy public_image_domain and verify idempotent re-run.
	if err := db.DB.Model(&models.Settings{}).Where("id = ?", setting.ID).Updates(map[string]any{
		"default_storage":     s3Bucket.Id,
		"public_image_domain": "img.example.com/",
	}).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := InitializeDatabase(cfg, db); err != nil {
		t.Fatal(err)
	}

	var migratedS3 models.Buckets
	if err := db.DB.First(&migratedS3, s3Bucket.Id).Error; err != nil {
		t.Fatal(err)
	}
	if got := migratedS3.Config[publicurl.ConfigKey]; got != "https://img.example.com" {
		t.Fatalf("migrated S3 public_domain = %v, want https://img.example.com", got)
	}
	if err := db.DB.First(&setting, setting.ID).Error; err != nil {
		t.Fatal(err)
	}
	if setting.PublicImageDomain != "" {
		t.Fatalf("legacy public_image_domain not cleared after migration: %q", setting.PublicImageDomain)
	}
	if err := db.DB.First(&admin, models.SuperAdminID).Error; err != nil {
		t.Fatal(err)
	}
	if admin.AuthVersion != 6 {
		t.Fatalf("admin auth_version changed on idempotent restart: got %d, want 6", admin.AuthVersion)
	}
	againCode, err := localsecret.Read(recoveryPath)
	if err != nil || againCode != recoveryCode {
		t.Fatalf("recovery code changed on idempotent restart: err=%v", err)
	}
}

func requirePostgresTestURL(t *testing.T) string {
	t.Helper()
	raw, enabled := os.LookupEnv("ONEIMG_TEST_POSTGRES_URL")
	if !enabled {
		t.Skip("PostgreSQL integration explicitly disabled")
	}
	if raw == "" {
		t.Fatal("ONEIMG_TEST_POSTGRES_URL is empty")
	}
	return raw
}

func createIsolatedPostgresSchema(t *testing.T, rawURL string) string {
	t.Helper()
	adminCfg := &config.Config{DBType: "postgres", DatabaseURL: rawURL}
	admin, err := database.OpenPostgres(adminCfg, "public")
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()

	var nonce [12]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		t.Fatal(err)
	}
	schema := "oneimg_test_" + hex.EncodeToString(nonce[:])
	if err := admin.DB.Exec(`CREATE SCHEMA "` + schema + `"`).Error; err != nil {
		t.Fatalf("cannot create isolated schema %s: %v", schema, err)
	}
	t.Cleanup(func() {
		conn, err := database.OpenPostgres(adminCfg, "public")
		if err != nil {
			return
		}
		defer conn.Close()
		_ = conn.DB.Exec(`DROP SCHEMA "` + schema + `" CASCADE`).Error
	})
	return schema
}

func assertCoreBootState(t *testing.T, db *gorm.DB) {
	t.Helper()
	var settingsCount int64
	if err := db.Model(&models.Settings{}).Count(&settingsCount).Error; err != nil || settingsCount != 1 {
		t.Fatalf("settings count = %d, err = %v, want 1", settingsCount, err)
	}
	var users []models.User
	if err := db.Find(&users).Error; err != nil || len(users) != 1 || users[0].Role != models.RoleAdmin {
		t.Fatalf("users = %+v, err = %v, want 1 admin", users, err)
	}
	var buckets []models.Buckets
	if err := db.Find(&buckets).Error; err != nil || len(buckets) != 1 || buckets[0].Id != 1 || buckets[0].Type != "default" {
		t.Fatalf("buckets = %+v, err = %v, want 1 default bucket with id=1", buckets, err)
	}
	var migrationsCount int64
	if err := db.Model(&database.SchemaMigration{}).Count(&migrationsCount).Error; err != nil || migrationsCount != 2 {
		t.Fatalf("schema migrations count = %d, err = %v, want 2", migrationsCount, err)
	}
}

func TestInitializeDatabasePostgresConcurrentBoot(t *testing.T) {
	rawURL := requirePostgresTestURL(t)
	root := t.TempDir()
	t.Chdir(root)

	schema := createIsolatedPostgresSchema(t, rawURL)

	runConcurrentPair := func(phase string) {
		t.Helper()
		cfg1 := startupTestConfig(root, "postgres")
		cfg1.DatabaseURL = rawURL
		cfg2 := startupTestConfig(root, "postgres")
		cfg2.DatabaseURL = rawURL

		db1, err := database.OpenPostgres(cfg1, schema)
		if err != nil {
			t.Fatalf("%s: open pool 1: %v", phase, err)
		}
		defer db1.Close()

		db2, err := database.OpenPostgres(cfg2, schema)
		if err != nil {
			t.Fatalf("%s: open pool 2: %v", phase, err)
		}
		defer db2.Close()

		start := make(chan struct{})
		errs := make(chan error, 2)
		launch := func(cfg *config.Config, pool *database.Database) {
			<-start
			_, bootErr := InitializeDatabase(cfg, pool)
			errs <- bootErr
		}
		go launch(cfg1, db1)
		go launch(cfg2, db2)
		close(start)

		deadline := time.After(30 * time.Second)
		for range 2 {
			select {
			case bootErr := <-errs:
				if bootErr != nil {
					t.Fatalf("%s: concurrent InitializeDatabase failed: %v", phase, bootErr)
				}
			case <-deadline:
				t.Fatalf("%s: concurrent InitializeDatabase timed out", phase)
			}
		}

		assertCoreBootState(t, db1.DB)
	}

	runConcurrentPair("empty_schema")
	runConcurrentPair("initialized_schema")
}

func TestInitializeDatabasePostgresSingleConnectionPool(t *testing.T) {
	rawURL := requirePostgresTestURL(t)
	root := t.TempDir()
	t.Chdir(root)

	for _, tc := range []struct {
		name    string
		maxOpen int
		maxIdle int
	}{
		{name: "max_open_1_max_idle_0", maxOpen: 1, maxIdle: 0},
		{name: "max_open_1_max_idle_1", maxOpen: 1, maxIdle: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			schema := createIsolatedPostgresSchema(t, rawURL)
			stateRoot := t.TempDir()
			cfg := startupTestConfig(stateRoot, "postgres")
			cfg.DatabaseURL = rawURL
			cfg.DBMaxOpenConns = tc.maxOpen
			cfg.DBMaxIdleConns = tc.maxIdle

			db, err := database.OpenPostgres(cfg, schema)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()

			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()

			// Cold start on empty schema under single-connection pool.
			sys, err := initializeDatabaseContext(ctx, cfg, db)
			if err != nil {
				t.Fatalf("cold boot with maxOpen=%d maxIdle=%d failed: %v", tc.maxOpen, tc.maxIdle, err)
			}
			assertCoreBootState(t, sys.Database.DB)

			// Warm restart through public InitializeDatabase entrypoint under 15s timeout.
			done := make(chan error, 1)
			go func() {
				_, restartErr := InitializeDatabase(cfg, db)
				done <- restartErr
			}()
			select {
			case restartErr := <-done:
				if restartErr != nil {
					t.Fatalf("warm boot with maxOpen=%d maxIdle=%d failed: %v", tc.maxOpen, tc.maxIdle, restartErr)
				}
			case <-time.After(15 * time.Second):
				t.Fatalf("warm boot with maxOpen=%d maxIdle=%d timed out", tc.maxOpen, tc.maxIdle)
			}

			// Verify the single pooled connection is returned and usable after startup completes.
			postCtx, postCancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer postCancel()
			var count int64
			if err := db.DB.WithContext(postCtx).Model(&models.Settings{}).Count(&count).Error; err != nil || count != 1 {
				t.Fatalf("post-boot query failed: count=%d err=%v", count, err)
			}
		})
	}
}
