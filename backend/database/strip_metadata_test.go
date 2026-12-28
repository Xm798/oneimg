package database_test

import (
	"testing"

	"oneimg/backend/database"
	"oneimg/backend/models"
	"oneimg/internal/testdb"
)

func TestUpgradeKeepsMetadataOnlyForInstallsStoringOriginals(t *testing.T) {
	for _, original := range []bool{false, true} {
		db := testdb.New(t).DB
		if err := db.Migrator().DropColumn(&models.Settings{}, "strip_metadata"); err != nil {
			t.Fatal(err)
		}
		if err := db.Exec("INSERT INTO settings (original_image) VALUES (?)", original).Error; err != nil {
			t.Fatal(err)
		}
		if err := database.MigrateSchema(db); err != nil {
			t.Fatal(err)
		}
		var settings models.Settings
		if err := db.First(&settings).Error; err != nil || settings.StripMetadata == original {
			t.Fatalf("original_image=%v: strip_metadata=%v, %v", original, settings.StripMetadata, err)
		}

		// Later starts leave the administrator's choice alone.
		if err := db.Model(&settings).Update("strip_metadata", original).Error; err != nil {
			t.Fatal(err)
		}
		if err := database.MigrateSchema(db); err != nil {
			t.Fatal(err)
		}
		if err := db.First(&settings).Error; err != nil || settings.StripMetadata != original {
			t.Fatalf("restart changed strip_metadata to %v, %v", settings.StripMetadata, err)
		}
	}

	fresh := testdb.New(t).DB
	settings := models.NewSettings()
	if err := fresh.Create(&settings).Error; err != nil {
		t.Fatal(err)
	}
	if err := fresh.First(&settings).Error; err != nil || !settings.StripMetadata {
		t.Fatalf("new install: strip_metadata=%v, %v", settings.StripMetadata, err)
	}
}
