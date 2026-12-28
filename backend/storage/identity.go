package storage

import (
	"errors"
	"net"
	"net/url"
	"path"
	"path/filepath"
	"strconv"
	"strings"

	"oneimg/backend/models"
	"oneimg/backend/utils/ftp"
	"oneimg/backend/utils/secureconfig"
	"oneimg/backend/utils/storageobject"
	"oneimg/backend/utils/webdav"
)

// NormalizedPhysicalEndpoint canonicalizes an HTTP(S) endpoint for cross-bucket identity comparison.
func NormalizedPhysicalEndpoint(raw string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return "", errors.New("invalid physical endpoint")
	}
	host := strings.ToLower(u.Host)
	if (u.Scheme == "http" && u.Port() == "80") || (u.Scheme == "https" && u.Port() == "443") {
		host = strings.ToLower(u.Hostname())
		if strings.Contains(host, ":") {
			host = "[" + host + "]"
		}
	}
	return u.Scheme + "://" + host + strings.TrimRight(u.EscapedPath(), "/"), nil
}

// PhysicalIdentity computes the canonical physical object identity for a bucket and key
// without establishing any remote network connection.
func PhysicalIdentity(bucket models.Buckets, key string) (string, error) {
	switch bucket.Type {
	case "default":
		return localPhysicalIdentity(key)
	case "s3", "r2":
		prefix := bucket.Type
		endpoint := secureconfig.GetString(bucket.Config, prefix+"_endpoint")
		bucketName := secureconfig.GetString(bucket.Config, prefix+"_bucket")
		return objectPhysicalIdentity(endpoint, bucketName, key)
	case "webdav":
		return webdavPhysicalIdentity(secureconfig.GetString(bucket.Config, "webdav_url"), key)
	case "ftp":
		host := secureconfig.GetString(bucket.Config, "ftp_host")
		port := secureconfig.GetInt(bucket.Config, "ftp_port")
		return ftpPhysicalIdentity(host, port, key)
	default:
		return "", errors.New("unsupported physical identity")
	}
}

func localPhysicalIdentity(key string) (string, error) {
	rel, err := storageobject.SafeLocalPath(key)
	if err != nil {
		return "", err
	}
	full, err := filepath.Abs(rel)
	if err != nil {
		return "", err
	}
	return "local:" + full, nil
}

func objectPhysicalIdentity(rawEndpoint, bucketName, key string) (string, error) {
	cleanKey, err := validateObjectKey(key)
	if err != nil {
		return "", err
	}
	endpoint, err := NormalizedPhysicalEndpoint(rawEndpoint)
	if err != nil || bucketName == "" {
		return "", errors.New("unknown physical bucket identity")
	}
	return "object:" + endpoint + "/" + bucketName + "/" + cleanKey, nil
}

func webdavPhysicalIdentity(rawBaseURL, key string) (string, error) {
	cleanKey, err := webdav.ValidatePath(key)
	if err != nil {
		return "", err
	}
	if cleanKey == "" {
		return "", storageobject.ErrInvalidPath
	}
	u, err := url.Parse(rawBaseURL)
	if err != nil {
		return "", err
	}
	endpoint, err := NormalizedPhysicalEndpoint(u.Scheme + "://" + u.Host)
	if err != nil {
		return "", err
	}
	return "webdav:" + endpoint + path.Clean("/"+strings.Trim(u.Path, "/")+"/"+cleanKey), nil
}

func ftpPhysicalIdentity(rawHost string, port int, key string) (string, error) {
	cleanKey, err := ftp.ValidateObjectPath(key)
	if err != nil {
		return "", err
	}
	host := strings.ToLower(strings.TrimSuffix(strings.TrimPrefix(strings.TrimSpace(rawHost), "["), "]"))
	if port == 0 {
		port = 21
	}
	if host == "" {
		return "", errors.New("unknown FTP identity")
	}
	// Ignore account identity conservatively: different accounts may expose the same filesystem.
	return "ftp:" + net.JoinHostPort(host, strconv.Itoa(port)) + "/" + cleanKey, nil
}
