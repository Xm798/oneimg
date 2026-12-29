package v1

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"

	"oneimg/backend/models"
	"oneimg/backend/services"

	"github.com/gin-gonic/gin"
)

type settingGroup struct {
	name       string
	permission string
	keys       []string
}

// settingGroups decides which permission each setting needs, for reads and writes.
var settingGroups = []settingGroup{
	{"upload", "setting:upload", []string{"default_storage", "default_path", "file_name", "max_file_size", "video_upload_enabled", "max_video_file_size", "allowed_types", "save_original_name", "cdn_domain"}},
	{"image", "setting:image", []string{"original_image", "save_webp", "webp_on_request", "thumbnail", "animated_poster", "strip_metadata", "main_image_quality", "skip_compress_formats"}},
	{"security", "setting:security", []string{"registration_enabled", "referer_white_enable", "referer_white_list"}},
	{"seo", "setting:seo", []string{"seo_title", "seo_description", "seo_keywords", "seo_icp", "public_security", "seo_icon"}},
}

type settingsPatchRequest struct {
	services.SettingsPatch
	// Now part of the S3/R2/B2 storage config; decoded only to answer with a specific error.
	PublicImageDomain *string `json:"public_image_domain"`
}

func (s *Server) getSettings(c *gin.Context) {
	user, _ := currentUser(c)
	groups, ok := requestedSettingGroups(c, *user)
	if !ok {
		return
	}
	item, err := s.svc(c).Settings.Get()
	if err != nil {
		writeInternalProblem(c, "settings_read_failed", "读取设置失败", err)
		return
	}
	writeData(c, http.StatusOK, settingsForGroups(item, groups), nil)
}

func (s *Server) patchSettings(c *gin.Context) {
	var input settingsPatchRequest
	if !bindJSON(c, &input) {
		return
	}
	if input.PublicImageDomain != nil {
		message := "图片直链域名已改为在各 S3/R2/B2 存储中设置，请使用存储接口的 config.public_domain"
		writeProblem(c, http.StatusUnprocessableEntity, "validation_error", message,
			FieldProblem{Field: "public_image_domain", Code: "moved", Message: message})
		return
	}
	user, _ := currentUser(c)
	groups, err := patchedSettingGroups(input.SettingsPatch)
	if err != nil {
		writeInternalProblem(c, "settings_update_failed", "更新设置失败", err)
		return
	}
	if len(groups) == 0 {
		writeProblem(c, http.StatusUnprocessableEntity, "validation_error", "至少需要更新一个设置字段")
		return
	}
	for _, group := range groups {
		if !models.Can(*user, group.permission) {
			writeProblem(c, http.StatusForbidden, "permission_denied", "缺少设置分组权限: "+group.name)
			return
		}
	}
	item, err := s.svc(c).Settings.Update(input.SettingsPatch)
	if errors.Is(err, services.ErrStorageDisabled) {
		message := "已停用的存储不能设为系统默认存储"
		writeProblem(c, http.StatusUnprocessableEntity, "storage_disabled", message,
			FieldProblem{Field: "default_storage", Code: "storage_disabled", Message: message})
		return
	}
	var fieldErr *services.SettingsFieldError
	if errors.As(err, &fieldErr) {
		writeProblem(c, http.StatusUnprocessableEntity, "validation_error", fieldErr.Message+"，事务已回滚",
			FieldProblem{Field: fieldErr.Field, Code: "invalid", Message: fieldErr.Message})
		return
	}
	if errors.Is(err, services.ErrSettingsValidation) {
		writeProblem(c, http.StatusUnprocessableEntity, "validation_error", "设置值无效，事务已回滚")
		return
	}
	if err != nil {
		writeInternalProblem(c, "settings_update_failed", "更新设置失败，事务已回滚", err)
		return
	}
	writeData(c, http.StatusOK, settingsForGroups(item, groups), nil)
}

func requestedSettingGroups(c *gin.Context, user models.User) ([]settingGroup, bool) {
	requested := settingGroups
	if raw := strings.TrimSpace(c.Query("groups")); raw != "" {
		requested = nil
		for _, name := range strings.Split(raw, ",") {
			name = strings.TrimSpace(name)
			i := slices.IndexFunc(settingGroups, func(group settingGroup) bool { return group.name == name })
			if i < 0 {
				writeProblem(c, http.StatusUnprocessableEntity, "invalid_query_parameter", "未知设置分组: "+name)
				return nil, false
			}
			requested = append(requested, settingGroups[i])
		}
	}
	result := make([]settingGroup, 0, len(requested))
	seen := map[string]bool{}
	for _, group := range requested {
		if models.Can(user, group.permission) && !seen[group.name] {
			seen[group.name] = true
			result = append(result, group)
		}
	}
	if len(result) == 0 {
		writeProblem(c, http.StatusForbidden, "permission_denied", "无权读取所请求的设置分组")
		return nil, false
	}
	return result, true
}

// patchedSettingGroups returns the groups whose permission the patch needs.
func patchedSettingGroups(patch services.SettingsPatch) ([]settingGroup, error) {
	encoded, err := json.Marshal(patch)
	if err != nil {
		return nil, err
	}
	var fields map[string]any
	if err := json.Unmarshal(encoded, &fields); err != nil {
		return nil, err
	}
	var result []settingGroup
	for _, group := range settingGroups {
		matched := false
		for _, key := range group.keys {
			if _, ok := fields[key]; ok {
				matched = true
				delete(fields, key)
			}
		}
		if matched {
			result = append(result, group)
		}
	}
	if len(fields) > 0 {
		return nil, fmt.Errorf("settings without a permission group: %v", slices.Collect(maps.Keys(fields)))
	}
	return result, nil
}

func settingsForGroups(item models.Settings, groups []settingGroup) map[string]any {
	all := settingsMap(item)
	names := make([]string, 0, len(groups))
	result := map[string]any{}
	for _, group := range groups {
		names = append(names, group.name)
		for _, key := range group.keys {
			result[key] = all[key]
		}
	}
	result["groups"] = names
	return result
}

func settingsMap(item models.Settings) map[string]any {
	return map[string]any{
		"video_upload_enabled": item.VideoUploadEnabled, "max_video_file_size": item.MaxVideoFileSize,
		"original_image": item.OriginalImage, "save_webp": item.SaveWebp, "webp_on_request": item.WebpOnRequest, "thumbnail": item.Thumbnail, "animated_poster": item.AnimatedPoster,
		"strip_metadata":       item.StripMetadata,
		"registration_enabled": item.StartRegister, "save_original_name": item.SaveOriginalName,
		"default_storage": item.DefaultStorage, "max_file_size": item.MaxFileSize, "allowed_types": item.AllowedTypes,
		"main_image_quality": item.MainImageQuality, "skip_compress_formats": item.SkipCompressFormat,
		"default_path": item.DefaultPath, "file_name": item.FileName, "cdn_domain": item.CDNDomain,
		"referer_white_enable": item.RefererWhiteEnable, "referer_white_list": item.RefererWhiteList,
		"seo_title": item.SEOTitle, "seo_description": item.SEODescription, "seo_keywords": item.SEOKeywords,
		"seo_icp": item.SEOICP, "public_security": item.PublicSecurity, "seo_icon": item.SEOicon,
	}
}
