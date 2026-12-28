package buckets

// 存储配置转换

import (
	"oneimg/backend/models"
	"oneimg/backend/utils/secureconfig"
)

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
