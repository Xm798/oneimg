package models

// Settings is stored as a single row.
type Settings struct {
	ID               int    `gorm:"type:integer;primarykey;column:id;autoIncrement" json:"id"`
	OriginalImage    bool   `gorm:"column:original_image;default:false" json:"original_image"` // Takes precedence over SaveWebp
	SaveWebp         bool   `gorm:"column:save_webp;default:false" json:"save_webp"`
	WebpOnRequest    bool   `gorm:"column:webp_on_request;default:false" json:"webp_on_request"` // Serve main images as WebP for ?format=webp
	Thumbnail        bool   `gorm:"column:thumbnail;default:true" json:"thumbnail"`
	AnimatedPoster   bool   `gorm:"column:animated_poster;default:true" json:"animated_poster"` // Store a still first frame next to animated images
	StripMetadata    bool   `gorm:"column:strip_metadata;default:true" json:"strip_metadata"`   // Applies to images kept in their original format
	StartRegister    bool   `gorm:"column:start_register;default:false" json:"start_register"`
	StartAPI         bool   `gorm:"column:start_api;default:false" json:"-"`   // Legacy; kept so that InvalidateLegacyAPIAccess can clear it
	APIToken         string `gorm:"column:api_token;default:''" json:"-"`      // Legacy; kept so that InvalidateLegacyAPIAccess can clear it
	APITokenHash     string `gorm:"column:api_token_hash;default:''" json:"-"` // Legacy; kept so that InvalidateLegacyAPIAccess can clear it
	SaveOriginalName bool   `gorm:"column:save_original_name;default:false" json:"save_original_name"`

	DefaultStorage int `gorm:"column:default_storage;default:1" json:"default_storage"`

	VideoUploadEnabled bool `gorm:"column:video_upload_enabled;default:false" json:"video_upload_enabled"`
	MaxVideoFileSize   int  `gorm:"column:max_video_file_size;default:104857600" json:"max_video_file_size"`

	MaxFileSize        int    `gorm:"column:max_file_size;default:10485760" json:"max_file_size"` // Bytes
	AllowedTypes       string `gorm:"column:allowed_types;default:'image/jpeg,image/png,image/gif,image/webp'" json:"allowed_types"`
	MainImageQuality   int    `gorm:"column:main_image_quality;default:85" json:"main_image_quality"`
	SkipCompressFormat string `gorm:"column:skip_compress_formats;default:'image/gif,image/svg+xml,image/webp'" json:"skip_compress_formats"` // Comma-separated; the main image keeps these formats
	DefaultPath        string `gorm:"column:default_path;default:'/uploads/{year}/{moon}'" json:"default_path"`
	FileName           string `gorm:"column:file_name;default:'{random}'" json:"file_name"`

	PublicImageDomain string `gorm:"column:public_image_domain;default:''" json:"-"` // Replaced by public_domain in the S3/R2 bucket config: cleared by the startup migration, kept for rollbacks
	CDNDomain         string `gorm:"column:cdn_domain;default:''" json:"cdn_domain"` // Local storage only; the root of the domain maps to the uploads directory

	RefererWhiteEnable bool   `gorm:"column:referer_white_enable;default:false" json:"referer_white_enable"`
	RefererWhiteList   string `gorm:"column:referer_white_list;default:''" json:"referer_white_list"` // Comma-separated

	// NewSettings sets the title, description and keywords of new installations. The
	// column defaults stay those of early releases: changing them would make the
	// startup migration rebuild the settings table of existing installations.
	SEOTitle       string `gorm:"column:seo_title;default:'初春图床'" json:"seo_title"`
	SEODescription string `gorm:"column:seo_description;default:'初春图床，一个免费、稳定、高效的图床服务'" json:"seo_description"`
	SEOKeywords    string `gorm:"column:seo_keywords;default:'初春网络,雾创岛,初春图床,图床,免费,稳定,高效'" json:"seo_keywords"`
	SEOICP         string `gorm:"column:seo_icp;default:''" json:"seo_icp"`
	PublicSecurity string `gorm:"column:public_security;default:''" json:"public_security"`
	SEOicon        string `gorm:"column:seo_icon;default:''" json:"seo_icon"`
}

// Applied to new installations only.
const (
	DefaultSEOTitle       = "OneImg"
	DefaultSEODescription = "OneImg：自托管的图片与视频外链服务"
	DefaultSEOKeywords    = "OneImg,图床,图片托管,视频托管"
)

func NewSettings() Settings {
	return Settings{
		SEOTitle:       DefaultSEOTitle,
		SEODescription: DefaultSEODescription,
		SEOKeywords:    DefaultSEOKeywords,
	}
}

func (Settings) TableName() string {
	return "settings"
}
