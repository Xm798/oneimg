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
	"oneimg/backend/utils/shutdown"
	"oneimg/backend/utils/storageobject"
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
	_, _, err := s.resolveTarget(user, setting, bucketID, tagIDs)
	return err
}

func (s *UploadService) resolveTarget(user models.User, setting models.Settings, bucketID int, tagIDs []int) (models.Buckets, []int, error) {
	if bucketID == 0 {
		bucketID = setting.DefaultStorage
	}
	var bucket models.Buckets
	if err := s.db.First(&bucket, bucketID).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return bucket, nil, ErrBucketAccess
		}
		return bucket, nil, err
	}
	if bucket.Disabled {
		return bucket, nil, ErrStorageDisabled
	}
	if !acceptsUploads(user, setting, bucket) {
		return bucket, nil, ErrBucketAccess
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
	s = s.WithContext(c.Request.Context())
	var setting models.Settings
	if err := s.db.First(&setting).Error; err != nil {
		return nil, err
	}
	bucket, tagIDs, err := s.resolveTarget(user, setting, bucketID, tagIDs)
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
		// The image that a duplicate would reuse can be deleted meanwhile. The
		// file is then stored after all, unless there is yet another duplicate.
		for range 3 {
			item.ImageID, item.Result, item.Error = s.uploadFile(c, user, setting, bucket, store, file, tagIDs)
			if !errors.Is(item.Error, errDuplicateDeleted) {
				break
			}
		}
		results = append(results, item)
	}
	return results, nil
}

func (s *UploadService) uploadFile(
	c *gin.Context,
	user models.User,
	setting models.Settings,
	bucket models.Buckets,
	store storage.Store,
	file *multipart.FileHeader,
	tagIDs []int,
) (int, *interfaces.ImageUploadResult, error) {
	uploaded, err := uploads.UploadWithStore(c, &setting, &bucket, file, store)
	if err != nil {
		return 0, nil, err
	}
	image, err := s.commitUploadedFile(bucket, user.ID, tagIDs, uploaded)
	if errors.Is(err, errCommitUnsettled) {
		for _, object := range uploaded.CreatedObjects {
			log.Printf("上传记录提交结果不确定，未删除对象，需核查 bucket=%d key=%q", bucket.Id, object.Key)
		}
		return 0, nil, err
	}
	if err != nil {
		uploads.RemoveCreatedObjects(c.Request.Context(), store, bucket.Id, uploaded.CreatedObjects)
		return 0, nil, err
	}
	uploaded.ID = image.Id
	return image.Id, uploaded, nil
}

// errDuplicateDeleted means that the image an upload wanted to reuse is gone.
// Uploading again is safe, as with other conflicts.
var errDuplicateDeleted = fmt.Errorf("%w: duplicate image was deleted", storageobject.ErrConflict)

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
	replaces := uploaded.ReplacesURL != ""
	if !uploaded.Duplicate {
		storageBytes, err := database.StorageBytes(uploaded.FileSize, uploaded.ThumbnailSize, uploaded.PosterSize)
		if err != nil {
			return image, err
		}
		image = models.Image{
			Id:               uploaded.ID,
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

	if replaces {
		storageTopology.RLock()
		defer storageTopology.RUnlock()
	}
	unlockBucket := lockBucket(bucket.Id, false)
	defer unlockBucket()
	var leftovers models.Image
	if replaces {
		replaced, unlockObjects, err := s.lockReplacedImage(bucket, uploaded)
		if err != nil {
			return image, err
		}
		defer unlockObjects()
		leftovers = replaced
	}
	if uploaded.Duplicate {
		// A deletion removes the objects before the record. An image without
		// resolvable objects cannot be deleted, so nothing is to be waited for.
		reused := models.Image{Url: uploaded.URL, Thumbnail: uploaded.ThumbnailURL, Poster: uploaded.PosterURL, Storage: uploaded.Storage}
		if keys, err := imageObjectKeys(reused, bucket); err == nil {
			unlockObjects := lockObjects(keys)
			defer unlockObjects()
		}
	}

	commitSent := false
	err := commitDetached(s.db, func(tx *gorm.DB) error {
		if err := recordUpload(tx, bucket, &image, tagIDs, uploaded); err != nil {
			return err
		}
		commitSent = true
		return nil
	})
	if err == nil && replaces {
		s.removeLeftovers(leftovers, bucket)
	}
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

// lockReplacedImage locks the objects of the image that an upload replaces. It
// returns the image reduced to the thumbnail and poster that nothing else uses.
func (s *UploadService) lockReplacedImage(bucket models.Buckets, uploaded *interfaces.ImageUploadResult) (leftovers models.Image, unlock func(), err error) {
	var image models.Image
	err = s.db.Where("id = ? AND url = ?", uploaded.ID, uploaded.ReplacesURL).First(&image).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		err = errDuplicateDeleted
	}
	if err != nil {
		return leftovers, nil, err
	}
	keys, err := imageObjectKeys(image, bucket)
	if err != nil {
		log.Printf("无法确定存储 %d 中图片 %d 的文件位置，已保留其旧缩略图", bucket.Id, image.Id)
		return leftovers, func() {}, nil
	}
	unlock = lockObjects(keys)
	references, err := findObjectReferences(s.db, bucket, []models.Image{image})
	if err == nil {
		if blocker, blocked := references.blocker(keys); blocked {
			logUnclearReference(image.Id, blocker)
			return leftovers, unlock, nil
		}
		leftovers, err = deletionTarget(image, bucket, func(key string) bool { return references.used[key] })
	}
	if err != nil {
		unlock()
		if errors.Is(err, gorm.ErrRecordNotFound) {
			err = errDuplicateDeleted
		}
		return leftovers, nil, err
	}
	leftovers.Url = ""
	return leftovers, unlock, nil
}

func (s *UploadService) removeLeftovers(leftovers models.Image, bucket models.Buckets) {
	ctx, cancel := shutdown.Detach(s.db.Statement.Context, detachedCommitTimeout)
	defer cancel()
	if err := deleteStoredImage(ctx, leftovers, bucket); err != nil {
		log.Printf("对象清理失败，需核查孤儿对象 bucket=%d thumbnail=%q poster=%q cause=%q", bucket.Id, leftovers.Thumbnail, leftovers.Poster, storage.FailureCause(err))
	}
}

func recordUpload(tx *gorm.DB, snapshot models.Buckets, image *models.Image, tagIDs []int, uploaded *interfaces.ImageUploadResult) error {
	var current models.Buckets
	if err := forUpdate(tx).First(&current, snapshot.Id).Error; err != nil {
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
	if uploaded.ReplacesURL != "" {
		if err := releaseReplacedImage(tx, image, uploaded.ReplacesURL); err != nil {
			return err
		}
	}
	if uploaded.Duplicate {
		var found int64
		if err := tx.Model(&models.Image{}).Where("id = ? AND bucket_id = ?", image.Id, snapshot.Id).Count(&found).Error; err != nil {
			return err
		}
		if found == 0 {
			return errDuplicateDeleted
		}
	} else {
		reserved, err := database.ReserveUsage(tx, snapshot.Id, *image.StorageBytes)
		if err != nil {
			return err
		}
		if !reserved {
			return ErrStorageCapacityExceeded
		}
		save := tx.Create
		if uploaded.ReplacesURL != "" {
			save = tx.Save
		}
		if err := save(image).Error; err != nil {
			return fmt.Errorf("save image record: %w", err)
		}
	}
	if err := createImageTagLinks(tx, image.Id, tagIDs); err != nil {
		return fmt.Errorf("save image tags: %w", err)
	}
	return nil
}

// releaseReplacedImage frees the usage of the record that image takes over. The
// record keeps its ID, tags and creation time.
func releaseReplacedImage(tx *gorm.DB, image *models.Image, url string) error {
	var replaced models.Image
	err := tx.Where("id = ? AND bucket_id = ? AND url = ?", image.Id, image.BucketId, url).First(&replaced).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return errDuplicateDeleted
	}
	if err != nil {
		return err
	}
	image.CreatedAt = replaced.CreatedAt
	// Hooks fill the search columns of new records only.
	if err := image.BeforeCreate(tx); err != nil {
		return err
	}
	if err := tx.Model(&models.Image{}).Where("id = ?", image.Id).UpdateColumn("storage_bytes", 0).Error; err != nil {
		return err
	}
	return releaseBucketUsage(tx, image.BucketId, imageStorageBytes(replaced), replaced.StorageBytes == nil)
}

// forUpdate locks the rows that tx reads until its transaction ends. SQLite needs
// no clause: its transactions take the write lock on BEGIN.
func forUpdate(tx *gorm.DB) *gorm.DB {
	if tx.Dialector.Name() == "postgres" {
		return tx.Clauses(clause.Locking{Strength: "UPDATE"})
	}
	return tx
}

// uploadCommitted settles a COMMIT that returned an error, which can still take
// effect when only its reply was lost. The upload transaction holds the bucket
// lock until it ends, so once this one gets the lock the outcome is final.
func uploadCommitted(db *gorm.DB, image models.Image) (bool, error) {
	var count int64
	err := commitDetached(db, func(tx *gorm.DB) error {
		if err := forUpdate(tx).First(&models.Buckets{}, image.BucketId).Error; err != nil {
			return err
		}
		return tx.Model(&models.Image{}).Where("id = ? AND url = ?", image.Id, image.Url).Count(&count).Error
	})
	return count > 0, err
}

// createImageTagLinks leaves out tags that were deleted during the upload.
func createImageTagLinks(tx *gorm.DB, imageID int, tagIDs []int) error {
	if len(tagIDs) == 0 {
		return nil
	}
	var existing []int
	if err := tx.Model(&models.Tags{}).Where("id IN ?", tagIDs).Pluck("id", &existing).Error; err != nil {
		return err
	}
	if len(existing) == 0 {
		return nil
	}
	links := make([]models.ImageToTags, 0, len(existing))
	for _, tagID := range existing {
		links = append(links, models.ImageToTags{ImageId: imageID, TagId: tagID})
	}
	return tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&links).Error
}

var (
	ErrBucketAccess            = errors.New("storage bucket access denied")
	ErrStorageCapacityExceeded = errors.New("storage capacity exceeded")
)
