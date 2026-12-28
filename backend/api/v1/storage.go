package v1

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"oneimg/backend/models"
	"oneimg/backend/services"
	"oneimg/backend/utils/secureconfig"
	"oneimg/backend/utils/storageobject"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

type storageDTO struct {
	ID            int                   `json:"id"`
	Name          string                `json:"name"`
	Type          string                `json:"type"`
	CapacityBytes uint64                `json:"capacity_bytes"`
	UsageBytes    uint64                `json:"usage_bytes"`
	UsageExact    bool                  `json:"usage_exact"`
	Filesystem    *storageFilesystemDTO `json:"filesystem,omitempty"`
	Config        map[string]any        `json:"config,omitempty"`
	Disabled      bool                  `json:"disabled"`
}

type storageFilesystemDTO struct {
	TotalBytes     uint64 `json:"total_bytes"`
	UsedBytes      uint64 `json:"used_bytes"`
	AvailableBytes uint64 `json:"available_bytes"`
}

type storageRequest struct {
	Name          string         `json:"name"`
	Type          string         `json:"type"`
	CapacityBytes uint64         `json:"capacity_bytes"`
	Config        map[string]any `json:"config"`
}

func toStorageDTO(item services.StorageBucketSummary) storageDTO {
	result := storageDTO{
		ID: item.Bucket.Id, Name: item.Bucket.Name, Type: item.Bucket.Type,
		CapacityBytes: item.Bucket.Capacity, UsageBytes: item.UsageBytes,
		UsageExact: item.UsageExact, Config: item.Bucket.Config,
		Disabled: item.Bucket.Disabled,
	}
	if item.Filesystem != nil {
		result.Filesystem = &storageFilesystemDTO{
			TotalBytes: item.Filesystem.TotalBytes, UsedBytes: item.Filesystem.UsedBytes,
			AvailableBytes: item.Filesystem.AvailableBytes,
		}
	}
	return result
}

func toUploadStorageDTO(item models.Buckets) storageDTO {
	return storageDTO{
		ID: item.Id, Name: item.Name, Type: item.Type,
		CapacityBytes: item.Capacity, UsageBytes: item.Usage, UsageExact: false,
	}
}

func (s *Server) listStorage(c *gin.Context) {
	items, err := s.svc(c).Storage.List()
	if err != nil {
		writeInternalProblem(c, "storage_list_failed", "读取存储桶失败", err)
		return
	}
	result := make([]storageDTO, 0, len(items))
	for _, item := range items {
		result = append(result, toStorageDTO(item))
	}
	writeData(c, http.StatusOK, result, nil)
}

func (s *Server) getStorage(c *gin.Context) {
	id, ok := parsePositiveID(c, "id")
	if !ok {
		return
	}
	item, err := s.svc(c).Storage.Get(id)
	if handleStorageError(c, err) {
		return
	}
	writeData(c, http.StatusOK, toStorageDTO(item), nil)
}

func (s *Server) createStorage(c *gin.Context) {
	var input storageRequest
	if !bindJSON(c, &input) {
		return
	}
	item, err := s.svc(c).Storage.Create(services.StorageInput{Name: input.Name, Type: input.Type, CapacityBytes: input.CapacityBytes, Config: input.Config})
	if handleStorageError(c, err) {
		return
	}
	summary, err := s.svc(c).Storage.Get(item.Id)
	if handleStorageError(c, err) {
		return
	}
	c.Header("Location", "/api/v1/storage-buckets/"+itoa(item.Id))
	writeData(c, http.StatusCreated, toStorageDTO(summary), nil)
}

func (s *Server) updateStorage(c *gin.Context) {
	id, ok := parsePositiveID(c, "id")
	if !ok {
		return
	}
	var input storageRequest
	if !bindJSON(c, &input) {
		return
	}
	item, err := s.svc(c).Storage.Update(id, services.StorageInput{Name: input.Name, Type: input.Type, CapacityBytes: input.CapacityBytes, Config: input.Config})
	if handleStorageError(c, err) {
		return
	}
	summary, err := s.svc(c).Storage.Get(item.Id)
	if handleStorageError(c, err) {
		return
	}
	writeData(c, http.StatusOK, toStorageDTO(summary), nil)
}

func (s *Server) deleteStorage(c *gin.Context) {
	id, ok := parsePositiveID(c, "id")
	if !ok {
		return
	}
	// 默认只删除数据库记录并保留远端对象；显式 purge_objects=true 才清除物理文件。
	purgeObjects := false
	switch raw, exists := c.GetQuery("purge_objects"); {
	case !exists, raw == "false":
	case raw == "true":
		purgeObjects = true
	default:
		writeProblem(c, http.StatusUnprocessableEntity, "invalid_query_parameter", "purge_objects 只能是 true 或 false")
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), 5*time.Minute)
	defer cancel()
	err := s.svc(c).Storage.Delete(ctx, id, purgeObjects)
	if errors.Is(err, context.DeadlineExceeded) {
		logStorageFailure(c, "storage_delete_timeout", err)
		writeProblem(c, http.StatusGatewayTimeout, "storage_delete_timeout", "存储清理超时，已完成批次的清理结果已保存，可重试删除操作继续完成")
		return
	}
	if handleStorageError(c, err) {
		return
	}
	writeNoContent(c)
}

func (s *Server) disableStorage(c *gin.Context) { s.setStorageDisabled(c, true) }

func (s *Server) enableStorage(c *gin.Context) { s.setStorageDisabled(c, false) }

func (s *Server) setStorageDisabled(c *gin.Context, disabled bool) {
	id, ok := parsePositiveID(c, "id")
	if !ok {
		return
	}
	if _, err := s.svc(c).Storage.SetDisabled(id, disabled); handleStorageError(c, err) {
		return
	}
	summary, err := s.svc(c).Storage.Get(id)
	if handleStorageError(c, err) {
		return
	}
	writeData(c, http.StatusOK, toStorageDTO(summary), nil)
}

func (s *Server) testStorageConnection(c *gin.Context) {
	var input struct {
		ID            *int           `json:"id"`
		Name          string         `json:"name"`
		Type          string         `json:"type"`
		CapacityBytes uint64         `json:"capacity_bytes"`
		Config        map[string]any `json:"config"`
	}
	if !bindJSON(c, &input) {
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), 25*time.Second)
	defer cancel()
	actor, _ := currentUser(c)
	detail, err := s.svc(c).Storage.TestConnection(ctx, *actor, services.StorageInput{Name: input.Name, Type: input.Type, CapacityBytes: input.CapacityBytes, Config: input.Config}, input.ID)
	if errors.Is(err, context.DeadlineExceeded) {
		c.Header("Retry-After", "5")
		logStorageFailure(c, "storage_connection_timeout", err)
		writeProblem(c, http.StatusGatewayTimeout, "storage_connection_timeout", "存储连接测试超时")
		return
	}
	if errors.Is(err, services.ErrPermissionDenied) {
		writeProblem(c, http.StatusForbidden, "permission_denied", "没有测试已有存储的权限")
		return
	}
	if handleStorageError(c, err) {
		return
	}
	writeData(c, http.StatusOK, gin.H{"detail": detail}, nil)
}

func (s *Server) uploadOptions(c *gin.Context) {
	user, _ := currentUser(c)
	setting, buckets, err := s.svc(c).Storage.UploadOptions(*user)
	if err != nil {
		writeInternalProblem(c, "upload_options_failed", "读取上传选项失败", err)
		return
	}
	items := make([]storageDTO, 0, len(buckets))
	for _, bucket := range buckets {
		items = append(items, toUploadStorageDTO(bucket))
	}
	allowedTypes := []string{}
	for _, value := range strings.Split(setting.AllowedTypes, ",") {
		value = strings.ToLower(strings.TrimSpace(value))
		if strings.HasPrefix(value, "image/") {
			allowedTypes = append(allowedTypes, value)
		}
	}
	if setting.VideoUploadEnabled {
		allowedTypes = append(allowedTypes, "video/mp4", "video/webm")
	}
	writeData(c, http.StatusOK, gin.H{"video_upload_enabled": setting.VideoUploadEnabled, "max_video_file_size": setting.MaxVideoFileSize, "max_file_size": setting.MaxFileSize, "allowed_types": allowedTypes, "max_files": 10, "default_storage": setting.DefaultStorage, "storage_buckets": items}, nil)
}

func handleStorageError(c *gin.Context, err error) bool {
	if err == nil {
		return false
	}
	var domainErr *services.StorageDomainError
	var unresolvable *services.UnresolvableImagesError
	switch {
	case errors.Is(err, secureconfig.ErrConfigSecretRequired):
		writeProblem(c, http.StatusServiceUnavailable, "config_secret_required", "服务器未配置 CONFIG_SECRET，无法加解密存储凭据")
	case errors.As(err, &domainErr):
		writeProblem(c, http.StatusUnprocessableEntity, "validation_error", domainErr.Message,
			FieldProblem{Field: "config.public_domain", Code: "invalid", Message: domainErr.Message})
	case errors.Is(err, services.ErrNewEndpointCredentials):
		writeProblem(c, http.StatusUnprocessableEntity, "credentials_required_for_new_endpoint", "更换存储端点或账户必须提供新凭证")
	case errors.Is(err, gorm.ErrRecordNotFound):
		writeProblem(c, http.StatusNotFound, "storage_not_found", "存储桶不存在")
	case errors.Is(err, services.ErrDefaultStorage):
		writeProblem(c, http.StatusForbidden, "default_storage_protected", "内置的本地存储不能修改或删除")
	case errors.Is(err, services.ErrStorageInUseAsDefault):
		writeProblem(c, http.StatusConflict, "storage_is_upload_default", "该存储是当前系统默认存储，请先在存储页切换默认存储后再删除或停用")
	case errors.Is(err, services.ErrStorageTypeInvalid), errors.Is(err, services.ErrStorageConfigInvalid), errors.Is(err, services.ErrStorageCapacity):
		writeProblem(c, http.StatusUnprocessableEntity, "validation_error", "存储配置无效")
	case errors.Is(err, services.ErrPurgeInterrupted):
		writeProblem(c, http.StatusConflict, "storage_purge_interrupted", "清理期间存储被启用或更换了位置，清理已停止，剩余的文件、记录和存储桶已保留；请核对存储的状态和位置，确认仍要清理后再次删除")
	case errors.As(err, &unresolvable):
		sendProblem(c, Problem{
			Status: http.StatusConflict,
			Code:   "storage_purge_incomplete",
			Detail: fmt.Sprintf("有 %d 条记录的文件位置无法确定，已保留这些记录、文件和存储桶，其余已清理；请按服务器日志中的图片 ID 修正路径后重试，或选择保留远端文件（purge_objects=false）来删除存储桶", unresolvable.Count),
			Purge:  &PurgeProgress{UnresolvableImages: unresolvable.Count},
		})
	case errors.Is(err, services.ErrStorageDelete):
		writeStorageFailure(c, "storage_delete_failed", "物理文件删除失败，已完成批次的清理结果已保存，剩余记录和存储桶已保留，可重试删除操作", err)
	case errors.Is(err, services.ErrStorageConnection):
		detail := "存储连接测试失败"
		if errors.Is(err, storageobject.ErrConditionalUnsupported) {
			detail = "存储服务器不支持“仅在文件不存在时写入”，无法用于上传"
		}
		writeStorageFailure(c, "storage_connection_failed", detail, err)
	case errors.Is(err, gorm.ErrDuplicatedKey):
		writeProblem(c, http.StatusConflict, "storage_name_conflict", "存储桶名称已存在")
	default:
		writeInternalProblem(c, "storage_operation_failed", "存储操作失败", err)
	}
	return true
}
