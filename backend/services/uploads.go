package services

import (
	"context"
	"errors"
	"fmt"
	"log"
	"mime/multipart"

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
	db             *gorm.DB
	storageFactory storage.Factory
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
	store, err := s.storageFactory.Open(bucket)
	if err != nil {
		return nil, err
	}
	defer store.Close()

	results := make([]UploadFileResult, 0, len(files))
	for _, file := range files {
		item := UploadFileResult{FileName: file.Filename}
		uploaded, err := uploads.UploadWithStore(c, &setting, &bucket, file, store)
		if err != nil {
			item.Error = err
			results = append(results, item)
			continue
		}

		image, commitErr := s.commitUploadedFile(bucket, user.ID, tagIDs, uploaded)
		if commitErr != nil {
			if errors.Is(commitErr, errCommitUnsettled) {
				for _, object := range uploaded.CreatedObjects {
					log.Printf("上传记录提交结果不确定，未删除对象，需核查 bucket=%d key=%q", bucket.Id, object.Key)
				}
			} else {
				uploads.RemoveCreatedObjects(store, bucket.Id, uploaded.CreatedObjects)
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

// errCommitUnsettled marks an upload whose record may or may not have been
// committed. Its objects must stay, because a committed record would need them.
var errCommitUnsettled = errors.New("upload commit outcome is unknown")

// commitUploadedFile records a stored upload. An error other than
// errCommitUnsettled guarantees that no record references the new objects.
func (s *UploadService) commitUploadedFile(
	bucket models.Buckets,
	userID int,
	tagIDs []int,
	uploaded *interfaces.ImageUploadResult,
) (models.Image, error) {
	image := models.Image{Id: uploaded.ID}
	if !uploaded.Duplicate {
		storageBytes, err := database.StorageBytes(uploaded.FileSize, uploaded.ThumbnailSize, uploaded.PosterSize)
		if err != nil {
			return image, err
		}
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

	commitSent := false
	err := commitDetached(s.db, func(tx *gorm.DB) error {
		if err := recordUpload(tx, bucket, &image, tagIDs, uploaded.Duplicate); err != nil {
			return err
		}
		commitSent = true
		return nil
	})
	if err == nil || !commitSent || uploaded.Duplicate {
		return image, err
	}
	committed, checkErr := uploadCommitted(s.db, image)
	if checkErr != nil {
		return image, fmt.Errorf("%w: %w (check failed: %w)", errCommitUnsettled, err, checkErr)
	}
	if committed {
		return image, nil
	}
	return image, err
}

func recordUpload(tx *gorm.DB, snapshot models.Buckets, image *models.Image, tagIDs []int, duplicate bool) error {
	current, err := lockBucketRow(tx, snapshot.Id)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return ErrStorageConfigChanged
		}
		return err
	}
	if current.Disabled {
		return ErrStorageDisabled
	}
	if current.ConfigVersion != snapshot.ConfigVersion {
		return ErrStorageConfigChanged
	}
	if !duplicate {
		reserved, err := database.ReserveUsage(tx, snapshot.Id, *image.StorageBytes)
		if err != nil {
			return err
		}
		if !reserved {
			return ErrStorageCapacityExceeded
		}
		if err := tx.Create(image).Error; err != nil {
			return fmt.Errorf("save image record: %w", err)
		}
	}
	if err := createImageTagLinks(tx, image.Id, tagIDs); err != nil {
		return fmt.Errorf("save image tags: %w", err)
	}
	return nil
}

// lockBucketRow reads a bucket and blocks other transactions that lock it until
// tx ends. SQLite needs no clause: its transactions take the write lock on BEGIN.
func lockBucketRow(tx *gorm.DB, id int) (models.Buckets, error) {
	var bucket models.Buckets
	if tx.Dialector.Name() == "postgres" {
		tx = tx.Clauses(clause.Locking{Strength: "UPDATE"})
	}
	err := tx.First(&bucket, id).Error
	return bucket, err
}

// uploadCommitted settles a COMMIT that returned an error, which can still take
// effect when only its reply was lost. The upload transaction holds the bucket
// lock until it ends, so once this one gets the lock the outcome is final.
func uploadCommitted(db *gorm.DB, image models.Image) (bool, error) {
	var count int64
	err := commitDetached(db, func(tx *gorm.DB) error {
		if _, err := lockBucketRow(tx, image.BucketId); err != nil {
			return err
		}
		return tx.Model(&models.Image{}).Where("id = ? AND url = ?", image.Id, image.Url).Count(&count).Error
	})
	return count > 0, err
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
