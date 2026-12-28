package media

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"oneimg/backend/database"
	"oneimg/backend/models"
	"oneimg/backend/utils/settings"
	"oneimg/internal/testdb"

	"github.com/gin-gonic/gin"
)

func TestLookupImageByPathPrecedence(t *testing.T) {
	db := testdb.New(t)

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
}

func TestImageProxyReportsLookupFailure(t *testing.T) {
	db := mediaDB(t)
	if err := db.DB.Migrator().DropTable(&models.Image{}); err != nil {
		t.Fatal(err)
	}
	logs := captureLog(t)
	body := assertMediaErrorJSON(t, serveProxy(t, "/uploads/shared.png", nil), http.StatusInternalServerError)
	if strings.Contains(body.Detail, "images") {
		t.Fatalf("body exposes the database error: %q", body.Detail)
	}
	if line := logs.String(); strings.Count(line, "\n") != 1 || !strings.Contains(line, "media_error code=media_image_lookup") {
		t.Fatalf("log = %q", line)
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
	logs := captureLog(t)
	if !ImageProxy(c) || c.Writer.Status() != statusClientClosedRequest || w.Body.Len() != 0 {
		t.Fatalf("canceled request: status %d, body %q", c.Writer.Status(), w.Body.String())
	}
	if logs.Len() != 0 {
		t.Fatalf("client abort was logged: %q", logs.String())
	}
}
