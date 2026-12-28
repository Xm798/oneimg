package models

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

// 定义每个bucket的存储类型

// FTP 存储
type FTPBucket struct {
	FTPHost string `json:"ftp_host"`
	FTPUser string `json:"ftp_user"`
	FTPPass string `json:"ftp_pass"`
	FTPPort int    `json:"ftp_port"`
}

// WebDav 存储
type WebDavBucket struct {
	WebdavURL  string `json:"webdav_url"`
	WebdavUser string `json:"webdav_user"`
	WebdavPass string `json:"webdav_pass"`
}
