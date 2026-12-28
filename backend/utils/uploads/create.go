package uploads

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log"
	"mime/multipart"
	"time"

	"oneimg/backend/interfaces"
	"oneimg/backend/models"
	"oneimg/backend/storage"
	"oneimg/backend/utils/images"
	"oneimg/backend/utils/storageobject"

	"github.com/gin-gonic/gin"
)

// detachedStorageTimeout bounds storage calls that no longer follow the request.
const detachedStorageTimeout = 30 * time.Second

// UploadWithStore uploads header using a caller-owned storage.Store.
func UploadWithStore(c *gin.Context, setting *models.Settings, bucket *models.Buckets, header *multipart.FileHeader, store storage.Store) (*interfaces.ImageUploadResult, error) {
	processed, err := prepareUpload(c.Request.Context(), header, setting, c.GetInt("user_role"))
	if err != nil {
		return nil, err
	}
	defer processed.Close()
	duplicate, err := findDuplicateUploadResult(c, bucket, processed.ContentHash)
	if err != nil {
		return nil, err
	}
	if duplicate != nil {
		return duplicate, nil
	}
	return createProcessedUpload(c, setting, bucket, header, processed, store)
}

func createProcessedUpload(c *gin.Context, setting *models.Settings, bucket *models.Buckets, header *multipart.FileHeader, processed *preparedUpload, store storage.Store) (*interfaces.ImageUploadResult, error) {
	subdir := setting.DefaultPath
	if subdir == "" {
		subdir = "uploads/{year}/{month}"
	}
	subdir = objectDir(images.ImageSvc.ReplaceMagicVariables(subdir, header.Filename, c.GetInt("user_role")), bucket.Type)
	name := processed.UniqueFileName
attempts:
	for attempt := range 3 {
		if attempt > 0 {
			name = images.ImageSvc.BuildOutputFileName(header.Filename, processed.OutputExt, *setting, c.GetInt("user_role"))
		}
		key := ensureLeadingSlash(PathJoin(subdir, name))
		thumb := ensureLeadingSlash(buildThumbnailPath(subdir, name))
		poster := PosterPathForKey(key)
		if _, err := processed.Body.Seek(0, io.SeekStart); err != nil {
			return nil, err
		}
		err := store.Create(c.Request.Context(), key, processed.Body, processed.MimeType)
		if errors.Is(err, storageobject.ErrConflict) {
			continue
		}
		if err != nil {
			if errors.Is(err, storageobject.ErrOutcomeUncertain) {
				logUncertainObject(err, bucket.Id, key)
			}
			return nil, err
		}
		result := &interfaces.ImageUploadResult{
			Success: true, Message: "上传成功", FileName: name, OriginalFileName: header.Filename,
			OriginalFileSize: processed.OriginalSize, FileSize: processed.FileSize,
			MimeType: processed.MimeType, URL: key, IsAnimated: processed.IsAnimated, Storage: bucket.Type,
			Width: processed.Width, Height: processed.Height, ContentHash: processed.ContentHash,
			CreatedAt: time.Now().Format("2006-01-02 15:04:05"), CreatedObjects: []interfaces.CreatedObject{{Key: key}},
		}
		for _, derived := range []struct {
			enabled bool
			label   string
			key     string
			data    []byte
			url     *string
			size    *int64
		}{
			{setting.Thumbnail, "缩略图", thumb, processed.ThumbnailBytes, &result.ThumbnailURL, &result.ThumbnailSize},
			{setting.AnimatedPoster, "动图首帧", poster, processed.PosterBytes, &result.PosterURL, &result.PosterSize},
		} {
			if !derived.enabled || len(derived.data) == 0 {
				continue
			}
			err := createDerived(c.Request.Context(), store, derived.key, derived.data)
			switch {
			case err == nil:
				*derived.url, *derived.size = derived.key, int64(len(derived.data))
				result.CreatedObjects = append(result.CreatedObjects, interfaces.CreatedObject{Key: derived.key})
			case errors.Is(err, storageobject.ErrConflict):
				RemoveCreatedObjects(store, bucket.Id, result.CreatedObjects)
				continue attempts
			case errors.Is(err, storageobject.ErrOutcomeUncertain):
				logUncertainObject(err, bucket.Id, derived.key)
			default:
				log.Printf("%s写入失败 bucket=%d key=%q cause=%q", derived.label, bucket.Id, derived.key, storage.FailureCause(err))
			}
		}
		return result, nil
	}
	return nil, storageobject.ErrConflict
}

// createDerived stores a companion of an object that already exists, so it
// finishes even when the client disconnects.
func createDerived(ctx context.Context, store storage.Store, key string, data []byte) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), detachedStorageTimeout)
	defer cancel()
	return store.Create(ctx, key, bytes.NewReader(data), "image/webp")
}

// RemoveCreatedObjects deletes the objects of an upload that has no record.
func RemoveCreatedObjects(store storage.Store, bucketID int, objects []interfaces.CreatedObject) {
	ctx, cancel := context.WithTimeout(context.Background(), detachedStorageTimeout)
	defer cancel()
	for _, object := range objects {
		if err := storage.DeleteIdempotent(ctx, store, object.Key); err != nil {
			log.Printf("对象清理失败，需核查孤儿对象 bucket=%d key=%q cause=%q", bucketID, object.Key, storage.FailureCause(err))
		}
	}
}

func logUncertainObject(err error, bucket int, key string) {
	log.Printf("写入结果不确定，未尝试删除，需核查孤儿对象 bucket=%d key=%q cause=%q", bucket, key, storage.FailureCause(err))
}
