package database_test

import (
	"testing"

	"oneimg/backend/database"
	"oneimg/backend/models"
	"oneimg/internal/testdb"
)

func TestWebPConversionIsOptInAndUpgradeKeepsStoredChoice(t *testing.T) {
	fresh := testdb.New(t).DB
	settings := models.NewSettings()
	if err := fresh.Create(&settings).Error; err != nil {
		t.Fatal(err)
	}
	if err := fresh.First(&settings).Error; err != nil || settings.SaveWebp {
		t.Fatalf("new install: save_webp=%v, %v", settings.SaveWebp, err)
	}

	for _, stored := range []bool{false, true} {
		db := testdb.New(t).DB
		if err := db.Migrator().DropColumn(&models.Settings{}, "save_webp"); err != nil {
			t.Fatal(err)
		}
		// Earlier builds created the column with DEFAULT true.
		if err := db.Exec("ALTER TABLE settings ADD COLUMN save_webp boolean DEFAULT true").Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Exec("INSERT INTO settings (save_webp, seo_title) VALUES (?, 'kept')", stored).Error; err != nil {
			t.Fatal(err)
		}
		if err := database.MigrateSchema(db); err != nil {
			t.Fatal(err)
		}
		var upgraded models.Settings
		if err := db.First(&upgraded).Error; err != nil || upgraded.SaveWebp != stored || upgraded.SEOTitle != "kept" {
			t.Fatalf("stored save_webp=%v: got %v, title %q, %v", stored, upgraded.SaveWebp, upgraded.SEOTitle, err)
		}
	}
}
