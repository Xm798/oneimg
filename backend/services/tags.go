package services

import (
	"context"
	"errors"

	"oneimg/backend/models"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

var (
	ErrTagNameInvalid = errors.New("tag name must contain between 1 and 10 characters")
	ErrTagConflict    = errors.New("tag name already exists")
)

type TagService struct{ db *gorm.DB }

func NewTagService(db *gorm.DB) *TagService { return &TagService{db: db} }

func (s *TagService) WithContext(ctx context.Context) *TagService {
	if s == nil {
		return nil
	}
	cp := *s
	cp.db = s.db.WithContext(ctx)
	return &cp
}

func validateTagName(name string) (string, error) {
	name, ok := trimmedName(name, 1, 10)
	if !ok {
		return "", ErrTagNameInvalid
	}
	return name, nil
}

func (s *TagService) List() ([]models.Tags, error) {
	items := make([]models.Tags, 0)
	err := s.db.Order("id ASC").Find(&items).Error
	return items, err
}

type TagUsage struct {
	Tag   models.Tags
	Count int64
}

// ListWithUsage returns every tag, but counts only files that user can see: all
// files for an admin, their own for anyone else.
func (s *TagService) ListWithUsage(user models.User) ([]TagUsage, error) {
	tags, err := s.List()
	if err != nil {
		return nil, err
	}
	query := s.db.Table("image_to_tags").
		Select("image_to_tags.tag_id AS tag_id, COUNT(*) AS count").
		Joins("JOIN images ON images.id = image_to_tags.image_id").
		Group("image_to_tags.tag_id")
	if user.Role != models.RoleAdmin {
		query = query.Where("images.user_id = ?", user.ID)
	}
	var rows []struct {
		TagID int
		Count int64
	}
	if err := query.Scan(&rows).Error; err != nil {
		return nil, err
	}
	counts := make(map[int]int64, len(rows))
	for _, row := range rows {
		counts[row.TagID] = row.Count
	}
	result := make([]TagUsage, 0, len(tags))
	for _, tag := range tags {
		result = append(result, TagUsage{Tag: tag, Count: counts[tag.Id]})
	}
	return result, nil
}

func (s *TagService) Create(name string) (models.Tags, error) {
	name, err := validateTagName(name)
	if err != nil {
		return models.Tags{}, err
	}
	item := models.Tags{Name: name}
	if err := s.db.Create(&item).Error; err != nil {
		if errors.Is(err, gorm.ErrDuplicatedKey) {
			return models.Tags{}, ErrTagConflict
		}
		return models.Tags{}, err
	}
	return item, nil
}

func (s *TagService) Update(id int, name string) (models.Tags, error) {
	name, err := validateTagName(name)
	if err != nil {
		return models.Tags{}, err
	}
	var item models.Tags
	if err := s.db.First(&item, id).Error; err != nil {
		return models.Tags{}, err
	}
	if err := s.db.Model(&item).Update("name", name).Error; err != nil {
		if errors.Is(err, gorm.ErrDuplicatedKey) {
			return models.Tags{}, ErrTagConflict
		}
		return models.Tags{}, err
	}
	item.Name = name
	return item, nil
}

func (s *TagService) Delete(id int) error {
	return s.db.Transaction(func(tx *gorm.DB) error {
		// The tag can be linked to images in any bucket.
		if err := lockBucketRows(tx); err != nil {
			return err
		}
		var item models.Tags
		if err := tx.First(&item, id).Error; err != nil {
			return err
		}
		if err := tx.Where("tag_id = ?", id).Delete(&models.ImageToTags{}).Error; err != nil {
			return err
		}
		return tx.Delete(&item).Error
	})
}

func (s *TagService) UpdateImageTags(imageIDs, addTagIDs, removeTagIDs []int) error {
	return s.db.Transaction(func(tx *gorm.DB) error {
		var bucketIDs []int
		if err := tx.Model(&models.Image{}).Where("id IN ?", imageIDs).Distinct().Pluck("bucket_id", &bucketIDs).Error; err != nil {
			return err
		}
		if err := lockBucketRows(tx.Where("id IN ?", bucketIDs)); err != nil {
			return err
		}
		// Images and tags that exist now stay until the transaction ends.
		var imageCount int64
		if err := tx.Model(&models.Image{}).Where("id IN ?", imageIDs).Count(&imageCount).Error; err != nil {
			return err
		}
		if imageCount != int64(len(imageIDs)) {
			return gorm.ErrRecordNotFound
		}
		allTags := append(append([]int{}, addTagIDs...), removeTagIDs...)
		if len(allTags) > 0 {
			var tagCount int64
			if err := tx.Model(&models.Tags{}).Where("id IN ?", allTags).Count(&tagCount).Error; err != nil {
				return err
			}
			unique := UniquePositive(allTags)
			if tagCount != int64(len(unique)) {
				return gorm.ErrRecordNotFound
			}
		}
		if len(removeTagIDs) > 0 {
			if err := tx.Where("image_id IN ? AND tag_id IN ?", imageIDs, removeTagIDs).Delete(&models.ImageToTags{}).Error; err != nil {
				return err
			}
		}
		links := make([]models.ImageToTags, 0, len(imageIDs)*len(addTagIDs))
		for _, imageID := range imageIDs {
			for _, tagID := range addTagIDs {
				links = append(links, models.ImageToTags{ImageId: imageID, TagId: tagID})
			}
		}
		if len(links) > 0 {
			return tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&links).Error
		}
		return nil
	})
}

// UniquePositive keeps the first occurrence of each positive value and never returns nil.
func UniquePositive(values []int) []int {
	seen := make(map[int]struct{}, len(values))
	result := make([]int, 0, len(values))
	for _, value := range values {
		if value <= 0 {
			continue
		}
		if _, ok := seen[value]; ok {
			continue
		}
		seen[value] = struct{}{}
		result = append(result, value)
	}
	return result
}
