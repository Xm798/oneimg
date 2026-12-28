package webdav

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"oneimg/backend/utils/storageobject"
	"path"
	"strings"
	"sync"
	"time"
)

type Config struct {
	BaseURL  string
	Username string
	Password string
	Timeout  time.Duration
}

type WebDAVClient struct {
	config     Config
	httpClient *http.Client
	// knownDirs holds directories that exist, so that a batch checks each one once.
	knownDirs sync.Map
}

// StatusError is an HTTP status with which a server refused a request.
type StatusError int

func (e StatusError) Error() string { return fmt.Sprintf("HTTP %d", int(e)) }

func newTransport(responseHeaderTimeout time.Duration) *http.Transport {
	return &http.Transport{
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
	}
}

var (
	defaultTransport = newTransport(30 * time.Second)
	// Some gateways answer a PUT only after they have passed the object on, so
	// uploads are bounded by the timeout of their client alone.
	uploadTransport = newTransport(0)
)

// methodTransport gives only uploads unlimited time to answer: a hanging DELETE
// would otherwise block other storage changes along with it.
type methodTransport struct{}

func (methodTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	if request.Method == http.MethodPut {
		return uploadTransport.RoundTrip(request)
	}
	return defaultTransport.RoundTrip(request)
}

func noRedirect(*http.Request, []*http.Request) error {
	return http.ErrUseLastResponse
}

var mediaClient = &http.Client{
	CheckRedirect: noRedirect,
	Transport:     defaultTransport,
}

// ValidatePath rejects NUL bytes and any ".." path segment before normalization.
// An empty normalized path is returned as "" without error so callers can decide
// whether root paths are permitted (e.g. stat/mkdir) or disallowed (object operations).
func ValidatePath(raw string) (string, error) {
	if strings.ContainsRune(raw, 0) {
		return "", storageobject.ErrInvalidPath
	}
	slashed := strings.ReplaceAll(raw, `\`, "/")
	parts := strings.Split(slashed, "/")
	cleanParts := make([]string, 0, len(parts))
	for _, part := range parts {
		if part == ".." {
			return "", storageobject.ErrInvalidPath
		}
		if part != "" && part != "." {
			cleanParts = append(cleanParts, part)
		}
	}
	return strings.Join(cleanParts, "/"), nil
}

func validateObjectPath(raw string) (string, error) {
	clean, err := ValidatePath(raw)
	if err != nil {
		return "", err
	}
	if clean == "" {
		return "", storageobject.ErrInvalidPath
	}
	return clean, nil
}

// DrainAndClose reads a short rest of body so that its connection can be reused.
func DrainAndClose(body io.ReadCloser) {
	if body == nil {
		return
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(body, 64*1024))
	_ = body.Close()
}

func (c *WebDAVClient) objectURL(cleanPath string) string {
	u, err := url.Parse(c.config.BaseURL)
	if err != nil {
		return ""
	}
	u.Path = strings.TrimRight(u.Path, "/") + "/" + cleanPath
	u.RawPath = ""
	return u.String()
}

func (c *WebDAVClient) setBasicAuth(req *http.Request) {
	if c.config.Username != "" {
		req.SetBasicAuth(c.config.Username, c.config.Password)
	}
}

// 创建WebDAV客户端
func Client(cfg Config) *WebDAVClient {
	if cfg.Timeout == 0 {
		cfg.Timeout = 30 * time.Second
	}
	if cfg.BaseURL != "" && !strings.HasSuffix(cfg.BaseURL, "/") {
		cfg.BaseURL += "/"
	}
	return &WebDAVClient{
		config: cfg,
		httpClient: &http.Client{
			Timeout:       cfg.Timeout,
			CheckRedirect: noRedirect,
			Transport:     methodTransport{},
		},
	}
}

// WebDAVStat 检查路径是否存在
func (c *WebDAVClient) WebDAVStat(ctx context.Context, rawPath string) (bool, error) {
	cleanPath, err := ValidatePath(rawPath)
	if err != nil {
		return false, err
	}
	fullURL := c.objectURL(cleanPath)

	req, err := http.NewRequestWithContext(ctx, "PROPFIND", fullURL, nil)
	if err != nil {
		return false, fmt.Errorf("构建请求失败：%w", err)
	}

	c.setBasicAuth(req)
	req.Header.Set("Depth", "0")
	req.Header.Set("User-Agent", "OneIMG/3.0")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return false, fmt.Errorf("请求失败：%w", err)
	}
	defer DrainAndClose(resp.Body)

	switch resp.StatusCode {
	case 207:
		return true, nil
	case 404:
		return false, nil
	default:
		return false, StatusError(resp.StatusCode)
	}
}

// WebDAVMkdirAll 递归创建目录
func (c *WebDAVClient) WebDAVMkdirAll(ctx context.Context, dirPath string) error {
	cleanDir, err := ValidatePath(dirPath)
	if err != nil {
		return err
	}
	if cleanDir == "" {
		return nil
	}
	if _, known := c.knownDirs.Load(cleanDir); known {
		return nil
	}

	parts := strings.Split(cleanDir, "/")
	currentPath := ""
	for _, part := range parts {
		if part == "" {
			continue
		}
		if currentPath == "" {
			currentPath = part
		} else {
			currentPath += "/" + part
		}

		exists, err := c.WebDAVStat(ctx, currentPath)
		if err != nil {
			return fmt.Errorf("检查目录 %s 失败：%w", currentPath, err)
		}
		if exists {
			continue
		}

		fullURL := c.objectURL(currentPath)
		req, err := http.NewRequestWithContext(ctx, "MKCOL", fullURL, nil)
		if err != nil {
			return fmt.Errorf("构建创建目录请求失败：%w", err)
		}
		c.setBasicAuth(req)

		resp, err := c.httpClient.Do(req)
		if err != nil {
			return fmt.Errorf("创建目录 %s 失败：%w", currentPath, err)
		}
		statusCode := resp.StatusCode
		DrainAndClose(resp.Body)

		// 兼容更多状态码：201=创建成功，405=已存在，204=无内容（部分服务器返回）
		if statusCode != 201 && statusCode != 405 && statusCode != 204 {
			return fmt.Errorf("创建目录 %s 失败：%w", currentPath, StatusError(statusCode))
		}
		log.Printf("目录 %s 创建成功", currentPath)
	}
	c.knownDirs.Store(cleanDir, struct{}{})
	return nil
}

// WebDAVCreate stores body at rawPath only if nothing is there yet.
func (c *WebDAVClient) WebDAVCreate(ctx context.Context, rawPath string, body io.Reader) error {
	cleanPath, err := validateObjectPath(rawPath)
	if err != nil {
		return err
	}
	dir := path.Dir(cleanPath)
	if dir != "." && dir != "" {
		if err := c.WebDAVMkdirAll(ctx, dir); err != nil {
			return err
		}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, c.objectURL(cleanPath), body)
	if err != nil {
		return err
	}
	c.setBasicAuth(req)
	req.Header.Set("If-None-Match", "*")
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("%w: %w", storageobject.ErrOutcomeUncertain, err)
	}
	defer DrainAndClose(resp.Body)
	switch resp.StatusCode {
	case http.StatusCreated:
		return nil
	case http.StatusPreconditionFailed:
		return storageobject.ErrConflict
	case http.StatusOK, http.StatusNoContent:
		return errors.Join(storageobject.ErrConditionalUnsupported, storageobject.ErrOutcomeUncertain)
	default:
		err := fmt.Errorf("conditional WebDAV create failed: %w", StatusError(resp.StatusCode))
		// A gateway can report 5xx after the backend has already stored the object.
		if resp.StatusCode >= http.StatusInternalServerError {
			return errors.Join(storageobject.ErrOutcomeUncertain, err)
		}
		return err
	}
}

// WebDAVDelete 删除文件/目录
func (c *WebDAVClient) WebDAVDelete(ctx context.Context, rawPath string) error {
	cleanPath, err := validateObjectPath(rawPath)
	if err != nil {
		return err
	}
	fullURL := c.objectURL(cleanPath)

	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, fullURL, nil)
	if err != nil {
		return fmt.Errorf("构建删除请求失败：%w", err)
	}
	c.setBasicAuth(req)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("删除失败：%w", err)
	}
	defer DrainAndClose(resp.Body)

	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return nil
	}
	if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusGone {
		if err := c.verifyRoot(ctx); err != nil {
			return err
		}
		return storageobject.ErrNotFound
	}
	return fmt.Errorf("删除失败：%w", StatusError(resp.StatusCode))
}

// WebDAVExists returns an error when the server shows neither the object nor its absence.
func (c *WebDAVClient) WebDAVExists(ctx context.Context, rawPath string) (bool, error) {
	cleanPath, err := validateObjectPath(rawPath)
	if err != nil {
		return false, err
	}
	exists, err := c.WebDAVStat(ctx, cleanPath)
	if exists || err != nil {
		return exists, err
	}
	return false, c.verifyRoot(ctx)
}

// verifyRoot tells a missing object from a base URL that leads nowhere. It checks
// the root because servers can drop a collection with its last object.
func (c *WebDAVClient) verifyRoot(ctx context.Context) error {
	const root = ""
	if _, known := c.knownDirs.Load(root); known {
		return nil
	}
	exists, err := c.WebDAVStat(ctx, root)
	if err == nil && !exists {
		err = StatusError(http.StatusNotFound)
	}
	var status StatusError
	if errors.As(err, &status) {
		return fmt.Errorf("%w: %w", storageobject.ErrAbsenceUnproven, err)
	}
	if err != nil {
		return fmt.Errorf("cannot establish WebDAV object absence: %w", err)
	}
	c.knownDirs.Store(root, struct{}{})
	return nil
}

// WebDAVMedia bounds connection/header waits but leaves streaming lifetime to the request context.
func (c *WebDAVClient) WebDAVMedia(ctx context.Context, rawPath, method, byteRange, ifRange, ifNoneMatch, ifModifiedSince string) (*http.Response, error) {
	if method != http.MethodGet && method != http.MethodHead {
		return nil, errors.New("public media is read-only")
	}
	cleanPath, err := validateObjectPath(rawPath)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, method, c.objectURL(cleanPath), nil)
	if err != nil {
		return nil, err
	}
	c.setBasicAuth(req)
	req.Header.Set("Accept-Encoding", "identity")
	if ifNoneMatch != "" {
		req.Header.Set("If-None-Match", ifNoneMatch)
	}
	if ifModifiedSince != "" {
		req.Header.Set("If-Modified-Since", ifModifiedSince)
	}
	if byteRange != "" {
		req.Header.Set("Range", byteRange)
		if ifRange != "" {
			req.Header.Set("If-Range", ifRange)
		}
	}
	return mediaClient.Do(req)
}
