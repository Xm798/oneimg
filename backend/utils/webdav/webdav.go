package webdav

import (
	"bytes"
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
	"strconv"
	"strings"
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
}

var sharedTransport = &http.Transport{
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
}

func noRedirect(*http.Request, []*http.Request) error {
	return http.ErrUseLastResponse
}

var mediaClient = &http.Client{
	CheckRedirect: noRedirect,
	Transport:     sharedTransport,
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

func drainAndClose(body io.ReadCloser) {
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
			Transport:     sharedTransport,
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
	defer drainAndClose(resp.Body)

	switch resp.StatusCode {
	case 207:
		return true, nil
	case 404:
		return false, nil
	case 401:
		return false, errors.New("认证失败：用户名或密码错误")
	case 403:
		return false, errors.New("权限不足：无访问该路径的权限")
	case 500:
		return false, fmt.Errorf("服务器内部错误（可能是路径格式错误）：%s", cleanPath)
	default:
		return false, fmt.Errorf("未知错误，状态码：%d", resp.StatusCode)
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
		drainAndClose(resp.Body)

		log.Printf("创建目录 %s 响应状态码：%d", currentPath, statusCode)

		// 兼容更多状态码：201=创建成功，405=已存在，204=无内容（部分服务器返回）
		if statusCode != 201 && statusCode != 405 && statusCode != 204 {
			return fmt.Errorf("创建目录 %s 失败，状态码：%d", currentPath, statusCode)
		}
		log.Printf("目录 %s 创建成功", currentPath)
	}
	return nil
}

// WebDAVUpload 上传文件（入参为io.Reader，兼容所有流类型）
func (c *WebDAVClient) WebDAVUpload(ctx context.Context, remotePath string, file io.Reader) error {
	cleanRemotePath, err := validateObjectPath(remotePath)
	if err != nil {
		return err
	}
	dirPath := path.Dir(cleanRemotePath)
	if dirPath == "." {
		dirPath = ""
	}

	if dirPath != "" {
		if err := c.WebDAVMkdirAll(ctx, dirPath); err != nil {
			return fmt.Errorf("创建文件目录失败：%w", err)
		}
	}

	fileBytes, err := io.ReadAll(file)
	if err != nil {
		return fmt.Errorf("读取上传文件内容失败：%w", err)
	}
	fileSize := int64(len(fileBytes))
	if fileSize == 0 {
		return errors.New("上传文件内容为空")
	}

	fullURL := c.objectURL(cleanRemotePath)
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, fullURL, bytes.NewReader(fileBytes))
	if err != nil {
		return fmt.Errorf("构建上传请求失败：%w", err)
	}

	c.setBasicAuth(req)
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set("Content-Length", strconv.FormatInt(fileSize, 10))
	req.Header.Set("User-Agent", "OneIMG/3.0")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("上传失败：%w", err)
	}
	defer drainAndClose(resp.Body)

	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		log.Printf("文件 %s 上传成功", cleanRemotePath)
		return nil
	}
	return fmt.Errorf("上传失败，状态码：%d", resp.StatusCode)
}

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
		return storageobject.ErrOutcomeUncertain
	}
	defer drainAndClose(resp.Body)
	switch resp.StatusCode {
	case http.StatusCreated:
		return nil
	case http.StatusPreconditionFailed:
		return storageobject.ErrConflict
	case http.StatusOK, http.StatusNoContent:
		return errors.Join(storageobject.ErrConditionalUnsupported, storageobject.ErrOutcomeUncertain)
	default:
		err := fmt.Errorf("conditional WebDAV create failed: status %d", resp.StatusCode)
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
	defer drainAndClose(resp.Body)

	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return nil
	}
	if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusGone {
		return storageobject.ErrNotFound
	}
	return fmt.Errorf("删除失败，状态码：%d", resp.StatusCode)
}

// WebDAVMedia bounds connection/header waits but leaves streaming lifetime to the request context.
func (c *WebDAVClient) WebDAVMedia(ctx context.Context, rawPath, method, byteRange, ifRange string, validators ...string) (*http.Response, error) {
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
	if len(validators) > 0 && validators[0] != "" {
		req.Header.Set("If-None-Match", validators[0])
	}
	if len(validators) > 1 && validators[1] != "" {
		req.Header.Set("If-Modified-Since", validators[1])
	}
	if byteRange != "" {
		req.Header.Set("Range", byteRange)
		if ifRange != "" {
			req.Header.Set("If-Range", ifRange)
		}
	}
	return mediaClient.Do(req)
}
