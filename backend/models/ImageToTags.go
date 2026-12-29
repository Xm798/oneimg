package models

type ImageToTags struct {
	ImageId int `json:"image_id" gorm:"primaryKey"`
	// The primary key starts with image_id, so lookups by tag need their own index.
	TagId int `json:"tag_id" gorm:"primaryKey;index"`
}
