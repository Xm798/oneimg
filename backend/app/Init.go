package app

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sync"

	"oneimg/backend/config"
	"oneimg/backend/database"
	"oneimg/backend/models"
	"oneimg/backend/services"
	"oneimg/backend/utils/images"
	"oneimg/backend/utils/passkeys"
	"oneimg/backend/utils/webpcache"

	"golang.org/x/crypto/bcrypt"
	"gorm.io/gorm"
)

var runtimeStateMu sync.Mutex

type System struct {
	Config   *config.Config
	Database *database.Database
	Services *services.Services
}

func Init() *System {
	cfg, err := config.NewConfig()
	if err != nil {
		log.Fatalf("配置无效: %v", err)
	}
	result, err := Initialize(cfg)
	if err != nil {
		log.Fatal(err)
	}
	return result
}

func Initialize(cfg *config.Config) (*System, error) {
	db, err := database.Open(cfg)
	if err != nil {
		return nil, err
	}
	return InitializeDatabase(cfg, db)
}

// runStartupSteps requires the startup lock: the steps are not safe to run twice at once.
func runStartupSteps(cfg *config.Config, locked *database.Database) error {
	if err := database.MigrateSchema(locked.DB); err != nil {
		return fmt.Errorf("database schema initialization failed (%s)", database.ErrorCode(err))
	}
	if err := InitDefaultUser(cfg, locked); err != nil {
		if errors.Is(err, bcrypt.ErrPasswordTooLong) {
			return errors.New("管理员初始化失败：DEFAULT_PASS 不能超过 72 个字节")
		}
		return fmt.Errorf("管理员初始化失败 (%s)", database.ErrorCode(err))
	}
	if err := MigrateAuthenticationState(locked.DB, cfg); err != nil {
		return fmt.Errorf("认证状态迁移失败 (%s)", database.ErrorCode(err))
	}
	if err := MigrateLegacyUserPermissions(locked.DB); err != nil {
		return fmt.Errorf("用户权限兼容迁移失败 (%s)", database.ErrorCode(err))
	}
	if err := InitSettings(locked); err != nil {
		return err
	}
	if err := MigrateImageTypes(locked.DB); err != nil {
		return fmt.Errorf("图像类型迁移失败 (%s)", database.ErrorCode(err))
	}
	if err := InvalidateLegacyAPIAccess(locked.DB); err != nil {
		return fmt.Errorf("旧 API Token 清理失败 (%s)", database.ErrorCode(err))
	}
	if err := InitDefaultStorage(locked); err != nil {
		return err
	}
	if err := services.MigrateStorageAccounting(locked.DB, "uploads", "data"); err != nil {
		return fmt.Errorf("存储计量迁移失败 (%s)", database.ErrorCode(err))
	}
	if err := ResetRemovedStorageDefaults(locked.DB); err != nil {
		return fmt.Errorf("已移除存储的默认配置修复失败 (%s)", database.ErrorCode(err))
	}
	if err := MigratePublicImageDomain(locked.DB); err != nil {
		return fmt.Errorf("图片直链域名迁移失败 (%s)", database.ErrorCode(err))
	}
	return nil
}

// InitializeDatabase shares schema and business initialization with disposable
// integration databases. Ownership of the connection transfers to the System.
func InitializeDatabase(cfg *config.Config, db *database.Database) (result *System, err error) {
	return initializeDatabaseContext(context.Background(), cfg, db)
}

func initializeDatabaseContext(ctx context.Context, cfg *config.Config, db *database.Database) (result *System, err error) {
	defer func() {
		if err != nil && db != nil {
			_ = db.Close()
		}
	}()

	if err := os.MkdirAll(cfg.StateDirectory(), 0700); err != nil {
		return nil, fmt.Errorf("cannot create local state directory")
	}

	runtimeStateMu.Lock()
	config.App = cfg
	images.InitImageService()
	budgetErr := images.ConfigureBudget(cfg.ImageMaxPixels, cfg.ImageMaxDimension)
	webpcache.SetCurrent(webpcache.New(filepath.Join(cfg.StateDirectory(), "webp-cache"), int64(cfg.WebPCacheMaxMB)<<20))
	runtimeStateMu.Unlock()
	if budgetErr != nil {
		return nil, budgetErr
	}
	if err := passkeys.Init(cfg); err != nil {
		log.Printf("Passkey 功能已禁用: %v", err)
	} else {
		log.Printf("Passkey 功能已启用 (RP ID: %s)", passkeys.RPID())
	}

	if err := database.WithStartupLock(ctx, db, func(locked *database.Database) error {
		return runStartupSteps(cfg, locked)
	}); err != nil {
		return nil, err
	}

	runtimeStateMu.Lock()
	database.SetDB(db)
	runtimeStateMu.Unlock()

	r := &System{
		Config:   cfg,
		Database: db,
		Services: services.New(db, cfg),
	}

	return r, nil
}

// LocalStorageName applies to new installations only; existing ones keep the name
// they have. The former name contained the word for "default", which means the
// bucket preselected for uploads.
const LocalStorageName = "本地存储"

func InitDefaultStorage(db *database.Database) error {
	err := db.DB.Transaction(func(tx *gorm.DB) error {
		return initDefaultStorage(&database.Database{DB: tx})
	})
	if err != nil {
		return fmt.Errorf("default storage initialization failed (%s)", database.ErrorCode(err))
	}
	return nil
}

func initDefaultStorage(db *database.Database) error {
	storageType := "default"
	storagePath := "/uploads"

	var count int64
	if err := db.DB.Model(&models.Buckets{}).Where("type = ?", storageType).Count(&count).Error; err != nil {
		return fmt.Errorf("default storage lookup failed (%s)", database.ErrorCode(err))
	}

	if count > 0 {
		log.Println("存储配置已存在，跳过默认存储初始化")
		return database.SyncSequences(db.DB, nil)
	}

	Config := map[string]any{
		"storagePath": storagePath,
	}

	storage := models.Buckets{
		Id:       1,
		Name:     LocalStorageName,
		Type:     storageType,
		Capacity: 0,
		Config:   Config,
		Usage:    0,
	}

	result := db.DB.Create(&storage)
	if result.Error != nil {
		return fmt.Errorf("default storage creation failed (%s)", database.ErrorCode(result.Error))
	}

	if err := Migrate(db); err != nil {
		return err
	}
	if err := database.SyncSequences(db.DB, nil); err != nil {
		return err
	}
	log.Printf("默认存储配置创建成功 - 存储类型: %s, 存储路径: %s", storage.Type, storagePath)
	return nil
}

func InitSettings(db *database.Database) error {
	var count int64
	if err := db.DB.Model(&models.Settings{}).Count(&count).Error; err != nil {
		return fmt.Errorf("settings lookup failed (%s)", database.ErrorCode(err))
	}
	if count > 0 {
		log.Println("系统配置已存在，跳过系统配置初始化")
		return nil
	}
	settings := models.NewSettings()
	result := db.DB.Create(&settings)
	if result.Error != nil {
		return fmt.Errorf("settings creation failed (%s)", database.ErrorCode(result.Error))
	}
	log.Printf("系统配置创建成功")
	return nil
}
