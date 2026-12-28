package media

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"oneimg/backend/database"
	"oneimg/backend/models"
	"oneimg/internal/testdb"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

func TestMediaLookupQueryPlanUsesIndex(t *testing.T) {
	db := testdb.New(t).DB
	rows := make([]models.Image, 0, 2000)
	for i := range 2000 {
		rows = append(rows, models.Image{Url: fmt.Sprintf("/uploads/2026/01/%d.png", i), Thumbnail: fmt.Sprintf("/thumbnails/2026/01/%d.webp", i), Poster: fmt.Sprintf("/uploads/2026/01/%d.poster.webp", i), FileName: "x.png"})
	}
	if err := db.CreateInBatches(rows, 500).Error; err != nil {
		t.Fatal(err)
	}

	// A path that matches nothing runs the url, thumbnail and poster queries in turn.
	type query struct {
		sql  string
		vars []any
	}
	var queries []query
	recorder := db.Session(&gorm.Session{NewDB: true})
	if err := recorder.Callback().Query().After("gorm:query").Register("test:record_lookup", func(tx *gorm.DB) {
		queries = append(queries, query{tx.Statement.SQL.String(), tx.Statement.Vars})
	}); err != nil {
		t.Fatal(err)
	}
	if _, found, err := lookupImageByPath(recorder, "/uploads/2026/01/missing.png"); err != nil || found {
		t.Fatalf("found=%v err=%v", found, err)
	}
	if err := recorder.Callback().Query().Remove("test:record_lookup"); err != nil {
		t.Fatal(err)
	}
	indexes := []string{"idx_images_url", "idx_images_thumbnail", "idx_images_poster"}
	if len(queries) != len(indexes) {
		t.Fatalf("lookup ran %d queries, want %d", len(queries), len(indexes))
	}

	explain := func(tx *gorm.DB, q query) (plan []string, err error) {
		if tx.Dialector.Name() == "sqlite" {
			var rows []struct{ Detail string }
			err = tx.Raw("EXPLAIN QUERY PLAN "+q.sql, q.vars...).Scan(&rows).Error
			for _, row := range rows {
				plan = append(plan, row.Detail)
			}
			return plan, err
		}
		err = tx.Raw("EXPLAIN "+q.sql, q.vars...).Scan(&plan).Error
		return plan, err
	}
	err := db.Transaction(func(tx *gorm.DB) error {
		if tx.Dialector.Name() == "postgres" {
			if err := tx.Exec("ANALYZE images").Error; err != nil {
				return err
			}
			// Tiny tables always favour a seq scan; disabling it asks only whether an index plan exists.
			if err := tx.Exec("SET LOCAL enable_seqscan = off").Error; err != nil {
				return err
			}
		}
		for i, q := range queries {
			plan, err := explain(tx, q)
			if err != nil {
				return err
			}
			if text := strings.Join(plan, "\n"); !strings.Contains(text, indexes[i]) {
				t.Errorf("lookup %d does not use %s:\n%s", i, indexes[i], text)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestImageProxyResolvesHistoricalPaths(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db := testdb.New(t)
	previous := database.GetDB()
	database.SetDB(db)
	t.Cleanup(func() { database.SetDB(previous) })
	t.Chdir(t.TempDir())
	if err := db.DB.Create(&models.Settings{}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.DB.Create(&models.Buckets{Id: 1, Name: "local", Type: "default"}).Error; err != nil {
		t.Fatal(err)
	}
	image := models.Image{Url: "/uploads/2024/05/legacy.png", Thumbnail: "/thumbnails/2024/05/legacy.webp", Poster: "/uploads/2024/05/legacy.poster.webp", FileName: "legacy.png", MimeType: "image/png", Storage: "default", BucketId: 1}
	if err := db.DB.Create(&image).Error; err != nil {
		t.Fatal(err)
	}
	for path, body := range map[string]string{"uploads/2024/05/legacy.png": "original", "data/thumbnails/2024/05/legacy.webp": "thumbnail", "uploads/2024/05/legacy.poster.webp": "poster"} {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, tt := range []struct {
		path, body, contentType string
		handled                 bool
	}{
		{image.Url, "original", "image/png", true},
		{image.Thumbnail, "thumbnail", "image/webp", true},
		{image.Poster, "poster", "image/webp", true},
		{"/uploads/2024/05/missing.png", "", "", false},
	} {
		recorder := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(recorder)
		c.Request = httptest.NewRequest(http.MethodGet, tt.path, nil)
		if handled := ImageProxy(c); handled != tt.handled {
			t.Fatalf("%s handled=%v", tt.path, handled)
		}
		if !tt.handled {
			continue
		}
		if recorder.Code != http.StatusOK || recorder.Body.String() != tt.body || !strings.HasPrefix(recorder.Header().Get("Content-Type"), tt.contentType) {
			t.Fatalf("%s: %d %q %q", tt.path, recorder.Code, recorder.Body.String(), recorder.Header().Get("Content-Type"))
		}
	}
}
