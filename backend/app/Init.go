package app

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"sync"

	"oneimg/backend/config"
	"oneimg/backend/database"
	"oneimg/backend/models"
	"oneimg/backend/services"
	"oneimg/backend/utils/images"
	"oneimg/backend/utils/passkeys"

	"golang.org/x/crypto/bcrypt"
	"gorm.io/gorm"
)

var runtimeStateMu sync.Mutex

type startupStep struct {
	id  string
	run func(ctx context.Context, db *database.Database) error
}

type System struct {
	Config   *config.Config
	Database *database.Database
	Services *services.Services
}

func Init() *System {
	config.NewConfig()
	result, err := Initialize(config.App)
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

func startupSteps(cfg *config.Config) []startupStep {
	return []startupStep{
		{
			id: "migrate_schema",
			run: func(_ context.Context, locked *database.Database) error {
				if err := database.MigrateSchema(locked.DB); err != nil {
					return fmt.Errorf("database schema initialization failed (%s)", database.ErrorCode(err))
				}
				return nil
			},
		},
		{
			id: "init_default_user",
			run: func(_ context.Context, locked *database.Database) error {
				if err := InitDefaultUser(cfg, locked); err != nil {
					if errors.Is(err, bcrypt.ErrPasswordTooLong) {
						return errors.New("管理员初始化失败：DEFAULT_PASS 不能超过 72 个字节")
					}
					return fmt.Errorf("管理员初始化失败 (%s)", database.ErrorCode(err))
				}
				return nil
			},
		},
		{
			id: "migrate_authentication_state",
			run: func(_ context.Context, locked *database.Database) error {
				if err := MigrateAuthenticationState(locked.DB, cfg); err != nil {
					return fmt.Errorf("认证状态迁移失败 (%s)", database.ErrorCode(err))
				}
				return nil
			},
		},
		{
			id: "migrate_legacy_user_permissions",
			run: func(_ context.Context, locked *database.Database) error {
				if err := MigrateLegacyUserPermissions(locked.DB); err != nil {
					return fmt.Errorf("用户权限兼容迁移失败 (%s)", database.ErrorCode(err))
				}
				return nil
			},
		},
		{
			id: "init_settings",
			run: func(_ context.Context, locked *database.Database) error {
				return InitSettings(locked)
			},
		},
		{
			id: "migrate_image_types",
			run: func(_ context.Context, locked *database.Database) error {
				if err := MigrateImageTypes(locked.DB); err != nil {
					return fmt.Errorf("图像类型迁移失败 (%s)", database.ErrorCode(err))
				}
				return nil
			},
		},
		{
			id: "invalidate_legacy_api_access",
			run: func(_ context.Context, locked *database.Database) error {
				if err := InvalidateLegacyAPIAccess(locked.DB); err != nil {
					return fmt.Errorf("旧 API Token 清理失败 (%s)", database.ErrorCode(err))
				}
				return nil
			},
		},
		{
			id: "init_default_storage",
			run: func(_ context.Context, locked *database.Database) error {
				return InitDefaultStorage(locked)
			},
		},
		{
			id: "migrate_storage_accounting",
			run: func(_ context.Context, locked *database.Database) error {
				if err := services.MigrateStorageAccounting(locked.DB, "uploads", "data"); err != nil {
					return fmt.Errorf("存储计量迁移失败 (%s)", database.ErrorCode(err))
				}
				return nil
			},
		},
		{
			id: "reset_removed_storage_defaults",
			run: func(_ context.Context, locked *database.Database) error {
				if err := ResetRemovedStorageDefaults(locked.DB); err != nil {
					return fmt.Errorf("已移除存储的默认配置修复失败 (%s)", database.ErrorCode(err))
				}
				return nil
			},
		},
		{
			id: "migrate_public_image_domain",
			run: func(_ context.Context, locked *database.Database) error {
				if err := MigratePublicImageDomain(locked.DB); err != nil {
					return fmt.Errorf("图片直链域名迁移失败 (%s)", database.ErrorCode(err))
				}
				return nil
			},
		},
	}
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
	runtimeStateMu.Unlock()
	if budgetErr != nil {
		return nil, budgetErr
	}
	if err := passkeys.Init(cfg); err != nil {
		log.Printf("Passkey 功能已禁用: %v", err)
	} else {
		log.Printf("Passkey 功能已启用 (RP ID: %s)", passkeys.RPID())
	}

	steps := startupSteps(cfg)
	if err := database.WithStartupLock(ctx, db, func(locked *database.Database) error {
		for _, step := range steps {
			if err := step.run(ctx, locked); err != nil {
				return err
			}
		}
		return nil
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

// LocalStorageName 是新安装时内置本地存储的名称。旧版本叫「本地默认存储」，
// 容易和「默认存储」（上传时默认选中的存储）混淆。已有安装保留原名，不做迁移。
const LocalStorageName = "本地存储"

// InitDefaultStorage 初始化默认存储配置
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
	// 默认使用本地存储
	storageType := "default"
	// 默认路径
	storagePath := "/uploads"

	// 查询是否已存在存储配置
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

	// 创建默认存储配置
	storage := models.Buckets{
		Id:       1,
		Name:     LocalStorageName,
		Type:     storageType,
		Capacity: 0, // 无限容量
		Config:   Config,
		Usage:    0,
	}

	result := db.DB.Create(&storage)
	if result.Error != nil {
		return fmt.Errorf("default storage creation failed (%s)", database.ErrorCode(result.Error))
	}

	// 版本存储迁移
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
