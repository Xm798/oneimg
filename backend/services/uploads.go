package services

import (
	"context"
	"errors"
	"fmt"
	"log"
	"mime/multipart"
	"time"

	"oneimg/backend/database"
	"oneimg/backend/interfaces"
	"oneimg/backend/models"
	"oneimg/backend/storage"
	"oneimg/backend/utils/uploads"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type UploadService struct {
	db              *gorm.DB
	storageFactory  storage.Factory
	storageUploader func(*models.Buckets) (interfaces.StorageUploader, error)
	deleteUploaded  func(context.Context, models.Image, models.Buckets) error
}

type UploadFileResult struct {
	FileName string
	ImageID  int
	Result   *interfaces.ImageUploadResult
	Error    error
}

func NewUploadService(db *gorm.DB) *UploadService {
	return &UploadService{
		db:             db,
		storageFactory: storage.DefaultFactory,
		deleteUploaded: deleteStoredImage,
	}
}

func (s *UploadService) WithContext(ctx context.Context) *UploadService {
	if s == nil {
		return nil
	}
	cp := *s
	cp.db = s.db.WithContext(ctx)
	return &cp
}

// ResolveTargetBucket runs the upload target checks so callers can reject a
// request before doing expensive work. UploadBatch repeats them, and the commit
// re-checks the bucket's state under its locks.
func (s *UploadService) ResolveTargetBucket(user models.User, setting models.Settings, bucketID int, tagIDs []int) error {
	_, _, err := s.resolveTarget(user, targetBucketID(setting, bucketID), tagIDs)
	return err
}

func targetBucketID(setting models.Settings, bucketID int) int {
	if bucketID == 0 {
		return setting.DefaultStorage
	}
	return bucketID
}

func (s *UploadService) resolveTarget(user models.User, bucketID int, tagIDs []int) (models.Buckets, []int, error) {
	var bucket models.Buckets
	var disabledCount int64
	if err := s.db.Model(&models.Buckets{}).Where("id = ? AND disabled = ?", bucketID, true).Count(&disabledCount).Error; err != nil {
		return bucket, nil, err
	}
	if disabledCount > 0 {
		return bucket, nil, ErrStorageDisabled
	}
	_, allowedBuckets, err := NewStorageService(s.db).UploadOptions(user)
	if err != nil {
		return bucket, nil, err
	}
	allowed := false
	for _, item := range allowedBuckets {
		if item.Id == bucketID {
			allowed = true
			break
		}
	}
	if !allowed {
		return bucket, nil, ErrBucketAccess
	}
	if err := s.db.First(&bucket, bucketID).Error; err != nil {
		return bucket, nil, err
	}
	tagIDs = uniqueInts(tagIDs)
	if len(tagIDs) > 0 {
		var count int64
		if err := s.db.Model(&models.Tags{}).Where("id IN ?", tagIDs).Count(&count).Error; err != nil {
			return bucket, nil, err
		}
		if count != int64(len(tagIDs)) {
			return bucket, nil, gorm.ErrRecordNotFound
		}
	}
	return bucket, tagIDs, nil
}

func (s *UploadService) UploadBatch(c *gin.Context, user models.User, files []*multipart.FileHeader, bucketID int, tagIDs []int) ([]UploadFileResult, error) {
	if c != nil && c.Request != nil {
		s = s.WithContext(c.Request.Context())
	}
	var setting models.Settings
	if err := s.db.First(&setting).Error; err != nil {
		return nil, err
	}
	bucketID = targetBucketID(setting, bucketID)
	bucket, tagIDs, err := s.resolveTarget(user, bucketID, tagIDs)
	if err != nil {
		return nil, err
	}
	var (
		uploader interfaces.StorageUploader
		store    storage.Store
	)
	if s.storageUploader != nil {
		uploader, err = s.storageUploader(&bucket)
		if err != nil {
			return nil, err
		}
	} else {
		store, err = s.storageFactory.Open(bucket)
		if err != nil {
			return nil, err
		}
		defer store.Close()
	}

	results := make([]UploadFileResult, 0, len(files))
	for _, file := range files {
		item := UploadFileResult{FileName: file.Filename}
		var uploaded *interfaces.ImageUploadResult
		if uploader != nil {
			uploaded, err = uploader.Upload(c, &setting, &bucket, file)
		} else {
			uploaded, err = uploads.UploadWithStore(c, &setting, &bucket, file, store)
		}
		if err != nil {
			item.Error = err
			results = append(results, item)
			continue
		}

		image, commitErr := s.commitUploadedFile(bucket, user.ID, tagIDs, uploaded)
		if commitErr != nil {
			if !uploaded.Duplicate {
				s.cleanupRolledBackObjects(bucket, store, uploaded.CreatedObjects)
			}
			item.Error = commitErr
			results = append(results, item)
			continue
		}
		uploaded.ID = image.Id
		item.ImageID, item.Result = image.Id, uploaded
		results = append(results, item)
	}
	return results, nil
}

func (s *UploadService) commitUploadedFile(
	bucket models.Buckets,
	userID int,
	tagIDs []int,
	uploaded *interfaces.ImageUploadResult,
) (models.Image, error) {
	image := models.Image{Id: uploaded.ID}
	var (
		storageBytes int64
		sizeErr      error
	)
	if !uploaded.Duplicate {
		storageBytes, sizeErr = database.StorageBytes(uploaded.FileSize, uploaded.ThumbnailSize, uploaded.PosterSize)
		image = models.Image{
			Url:              uploaded.URL,
			Thumbnail:        uploaded.ThumbnailURL,
			Poster:           uploaded.PosterURL,
			IsAnimated:       uploaded.IsAnimated,
			FileName:         uploaded.FileName,
			OriginalFileName: uploaded.OriginalFileName,
			OriginalFileSize: uploaded.OriginalFileSize,
			FileSize:         uploaded.FileSize,
			MimeType:         uploaded.MimeType,
			Width:            uploaded.Width,
			Height:           uploaded.Height,
			Storage:          uploaded.Storage,
			BucketId:         bucket.Id,
			UserId:           userID,
			ContentHash:      uploaded.ContentHash,
			StorageBytes:     &storageBytes,
		}
	}

	unlockBucket := lockBucket(bucket.Id, false)
	defer unlockBucket()

	err := s.db.Transaction(func(tx *gorm.DB) error {
		var current models.Buckets
		query := tx
		if tx.Dialector.Name() == "postgres" {
			query = query.Clauses(clause.Locking{Strength: "UPDATE"})
		}
		if err := query.First(&current, bucket.Id).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrStorageConfigChanged
			}
			return err
		}
		if current.Disabled {
			return ErrStorageDisabled
		}
		if current.ConfigVersion != bucket.ConfigVersion {
			return ErrStorageConfigChanged
		}
		if uploaded.Duplicate {
			if err := createImageTagLinks(tx, image.Id, tagIDs); err != nil {
				return fmt.Errorf("save image tags: %w", err)
			}
			return nil
		}
		if sizeErr != nil {
			return sizeErr
		}
		reserved, err := database.ReserveUsage(tx, bucket.Id, storageBytes)
		if err != nil {
			return err
		}
		if !reserved {
			return ErrStorageCapacityExceeded
		}
		if err := tx.Create(&image).Error; err != nil {
			return fmt.Errorf("save image record: %w", err)
		}
		if err := createImageTagLinks(tx, image.Id, tagIDs); err != nil {
			return fmt.Errorf("save image tags: %w", err)
		}
		return nil
	})
	return image, err
}

func (s *UploadService) cleanupRolledBackObjects(bucket models.Buckets, store storage.Store, objects []interfaces.CreatedObject) {
	if len(objects) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	for _, object := range objects {
		var cleanupErr error
		if store != nil {
			cleanupErr = storage.DeleteIdempotent(ctx, store, object.Key)
		} else {
			cleanupErr = s.deleteUploaded(ctx, models.Image{Storage: bucket.Type, Url: object.Key}, bucket)
		}
		if cleanupErr != nil {
			log.Printf("上传回滚清理失败，需核查孤儿对象 bucket=%d key=%q", bucket.Id, object.Key)
		}
	}
}

func createImageTagLinks(tx *gorm.DB, imageID int, tagIDs []int) error {
	if len(tagIDs) == 0 {
		return nil
	}
	links := make([]models.ImageToTags, 0, len(tagIDs))
	for _, tagID := range tagIDs {
		links = append(links, models.ImageToTags{ImageId: imageID, TagId: tagID})
	}
	return tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&links).Error
}

var (
	ErrBucketAccess            = errors.New("storage bucket access denied")
	ErrStorageCapacityExceeded = errors.New("storage capacity exceeded")
)
