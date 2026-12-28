package media

import (
	"errors"
	"log"
	"net"
	"net/http"
	"net/url"
	"strings"

	"oneimg/backend/config"
	"oneimg/backend/database"
	"oneimg/backend/models"
	"oneimg/backend/storage"
	"oneimg/backend/utils/settings"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

type mediaProxyError struct {
	Status int    `json:"status"`
	Detail string `json:"detail"`
}

func mediaError(status int, detail string) mediaProxyError {
	return mediaProxyError{Status: status, Detail: detail}
}

func lookupImageByPath(db *gorm.DB, cleanPath string) (models.Image, bool, error) {
	var imageModel models.Image
	res := db.Where("url = ?", cleanPath).Order("id ASC").Limit(1).Find(&imageModel)
	if res.Error != nil {
		return models.Image{}, false, res.Error
	}
	if res.RowsAffected > 0 {
		return imageModel, true, nil
	}
	res = db.Where("thumbnail = ?", cleanPath).Order("id ASC").Limit(1).Find(&imageModel)
	if res.Error != nil {
		return models.Image{}, false, res.Error
	}
	if res.RowsAffected > 0 {
		return imageModel, true, nil
	}
	res = db.Where("poster = ?", cleanPath).Order("id ASC").Limit(1).Find(&imageModel)
	if res.Error != nil {
		return models.Image{}, false, res.Error
	}
	if res.RowsAffected > 0 {
		return imageModel, true, nil
	}
	return models.Image{}, false, nil
}

func ImageProxy(c *gin.Context) bool {
	if !AllowReadMethod(c) {
		return true
	}
	cleanPath := c.Request.URL.Path
	if cleanPath == "" || cleanPath == "/" {
		return false
	}

	db := database.GetDB()
	if db == nil || db.DB == nil {
		return false
	}

	ctx := c.Request.Context()
	queryDB := db.DB.WithContext(ctx)
	imageModel, found, err := lookupImageByPath(queryDB, cleanPath)
	if err != nil || !found {
		return false
	}

	setting, setErr := settings.GetSettingsContext(ctx)
	if setErr != nil {
		writeError(c, http.StatusInternalServerError, "图片服务暂不可用", &mediaFailure{code: "media_setting_load", backend: imageModel.Storage, bucketID: imageModel.BucketId})
		return true
	}

	if setting.RefererWhiteEnable && setting.RefererWhiteList != "" {
		if !checkReferer(c.Request.Referer(), setting.RefererWhiteList, selfDomains(c)) {
			writeError(c, http.StatusForbidden, "来源非法", nil)
			return true
		}
	}

	if imageModel.Width == 0 && imageModel.Height == 0 && !strings.HasPrefix(imageModel.MimeType, "video/") {
		log.Printf("图片[%s]元信息不完整（宽高为0），继续代理访问", cleanPath)
	}

	var bucket models.Buckets
	if err := queryDB.Where("id = ?", imageModel.BucketId).First(&bucket).Error; err != nil {
		code := "media_bucket_lookup"
		if errors.Is(err, gorm.ErrRecordNotFound) {
			code = "media_bucket_missing"
		}
		writeError(c, http.StatusInternalServerError, "存储配置不可用", &mediaFailure{code: code, backend: imageModel.Storage, bucketID: imageModel.BucketId})
		return true
	}

	var imageUrl string
	mimeType := imageModel.MimeType
	switch {
	case imageModel.Thumbnail == cleanPath:
		imageUrl = imageModel.Thumbnail
		mimeType = "image/webp"
	case imageModel.Poster == cleanPath:
		imageUrl = imageModel.Poster
		mimeType = "image/webp"
	default:
		imageUrl = imageModel.Url
	}

	// The record names where its file is: up to v4.5.2, import-local could register
	// local images in a remote bucket.
	openBucket := bucket
	openBucket.Type = imageModel.Storage
	store, err := storage.DefaultFactory.Open(openBucket)
	if err != nil {
		code := "media_store_open"
		if errors.Is(err, storage.ErrUnsupportedStorageType) {
			code = "media_unsupported_storage"
		}
		writeError(c, http.StatusInternalServerError, "存储配置不可用", bucketFailure(code, openBucket))
		return true
	}
	defer store.Close()

	serveMediaStore(c, store, bucket.Id, imageUrl, mimeType)
	return true
}

func checkReferer(referer string, whiteList string, selfDomains []string) bool {
	if referer == "" {
		return true
	}

	refererDomain, err := extractDomainFromReferer(referer)
	if err != nil {
		return false
	}

	for _, selfDomain := range selfDomains {
		if refererDomain == selfDomain || strings.HasSuffix(refererDomain, "."+selfDomain) {
			return true
		}
	}

	whiteListDomains := strings.Split(strings.TrimSpace(whiteList), ",")

	domainSet := make(map[string]bool)
	for _, d := range whiteListDomains {
		domain := strings.ToLower(strings.TrimSpace(d))
		if domain != "" {
			domainSet[domain] = true
		}
	}

	for allowedDomain := range domainSet {
		if refererDomain == allowedDomain {
			return true
		}
		if strings.HasSuffix(refererDomain, "."+allowedDomain) {
			return true
		}
	}

	return false
}

func extractDomainFromReferer(referer string) (string, error) {
	referer = strings.TrimSpace(referer)
	lower := strings.ToLower(referer)
	if !strings.HasPrefix(lower, "http://") && !strings.HasPrefix(lower, "https://") {
		referer = "http://" + referer
	}

	parsedURL, err := url.Parse(referer)
	if err != nil {
		return "", err
	}

	host := strings.ToLower(parsedURL.Hostname())
	if host == "" {
		return "", errors.New("empty referer host")
	}

	return host, nil
}

// selfDomains lists the hosts this site is reached by. APP_URL alone is not
// enough: deployments that keep its localhost default are served under another
// host. X-Forwarded-Host is client-controlled and grants nothing.
func selfDomains(c *gin.Context) []string {
	var domains []string
	if config.App != nil {
		if parsed, err := url.Parse(strings.TrimSpace(config.App.AppURL)); err == nil && parsed.Hostname() != "" {
			domains = append(domains, strings.ToLower(parsed.Hostname()))
		}
	}
	if host := extractHostFromHostPort(c.Request.Host); host != "" {
		domains = append(domains, host)
	}
	return domains
}

func extractHostFromHostPort(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if host, _, err := net.SplitHostPort(raw); err == nil {
		return strings.ToLower(strings.TrimSpace(host))
	}
	return strings.ToLower(strings.TrimSuffix(strings.TrimPrefix(raw, "["), "]"))
}
