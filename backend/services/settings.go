package services

import (
	"context"
	"errors"
	"net/url"
	"strings"

	"oneimg/backend/models"
	"oneimg/backend/utils/images"
	"oneimg/backend/utils/publicurl"

	"gorm.io/gorm"
)

var ErrSettingsValidation = errors.New("invalid settings value")

// SettingsFieldError 描述单个设置字段校验失败的原因，可用 errors.Is 匹配 ErrSettingsValidation。
type SettingsFieldError struct {
	Field   string
	Message string
}

func (e *SettingsFieldError) Error() string { return e.Field + ": " + e.Message }
func (e *SettingsFieldError) Unwrap() error { return ErrSettingsValidation }

func fieldError(field, message string) error {
	return &SettingsFieldError{Field: field, Message: message}
}

type SettingsService struct{ db *gorm.DB }

// SettingsPatch lists the fields to change by their API names; nil leaves a field alone.
type SettingsPatch struct {
	OriginalImage       *bool   `json:"original_image,omitempty"`
	SaveWebP            *bool   `json:"save_webp,omitempty"`
	Thumbnail           *bool   `json:"thumbnail,omitempty"`
	AnimatedPoster      *bool   `json:"animated_poster,omitempty"`
	StripMetadata       *bool   `json:"strip_metadata,omitempty"`
	RegistrationEnabled *bool   `json:"registration_enabled,omitempty"`
	SaveOriginalName    *bool   `json:"save_original_name,omitempty"`
	DefaultStorage      *int    `json:"default_storage,omitempty"`
	MaxFileSize         *int    `json:"max_file_size,omitempty"`
	VideoUploadEnabled  *bool   `json:"video_upload_enabled,omitempty"`
	MaxVideoFileSize    *int    `json:"max_video_file_size,omitempty"`
	AllowedTypes        *string `json:"allowed_types,omitempty"`
	MainImageQuality    *int    `json:"main_image_quality,omitempty"`
	SkipCompressFormats *string `json:"skip_compress_formats,omitempty"`
	DefaultPath         *string `json:"default_path,omitempty"`
	FileName            *string `json:"file_name,omitempty"`
	CDNDomain           *string `json:"cdn_domain,omitempty"`
	RefererWhiteEnable  *bool   `json:"referer_white_enable,omitempty"`
	RefererWhiteList    *string `json:"referer_white_list,omitempty"`
	SEOTitle            *string `json:"seo_title,omitempty"`
	SEODescription      *string `json:"seo_description,omitempty"`
	SEOKeywords         *string `json:"seo_keywords,omitempty"`
	SEOICP              *string `json:"seo_icp,omitempty"`
	PublicSecurity      *string `json:"public_security,omitempty"`
	SEOIcon             *string `json:"seo_icon,omitempty"`
}

func NewSettingsService(db *gorm.DB) *SettingsService { return &SettingsService{db: db} }

func (s *SettingsService) WithContext(ctx context.Context) *SettingsService {
	if s == nil {
		return nil
	}
	cp := *s
	cp.db = s.db.WithContext(ctx)
	return &cp
}

func (s *SettingsService) Get() (models.Settings, error) {
	var item models.Settings
	err := s.db.First(&item).Error
	return item, err
}

func (s *SettingsService) Update(input SettingsPatch) (models.Settings, error) {
	var result models.Settings
	err := s.db.Transaction(func(tx *gorm.DB) error {
		if err := tx.First(&result).Error; err != nil {
			return err
		}
		updates := map[string]any{}
		put := func(key string, value any) { updates[key] = value }
		if input.OriginalImage != nil {
			put("original_image", *input.OriginalImage)
		}
		if input.SaveWebP != nil {
			put("save_webp", *input.SaveWebP)
		}
		if input.Thumbnail != nil {
			put("thumbnail", *input.Thumbnail)
		}
		if input.AnimatedPoster != nil {
			put("animated_poster", *input.AnimatedPoster)
		}
		if input.StripMetadata != nil {
			put("strip_metadata", *input.StripMetadata)
		}
		if input.RegistrationEnabled != nil {
			put("start_register", *input.RegistrationEnabled)
		}
		if input.SaveOriginalName != nil {
			put("save_original_name", *input.SaveOriginalName)
		}
		if input.DefaultStorage != nil {
			if *input.DefaultStorage <= 0 {
				return fieldError("default_storage", "请选择一个存储")
			}
			var target models.Buckets
			if err := tx.Select("id", "disabled").First(&target, *input.DefaultStorage).Error; err != nil {
				if errors.Is(err, gorm.ErrRecordNotFound) {
					return fieldError("default_storage", "存储不存在")
				}
				return err
			}
			if target.Disabled {
				return ErrStorageDisabled
			}
			put("default_storage", *input.DefaultStorage)
		}
		if input.MaxFileSize != nil {
			if *input.MaxFileSize < 1024 || *input.MaxFileSize > 1024*1024*1024 {
				return fieldError("max_file_size", "图片大小上限需要在 1 KiB 到 1 GiB 之间")
			}
			put("max_file_size", *input.MaxFileSize)
		}
		if input.VideoUploadEnabled != nil {
			put("video_upload_enabled", *input.VideoUploadEnabled)
		}
		if input.MaxVideoFileSize != nil {
			if *input.MaxVideoFileSize < 1<<20 || *input.MaxVideoFileSize > 1<<30 {
				return fieldError("max_video_file_size", "视频大小上限需要在 1 MiB 到 1 GiB 之间")
			}
			put("max_video_file_size", *input.MaxVideoFileSize)
		}
		if input.AllowedTypes != nil {
			value := strings.TrimSpace(*input.AllowedTypes)
			if value == "" {
				return fieldError("allowed_types", "至少保留一种图片类型")
			}
			for _, mime := range strings.Split(value, ",") {
				mime = strings.ToLower(strings.TrimSpace(mime))
				if mime != "image/jpeg" && mime != "image/png" && mime != "image/gif" && mime != "image/webp" {
					return fieldError("allowed_types", "只支持 image/jpeg、image/png、image/gif、image/webp")
				}
			}
			put("allowed_types", strings.ToLower(strings.ReplaceAll(value, " ", "")))
		}
		if input.MainImageQuality != nil {
			if *input.MainImageQuality < 0 || *input.MainImageQuality > 100 {
				return fieldError("main_image_quality", "压缩质量需要在 0 到 100 之间")
			}
			put("main_image_quality", *input.MainImageQuality)
		}
		if input.SkipCompressFormats != nil {
			value := strings.TrimSpace(*input.SkipCompressFormats)
			if value == "" {
				return fieldError("skip_compress_formats", "跳过压缩的格式不能为空")
			}
			put("skip_compress_formats", value)
		}
		// 只校验发生变化的模板：升级前保存的旧值即使不合规，也不阻止保存其他设置。
		if input.DefaultPath != nil {
			value := strings.TrimSpace(*input.DefaultPath)
			if value != result.DefaultPath {
				if err := images.ValidatePathTemplate(value); err != nil {
					return fieldError("default_path", err.Error())
				}
			}
			put("default_path", value)
		}
		if input.FileName != nil {
			value := strings.TrimSpace(*input.FileName)
			if value != result.FileName {
				if err := images.ValidateNameTemplate(value); err != nil {
					return fieldError("file_name", err.Error())
				}
			}
			put("file_name", value)
		}
		if input.CDNDomain != nil {
			value, err := publicurl.NormalizeDomain(*input.CDNDomain)
			if err != nil {
				return fieldError("cdn_domain", err.Error())
			}
			put("cdn_domain", value)
		}
		if input.RefererWhiteEnable != nil {
			put("referer_white_enable", *input.RefererWhiteEnable)
		}
		if input.RefererWhiteList != nil {
			put("referer_white_list", strings.TrimSpace(*input.RefererWhiteList))
		}
		if input.SEOTitle != nil {
			put("seo_title", strings.TrimSpace(*input.SEOTitle))
		}
		if input.SEODescription != nil {
			put("seo_description", strings.TrimSpace(*input.SEODescription))
		}
		if input.SEOKeywords != nil {
			put("seo_keywords", strings.TrimSpace(*input.SEOKeywords))
		}
		if input.SEOICP != nil {
			put("seo_icp", strings.TrimSpace(*input.SEOICP))
		}
		if input.PublicSecurity != nil {
			put("public_security", strings.TrimSpace(*input.PublicSecurity))
		}
		if input.SEOIcon != nil {
			value, err := validateSEOIconURL(*input.SEOIcon)
			if err != nil {
				return err
			}
			put("seo_icon", value)
		}
		if len(updates) == 0 {
			return ErrSettingsValidation
		}
		if err := tx.Model(&result).Updates(updates).Error; err != nil {
			return err
		}
		return tx.First(&result, result.ID).Error
	})
	return result, err
}

func validateSEOIconURL(raw string) (string, error) {
	value := strings.TrimSpace(raw)
	if value == "" {
		return "", nil
	}
	for _, r := range value {
		if r <= 0x1f || r == 0x7f || r == '\\' {
			return "", fieldError("seo_icon", "站点图标地址包含非法字符")
		}
	}
	if strings.HasPrefix(value, "/") {
		if strings.HasPrefix(value, "//") {
			return "", fieldError("seo_icon", "站点图标地址仅支持站内相对路径或 http/https 链接")
		}
		if _, err := url.Parse(value); err != nil {
			return "", fieldError("seo_icon", "站点图标地址格式无效")
		}
		return value, nil
	}
	parsed, err := url.Parse(value)
	if err != nil {
		return "", fieldError("seo_icon", "站点图标地址格式无效")
	}
	scheme := strings.ToLower(parsed.Scheme)
	if scheme != "http" && scheme != "https" {
		return "", fieldError("seo_icon", "站点图标地址仅支持站内相对路径或 http/https 链接")
	}
	if parsed.Hostname() == "" || parsed.User != nil {
		return "", fieldError("seo_icon", "站点图标地址格式无效")
	}
	return value, nil
}
