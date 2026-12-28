package services

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"

	"oneimg/backend/models"

	"gorm.io/gorm"
)

func TestDeleteKeepsObjectSpelledDifferentlyByAnotherRecord(t *testing.T) {
	const key = "/a/x.png"
	for _, alias := range []string{"/a//x.png", "/./a/x.png", `\a\x.png`, "a/./x.png/", `//a\./x.png`} {
		for name, open := range map[string]func(*testing.T) deleteBackend{
			"local": localDeleteBackend, "webdav": webdavDeleteBackend, "ftp": ftpDeleteBackend,
		} {
			t.Run(name+" "+alias, func(t *testing.T) {
				backend := open(t)
				db := newServiceTestDB(t)
				if err := db.Create(&models.Buckets{Id: 2, Name: name, Type: backend.bucketType, Config: backend.config}).Error; err != nil {
					t.Fatal(err)
				}
				records := []models.Image{
					{Url: key, Storage: backend.bucketType, BucketId: 2},
					{Url: "/b.png", Thumbnail: alias, Storage: backend.bucketType, BucketId: 2},
				}
				if err := db.Create(&records).Error; err != nil {
					t.Fatal(err)
				}
				backend.put(key)
				if err := NewImageService(db).Delete(context.Background(), records[0].Id); err != nil {
					t.Fatal(err)
				}
				if !backend.exists(key) {
					t.Fatal("object still used by another record was removed")
				}
			})
		}
	}
}

// Whatever PhysicalIdentity treats as one object must be found by the lookup,
// so keys are generated instead of listed.
func TestEverySpellingOfAnObjectIsFound(t *testing.T) {
	db := newServiceTestDB(t)
	dav := func(base string) map[string]any {
		return map[string]any{"webdav_url": "https://dav.example.test" + base}
	}
	buckets := []models.Buckets{
		{Id: 1, Name: "local", Type: "default"},
		{Id: 2, Name: "dav", Type: "webdav", Config: dav("/dav/")},
		{Id: 3, Name: "dav-nested", Type: "webdav", Config: dav("/dav/a")},
		{Id: 4, Name: "ftp", Type: "ftp", Config: map[string]any{"ftp_host": "ftp.example.test"}},
		{Id: 5, Name: "s3", Type: "s3", Config: map[string]any{"s3_endpoint": "https://obj.example.test", "s3_bucket": "m"}},
		{Id: 6, Name: "r2", Type: "r2", Config: map[string]any{"r2_endpoint": "https://obj.example.test", "r2_bucket": "m"}},
	}
	if err := db.Create(&buckets).Error; err != nil {
		t.Fatal(err)
	}

	tokens := []string{"/", "/", "/", `\`, ".", ".", "a", "a", "b.png", "thumbnails", "data", "...", "图", " ", "%2e", "_"}
	if db.Dialector.Name() == "sqlite" {
		tokens = append(tokens, "\xe9") // imported from a Latin-1 filesystem
	}
	random := rand.New(rand.NewPCG(1, 2))
	records := make([]models.Image, 0, 6000)
	for i := range cap(records) {
		var key strings.Builder
		for range 1 + random.IntN(8) {
			key.WriteString(tokens[random.IntN(len(tokens))])
		}
		bucket := buckets[random.IntN(len(buckets))]
		record := models.Image{Url: fmt.Sprintf("/unique-%d", i), Storage: bucket.Type, BucketId: bucket.Id}
		*objectFields(&record)[random.IntN(3)] = key.String()
		records = append(records, record)
	}
	if err := db.CreateInBatches(&records, 200).Error; err != nil {
		t.Fatal(err)
	}

	users := map[string][]models.Image{}
	for _, record := range records {
		if keys, err := imageObjectKeys(record, buckets[record.BucketId-1]); err == nil {
			for _, key := range keys {
				users[key] = append(users[key], record)
			}
		}
	}
	shared := 0
	for identity, images := range users {
		distinct := map[int]bool{}
		for _, image := range images {
			distinct[image.Id] = true
		}
		if len(distinct) < 2 {
			continue
		}
		shared++
		for _, image := range images {
			references, err := findObjectReferences(db, buckets[image.BucketId-1], []models.Image{image})
			if err != nil {
				t.Fatal(err)
			}
			if !references.used[identity] {
				t.Fatalf("record %d %q misses the other users of %s", image.Id, objectKeys(image), identity)
			}
		}
	}
	if shared < 100 {
		t.Fatalf("only %d shared objects were generated", shared)
	}
}

func objectKeys(image models.Image) []string {
	return []string{image.Url, image.Thumbnail, image.Poster}
}

func TestBrokenBucketBlocksOnlyObjectsOfTheSameName(t *testing.T) {
	backend := s3DeleteBackend(t)
	db := newServiceTestDB(t)
	if err := db.Create(&[]models.Buckets{
		{Id: 2, Name: "broken", Type: "s3", Config: map[string]any{}},
		{Id: 3, Name: "s3", Type: "s3", Config: backend.config},
	}).Error; err != nil {
		t.Fatal(err)
	}
	records := []models.Image{
		{Url: "/old.png", Storage: "s3", BucketId: 2},
		{Url: "/unrelated.png", Storage: "s3", BucketId: 3},
		{Url: "//old.png", Storage: "s3", BucketId: 3},
		{Url: "/last.png", Storage: "s3", BucketId: 3},
	}
	if err := db.Create(&records).Error; err != nil {
		t.Fatal(err)
	}
	for _, record := range records {
		backend.put(record.Url)
	}
	if err := NewImageService(db).Delete(context.Background(), records[1].Id); err != nil {
		t.Fatalf("unrelated delete: %v", err)
	}
	if err := NewImageService(db).Delete(context.Background(), records[2].Id); !errors.Is(err, ErrObjectUnresolvable) {
		t.Fatalf("delete of an object that the broken bucket may use = %v, want ErrObjectUnresolvable", err)
	}
	var kept *UnresolvableImagesError
	if err := NewStorageService(db).Delete(context.Background(), 3, true); !errors.As(err, &kept) || kept.Count != 1 {
		t.Fatalf("purge = %v, want one image kept", err)
	}
	requireImages(t, db, 3, records[2].Id)
	if backend.exists("/unrelated.png") || backend.exists("/last.png") || !backend.exists("//old.png") {
		t.Fatal("purge must delete exactly the objects that nothing else can use")
	}
}

func TestPurgeSkipsImagesWithoutAnObject(t *testing.T) {
	backend := webdavDeleteBackend(t)
	db := newServiceTestDB(t)
	if err := db.Create(&models.Buckets{Id: 2, Name: "dav", Type: "webdav", Config: backend.config}).Error; err != nil {
		t.Fatal(err)
	}
	records := []models.Image{
		{Url: "/a.png", Storage: "webdav", BucketId: 2},
		{Url: "x/../a.png", Thumbnail: "/shared.webp", Storage: "webdav", BucketId: 2},
		{Url: "/b.png", Thumbnail: "shared.webp", Storage: "webdav", BucketId: 2},
		{Url: "/c.png", Storage: "webdav", BucketId: 2},
	}
	if err := db.Create(&records).Error; err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"/a.png", "/b.png", "/c.png", "/shared.webp"} {
		backend.put(key)
	}
	service := NewStorageService(db)
	service.purgeBatchSize = 2
	for range 2 {
		var kept *UnresolvableImagesError
		if err := service.Delete(context.Background(), 2, true); !errors.As(err, &kept) || kept.Count != 2 || !errors.Is(err, ErrStorageDelete) {
			t.Fatalf("purge = %v, want two images kept", err)
		}
		// The first record names the file that the broken one may mean.
		requireImages(t, db, 2, records[0].Id, records[1].Id)
		if !backend.exists("/a.png") || backend.exists("/b.png") || backend.exists("/c.png") || !backend.exists("/shared.webp") {
			t.Fatal("purge must keep the objects of kept images and delete the rest")
		}
	}
	if err := db.Model(&records[1]).Update("url", "/a.png").Error; err != nil {
		t.Fatal(err)
	}
	if err := service.Delete(context.Background(), 2, true); err != nil {
		t.Fatalf("purge after the repair: %v", err)
	}
	if backend.exists("/a.png") || backend.exists("/shared.webp") {
		t.Fatal("objects left behind")
	}
}

func requireImages(t *testing.T, db *gorm.DB, bucketID int, want ...int) {
	t.Helper()
	var ids []int
	if err := db.Model(&models.Image{}).Where("bucket_id = ?", bucketID).Order("id").Pluck("id", &ids).Error; err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(ids, want) {
		t.Fatalf("images = %v, want %v", ids, want)
	}
	if err := db.First(&models.Buckets{}, bucketID).Error; err != nil {
		t.Fatalf("bucket: %v", err)
	}
}
