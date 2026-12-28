package s3

import (
	"cmp"
	"container/list"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"oneimg/backend/models"
	"oneimg/backend/utils/secureconfig"
	"oneimg/backend/utils/storageobject"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	awss3 "github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go"
	smithyhttp "github.com/aws/smithy-go/transport/http"
)

const defaultClientCacheMaxEntries = 64

func newHTTPClient(responseHeaderTimeout time.Duration) *http.Client {
	return &http.Client{
		Transport: &http.Transport{
			Proxy: http.ProxyFromEnvironment,
			DialContext: (&net.Dialer{
				Timeout:   30 * time.Second,
				KeepAlive: 30 * time.Second,
			}).DialContext,
			TLSHandshakeTimeout:   10 * time.Second,
			ResponseHeaderTimeout: responseHeaderTimeout,
			IdleConnTimeout:       90 * time.Second,
			MaxIdleConns:          100,
			MaxIdleConnsPerHost:   16,
		},
	}
}

// httpClients serves all buckets. Some gateways answer a PUT only after they have
// passed the object on, so uploads are bounded by their context alone.
type httpClients struct{ uploads, others *http.Client }

var sharedHTTPClients = httpClients{uploads: newHTTPClient(0), others: newHTTPClient(30 * time.Second)}

func (c httpClients) Do(request *http.Request) (*http.Response, error) {
	if request.Method == http.MethodPut {
		return c.uploads.Do(request)
	}
	return c.others.Do(request)
}

type clientSpec struct {
	bucketType string
	endpoint   string
	bucketName string
	region     string
	accessKey  string
	secretKey  string
}

type clientCacheKey struct {
	bucketID    int
	fingerprint string
}

type clientCacheEntry struct {
	key    clientCacheKey
	client *awss3.Client
}

// ClientCache is a bounded LRU of S3/R2 clients keyed by bucket and an HMAC of its
// configuration, which keeps credentials out of the keys.
type ClientCache struct {
	mu         sync.Mutex
	maxEntries int
	hmacKey    []byte
	lru        *list.List
	entries    map[clientCacheKey]*list.Element
}

func NewClientCache(maxEntries int) *ClientCache {
	if maxEntries <= 0 {
		maxEntries = defaultClientCacheMaxEntries
	}
	hmacKey := make([]byte, 32)
	if _, err := rand.Read(hmacKey); err != nil {
		panic(fmt.Sprintf("s3 client cache random key: %v", err))
	}
	return &ClientCache{
		maxEntries: maxEntries,
		hmacKey:    hmacKey,
		lru:        list.New(),
		entries:    make(map[clientCacheKey]*list.Element, maxEntries),
	}
}

func (c *ClientCache) fingerprint(spec clientSpec) string {
	mac := hmac.New(sha256.New, c.hmacKey)
	mac.Write([]byte(spec.bucketType))
	mac.Write([]byte{0})
	mac.Write([]byte(spec.endpoint))
	mac.Write([]byte{0})
	mac.Write([]byte(spec.bucketName))
	mac.Write([]byte{0})
	mac.Write([]byte(spec.region))
	mac.Write([]byte{0})
	mac.Write([]byte(spec.accessKey))
	mac.Write([]byte{0})
	mac.Write([]byte(spec.secretKey))
	return hex.EncodeToString(mac.Sum(nil))
}

func (c *ClientCache) getOrCreate(bucketID int, spec clientSpec) *awss3.Client {
	if bucketID == 0 {
		return buildS3Client(spec)
	}

	key := clientCacheKey{
		bucketID:    bucketID,
		fingerprint: c.fingerprint(spec),
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	if elem, ok := c.entries[key]; ok {
		c.lru.MoveToFront(elem)
		return elem.Value.(*clientCacheEntry).client
	}
	client := buildS3Client(spec)
	c.entries[key] = c.lru.PushFront(&clientCacheEntry{key: key, client: client})
	if c.lru.Len() > c.maxEntries {
		oldest := c.lru.Remove(c.lru.Back()).(*clientCacheEntry)
		delete(c.entries, oldest.key)
	}
	return client
}

// Invalidate drops the clients of a bucket so that replaced or deleted
// credentials do not stay in memory.
func (c *ClientCache) Invalidate(bucketID int) {
	if bucketID == 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for key, elem := range c.entries {
		if key.bucketID == bucketID {
			c.lru.Remove(elem)
			delete(c.entries, key)
		}
	}
}

func (c *ClientCache) Len() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.lru.Len()
}

var defaultClientCache = NewClientCache(defaultClientCacheMaxEntries)

// InvalidateClient drops the shared clients of a bucket.
func InvalidateClient(bucketID int) {
	defaultClientCache.Invalidate(bucketID)
}

func buildS3Client(spec clientSpec) *awss3.Client {
	awsCfg := aws.Config{
		Region:      spec.region,
		Credentials: credentials.NewStaticCredentialsProvider(spec.accessKey, spec.secretKey, ""),
		HTTPClient:  sharedHTTPClients,
	}
	// BaseEndpoint alone lets the SDK rewrite to bucket.host, which breaks MinIO and
	// IP endpoints; path-style keeps the configured host as the request host.
	return awss3.NewFromConfig(awsCfg, func(o *awss3.Options) {
		o.BaseEndpoint = aws.String(spec.endpoint)
		o.UsePathStyle = true
	})
}

func extractClientSpec(bucket models.Buckets) (clientSpec, error) {
	spec := clientSpec{bucketType: bucket.Type}
	defaultRegion := "us-east-1"
	switch bucket.Type {
	case "s3":
	case "r2":
		defaultRegion = "auto"
	default:
		return spec, fmt.Errorf("不支持的 S3/R2 存储类型: %s", bucket.Type)
	}
	for suffix, field := range map[string]*string{
		"_endpoint": &spec.endpoint, "_bucket": &spec.bucketName, "_region": &spec.region,
		"_access_key": &spec.accessKey, "_secret_key": &spec.secretKey,
	} {
		value, err := secureconfig.GetStringValue(bucket.Config, bucket.Type+suffix)
		if err != nil {
			return spec, fmt.Errorf("解密 %s 存储配置失败: %w", strings.ToUpper(bucket.Type), err)
		}
		*field = value
	}
	spec.region = cmp.Or(strings.TrimSpace(spec.region), defaultRegion)

	if spec.accessKey == "" || spec.secretKey == "" {
		return spec, fmt.Errorf("S3/R2密钥为空")
	}
	if spec.bucketName == "" || spec.endpoint == "" {
		return spec, fmt.Errorf("S3/R2配置缺失 [bucket:%s, endpoint:%s]", spec.bucketName, spec.endpoint)
	}
	return spec, nil
}

// NewS3Client creates or retrieves a cached S3/R2 client built from explicit bucket configuration.
func NewS3Client(bucket models.Buckets) (*awss3.Client, error) {
	return defaultClientCache.GetForBucket(bucket)
}

func (c *ClientCache) GetForBucket(bucket models.Buckets) (*awss3.Client, error) {
	spec, err := extractClientSpec(bucket)
	if err != nil {
		return nil, err
	}
	return c.getOrCreate(bucket.Id, spec), nil
}

// ClassifyPutError maps conditional PutObject errors to conflict, explicit non-write 4xx, or uncertain outcome.
func ClassifyPutError(err error) error {
	if err == nil {
		return nil
	}
	var apiErr smithy.APIError
	if errors.As(err, &apiErr) {
		switch apiErr.ErrorCode() {
		case "PreconditionFailed", "ConditionalRequestConflict":
			return storageobject.ErrConflict
		case "NotImplemented":
			return fmt.Errorf("%w: %w: %w", storageobject.ErrConditionalUnsupported, storageobject.ErrOutcomeUncertain, err)
		}
	}
	var respErr *smithyhttp.ResponseError
	if errors.As(err, &respErr) {
		switch respErr.HTTPStatusCode() {
		case http.StatusBadRequest,
			http.StatusUnauthorized,
			http.StatusForbidden,
			http.StatusNotFound,
			http.StatusMethodNotAllowed,
			http.StatusLengthRequired,
			http.StatusRequestEntityTooLarge,
			http.StatusUnprocessableEntity:
			return fmt.Errorf("s3 put rejected (HTTP %d): %w", respErr.HTTPStatusCode(), err)
		}
	}
	return fmt.Errorf("%w: %w", storageobject.ErrOutcomeUncertain, err)
}

// IsNotFound reports whether an S3/R2 error indicates that the target object key does not exist.
func IsNotFound(err error) bool {
	if err == nil {
		return false
	}
	var apiErr smithy.APIError
	if errors.As(err, &apiErr) {
		switch apiErr.ErrorCode() {
		case "NoSuchKey", "NotFound":
			return true
		}
		if apiErr.ErrorCode() != "" {
			return false
		}
	}
	var respErr *smithyhttp.ResponseError
	return errors.As(err, &respErr) && respErr.HTTPStatusCode() == http.StatusNotFound
}
