package services

import (
	"context"
	"path/filepath"

	"oneimg/backend/config"
	"oneimg/backend/database"
)

type Services struct {
	Config   *config.Config
	Accounts *AccountService
	Passkeys *PasskeyService
	Tokens   *TokenService
	Tags     *TagService
	Images   *ImageService
	Users    *UserService
	Avatars  *AvatarService
	Settings *SettingsService
	Stats    *StatsService
	Storage  *StorageService
	Uploads  *UploadService
	Imports  *RemoteImporter
}

func New(db *database.Database, cfg *config.Config) *Services {
	result := &Services{
		Config: cfg,
		Tokens: NewTokenService(db.DB, cfg.ConfigSecret),
	}
	result.Accounts = NewAccountService(db.DB)
	result.Accounts.recoveryPath = filepath.Join(cfg.StateDirectory(), ".admin_recovery_code")
	result.Passkeys = NewPasskeyService(db.DB, result.Accounts)
	result.Tags = NewTagService(db.DB)
	result.Images = NewImageService(db.DB)
	result.Avatars = NewAvatarService(db.DB, filepath.Join(cfg.StateDirectory(), "avatars"))
	result.Users = NewUserService(db.DB)
	result.Users.avatars = result.Avatars
	result.Settings = NewSettingsService(db.DB)
	result.Stats = NewStatsService(db.DB)
	result.Storage = NewStorageService(db.DB)
	result.Uploads = NewUploadService(db.DB)
	result.Imports = NewRemoteImporter(ImportConfig{})
	return result
}

func (s *Services) WithContext(ctx context.Context) *Services {
	if s == nil {
		return nil
	}
	cp := *s
	cp.Accounts = s.Accounts.WithContext(ctx)
	cp.Passkeys = s.Passkeys.WithContext(ctx)
	cp.Tokens = s.Tokens.WithContext(ctx)
	cp.Tags = s.Tags.WithContext(ctx)
	cp.Images = s.Images.WithContext(ctx)
	cp.Avatars = s.Avatars.WithContext(ctx)
	cp.Users = s.Users.WithContext(ctx)
	cp.Settings = s.Settings.WithContext(ctx)
	cp.Stats = s.Stats.WithContext(ctx)
	cp.Storage = s.Storage.WithContext(ctx)
	cp.Uploads = s.Uploads.WithContext(ctx)
	return &cp
}
