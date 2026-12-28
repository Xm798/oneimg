package s3

import (
	"container/list"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/http"
	"sync"
	"time"

	"oneimg/backend/models"
	utilsBuckets "oneimg/backend/utils/buckets"
	"oneimg/backend/utils/storageobject"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	awss3 "github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go"
	smithyhttp "github.com/aws/smithy-go/transport/http"
)

const defaultClientCacheMaxEntries = 64

var sharedHTTPClient = &http.Client{
	Transport: &http.Transport{
		Proxy: http.ProxyFromEnvironment,
		DialContext: (&net.Dialer{
			Timeout:   30 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: 30 * time.Second,
		IdleConnTimeout:       90 * time.Second,
		MaxIdleConns:          100,
		MaxIdleConnsPerHost:   16,
	},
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

type inflightBuild struct {
	done   chan struct{}
	client *awss3.Client
}

// ClientCache caches S3/R2 clients using a bounded LRU keyed by (bucketID, HMAC fingerprint)
// with singleflight deduplication for concurrent misses.
type ClientCache struct {
	mu         sync.Mutex
	maxEntries int
	hmacKey    []byte
	lru        *list.List
	entries    map[clientCacheKey]*list.Element
	inflight   map[clientCacheKey]*inflightBuild
	gen        map[int]uint64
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
		inflight:   make(map[clientCacheKey]*inflightBuild),
		gen:        make(map[int]uint64),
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
	if elem, ok := c.entries[key]; ok {
		c.lru.MoveToFront(elem)
		client := elem.Value.(*clientCacheEntry).client
		c.mu.Unlock()
		return client
	}
	if call, ok := c.inflight[key]; ok {
		c.mu.Unlock()
		<-call.done
		return call.client
	}
	startGen := c.gen[bucketID]
	call := &inflightBuild{done: make(chan struct{})}
	c.inflight[key] = call
	c.mu.Unlock()

	client := buildS3Client(spec)

	c.mu.Lock()
	delete(c.inflight, key)
	if c.gen[bucketID] == startGen {
		if existing, ok := c.entries[key]; ok {
			c.lru.MoveToFront(existing)
			client = existing.Value.(*clientCacheEntry).client
		} else {
			elem := c.lru.PushFront(&clientCacheEntry{key: key, client: client})
			c.entries[key] = elem
			for c.lru.Len() > c.maxEntries {
				oldest := c.lru.Back()
				if oldest == nil {
					break
				}
				c.lru.Remove(oldest)
				delete(c.entries, oldest.Value.(*clientCacheEntry).key)
			}
		}
	}
	call.client = client
	close(call.done)
	c.mu.Unlock()

	return client
}

func (c *ClientCache) Invalidate(bucketID int) {
	if bucketID == 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.gen[bucketID]++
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

// InvalidateClient evicts all cached S3/R2 clients associated with bucketID.
func InvalidateClient(bucketID int) {
	defaultClientCache.Invalidate(bucketID)
}

func buildS3Client(spec clientSpec) *awss3.Client {
	awsCfg := aws.Config{
		Region:      spec.region,
		Credentials: credentials.NewStaticCredentialsProvider(spec.accessKey, spec.secretKey, ""),
		HTTPClient:  sharedHTTPClient,
	}
	// BaseEndpoint alone lets the SDK rewrite to bucket.host, which breaks MinIO and
	// IP endpoints; path-style keeps the configured host as the request host.
	return awss3.NewFromConfig(awsCfg, func(o *awss3.Options) {
		o.BaseEndpoint = aws.String(spec.endpoint)
		o.UsePathStyle = true
	})
}

func extractClientSpec(bucket models.Buckets) (clientSpec, error) {
	var spec clientSpec
	spec.bucketType = bucket.Type

	switch bucket.Type {
	case "s3":
		storageConfig, err := utilsBuckets.ConvertToS3Bucket(bucket.Config)
		if err != nil {
			return spec, fmt.Errorf("解密 S3 存储配置失败: %w", err)
		}
		spec.endpoint = storageConfig.S3Endpoint
		spec.bucketName = storageConfig.S3Bucket
		spec.accessKey = storageConfig.S3AccessKey
		spec.secretKey = storageConfig.S3SecretKey
		spec.region = storageConfig.S3Region
		if spec.region == "" {
			spec.region = "us-east-1"
		}
	case "r2":
		storageConfig, err := utilsBuckets.ConvertToR2Bucket(bucket.Config)
		if err != nil {
			return spec, fmt.Errorf("解密 R2 存储配置失败: %w", err)
		}
		spec.endpoint = storageConfig.R2Endpoint
		spec.bucketName = storageConfig.R2Bucket
		spec.accessKey = storageConfig.R2AccessKey
		spec.secretKey = storageConfig.R2SecretKey
		spec.region = storageConfig.R2Region
		if spec.region == "" {
			spec.region = "auto"
		}
	default:
		return spec, fmt.Errorf("不支持的 S3/R2 存储类型: %s", bucket.Type)
	}

	if spec.accessKey == "" || spec.secretKey == "" {
		return spec, fmt.Errorf("S3/R2密钥为空")
	}
	if spec.bucketName == "" || spec.endpoint == "" {
		return spec, fmt.Errorf("S3/R2配置缺失 [bucket:%s, endpoint:%s]", spec.bucketName, spec.endpoint)
	}
	return spec, nil
}

// NewS3Client creates or retrieves a cached S3/R2 client built from explicit bucket configuration.
func NewS3Client(_ models.Settings, buckets models.Buckets) (*awss3.Client, error) {
	return defaultClientCache.GetForBucket(buckets)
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
