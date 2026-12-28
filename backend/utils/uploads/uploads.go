package uploads

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log"
	"path"
	"path/filepath"
	"strings"

	"oneimg/backend/database"
	"oneimg/backend/interfaces"
	"oneimg/backend/models"

	"github.com/gin-gonic/gin"
)

// saveFile 保存文件到磁盘
func saveFile(path string, data []byte) error { return saveStream(path, bytes.NewReader(data)) }

func buildThumbnailPath(subDir, uniqueFileName string) string {
	relDir := strings.Trim(strings.TrimPrefix(strings.Trim(subDir, "/"), "uploads/"), "/")
	fileName := thumbnailFileName(uniqueFileName)
	if relDir == "" || relDir == "uploads" {
		return PathJoin("thumbnails", fileName)
	}
	return PathJoin("thumbnails", relDir, fileName)
}

func thumbnailFileName(fileName string) string {
	ext := filepath.Ext(fileName)
	if ext == "" {
		return fileName + ".webp"
	}
	return strings.TrimSuffix(fileName, ext) + ".webp"
}

// PosterPathForKey returns the companion first-frame static WebP key in the same directory as key.
func PosterPathForKey(key string) string {
	clean := strings.TrimPrefix(strings.ReplaceAll(strings.TrimSpace(key), `\`, "/"), "/")
	if clean == "" {
		return ""
	}
	dir := path.Dir(clean)
	base := path.Base(clean)
	ext := path.Ext(base)
	posterName := strings.TrimSuffix(base, ext) + ".poster.webp"
	if dir == "." || dir == "" {
		return "/" + posterName
	}
	return "/" + dir + "/" + posterName
}

// IsPosterFileName reports whether name uses the derived animated poster suffix.
func IsPosterFileName(name string) bool {
	return strings.HasSuffix(strings.ToLower(strings.TrimSpace(name)), ".poster.webp")
}

func localThumbnailFilePath(thumbnailPath string) string {
	return filepath.Join(".", "data", strings.TrimPrefix(thumbnailPath, "/"))
}

func findDuplicateUploadResult(c *gin.Context, bucket *models.Buckets, contentHash string) (*interfaces.ImageUploadResult, error) {
	if strings.TrimSpace(contentHash) == "" || bucket == nil {
		return nil, nil
	}
	db := database.GetDB()
	if db == nil || db.DB == nil {
		log.Printf("检查重复图片失败 (database_unavailable)")
		return nil, errors.New("database unavailable for duplicate lookup")
	}

	ctx := context.Background()
	userID := 0
	if c != nil {
		userID = c.GetInt("user_id")
		if c.Request != nil {
			ctx = c.Request.Context()
		}
	}

	var imageModel models.Image
	result := db.DB.WithContext(ctx).
		Where("content_hash = ? AND storage = ? AND bucket_id = ? AND user_id = ?", contentHash, bucket.Type, bucket.Id, userID).
		Order("id ASC").
		Limit(1).
		Find(&imageModel)
	if result.Error != nil {
		code := database.ErrorCode(result.Error)
		log.Printf("检查重复图片失败 (%s)", code)
		return nil, fmt.Errorf("duplicate lookup failed (%s): %w", code, result.Error)
	}
	if result.RowsAffected == 0 {
		return nil, nil
	}

	return &interfaces.ImageUploadResult{
		Success:          true,
		Message:          "图片已存在",
		ID:               imageModel.Id,
		URL:              imageModel.Url,
		ThumbnailURL:     imageModel.Thumbnail,
		PosterURL:        imageModel.Poster,
		IsAnimated:       imageModel.IsAnimated,
		Storage:          imageModel.Storage,
		FileName:         imageModel.FileName,
		OriginalFileName: imageModel.OriginalFileName,
		OriginalFileSize: imageModel.OriginalFileSize,
		FileSize:         imageModel.FileSize,
		MimeType:         imageModel.MimeType,
		Width:            imageModel.Width,
		Height:           imageModel.Height,
		ContentHash:      imageModel.ContentHash,
		Duplicate:        true,
		CreatedAt:        imageModel.CreatedAt.Format("2006-01-02 15:04:05"),
	}, nil
}

// objectDir 生成对象所在目录：\ 按 / 处理，去掉首尾 / 以及 "."、".." 目录段。
// 本地存储始终写在 uploads 目录下，保证文件位于持久化挂载内，本地 CDN 域名也能生效；
// 远端存储保持配置的前缀不变。
func objectDir(dir, storageType string) string {
	parts := strings.Split(strings.ReplaceAll(dir, `\`, "/"), "/")
	kept := make([]string, 0, len(parts))
	for _, part := range parts {
		if part == "" || part == "." || part == ".." {
			continue
		}
		kept = append(kept, part)
	}
	dir = strings.Join(kept, "/")
	if storageType == "default" && dir != "uploads" && !strings.HasPrefix(dir, "uploads/") {
		return strings.TrimSuffix(PathJoin("uploads", dir), "/")
	}
	return dir
}

func ensureLeadingSlash(path string) string {
	if path == "" || strings.HasPrefix(path, "/") {
		return path
	}
	return "/" + path
}

// 辅助函数
func PathJoin(parts ...string) string {
	return strings.Join(parts, "/")
}
