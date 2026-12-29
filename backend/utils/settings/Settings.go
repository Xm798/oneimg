package settings

import (
	"context"

	"oneimg/backend/database"
	"oneimg/backend/models"
)

func GetSettingsContext(ctx context.Context) (models.Settings, error) {
	db := database.GetDB()
	if db == nil {
		return models.Settings{}, nil
	}
	var settings models.Settings
	err := db.DB.WithContext(ctx).First(&settings).Error
	if err != nil {
		return settings, err
	}

	return settings, nil
}
