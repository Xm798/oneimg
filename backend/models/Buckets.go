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
	Name          string         `json:"name" gorm:"not null;unique"`                      // 存储名称，唯一
	Type          string         `json:"type" gorm:"not null"`                             // 存储类型
	Capacity      uint64         `json:"capacity" gorm:"not null"`                         // 容量
	Config        map[string]any `json:"config" gorm:"type:text;not null;serializer:json"` // 配置
	Usage         uint64         `json:"usage" gorm:"not null"`                            // 配额控制计数器，不等同于文件系统使用量
	Disabled      bool           `json:"disabled" gorm:"not null;default:false"`           // 停用后不接受新上传，已有媒体照常读取
	ConfigVersion int64          `json:"-" gorm:"not null;default:1"`                      // Bumped when the physical location changes, so in-flight uploads to the old one are rejected
}
