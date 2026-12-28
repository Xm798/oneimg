package media

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"oneimg/backend/database"
	"oneimg/backend/models"
	"oneimg/backend/utils/settings"
	"oneimg/internal/testdb"

	"github.com/gin-gonic/gin"
)

func TestLookupImageByPathPrecedenceOrderAndErrors(t *testing.T) {
	db := testdb.New(t)

	// Seed rows testing:
	// 1. Primary URL precedence when another row's thumbnail matches the same path.
	// 2. Thumbnail lookup fallback when no row's URL matches.
	// 3. Deterministic lowest-ID selection when duplicate URLs exist.
	thumbConflictFirst := models.Image{
		FileName:  "thumb-conflict.png",
		Url:       "/uploads/other.png",
		Thumbnail: "/uploads/shared.png",
		MimeType:  "image/jpeg",
	}
	primarySecond := models.Image{
		FileName:  "primary.png",
		Url:       "/uploads/shared.png",
		Thumbnail: "/thumbnails/primary.webp",
		MimeType:  "image/png",
	}
	onlyThumb := models.Image{
		FileName:  "only-thumb.png",
		Url:       "/uploads/only-thumb-main.png",
		Thumbnail: "/thumbnails/only-thumb.webp",
		Poster:    "/uploads/only-thumb-main.poster.webp",
		MimeType:  "image/png",
	}
	dupFirst := models.Image{
		FileName: "dup-1.png",
		Url:      "/uploads/dup.png",
		MimeType: "image/png",
	}
	dupSecond := models.Image{
		FileName: "dup-2.png",
		Url:      "/uploads/dup.png",
		MimeType: "image/png",
	}
	for _, img := range []*models.Image{&thumbConflictFirst, &primarySecond, &onlyThumb, &dupFirst, &dupSecond} {
		if err := db.DB.Create(img).Error; err != nil {
			t.Fatal(err)
		}
	}

	got, found, err := lookupImageByPath(db.DB, "/uploads/shared.png")
	if err != nil || !found || got.Id != primarySecond.Id {
		t.Fatalf("primary URL precedence failed: got=(id=%d, found=%v, err=%v), want id=%d", got.Id, found, err, primarySecond.Id)
	}

	got, found, err = lookupImageByPath(db.DB, "/thumbnails/only-thumb.webp")
	if err != nil || !found || got.Id != onlyThumb.Id {
		t.Fatalf("thumbnail lookup failed: got=(id=%d, found=%v, err=%v), want id=%d", got.Id, found, err, onlyThumb.Id)
	}

	got, found, err = lookupImageByPath(db.DB, "/uploads/only-thumb-main.poster.webp")
	if err != nil || !found || got.Id != onlyThumb.Id {
		t.Fatalf("poster lookup failed: got=(id=%d, found=%v, err=%v), want id=%d", got.Id, found, err, onlyThumb.Id)
	}

	got, found, err = lookupImageByPath(db.DB, "/uploads/dup.png")
	if err != nil || !found || got.Id != dupFirst.Id {
		t.Fatalf("duplicate URL order failed: got=(id=%d, found=%v, err=%v), want id=%d", got.Id, found, err, dupFirst.Id)
	}

	_, found, err = lookupImageByPath(db.DB, "/uploads/does-not-exist.png")
	if err != nil || found {
		t.Fatalf("missing path returned found=%v err=%v", found, err)
	}

	// Dropped table returns an error from lookupImageByPath and ImageProxy returns false cleanly.
	if err := db.DB.Migrator().DropTable(&models.Image{}); err != nil {
		t.Fatal(err)
	}
	_, found, err = lookupImageByPath(db.DB, "/uploads/shared.png")
	if err == nil || found {
		t.Fatalf("expected error on dropped images table, got found=%v err=%v", found, err)
	}

	gin.SetMode(gin.TestMode)
	origDB := database.GetDB()
	database.SetDB(db)
	t.Cleanup(func() { database.SetDB(origDB) })

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, "/uploads/shared.png", nil)
	if ImageProxy(c) {
		t.Fatal("expected ImageProxy to return false on DB lookup error")
	}
}

func TestImageProxyAndSettingsRespectCanceledContext(t *testing.T) {
	db := testdb.New(t)
	if err := db.DB.Create(&models.Settings{}).Error; err != nil {
		t.Fatal(err)
	}
	img := models.Image{FileName: "ctx.png", Url: "/uploads/ctx.png", MimeType: "image/png", Storage: "default", BucketId: 1}
	if err := db.DB.Create(&img).Error; err != nil {
		t.Fatal(err)
	}

	origDB := database.GetDB()
	database.SetDB(db)
	t.Cleanup(func() { database.SetDB(origDB) })

	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()

	if _, err := settings.GetSettingsContext(canceledCtx); !errors.Is(err, context.Canceled) {
		t.Fatalf("GetSettingsContext(canceled) err = %v, want context.Canceled", err)
	}

	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, "/uploads/ctx.png", nil).WithContext(canceledCtx)
	if ImageProxy(c) {
		t.Fatal("expected ImageProxy to return false on canceled request context")
	}
}
