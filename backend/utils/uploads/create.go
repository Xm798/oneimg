package uploads

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log"
	"mime/multipart"
	"regexp"
	"strings"
	"time"

	"oneimg/backend/interfaces"
	"oneimg/backend/models"
	"oneimg/backend/storage"
	"oneimg/backend/utils/images"
	"oneimg/backend/utils/storageobject"

	"github.com/gin-gonic/gin"
)

type createdUploader struct{}

func (*createdUploader) Upload(c *gin.Context, s *models.Settings, b *models.Buckets, f *multipart.FileHeader) (*interfaces.ImageUploadResult, error) {
	return uploadCreated(c, s, b, f)
}

type objectWriter struct {
	create func(context.Context, string, io.ReadSeeker, string) error
	remove func(context.Context, string) error
	close  func()
}

func objectWriterFromStore(store storage.Store) objectWriter {
	return objectWriter{
		create: store.Create,
		remove: func(ctx context.Context, key string) error {
			return storage.DeleteIdempotent(ctx, store, key)
		},
		close: func() { _ = store.Close() },
	}
}

func newObjectWriter(_ *models.Settings, bucket *models.Buckets) (objectWriter, error) {
	store, err := storage.DefaultFactory.Open(*bucket)
	if err != nil {
		return objectWriter{close: func() {}}, err
	}
	return objectWriterFromStore(store), nil
}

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
	writer := objectWriterFromStore(store)
	writer.close = func() {}
	return createProcessedUpload(c, setting, bucket, header, processed, writer)
}

func uploadCreated(c *gin.Context, setting *models.Settings, bucket *models.Buckets, header *multipart.FileHeader) (*interfaces.ImageUploadResult, error) {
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
	writer, err := newObjectWriter(setting, bucket)
	if err != nil {
		return nil, err
	}
	defer writer.close()
	return createProcessedUpload(c, setting, bucket, header, processed, writer)
}

func createProcessedUpload(c *gin.Context, setting *models.Settings, bucket *models.Buckets, header *multipart.FileHeader, processed *preparedUpload, writer objectWriter) (*interfaces.ImageUploadResult, error) {
	subdir := setting.DefaultPath
	if subdir == "" {
		subdir = "uploads/{year}/{month}"
	}
	subdir = objectDir(images.ImageSvc.ReplaceMagicVariables(subdir, header.Filename, c.GetInt("user_role")), bucket.Type)
	name := processed.UniqueFileName
	for attempt := 0; attempt < 3; attempt++ {
		if attempt > 0 {
			name = images.ImageSvc.BuildOutputFileName(header.Filename, processed.OutputExt, *setting, c.GetInt("user_role"))
		}
		key := ensureLeadingSlash(PathJoin(subdir, name))
		thumb := ensureLeadingSlash(buildThumbnailPath(subdir, name))
		poster := PosterPathForKey(key)
		if _, err := processed.Body.Seek(0, io.SeekStart); err != nil {
			return nil, err
		}
		err := writer.create(c.Request.Context(), key, processed.Body, processed.MimeType)
		if errors.Is(err, storageobject.ErrConflict) {
			continue
		}
		if err != nil {
			logUncertainObject(err, bucket.Id, key)
			return nil, err
		}
		created := []interfaces.CreatedObject{{Key: key}}
		cleanupCreated := func() {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			for _, obj := range created {
				if cleanupErr := writer.remove(ctx, obj.Key); cleanupErr != nil {
					log.Printf("对象清理失败，需核查孤儿对象 bucket=%d key=%q", bucket.Id, obj.Key)
				}
			}
		}
		thumbnailURL := ""
		var thumbnailSize int64
		if setting.Thumbnail && len(processed.ThumbnailBytes) > 0 {
			err := writer.create(c.Request.Context(), thumb, bytes.NewReader(processed.ThumbnailBytes), "image/webp")
			if errors.Is(err, storageobject.ErrConflict) {
				cleanupCreated()
				continue
			}
			if err == nil {
				thumbnailURL, thumbnailSize = thumb, int64(len(processed.ThumbnailBytes))
				created = append(created, interfaces.CreatedObject{Key: thumb})
			} else if errors.Is(err, storageobject.ErrOutcomeUncertain) {
				logUncertainObject(err, bucket.Id, thumb)
			} else {
				log.Printf("缩略图写入失败 bucket=%d key=%q: %s", bucket.Id, thumb, sanitizeUploadError(err))
			}
		}
		posterURL := ""
		var posterSize int64
		if setting.AnimatedPoster && len(processed.PosterBytes) > 0 {
			err := writer.create(c.Request.Context(), poster, bytes.NewReader(processed.PosterBytes), "image/webp")
			if errors.Is(err, storageobject.ErrConflict) {
				cleanupCreated()
				continue
			}
			if err == nil {
				posterURL, posterSize = poster, int64(len(processed.PosterBytes))
				created = append(created, interfaces.CreatedObject{Key: poster})
			} else if errors.Is(err, storageobject.ErrOutcomeUncertain) {
				logUncertainObject(err, bucket.Id, poster)
			} else {
				log.Printf("动图首帧写入失败 bucket=%d key=%q: %s", bucket.Id, poster, sanitizeUploadError(err))
			}
		}
		return &interfaces.ImageUploadResult{
			Success: true, Message: "上传成功", FileName: name, OriginalFileName: header.Filename,
			OriginalFileSize: processed.OriginalSize, FileSize: processed.FileSize, ThumbnailSize: thumbnailSize, PosterSize: posterSize,
			MimeType: processed.MimeType, URL: key, ThumbnailURL: thumbnailURL, PosterURL: posterURL, IsAnimated: processed.IsAnimated, Storage: bucket.Type,
			Width: processed.Width, Height: processed.Height, ContentHash: processed.ContentHash,
			CreatedAt: time.Now().Format("2006-01-02 15:04:05"), CreatedObjects: created,
		}, nil
	}
	return nil, storageobject.ErrConflict
}

func logUncertainObject(err error, bucket int, key string) {
	if errors.Is(err, storageobject.ErrOutcomeUncertain) {
		log.Printf("写入结果不确定，未尝试删除，需核查孤儿对象 bucket=%d key=%q", bucket, key)
	}
}

var (
	uploadURLCredsPattern = regexp.MustCompile(`(?i)\b[a-z][a-z0-9+.-]*://[^\s@'"\)]+:[^\s@'"\)]+@[^\s'"\)]+`)
	uploadSecretPattern   = regexp.MustCompile(`(?i)(?:enc:v1:[A-Za-z0-9+/=_-]+|oneimg_pat_[A-Za-z0-9_-]+|\bbearer\s+[A-Za-z0-9._~+/=-]+)`)
)

func sanitizeUploadError(err error) string {
	if err == nil {
		return ""
	}
	msg := strings.Map(func(r rune) rune {
		if r == '\r' || r == '\n' || r == '\t' {
			return ' '
		}
		return r
	}, err.Error())
	msg = uploadURLCredsPattern.ReplaceAllString(msg, "[REDACTED_URL]")
	msg = uploadSecretPattern.ReplaceAllString(msg, "[REDACTED]")
	return msg
}
