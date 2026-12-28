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
	"oneimg/backend/utils/shutdown"
	"oneimg/backend/utils/storageobject"

	"github.com/gin-gonic/gin"
)

// cleanupTimeout bounds the removal of an upload that failed.
const cleanupTimeout = 30 * time.Second

// existsTimeout bounds the check for the object of a duplicate.
const existsTimeout = 15 * time.Second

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
	if duplicate != nil && !objectLost(c.Request.Context(), store, bucket.Id, duplicate.URL) {
		return duplicate, nil
	}
	result, err := createProcessedUpload(c, setting, bucket, header, processed, store)
	if err == nil && duplicate != nil {
		result.ID, result.ReplacesURL = duplicate.ID, duplicate.URL
	}
	return result, err
}

// objectLost reports whether storage has definitely lost the object at key.
func objectLost(ctx context.Context, store storage.Store, bucketID int, key string) bool {
	ctx, cancel := context.WithTimeout(ctx, existsTimeout)
	defer cancel()
	exists, err := store.Exists(ctx, key)
	if err != nil {
		log.Printf("无法确认重复图片的文件是否存在，返回已有记录 bucket=%d key=%q cause=%q", bucketID, key, storage.FailureCause(err))
		return false
	}
	return !exists
}

func createProcessedUpload(c *gin.Context, setting *models.Settings, bucket *models.Buckets, header *multipart.FileHeader, processed *preparedUpload, store storage.Store) (*interfaces.ImageUploadResult, error) {
	subdir := setting.DefaultPath
	if subdir == "" {
		subdir = "uploads/{year}/{month}"
	}
	subdir = objectDir(images.ImageSvc.ReplaceMagicVariables(subdir, header.Filename, c.GetInt("user_role")), bucket.Type)
	name := processed.UniqueFileName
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
				// The caller logs why the upload failed.
				log.Printf("写入结果不确定，未尝试删除，需核查孤儿对象 bucket=%d key=%q", bucket.Id, key)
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
		if conflict := createDerived(c.Request.Context(), store, bucket.Id, result, []derivedObject{
			{setting.Thumbnail, "缩略图", thumb, processed.ThumbnailBytes, &result.ThumbnailURL, &result.ThumbnailSize},
			{setting.AnimatedPoster, "动图首帧", poster, processed.PosterBytes, &result.PosterURL, &result.PosterSize},
		}); conflict {
			RemoveCreatedObjects(c.Request.Context(), store, bucket.Id, result.CreatedObjects)
			continue
		}
		return result, nil
	}
	return nil, storageobject.ErrConflict
}

type derivedObject struct {
	enabled bool
	label   string
	key     string
	data    []byte
	url     *string
	size    *int64
}

// createDerived stores the companions of the object in result, which already
// exists, so it finishes even when the client disconnects. A companion that
// cannot be stored is left out. It reports whether one of the names is taken.
func createDerived(ctx context.Context, store storage.Store, bucketID int, result *interfaces.ImageUploadResult, objects []derivedObject) (conflict bool) {
	ctx, cancel := shutdown.Detach(ctx, storage.UploadTimeout)
	defer cancel()
	for _, derived := range objects {
		if !derived.enabled || len(derived.data) == 0 {
			continue
		}
		err := store.Create(ctx, derived.key, bytes.NewReader(derived.data), "image/webp")
		switch {
		case err == nil:
			*derived.url, *derived.size = derived.key, int64(len(derived.data))
			result.CreatedObjects = append(result.CreatedObjects, interfaces.CreatedObject{Key: derived.key})
		case errors.Is(err, storageobject.ErrConflict):
			return true
		case errors.Is(err, storageobject.ErrOutcomeUncertain):
			log.Printf("写入结果不确定，未尝试删除，需核查孤儿对象 bucket=%d key=%q cause=%q", bucketID, derived.key, storage.FailureCause(err))
		default:
			log.Printf("%s写入失败 bucket=%d key=%q cause=%q", derived.label, bucketID, derived.key, storage.FailureCause(err))
		}
	}
	return false
}

// RemoveCreatedObjects deletes the objects of an upload that has no record.
func RemoveCreatedObjects(ctx context.Context, store storage.Store, bucketID int, objects []interfaces.CreatedObject) {
	ctx, cancel := shutdown.Detach(ctx, cleanupTimeout)
	defer cancel()
	for _, object := range objects {
		if err := storage.DeleteIdempotent(ctx, store, object.Key); err != nil {
			log.Printf("对象清理失败，需核查孤儿对象 bucket=%d key=%q cause=%q", bucketID, object.Key, storage.FailureCause(err))
		}
	}
}
