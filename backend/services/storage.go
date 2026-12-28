package services

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"oneimg/backend/database"
	"oneimg/backend/models"
	"oneimg/backend/storage"
	"oneimg/backend/utils/publicurl"
	"oneimg/backend/utils/s3"
	"oneimg/backend/utils/secureconfig"

	"golang.org/x/sys/unix"
	"gorm.io/gorm"
)

var (
	ErrStorageTypeInvalid     = errors.New("invalid storage type")
	ErrStorageConfigInvalid   = errors.New("invalid storage configuration")
	ErrDefaultStorage         = errors.New("default storage cannot be modified")
	ErrStorageInUseAsDefault  = errors.New("storage is the current upload default")
	ErrStorageDisabled        = errors.New("storage is disabled")
	ErrStorageConfigChanged   = errors.New("storage configuration changed during upload")
	ErrStorageCapacity        = errors.New("storage capacity is invalid")
	ErrPermissionDenied       = errors.New("permission denied")
	ErrNewEndpointCredentials = errors.New("credentials required for new endpoint")
)

// StorageDomainError 表示直链域名无效，Message 可以直接展示给用户。
type StorageDomainError struct {
	Message string
}

func (e *StorageDomainError) Error() string { return e.Message }

type FilesystemMetrics struct {
	TotalBytes     uint64
	UsedBytes      uint64
	AvailableBytes uint64
}

type StorageBucketSummary struct {
	Bucket     models.Buckets
	UsageBytes uint64
	UsageExact bool
	Filesystem *FilesystemMetrics
}

const (
	defaultPurgeBatchSize = 200
	purgeDeleteChunkSize  = 400
	detachedCommitTimeout = 15 * time.Second
)

type StorageService struct {
	db                *gorm.DB
	uploadsPath       string
	filesystemMetrics func(string) (*FilesystemMetrics, error)
	purgeBatchSize    int
}

type StorageInput struct {
	Name          string
	Type          string
	CapacityBytes uint64
	Config        map[string]any
}

func NewStorageService(db *gorm.DB) *StorageService {
	return &StorageService{
		db:                db,
		uploadsPath:       "uploads",
		filesystemMetrics: readFilesystemMetrics,
		purgeBatchSize:    defaultPurgeBatchSize,
	}
}

func (s *StorageService) effectivePurgeBatchSize() int {
	if s.purgeBatchSize > 0 {
		return s.purgeBatchSize
	}
	return defaultPurgeBatchSize
}

func (s *StorageService) WithContext(ctx context.Context) *StorageService {
	if s == nil {
		return nil
	}
	cp := *s
	cp.db = s.db.WithContext(ctx)
	return &cp
}

func (s *StorageService) List() ([]StorageBucketSummary, error) {
	items := make([]models.Buckets, 0)
	if err := s.db.Where("type <> ?", "telegram").Order("id ASC").Find(&items).Error; err != nil {
		return nil, err
	}
	return s.summarize(items)
}

func (s *StorageService) UploadOptions(user models.User) (models.Settings, []models.Buckets, error) {
	var setting models.Settings
	if err := s.db.First(&setting).Error; err != nil {
		return setting, nil, err
	}
	var buckets []models.Buckets
	if err := s.db.Where("type <> ?", "telegram").Order("id ASC").Find(&buckets).Error; err != nil {
		return setting, nil, err
	}
	result := make([]models.Buckets, 0, len(buckets))
	for _, bucket := range buckets {
		if bucket.Disabled {
			continue
		}
		if bucket.Id != setting.DefaultStorage {
			if bucket.Capacity > 0 && bucket.Usage >= bucket.Capacity {
				continue
			}
			if user.Role != models.RoleAdmin && !models.IntSliceContains(user.Permission.Buckets, bucket.Id) {
				continue
			}
		}
		bucket.Config = nil
		result = append(result, bucket)
	}
	return setting, result, nil
}

func (s *StorageService) Get(id int) (StorageBucketSummary, error) {
	var item models.Buckets
	if err := s.db.First(&item, id).Error; err != nil {
		return StorageBucketSummary{}, err
	}
	items, err := s.summarize([]models.Buckets{item})
	if err != nil {
		return StorageBucketSummary{}, err
	}
	return items[0], nil
}

func (s *StorageService) summarize(items []models.Buckets) ([]StorageBucketSummary, error) {
	aggregates, err := loadStorageAggregates(s.db)
	if err != nil {
		return nil, err
	}
	result := make([]StorageBucketSummary, 0, len(items))
	for _, item := range items {
		aggregate := aggregates[item.Id]
		usageExact := aggregate.UnknownCount == 0
		usageBytes := nonNegativeBytes(aggregate.ExactBytes)
		if !usageExact {
			usageBytes = maxUint64(item.Usage, nonNegativeBytes(aggregate.FallbackBytes))
		}
		item.Config = secureconfig.MaskBucketConfigValues(item.Config)
		summary := StorageBucketSummary{Bucket: item, UsageBytes: usageBytes, UsageExact: usageExact}
		if item.Type == "default" && s.filesystemMetrics != nil {
			if filesystem, metricErr := s.filesystemMetrics(s.uploadsPath); metricErr == nil {
				summary.Filesystem = filesystem
			}
		}
		result = append(result, summary)
	}
	return result, nil
}

func readFilesystemMetrics(path string) (*FilesystemMetrics, error) {
	var stats unix.Statfs_t
	if err := unix.Statfs(path, &stats); err != nil {
		return nil, err
	}
	blockSize := filesystemBlockSize(stats)
	total := stats.Blocks * blockSize
	free := stats.Bfree * blockSize
	available := stats.Bavail * blockSize
	used := uint64(0)
	if total >= free {
		used = total - free
	}
	return &FilesystemMetrics{TotalBytes: total, UsedBytes: used, AvailableBytes: available}, nil
}

func validateStorageInput(input StorageInput, allowDefault bool) (StorageInput, error) {
	if input.CapacityBytes > math.MaxInt64 {
		return input, ErrStorageCapacity
	}
	input.Name = strings.TrimSpace(input.Name)
	input.Type = strings.ToLower(strings.TrimSpace(input.Type))
	valid := map[string]bool{"s3": true, "r2": true, "ftp": true, "webdav": true}
	if allowDefault {
		valid["default"] = true
	}
	if input.Name == "" || !valid[input.Type] {
		return input, ErrStorageTypeInvalid
	}
	required := map[string][]string{
		"s3":     {"s3_endpoint", "s3_access_key", "s3_secret_key", "s3_bucket"},
		"r2":     {"r2_endpoint", "r2_access_key", "r2_secret_key", "r2_bucket"},
		"ftp":    {"ftp_host", "ftp_port", "ftp_user", "ftp_pass"},
		"webdav": {"webdav_url", "webdav_user", "webdav_pass"},
	}
	for _, key := range required[input.Type] {
		if key == "ftp_port" {
			port := secureconfig.GetInt(input.Config, key)
			if port < 1 || port > 65535 {
				return input, ErrStorageConfigInvalid
			}
			continue
		}
		val, err := secureconfig.GetStringValue(input.Config, key)
		if err != nil {
			return input, err
		}
		if strings.TrimSpace(val) == "" {
			return input, ErrStorageConfigInvalid
		}
	}
	if err := normalizeStorageDomain(&input); err != nil {
		return input, err
	}
	return input, nil
}

// normalizeStorageDomain 校验并规范 S3/R2 的直链域名；其他类型不经存储域名访问，不能保存该字段。
func normalizeStorageDomain(input *StorageInput) error {
	raw, exists := input.Config[publicurl.ConfigKey]
	if !exists {
		return nil
	}
	value, ok := raw.(string)
	if raw != nil && !ok {
		return &StorageDomainError{Message: "访问域名必须是字符串"}
	}
	if !publicurl.SupportsStorage(input.Type) {
		if strings.TrimSpace(value) != "" {
			return &StorageDomainError{Message: "只有 S3 和 R2 存储可以设置直链域名"}
		}
		delete(input.Config, publicurl.ConfigKey)
		return nil
	}
	domain, err := publicurl.NormalizeDomain(value)
	if err != nil {
		return &StorageDomainError{Message: err.Error()}
	}
	if domain == "" {
		delete(input.Config, publicurl.ConfigKey)
	} else {
		input.Config[publicurl.ConfigKey] = domain
	}
	return nil
}

func (s *StorageService) Create(input StorageInput) (models.Buckets, error) {
	input, err := validateStorageInput(input, false)
	if err != nil {
		return models.Buckets{}, err
	}
	config, err := secureconfig.EncryptBucketConfigValues(input.Config)
	if err != nil {
		return models.Buckets{}, err
	}
	item := models.Buckets{Name: input.Name, Type: input.Type, Capacity: input.CapacityBytes, Config: config, ConfigVersion: 1}
	if err := s.db.Create(&item).Error; err != nil {
		return models.Buckets{}, err
	}
	item.Config = secureconfig.MaskBucketConfigValues(item.Config)
	return item, nil
}

func (s *StorageService) Update(id int, input StorageInput) (models.Buckets, error) {
	storageTopology.Lock()
	defer storageTopology.Unlock()
	if id == 1 {
		return models.Buckets{}, ErrDefaultStorage
	}
	unlockBucket := lockBucket(id, true)
	defer unlockBucket()
	var existing models.Buckets
	if err := s.db.First(&existing, id).Error; err != nil {
		return existing, err
	}
	if input.Type != existing.Type {
		return existing, ErrStorageTypeInvalid
	}
	oldConfig, err := secureconfig.DecryptBucketConfigValues(existing.Config)
	if err != nil {
		return existing, err
	}
	merged, err := mergeStorageConfig(existing, input.Config)
	if err != nil {
		return existing, err
	}
	input.Config = merged
	input, err = validateStorageInput(input, false)
	if err != nil {
		return existing, err
	}
	if input.CapacityBytes > 0 && input.CapacityBytes < existing.Usage {
		return existing, ErrStorageCapacity
	}
	identityChanged, err := storage.LocationChanged(existing.Type, oldConfig, input.Config)
	if err != nil {
		return existing, fmt.Errorf("%w: %w", ErrStorageConfigInvalid, err)
	}
	encrypted, err := secureconfig.EncryptBucketConfigValues(input.Config)
	if err != nil {
		return existing, err
	}
	err = s.db.Transaction(func(tx *gorm.DB) error {
		changes := models.Buckets{Name: input.Name, Capacity: input.CapacityBytes, Config: encrypted}
		if err := tx.Model(&existing).Select("Name", "Capacity", "Config").Updates(&changes).Error; err != nil {
			return err
		}
		if identityChanged {
			if err := tx.Model(&models.Buckets{}).Where("id = ?", id).
				UpdateColumn("config_version", gorm.Expr("config_version + 1")).Error; err != nil {
				return err
			}
		}
		return tx.First(&existing, id).Error
	})
	if err != nil {
		return existing, err
	}
	s3.InvalidateClient(id)
	existing.Config = secureconfig.MaskBucketConfigValues(encrypted)
	return existing, nil
}

// SetDisabled 停用或启用存储。停用只拒绝新上传，不改动已有记录、授权和物理对象。
func (s *StorageService) SetDisabled(id int, disabled bool) (models.Buckets, error) {
	storageTopology.Lock()
	defer storageTopology.Unlock()
	if id == 1 {
		return models.Buckets{}, ErrDefaultStorage
	}
	unlockBucket := lockBucket(id, true)
	defer unlockBucket()
	var bucket models.Buckets
	if err := s.db.First(&bucket, id).Error; err != nil {
		return bucket, err
	}
	err := s.db.Transaction(func(tx *gorm.DB) error {
		if disabled {
			var defaultRefs int64
			if err := tx.Model(&models.Settings{}).Where("default_storage = ?", id).Count(&defaultRefs).Error; err != nil {
				return err
			}
			if defaultRefs > 0 {
				return ErrStorageInUseAsDefault
			}
		}
		return tx.Model(&models.Buckets{}).Where("id = ?", id).Update("disabled", disabled).Error
	})
	if err != nil {
		return bucket, err
	}
	s3.InvalidateClient(id)
	bucket.Disabled = disabled
	return bucket, nil
}

// Delete 删除存储及其图片记录、标签关联和用户授权。purgeObjects 为 false 时保留远端物理对象。
func (s *StorageService) Delete(ctx context.Context, id int, purgeObjects bool) error {
	s = s.WithContext(ctx)
	storageTopology.RLock()
	defer storageTopology.RUnlock()
	if id == 1 {
		return ErrDefaultStorage
	}
	unlockBucket := lockBucket(id, true)
	defer unlockBucket()
	var bucket models.Buckets
	if err := s.db.First(&bucket, id).Error; err != nil {
		return err
	}
	// 删除前拒绝当前上传默认存储，避免上传默认值被静默改回本地存储。
	var defaultRefs int64
	if err := s.db.Model(&models.Settings{}).Where("default_storage = ?", id).Count(&defaultRefs).Error; err != nil {
		return err
	}
	if defaultRefs > 0 {
		return ErrStorageInUseAsDefault
	}
	if purgeObjects {
		if err := s.purgeBucketInBatches(ctx, &bucket); err != nil {
			return err
		}
	}
	if err := s.deleteBucketRecords(id, bucket); err != nil {
		return err
	}
	s3.InvalidateClient(id)
	return nil
}

func (s *StorageService) purgeBucketInBatches(ctx context.Context, bucket *models.Buckets) error {
	batchSize := s.effectivePurgeBatchSize()
	disabledMarked := bucket.Disabled
	for {
		done, err := s.purgeOneBatch(ctx, bucket, batchSize, &disabledMarked)
		if err != nil {
			return err
		}
		if done {
			return nil
		}
	}
}

func (s *StorageService) purgeOneBatch(
	ctx context.Context,
	bucket *models.Buckets,
	batchSize int,
	disabledMarked *bool,
) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, fmt.Errorf("%w: %w", ErrStorageDelete, err)
	}
	var images []models.Image
	if err := s.db.Where("bucket_id = ?", bucket.Id).Order("id ASC").Limit(batchSize).Find(&images).Error; err != nil {
		return false, err
	}
	if len(images) == 0 {
		return true, nil
	}

	batchIDs := make([]int, 0, len(images))
	batchKeys := make([]string, 0, len(images)*3)
	inBatchRefs := make(map[string]int, len(images)*3)
	type imgKeys struct {
		urlKey    string
		thumbKey  string
		posterKey string
	}
	imageKeyMap := make([]imgKeys, len(images))

	for i, img := range images {
		batchIDs = append(batchIDs, img.Id)
		seenOnImage := make(map[string]struct{}, 3)
		effective := storage.BucketForImage(*bucket, img)
		if img.Url != "" {
			key, err := physicalIdentity(effective, img.Url)
			if err != nil {
				return false, fmt.Errorf("%w: physical identity is unavailable", ErrStorageDelete)
			}
			imageKeyMap[i].urlKey = key
			batchKeys = append(batchKeys, key)
			seenOnImage[key] = struct{}{}
		}
		if strings.TrimSpace(img.Thumbnail) != "" {
			key, err := physicalIdentity(effective, img.Thumbnail)
			if err != nil {
				return false, fmt.Errorf("%w: physical identity is unavailable", ErrStorageDelete)
			}
			imageKeyMap[i].thumbKey = key
			batchKeys = append(batchKeys, key)
			seenOnImage[key] = struct{}{}
		}
		if strings.TrimSpace(img.Poster) != "" {
			key, err := physicalIdentity(effective, img.Poster)
			if err != nil {
				return false, fmt.Errorf("%w: physical identity is unavailable", ErrStorageDelete)
			}
			imageKeyMap[i].posterKey = key
			batchKeys = append(batchKeys, key)
			seenOnImage[key] = struct{}{}
		}
		for key := range seenOnImage {
			inBatchRefs[key]++
		}
	}

	if !*disabledMarked {
		if err := s.db.Model(&models.Buckets{}).Where("id = ?", bucket.Id).Update("disabled", true).Error; err != nil {
			return false, err
		}
		bucket.Disabled = true
		*disabledMarked = true
	}

	unlock := lockObjects(batchKeys)
	defer unlock()

	var allBuckets []models.Buckets
	if err := s.db.Find(&allBuckets).Error; err != nil {
		return false, err
	}
	externallyReferenced, err := findReferencedPhysicalKeys(s.db, *bucket, images, batchIDs, allBuckets)
	if err != nil {
		return false, err
	}

	purged := make([]models.Image, 0, len(images))
	for i, img := range images {
		if err := ctx.Err(); err != nil {
			if commitErr := commitDeletedImages(s.db, bucket.Id, purged); commitErr != nil {
				return false, fmt.Errorf("%w: %w (commit partial purge failed: %v)", ErrStorageDelete, err, commitErr)
			}
			return false, fmt.Errorf("%w: %w", ErrStorageDelete, err)
		}

		keys := imageKeyMap[i]
		seenOnImage := make(map[string]struct{}, 3)
		if keys.urlKey != "" {
			seenOnImage[keys.urlKey] = struct{}{}
		}
		if keys.thumbKey != "" {
			seenOnImage[keys.thumbKey] = struct{}{}
		}
		if keys.posterKey != "" {
			seenOnImage[keys.posterKey] = struct{}{}
		}
		for key := range seenOnImage {
			inBatchRefs[key]--
		}

		target := img
		if keys.urlKey == "" || externallyReferenced[keys.urlKey] || inBatchRefs[keys.urlKey] > 0 {
			target.Url = ""
		}
		if keys.thumbKey == "" || keys.thumbKey == keys.urlKey || externallyReferenced[keys.thumbKey] || inBatchRefs[keys.thumbKey] > 0 {
			target.Thumbnail = ""
		}
		if keys.posterKey == "" || keys.posterKey == keys.urlKey || keys.posterKey == keys.thumbKey || externallyReferenced[keys.posterKey] || inBatchRefs[keys.posterKey] > 0 {
			target.Poster = ""
		}

		if err := deleteStoredImage(ctx, target, *bucket); err != nil {
			if commitErr := commitDeletedImages(s.db, bucket.Id, purged); commitErr != nil {
				return false, fmt.Errorf("%w: %w (commit partial purge failed: %v)", ErrStorageDelete, err, commitErr)
			}
			return false, fmt.Errorf("%w: %w", ErrStorageDelete, err)
		}
		purged = append(purged, img)
	}

	if err := commitDeletedImages(s.db, bucket.Id, purged); err != nil {
		return false, err
	}
	return false, nil
}

// commitDetached runs fn in a transaction that outlives the caller's request,
// for records that must follow a storage change that already happened.
func commitDetached(db *gorm.DB, fn func(tx *gorm.DB) error) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(db.Statement.Context), detachedCommitTimeout)
	defer cancel()
	return db.WithContext(ctx).Transaction(fn)
}

// commitDeletedImages removes the records of images whose objects are already
// gone and releases their usage.
func commitDeletedImages(db *gorm.DB, bucketID int, deleted []models.Image) error {
	if len(deleted) == 0 {
		return nil
	}
	ids := make([]int, 0, len(deleted))
	var freedBytes uint64
	deletedUnknown := false
	for _, img := range deleted {
		ids = append(ids, img.Id)
		freedBytes += imageStorageBytes(img)
		deletedUnknown = deletedUnknown || img.StorageBytes == nil
	}
	return commitDetached(db, func(tx *gorm.DB) error {
		for chunk := range slices.Chunk(ids, purgeDeleteChunkSize) {
			if err := tx.Where("image_id IN ?", chunk).Delete(&models.ImageToTags{}).Error; err != nil {
				return err
			}
			if err := tx.Where("id IN ?", chunk).Delete(&models.Image{}).Error; err != nil {
				return err
			}
		}
		return releaseBucketUsage(tx, bucketID, freedBytes, deletedUnknown)
	})
}

func (s *StorageService) deleteBucketRecords(id int, bucket models.Buckets) error {
	return s.db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Where("image_id IN (SELECT id FROM images WHERE bucket_id = ?)", id).Delete(&models.ImageToTags{}).Error; err != nil {
			return err
		}
		if err := tx.Where("bucket_id = ?", id).Delete(&models.Image{}).Error; err != nil {
			return err
		}
		var users []models.User
		if err := lockUsersForUpdate(tx).Find(&users).Error; err != nil {
			return err
		}
		for _, user := range users {
			filtered := make([]int, 0, len(user.Permission.Buckets))
			for _, bucketID := range user.Permission.Buckets {
				if bucketID != id {
					filtered = append(filtered, bucketID)
				}
			}
			if len(filtered) != len(user.Permission.Buckets) {
				// Rewriting only the buckets key keeps the codes as currently
				// committed, including a revocation that commits meanwhile.
				expr, err := database.JSONSetKey(tx, "permission", "buckets", filtered)
				if err != nil {
					return err
				}
				if err := tx.Model(&models.User{}).Where("id = ?", user.ID).Update("permission", expr).Error; err != nil {
					return err
				}
			}
		}
		if err := tx.Model(&models.Settings{}).Where("default_storage = ?", id).Update("default_storage", 1).Error; err != nil {
			return err
		}
		return tx.Delete(&bucket).Error
	})
}

func (s *StorageService) TestConnection(ctx context.Context, actor models.User, input StorageInput, existingID *int) (string, error) {
	s = s.WithContext(ctx)
	canUpdate := models.Can(actor, "storage:update")
	if (existingID != nil && !canUpdate) || (existingID == nil && !models.Can(actor, "storage:create") && !canUpdate) {
		return "", ErrPermissionDenied
	}
	if existingID != nil {
		var existing models.Buckets
		if err := s.db.First(&existing, *existingID).Error; err != nil {
			return "", err
		}
		if input.Type != "" && input.Type != existing.Type {
			return "", ErrStorageTypeInvalid
		}
		merged, err := mergeStorageConfig(existing, input.Config)
		if err != nil {
			return "", err
		}
		if input.Name == "" {
			input.Name = existing.Name
		}
		if input.Type == "" {
			input.Type = existing.Type
		}
		if input.CapacityBytes == 0 {
			input.CapacityBytes = existing.Capacity
		}
		input.Config = merged
	}
	input, err := validateStorageInput(input, true)
	if err != nil {
		return "", err
	}
	bucket := models.Buckets{Name: input.Name, Type: input.Type, Capacity: input.CapacityBytes, Config: input.Config}
	store, err := storage.DefaultFactory.Open(bucket)
	if err != nil {
		if errors.Is(err, storage.ErrUnsupportedStorageType) {
			return "", ErrStorageTypeInvalid
		}
		return "", err
	}
	defer store.Close()
	return store.TestConnection(ctx)
}
