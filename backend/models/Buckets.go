package models

import "gorm.io/gorm"

// RemovedStorageTelegram is a storage type that is no longer supported. Upgraded
// databases can still hold such buckets.
const RemovedStorageTelegram = "telegram"

// SupportedBuckets excludes buckets of removed storage types.
func SupportedBuckets(db *gorm.DB) *gorm.DB {
	return db.Where("type <> ?", RemovedStorageTelegram)
}

type Buckets struct {
	Id            int            `json:"id" gorm:"type:integer;primaryKey;autoIncrement"`
	Name          string         `json:"name" gorm:"not null;unique"`
	Type          string         `json:"type" gorm:"not null"`
	Capacity      uint64         `json:"capacity" gorm:"not null"` // Bytes; 0 means unlimited
	Config        map[string]any `json:"config" gorm:"type:text;not null;serializer:json"`
	Usage         uint64         `json:"usage" gorm:"not null"`                  // Quota counter in bytes, not the space used on the file system
	Disabled      bool           `json:"disabled" gorm:"not null;default:false"` // Refuses new uploads; existing media stays readable
	ConfigVersion int64          `json:"-" gorm:"not null;default:1"`            // Bumped when the physical location changes, so in-flight uploads to the old one are rejected
}
