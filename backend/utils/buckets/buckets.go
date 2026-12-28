package buckets

// 存储配置转换

import (
	"strings"

	"oneimg/backend/models"
	"oneimg/backend/utils/secureconfig"
)

// ConvertToS3Bucket 将map转换为S3Bucket
func ConvertToS3Bucket(config map[string]any) (models.S3Bucket, error) {
	endpoint, err := secureconfig.GetStringValue(config, "s3_endpoint")
	if err != nil {
		return models.S3Bucket{}, err
	}
	accessKey, err := secureconfig.GetStringValue(config, "s3_access_key")
	if err != nil {
		return models.S3Bucket{}, err
	}
	secretKey, err := secureconfig.GetStringValue(config, "s3_secret_key")
	if err != nil {
		return models.S3Bucket{}, err
	}
	bucket, err := secureconfig.GetStringValue(config, "s3_bucket")
	if err != nil {
		return models.S3Bucket{}, err
	}
	region, err := secureconfig.GetStringValue(config, "s3_region")
	if err != nil {
		return models.S3Bucket{}, err
	}
	return models.S3Bucket{
		S3Endpoint:  endpoint,
		S3AccessKey: accessKey,
		S3SecretKey: secretKey,
		S3Bucket:    bucket,
		S3Region:    strings.TrimSpace(region),
	}, nil
}

// ConvertToR2Bucket 将map转换为R2Bucket
func ConvertToR2Bucket(config map[string]any) (models.R2Bucket, error) {
	endpoint, err := secureconfig.GetStringValue(config, "r2_endpoint")
	if err != nil {
		return models.R2Bucket{}, err
	}
	accessKey, err := secureconfig.GetStringValue(config, "r2_access_key")
	if err != nil {
		return models.R2Bucket{}, err
	}
	secretKey, err := secureconfig.GetStringValue(config, "r2_secret_key")
	if err != nil {
		return models.R2Bucket{}, err
	}
	bucket, err := secureconfig.GetStringValue(config, "r2_bucket")
	if err != nil {
		return models.R2Bucket{}, err
	}
	region, err := secureconfig.GetStringValue(config, "r2_region")
	if err != nil {
		return models.R2Bucket{}, err
	}
	return models.R2Bucket{
		R2Endpoint:  endpoint,
		R2AccessKey: accessKey,
		R2SecretKey: secretKey,
		R2Bucket:    bucket,
		R2Region:    strings.TrimSpace(region),
	}, nil
}

// ConvertToFTPBucket 将map转换为FTPBucket
func ConvertToFTPBucket(config map[string]any) (models.FTPBucket, error) {
	host, err := secureconfig.GetStringValue(config, "ftp_host")
	if err != nil {
		return models.FTPBucket{}, err
	}
	user, err := secureconfig.GetStringValue(config, "ftp_user")
	if err != nil {
		return models.FTPBucket{}, err
	}
	pass, err := secureconfig.GetStringValue(config, "ftp_pass")
	if err != nil {
		return models.FTPBucket{}, err
	}
	return models.FTPBucket{
		FTPHost: host,
		FTPUser: user,
		FTPPass: pass,
		FTPPort: secureconfig.GetInt(config, "ftp_port"),
	}, nil
}

// ConvertToWebDavBucket 将map转换为WebDavBucket
func ConvertToWebDavBucket(config map[string]any) (models.WebDavBucket, error) {
	urlValue, err := secureconfig.GetStringValue(config, "webdav_url")
	if err != nil {
		return models.WebDavBucket{}, err
	}
	user, err := secureconfig.GetStringValue(config, "webdav_user")
	if err != nil {
		return models.WebDavBucket{}, err
	}
	pass, err := secureconfig.GetStringValue(config, "webdav_pass")
	if err != nil {
		return models.WebDavBucket{}, err
	}
	return models.WebDavBucket{
		WebdavURL:  urlValue,
		WebdavUser: user,
		WebdavPass: pass,
	}, nil
}

// 反转

// S3BucketToMap 将S3Bucket转换为map
func S3BucketToMap(s3 models.S3Bucket) map[string]any {
	m := map[string]any{
		"s3_endpoint":   s3.S3Endpoint,
		"s3_access_key": s3.S3AccessKey,
		"s3_secret_key": s3.S3SecretKey,
		"s3_bucket":     s3.S3Bucket,
	}
	if s3.S3Region != "" {
		m["s3_region"] = s3.S3Region
	}
	return m
}

// R2BucketToMap 将R2Bucket转换为map
func R2BucketToMap(r2 models.R2Bucket) map[string]any {
	m := map[string]any{
		"r2_endpoint":   r2.R2Endpoint,
		"r2_access_key": r2.R2AccessKey,
		"r2_secret_key": r2.R2SecretKey,
		"r2_bucket":     r2.R2Bucket,
	}
	if r2.R2Region != "" {
		m["r2_region"] = r2.R2Region
	}
	return m
}

// FTPBucketToMap 将FTPBucket转换为map
func FTPBucketToMap(ftp models.FTPBucket) map[string]any {
	return map[string]any{
		"ftp_host": ftp.FTPHost,
		"ftp_user": ftp.FTPUser,
		"ftp_pass": ftp.FTPPass,
		"ftp_port": ftp.FTPPort,
	}
}

// WebDavBucketToMap 将WebDavBucket转换为map
func WebDavBucketToMap(wd models.WebDavBucket) map[string]any {
	return map[string]any{
		"webdav_url":  wd.WebdavURL,
		"webdav_user": wd.WebdavUser,
		"webdav_pass": wd.WebdavPass,
	}
}
