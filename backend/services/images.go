package services

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"oneimg/backend/database"
	"oneimg/backend/models"
	"oneimg/backend/utils/publicurl"

	"gorm.io/gorm"
)

var ErrImageListQuery = errors.New("invalid image list query")

var ErrStorageDelete = errors.New("stored image could not be deleted")

// ErrObjectUnresolvable means that the location of an image, or of another record
// that may share its objects, cannot be determined, so that retrying is pointless.
var ErrObjectUnresolvable = fmt.Errorf("%w: object location cannot be determined", ErrStorageDelete)

// ErrImageChanged means that the objects of an image kept changing during its
// deletion. Nothing was deleted, and a retry can succeed.
var ErrImageChanged = errors.New("image changed during its deletion")

type ImageService struct{ db *gorm.DB }

type ImageListQuery struct {
	MediaType    string
	Page         int
	PageSize     int
	Sort         string
	Order        string
	Search       string
	BucketID     *int
	TagIDs       []int
	Untagged     bool
	UploaderRole *int
	User         models.User
}

type ImageRecord struct {
	Image        models.Image
	Tags         []models.Tags
	UploaderRole int
}

func NewImageService(db *gorm.DB) *ImageService { return &ImageService{db: db} }

func (s *ImageService) WithContext(ctx context.Context) *ImageService {
	if s == nil {
		return nil
	}
	cp := *s
	cp.db = s.db.WithContext(ctx)
	return &cp
}

func (s *ImageService) List(input ImageListQuery) ([]ImageRecord, int64, error) {
	sortFields := map[string]string{"created_at": "images.created_at", "file_size": "images.file_size", "filename": "images.file_name", "id": "images.id"}
	if input.Sort == "" {
		input.Sort = "created_at"
	}
	input.Order = strings.ToUpper(input.Order)
	if input.Order == "" {
		input.Order = "DESC"
	}
	if sortFields[input.Sort] == "" || (input.Order != "ASC" && input.Order != "DESC") || input.Page < 1 || input.PageSize < 1 {
		return nil, 0, ErrImageListQuery
	}
	query := s.db.Model(&models.Image{})
	if input.MediaType == "video" {
		query = query.Where(models.VideoSQL)
	} else if input.MediaType == "image" {
		query = query.Where("NOT (" + models.VideoSQL + ")")
	}
	if input.User.Role != models.RoleAdmin {
		query = query.Where("images.user_id = ?", input.User.ID)
	}
	if input.BucketID != nil {
		query = query.Where("images.bucket_id = ?", *input.BucketID)
	}
	if strings.TrimSpace(input.Search) != "" {
		pattern := "%" + models.SearchKey(strings.TrimSpace(input.Search)) + "%"
		expressions := make([]string, 0, 4)
		for _, column := range []string{"images.file_name_search", "images.original_filename_search", "images.url_search", "images.content_hash_search"} {
			expressions = append(expressions, database.SearchLike(s.db, column))
		}
		query = query.Where("("+strings.Join(expressions, " OR ")+")", pattern, pattern, pattern, pattern)
	}
	if input.UploaderRole != nil {
		query = query.Where("EXISTS (SELECT 1 FROM users uploader WHERE uploader.id = images.user_id AND uploader.role = ?)", *input.UploaderRole)
	}
	if input.Untagged {
		query = query.Where("NOT EXISTS (SELECT 1 FROM image_to_tags WHERE image_to_tags.image_id = images.id)")
	}
	if len(input.TagIDs) > 0 {
		query = query.Where("EXISTS (SELECT 1 FROM image_to_tags WHERE image_to_tags.image_id = images.id AND image_to_tags.tag_id IN ?)", input.TagIDs)
	}

	var total int64
	if err := query.Session(&gorm.Session{}).Count(&total).Error; err != nil {
		return nil, 0, err
	}
	field := sortFields[input.Sort]
	if input.Sort == "filename" {
		field = database.BinaryOrder(s.db, field)
	}
	if input.Sort == "created_at" {
		field = database.TimeOrder(s.db, field)
	}
	orderClause := field + " " + input.Order
	if input.Sort == "created_at" {
		orderClause = "CASE WHEN images.created_at IS NULL THEN 0 ELSE 1 END " + input.Order + ", " + orderClause
	}
	if input.Sort != "id" {
		orderClause += ", images.id " + input.Order
	}
	ids := make([]int, 0)
	if err := query.Session(&gorm.Session{}).Select("images.id").Order(orderClause).Offset((input.Page - 1) * input.PageSize).Limit(input.PageSize).Find(&ids).Error; err != nil {
		return nil, 0, err
	}
	if len(ids) == 0 {
		return []ImageRecord{}, total, nil
	}
	var fetched []models.Image
	if err := s.db.Where("id IN ?", ids).Find(&fetched).Error; err != nil {
		return nil, 0, err
	}
	byID := make(map[int]models.Image, len(fetched))
	for _, image := range fetched {
		byID[image.Id] = image
	}
	images := make([]models.Image, 0, len(ids))
	for _, id := range ids {
		if image, ok := byID[id]; ok {
			images = append(images, image)
		}
	}
	records, err := s.attachMetadata(images)
	if err != nil {
		return nil, 0, err
	}
	return records, total, nil
}

// Storages lists the buckets that the images visible to user are stored in. Unlike
// the upload options, it includes disabled and full buckets and those that user
// may not upload to.
func (s *ImageService) Storages(user models.User) ([]models.Buckets, error) {
	referenced := s.db.Model(&models.Image{}).Distinct("bucket_id")
	if user.Role != models.RoleAdmin {
		referenced = referenced.Where("user_id = ?", user.ID)
	}
	items := make([]models.Buckets, 0)
	err := s.db.Select("id", "name", "type", "disabled").Where("id IN (?)", referenced).Order("id ASC").Find(&items).Error
	return items, err
}

func (s *ImageService) Get(id int) (ImageRecord, error) {
	var image models.Image
	if err := s.db.First(&image, id).Error; err != nil {
		return ImageRecord{}, err
	}
	items, err := s.attachMetadata([]models.Image{image})
	if err != nil {
		return ImageRecord{}, err
	}
	return items[0], nil
}

// GetRecords returns the records that exist, keyed by image ID.
func (s *ImageService) GetRecords(ids []int) (map[int]ImageRecord, error) {
	var images []models.Image
	if err := s.db.Where("id IN ?", UniquePositive(ids)).Find(&images).Error; err != nil {
		return nil, err
	}
	records, err := s.attachMetadata(images)
	if err != nil {
		return nil, err
	}
	result := make(map[int]ImageRecord, len(records))
	for _, record := range records {
		result[record.Image.Id] = record
	}
	return result, nil
}

func (s *ImageService) GetMany(ids []int) ([]models.Image, error) {
	items := make([]models.Image, 0)
	err := s.db.Where("id IN ?", UniquePositive(ids)).Find(&items).Error
	if err == nil && len(items) != len(UniquePositive(ids)) {
		err = gorm.ErrRecordNotFound
	}
	return items, err
}

func (s *ImageService) attachMetadata(images []models.Image) ([]ImageRecord, error) {
	if len(images) == 0 {
		return []ImageRecord{}, nil
	}
	ids := make([]int, 0, len(images))
	userIDs := make([]int, 0, len(images))
	bucketIDs := make([]int, 0, len(images))
	for _, image := range images {
		ids = append(ids, image.Id)
		userIDs = append(userIDs, image.UserId)
		bucketIDs = append(bucketIDs, image.BucketId)
	}
	var links []models.ImageToTags
	if err := s.db.Where("image_id IN ?", ids).Find(&links).Error; err != nil {
		return nil, err
	}
	tagIDs := make([]int, 0, len(links))
	for _, link := range links {
		tagIDs = append(tagIDs, link.TagId)
	}
	var tags []models.Tags
	if len(tagIDs) > 0 {
		if err := s.db.Where("id IN ?", UniquePositive(tagIDs)).Find(&tags).Error; err != nil {
			return nil, err
		}
	}
	tagByID := make(map[int]models.Tags, len(tags))
	for _, tag := range tags {
		tagByID[tag.Id] = tag
	}
	tagsByImage := make(map[int][]models.Tags, len(images))
	for _, link := range links {
		if tag, ok := tagByID[link.TagId]; ok {
			tagsByImage[link.ImageId] = append(tagsByImage[link.ImageId], tag)
		}
	}
	var users []models.User
	if err := s.db.Select("id", "role").Where("id IN ?", UniquePositive(userIDs)).Find(&users).Error; err != nil {
		return nil, err
	}
	roleByUser := make(map[int]int, len(users))
	for _, user := range users {
		roleByUser[user.ID] = user.Role
	}
	var setting models.Settings
	if err := s.db.First(&setting).Error; err != nil {
		return nil, err
	}
	var buckets []models.Buckets
	if err := s.db.Select("id", "type", "config").Where("id IN ?", UniquePositive(bucketIDs)).Find(&buckets).Error; err != nil {
		return nil, err
	}
	domainByBucket := make(map[int]string, len(buckets))
	for _, bucket := range buckets {
		domainByBucket[bucket.Id] = publicurl.BucketDomain(bucket)
	}
	result := make([]ImageRecord, 0, len(images))
	for _, image := range images {
		domain := domainByBucket[image.BucketId]
		image.Url = publicurl.BuildCDNForStorage(setting, image.Storage, publicurl.BuildForStorage(image.Storage, domain, image.Url))
		image.Thumbnail = publicurl.BuildCDNForStorage(setting, image.Storage, publicurl.BuildForStorage(image.Storage, domain, image.Thumbnail))
		image.Poster = publicurl.BuildCDNForStorage(setting, image.Storage, publicurl.BuildForStorage(image.Storage, domain, image.Poster))
		itemTags := tagsByImage[image.Id]
		if itemTags == nil {
			itemTags = []models.Tags{}
		}
		result = append(result, ImageRecord{Image: image, Tags: itemTags, UploaderRole: roleByUser[image.UserId]})
	}
	return result, nil
}

func CanAccessImage(user models.User, image models.Image, permission string) bool {
	if image.UserId == models.SuperAdminID && user.ID != models.SuperAdminID {
		return false
	}
	if user.ID == models.SuperAdminID || image.UserId == user.ID {
		return true
	}
	return user.Role == models.RoleAdmin && (permission == "" || models.Can(user, permission))
}

func (s *ImageService) Delete(ctx context.Context, id int) error {
	s = s.WithContext(ctx)
	storageTopology.RLock()
	defer storageTopology.RUnlock()
	// An upload can store the image anew while its deletion waits for the locks.
	for range 3 {
		if err := s.deleteUnchanged(ctx, id); !errors.Is(err, ErrImageChanged) {
			return err
		}
	}
	return ErrImageChanged
}

// deleteUnchanged returns ErrImageChanged when the image has other objects once the
// locks for those that it had before are held.
func (s *ImageService) deleteUnchanged(ctx context.Context, id int) error {
	var before models.Image
	if err := s.db.First(&before, id).Error; err != nil {
		return err
	}
	var bucket models.Buckets
	if err := s.db.First(&bucket, before.BucketId).Error; err != nil {
		return err
	}
	unlockBucket := lockBucket(bucket.Id, false)
	defer unlockBucket()
	keys, err := imageObjectKeys(before, bucket)
	if err != nil {
		logUnresolvableImages(bucket.Id, id)
		return ErrObjectUnresolvable
	}
	unlock := lockObjects(keys)
	defer unlock()
	var image models.Image
	if err := s.db.First(&image, id).Error; err != nil {
		return err
	}
	if current, err := imageObjectKeys(image, bucket); err != nil || !slices.Equal(current, keys) {
		return ErrImageChanged
	}
	references, err := findObjectReferences(s.db, bucket, []models.Image{image})
	if err != nil {
		return err
	}
	if blocker, blocked := references.blocker(keys); blocked {
		logUnclearReference(image.Id, blocker)
		return ErrObjectUnresolvable
	}
	target, err := deletionTarget(image, bucket, func(key string) bool { return references.used[key] })
	if err != nil {
		return err
	}
	if err := deleteStoredImage(ctx, target, bucket); err != nil {
		return fmt.Errorf("%w: %w", ErrStorageDelete, err)
	}
	return commitDeletedImages(s.db, image.BucketId, []models.Image{image})
}
