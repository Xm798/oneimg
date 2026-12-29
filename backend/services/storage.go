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
	"oneimg/backend/utils/secureconfig"
	"oneimg/backend/utils/shutdown"
	"oneimg/backend/utils/webpcache"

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
	ErrPurgeInterrupted       = errors.New("storage was enabled or moved during its purge")
	ErrStorageConnection      = errors.New("storage connection failed")
	ErrStorageCapacity        = errors.New("storage capacity is invalid")
	ErrPermissionDenied       = errors.New("permission denied")
	ErrNewEndpointCredentials = errors.New("credentials required for new endpoint")
)

// StorageDomainError rejects a direct-link domain. Message is shown to the user.
type StorageDomainError struct {
	Message string
}

func (e *StorageDomainError) Error() string { return e.Message }

// UnresolvableImagesError reports how many images a finished purge kept, with
// their bucket, because it could not tell which objects are theirs alone. The
// server log names them.
type UnresolvableImagesError struct {
	Count int64
}

func (e *UnresolvableImagesError) Error() string {
	return fmt.Sprintf("purge kept %d images whose objects cannot be determined", e.Count)
}

func (e *UnresolvableImagesError) Unwrap() error { return ErrStorageDelete }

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
	// Other bucket changes and deletions can wait for a whole batch.
	defaultPurgeBatchSize = 50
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
	if err := s.db.Scopes(models.SupportedBuckets).Order("id ASC").Find(&items).Error; err != nil {
		return nil, err
	}
	aggregates, err := loadStorageAggregates(s.db)
	if err != nil {
		return nil, err
	}
	return s.summarize(items, aggregates), nil
}

func (s *StorageService) UploadOptions(user models.User) (models.Settings, []models.Buckets, error) {
	var setting models.Settings
	if err := s.db.First(&setting).Error; err != nil {
		return setting, nil, err
	}
	var buckets []models.Buckets
	if err := s.db.Scopes(models.SupportedBuckets).Order("id ASC").Find(&buckets).Error; err != nil {
		return setting, nil, err
	}
	result := make([]models.Buckets, 0, len(buckets))
	for _, bucket := range buckets {
		if !acceptsUploads(user, setting, bucket) {
			continue
		}
		bucket.Config = nil
		result = append(result, bucket)
	}
	return setting, result, nil
}

// acceptsUploads reports whether user can choose bucket for new files. The upload
// default is open to everyone and stays selectable when it is full.
func acceptsUploads(user models.User, setting models.Settings, bucket models.Buckets) bool {
	if bucket.Disabled || bucket.Type == models.RemovedStorageTelegram {
		return false
	}
	if bucket.Id == setting.DefaultStorage {
		return true
	}
	if bucket.Capacity > 0 && bucket.Usage >= bucket.Capacity {
		return false
	}
	return user.Role == models.RoleAdmin || slices.Contains(user.Permission.Buckets, bucket.Id)
}

func (s *StorageService) Get(id int) (StorageBucketSummary, error) {
	var item models.Buckets
	if err := s.db.First(&item, id).Error; err != nil {
		return StorageBucketSummary{}, err
	}
	aggregates, err := loadStorageAggregates(s.db.Where("bucket_id = ?", id))
	if err != nil {
		return StorageBucketSummary{}, err
	}
	return s.summarize([]models.Buckets{item}, aggregates)[0], nil
}

func (s *StorageService) summarize(items []models.Buckets, aggregates map[int]storageAggregate) []StorageBucketSummary {
	result := make([]StorageBucketSummary, 0, len(items))
	for _, item := range items {
		usageBytes, usageExact := aggregates[item.Id].usage(item.Usage)
		item.Config = secureconfig.MaskBucketConfigValues(item.Config)
		summary := StorageBucketSummary{Bucket: item, UsageBytes: usageBytes, UsageExact: usageExact}
		if item.Type == "default" && s.filesystemMetrics != nil {
			if filesystem, metricErr := s.filesystemMetrics(s.uploadsPath); metricErr == nil {
				summary.Filesystem = filesystem
			}
		}
		result = append(result, summary)
	}
	return result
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
	valid := map[string]bool{"s3": true, "r2": true, "b2": true, "ftp": true, "webdav": true}
	if allowDefault {
		valid["default"] = true
	}
	if input.Name == "" || !valid[input.Type] {
		return input, ErrStorageTypeInvalid
	}
	required := map[string][]string{
		"s3":     {"s3_endpoint", "s3_access_key", "s3_secret_key", "s3_bucket"},
		"r2":     {"r2_endpoint", "r2_access_key", "r2_secret_key", "r2_bucket"},
		"b2":     {"b2_endpoint", "b2_access_key", "b2_secret_key", "b2_bucket"},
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

// normalizeStorageDomain rejects a direct-link domain on types other than S3, R2
// and B2, whose objects are never served from it.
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
			return &StorageDomainError{Message: "只有 S3、R2 和 B2 存储可以设置直链域名"}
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
	storage.Invalidate(id)
	existing.Config = secureconfig.MaskBucketConfigValues(encrypted)
	return existing, nil
}

// SetDisabled only affects new uploads: records, permissions and stored objects
// stay as they are.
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
			if err := ensureNotUploadDefault(tx, id); err != nil {
				return err
			}
		}
		return tx.Model(&models.Buckets{}).Where("id = ?", id).Update("disabled", disabled).Error
	})
	if err != nil {
		return bucket, err
	}
	storage.Invalidate(id)
	bucket.Disabled = disabled
	return bucket, nil
}

// Delete keeps the stored objects unless purgeObjects is set, and removes only
// the bucket, its image records, their tag links and the user permissions for it.
func (s *StorageService) Delete(ctx context.Context, id int, purgeObjects bool) error {
	s = s.WithContext(ctx)
	if purgeObjects {
		return s.purgeBucket(ctx, id)
	}
	return s.withDeletableBucket(id, s.deleteBucketRecords)
}

// withDeletableBucket runs fn on the current state of a bucket while no upload
// can commit to it and no bucket can change its location. It takes the topology
// lock before the bucket lock, as every other holder of both does.
func (s *StorageService) withDeletableBucket(id int, fn func(bucket models.Buckets) error) error {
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
	// deleteBucketRecords would silently reset the upload default to local storage.
	if err := ensureNotUploadDefault(s.db, id); err != nil {
		return err
	}
	return fn(bucket)
}

func ensureNotUploadDefault(db *gorm.DB, id int) error {
	var references int64
	if err := db.Model(&models.Settings{}).Where("default_storage = ?", id).Count(&references).Error; err != nil {
		return err
	}
	if references > 0 {
		return ErrStorageInUseAsDefault
	}
	return nil
}

// purgeBucket deletes the objects and records of a bucket in batches and then
// the bucket. A purge can take minutes, so it holds the locks for one batch at a
// time: a waiting bucket edit would otherwise stall the deletions of all buckets.
func (s *StorageService) purgeBucket(ctx context.Context, id int) error {
	var started models.Buckets
	err := s.withDeletableBucket(id, func(bucket models.Buckets) error {
		started = bucket
		// Disabling refuses new uploads, so the batches reach an end.
		return s.db.Model(&models.Buckets{}).Where("id = ?", id).Update("disabled", true).Error
	})
	if err != nil {
		return err
	}
	resume := func(fn func(bucket models.Buckets) error) error {
		return s.withDeletableBucket(id, func(bucket models.Buckets) error {
			if !bucket.Disabled || bucket.ConfigVersion != started.ConfigVersion {
				return fmt.Errorf("%w: %w", ErrStorageDelete, ErrPurgeInterrupted)
			}
			return fn(bucket)
		})
	}
	for lastID, done := 0, false; !done; {
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("%w: %w", ErrStorageDelete, err)
		}
		err := resume(func(bucket models.Buckets) (err error) {
			lastID, done, err = s.purgeBatch(ctx, bucket, lastID)
			return err
		})
		if err != nil {
			return err
		}
	}
	return resume(func(bucket models.Buckets) error {
		// Uploads are refused, so what is left are the images that batches skipped.
		var kept int64
		if err := s.db.Model(&models.Image{}).Where("bucket_id = ?", id).Count(&kept).Error; err != nil {
			return err
		}
		if kept > 0 {
			return &UnresolvableImagesError{Count: kept}
		}
		return s.deleteBucketRecords(bucket)
	})
}

// purgeBatch deletes the next images of bucket after afterID. It returns the last
// image that it handled and whether none are left. Images whose objects cannot be
// determined stay, and count as users of the objects that they share.
func (s *StorageService) purgeBatch(ctx context.Context, bucket models.Buckets, afterID int) (lastID int, done bool, err error) {
	var images []models.Image
	if err := s.db.Where("bucket_id = ? AND id > ?", bucket.Id, afterID).Order("id ASC").Limit(s.purgeBatchSize).Find(&images).Error; err != nil {
		return afterID, false, err
	}
	if len(images) == 0 {
		return afterID, true, nil
	}
	lastID = images[len(images)-1].Id

	keysOf := make(map[int][]string, len(images))
	var batchKeys []string
	var unresolvable []int
	images = slices.DeleteFunc(images, func(image models.Image) bool {
		keys, err := imageObjectKeys(image, bucket)
		if err != nil {
			unresolvable = append(unresolvable, image.Id)
			return true
		}
		keysOf[image.Id] = keys
		batchKeys = append(batchKeys, keys...)
		return false
	})
	if len(unresolvable) > 0 {
		logUnresolvableImages(bucket.Id, unresolvable...)
	}

	unlock := lockObjects(batchKeys)
	defer unlock()

	references, err := findObjectReferences(s.db, bucket, images)
	if err != nil {
		return afterID, false, err
	}
	// A kept image goes on using its objects.
	images = slices.DeleteFunc(images, func(image models.Image) bool {
		blocker, blocked := references.blocker(keysOf[image.Id])
		if blocked {
			logUnclearReference(image.Id, blocker)
			for _, key := range keysOf[image.Id] {
				references.used[key] = true
			}
		}
		return blocked
	})
	lastUse := make(map[string]int, len(batchKeys))
	for i, image := range images {
		for _, key := range keysOf[image.Id] {
			lastUse[key] = i
		}
	}

	stores := bucketStores{}
	defer stores.close()
	purged := make([]models.Image, 0, len(images))
	var stopErr error
	for i, img := range images {
		if stopErr = ctx.Err(); stopErr != nil {
			break
		}
		// An object shared within the batch goes with its last record, so that a
		// purge that stops halfway leaves no record without its object.
		target, err := deletionTarget(img, bucket, func(key string) bool {
			return references.used[key] || lastUse[key] > i
		})
		if err != nil {
			stopErr = err
			break
		}
		if stopErr = stores.deleteImage(ctx, target, bucket); stopErr != nil {
			break
		}
		purged = append(purged, img)
	}

	commitErr := commitDeletedImages(s.db, bucket.Id, purged)
	switch {
	case stopErr != nil && commitErr != nil:
		return afterID, false, fmt.Errorf("%w: %w (commit partial purge failed: %v)", ErrStorageDelete, stopErr, commitErr)
	case stopErr != nil:
		return afterID, false, fmt.Errorf("%w: %w", ErrStorageDelete, stopErr)
	}
	return lastID, false, commitErr
}

// commitDetached runs fn in a transaction that outlives the caller's request,
// for records that must follow a storage change that already happened.
func commitDetached(db *gorm.DB, fn func(tx *gorm.DB) error) error {
	ctx, cancel := shutdown.Detach(db.Statement.Context, detachedCommitTimeout)
	defer cancel()
	return db.WithContext(ctx).Transaction(fn)
}

// lockBucketRow comes first in every transaction that adds or removes images of a
// bucket or tag links of its images. PostgreSQL then queues these transactions
// instead of letting them deadlock. Transactions over several buckets use
// lockBucketRows.
func lockBucketRow(tx *gorm.DB, id int) error {
	return database.ForUpdate(tx).Select("id").First(&models.Buckets{}, id).Error
}

// lockBucketRows locks the buckets that query selects, in ID order.
func lockBucketRows(query *gorm.DB) error {
	return database.ForUpdate(query).Select("id").Order("id ASC").Find(&[]models.Buckets{}).Error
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
	err := commitDetached(db, func(tx *gorm.DB) error {
		if err := lockBucketRow(tx, bucketID); err != nil {
			return err
		}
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
	if err == nil {
		webpcache.Current().RemoveImages(ids...)
	}
	return err
}

func (s *StorageService) deleteBucketRecords(bucket models.Buckets) error {
	id := bucket.Id
	var imageIDs []int
	err := s.db.Transaction(func(tx *gorm.DB) error {
		if err := lockBucketRow(tx, id); err != nil {
			return err
		}
		if err := tx.Where("image_id IN (SELECT id FROM images WHERE bucket_id = ?)", id).Delete(&models.ImageToTags{}).Error; err != nil {
			return err
		}
		if err := tx.Model(&models.Image{}).Where("bucket_id = ?", id).Pluck("id", &imageIDs).Error; err != nil {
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
	if err != nil {
		return err
	}
	storage.Invalidate(id)
	webpcache.Current().RemoveImages(imageIDs...)
	return nil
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
		return "", fmt.Errorf("%w: %w", ErrStorageConnection, err)
	}
	defer store.Close()
	detail, err := store.TestConnection(ctx)
	if err != nil {
		return "", fmt.Errorf("%w: %w", ErrStorageConnection, err)
	}
	return detail, nil
}
