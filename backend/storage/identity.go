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
	u, err := url.Parse(strings.TrimSpace(raw))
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
	endpoint, basePath, err := webdavBase(rawBaseURL)
	if err != nil {
		return "", err
	}
	return "webdav:" + endpoint + path.Join(basePath, cleanKey), nil
}

func ftpPhysicalIdentity(rawHost string, port int, key string) (string, error) {
	cleanKey, err := ftp.ValidateObjectPath(key)
	if err != nil {
		return "", err
	}
	address, err := ftpAddress(rawHost, port)
	if err != nil {
		return "", err
	}
	// Ignore account identity conservatively: different accounts may expose the same filesystem.
	return "ftp:" + address + "/" + cleanKey, nil
}

func webdavBase(raw string) (endpoint, basePath string, err error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return "", "", err
	}
	endpoint, err = NormalizedPhysicalEndpoint(u.Scheme + "://" + u.Host)
	if err != nil {
		return "", "", err
	}
	return endpoint, path.Clean("/" + strings.Trim(u.Path, "/")), nil
}

func ftpAddress(rawHost string, port int) (string, error) {
	host := strings.ToLower(strings.TrimSuffix(strings.TrimPrefix(strings.TrimSpace(rawHost), "["), "]"))
	if host == "" {
		return "", errors.New("unknown FTP identity")
	}
	if port == 0 {
		port = 21
	}
	return net.JoinHostPort(host, strconv.Itoa(port)), nil
}

// Namespace is the physical location that a bucket stores its keys in.
type Namespace struct {
	family   string
	endpoint string
	bucket   string
	basePath string
}

func storageFamily(bucketType string) string {
	if bucketType == "r2" {
		return "s3"
	}
	return bucketType
}

// SameFamily reports whether buckets of both types can hold the same object.
func SameFamily(a, b string) bool { return storageFamily(a) == storageFamily(b) }

// BucketNamespace computes the namespace of a bucket without contacting it.
func BucketNamespace(bucket models.Buckets) (Namespace, error) {
	n := Namespace{family: storageFamily(bucket.Type)}
	get := func(key string) string { return secureconfig.GetString(bucket.Config, key) }
	var err error
	switch bucket.Type {
	case "default":
	case "s3", "r2":
		n.bucket = get(bucket.Type + "_bucket")
		n.endpoint, err = NormalizedPhysicalEndpoint(get(bucket.Type + "_endpoint"))
		if err == nil && n.bucket == "" {
			err = errors.New("unknown physical bucket identity")
		}
	case "webdav":
		n.endpoint, n.basePath, err = webdavBase(get("webdav_url"))
	case "ftp":
		n.endpoint, err = ftpAddress(get("ftp_host"), secureconfig.GetInt(bucket.Config, "ftp_port"))
	default:
		err = errors.New("unsupported physical identity")
	}
	if err != nil {
		return Namespace{}, err
	}
	return n, nil
}

// Overlaps reports whether both namespaces can contain the same object. WebDAV
// base paths may nest, so they do not separate namespaces.
func (n Namespace) Overlaps(other Namespace) bool {
	return n.family == other.family && n.endpoint == other.endpoint && n.bucket == other.bucket
}

// KeyAliases lists the stored key spellings through which a record in owner can
// refer to the object that key names in n. The namespaces must overlap.
func (n Namespace) KeyAliases(key string, owner Namespace) []string {
	var out []string
	add := func(v string) {
		if v != "" {
			out = append(out, v)
		}
	}
	switch n.family {
	case "default":
		rel, err := storageobject.SafeLocalPath(key)
		if err == nil {
			clean := filepath.ToSlash(rel)
			add(clean)
			add("/" + clean)
			if strings.HasPrefix(clean, "data/thumbnails/") {
				thumbRel := strings.TrimPrefix(clean, "data/")
				add(thumbRel)
				add("/" + thumbRel)
			}
		}
		add(key)
	case "s3":
		trimmed := strings.TrimPrefix(key, "/")
		add(trimmed)
		add("/" + trimmed)
		add(key)
	case "webdav":
		full := path.Join(n.basePath, strings.ReplaceAll(key, "\\", "/"))
		if full == owner.basePath {
			add("/")
		} else if rel, ok := strings.CutPrefix(full, strings.TrimSuffix(owner.basePath, "/")+"/"); ok {
			add(rel)
			add("/" + rel)
		}
		if owner.basePath == n.basePath {
			add(key)
		}
	case "ftp":
		objPath := ftp.ObjectPath(key)
		add(objPath)
		add("/" + objPath)
		add(key)
	}
	return out
}

// LocationChanged reports whether a config edit points a bucket at a different
// physical location. Credentials, regions and public domains do not count,
// except the FTP account, which can select another login root.
func LocationChanged(bucketType string, oldConfig, newConfig map[string]any) (bool, error) {
	next, err := BucketNamespace(models.Buckets{Type: bucketType, Config: newConfig})
	if err != nil {
		return false, err
	}
	previous, err := BucketNamespace(models.Buckets{Type: bucketType, Config: oldConfig})
	if err != nil {
		// An unusable old location is what the edit repairs.
		return true, nil
	}
	return previous != next || ftpUser(bucketType, oldConfig) != ftpUser(bucketType, newConfig), nil
}

func ftpUser(bucketType string, config map[string]any) string {
	if bucketType != "ftp" {
		return ""
	}
	return secureconfig.GetString(config, "ftp_user")
}
