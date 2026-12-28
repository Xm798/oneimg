package services

import (
	"fmt"
	"net/url"
	"path"
	"strings"

	"oneimg/backend/models"
	"oneimg/backend/storage"
	"oneimg/backend/utils/secureconfig"
)

// Both updates and connection tests use the same validation-to-secret-use boundary.
func mergeStorageConfig(existing models.Buckets, supplied map[string]any) (map[string]any, error) {
	old, err := secureconfig.DecryptBucketConfigValues(existing.Config)
	if err != nil {
		return nil, err
	}
	merged := make(map[string]any, len(old)+len(supplied))
	for key, value := range old {
		merged[key] = value
	}
	for key, value := range supplied {
		valStr, err := secureconfig.GetStringValue(supplied, key)
		if err != nil {
			return nil, err
		}
		if secureconfig.IsBucketSensitiveKey(key) && (value == nil || strings.TrimSpace(valStr) == "") {
			continue
		}
		merged[key] = value
	}
	keys := map[string][]string{
		"webdav": {"webdav_url", "webdav_user"},
		"ftp":    {"ftp_host", "ftp_port", "ftp_user"},
		"s3":     {"s3_endpoint", "s3_bucket", "s3_access_key"},
		"r2":     {"r2_endpoint", "r2_bucket", "r2_access_key"},
	}
	changed := false
	for _, key := range keys[existing.Type] {
		left, err := secureconfig.GetStringValue(old, key)
		if err != nil {
			return nil, err
		}
		right, err := secureconfig.GetStringValue(merged, key)
		if err != nil {
			return nil, err
		}
		if key == "webdav_url" || strings.HasSuffix(key, "_endpoint") {
			left, right = normalizedEndpoint(left), normalizedEndpoint(right)
		}
		if left != right {
			changed = true
		}
	}
	secretKey := map[string]string{"webdav": "webdav_pass", "ftp": "ftp_pass", "s3": "s3_secret_key", "r2": "r2_secret_key"}[existing.Type]
	suppliedSecret, err := secureconfig.GetStringValue(supplied, secretKey)
	if err != nil {
		return nil, err
	}
	if changed && strings.TrimSpace(suppliedSecret) == "" {
		return nil, ErrNewEndpointCredentials
	}
	return merged, nil
}

func normalizedEndpoint(value string) string {
	u, err := url.Parse(strings.TrimSpace(value))
	if err != nil {
		return value
	}
	u.Scheme = strings.ToLower(u.Scheme)
	u.Host = strings.ToLower(u.Host)
	u.Path = strings.TrimRight(u.Path, "/")
	return u.String()
}

func normalizedWebDAVIdentity(raw string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return "", err
	}
	endpoint, err := storage.NormalizedPhysicalEndpoint(u.Scheme + "://" + u.Host)
	if err != nil {
		return "", err
	}
	return endpoint + path.Clean("/"+strings.Trim(u.Path, "/")), nil
}

// storageIdentityChanged reports whether the normalized physical storage target changed.
// Credential rotations, regions, names, capacities, and public domains do not change identity.
func storageIdentityChanged(bucketType string, oldConfig, newConfig map[string]any) (bool, error) {
	switch bucketType {
	case "s3", "r2":
		prefix := bucketType
		oldEndpointRaw, err := secureconfig.GetStringValue(oldConfig, prefix+"_endpoint")
		if err != nil {
			return false, err
		}
		newEndpointRaw, err := secureconfig.GetStringValue(newConfig, prefix+"_endpoint")
		if err != nil {
			return false, err
		}
		oldEndpoint, err := storage.NormalizedPhysicalEndpoint(strings.TrimSpace(oldEndpointRaw))
		if err != nil {
			return false, fmt.Errorf("%w: %v", ErrStorageConfigInvalid, err)
		}
		newEndpoint, err := storage.NormalizedPhysicalEndpoint(strings.TrimSpace(newEndpointRaw))
		if err != nil {
			return false, fmt.Errorf("%w: %v", ErrStorageConfigInvalid, err)
		}
		oldBucket, err := secureconfig.GetStringValue(oldConfig, prefix+"_bucket")
		if err != nil {
			return false, err
		}
		newBucket, err := secureconfig.GetStringValue(newConfig, prefix+"_bucket")
		if err != nil {
			return false, err
		}
		return oldEndpoint != newEndpoint || oldBucket != newBucket, nil
	case "webdav":
		oldURLRaw, err := secureconfig.GetStringValue(oldConfig, "webdav_url")
		if err != nil {
			return false, err
		}
		newURLRaw, err := secureconfig.GetStringValue(newConfig, "webdav_url")
		if err != nil {
			return false, err
		}
		oldURL, err := normalizedWebDAVIdentity(oldURLRaw)
		if err != nil {
			return false, fmt.Errorf("%w: %v", ErrStorageConfigInvalid, err)
		}
		newURL, err := normalizedWebDAVIdentity(newURLRaw)
		if err != nil {
			return false, fmt.Errorf("%w: %v", ErrStorageConfigInvalid, err)
		}
		return oldURL != newURL, nil
	case "ftp":
		oldHostRaw, err := secureconfig.GetStringValue(oldConfig, "ftp_host")
		if err != nil {
			return false, err
		}
		newHostRaw, err := secureconfig.GetStringValue(newConfig, "ftp_host")
		if err != nil {
			return false, err
		}
		oldHost := strings.ToLower(strings.TrimSuffix(strings.TrimPrefix(strings.TrimSpace(oldHostRaw), "["), "]"))
		newHost := strings.ToLower(strings.TrimSuffix(strings.TrimPrefix(strings.TrimSpace(newHostRaw), "["), "]"))
		oldPort := secureconfig.GetInt(oldConfig, "ftp_port")
		if oldPort == 0 {
			oldPort = 21
		}
		newPort := secureconfig.GetInt(newConfig, "ftp_port")
		if newPort == 0 {
			newPort = 21
		}
		oldUser, err := secureconfig.GetStringValue(oldConfig, "ftp_user")
		if err != nil {
			return false, err
		}
		newUser, err := secureconfig.GetStringValue(newConfig, "ftp_user")
		if err != nil {
			return false, err
		}
		return oldHost != newHost || oldPort != newPort || oldUser != newUser, nil
	default:
		return false, nil
	}
}
