package ftp

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/textproto"
	"oneimg/backend/utils/storageobject"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jlaffaye/ftp"
)

// FTP keys are relative to the login directory in every object lifecycle operation.
func ObjectPath(key string) string {
	return path.Clean(strings.TrimLeft(strings.ReplaceAll(key, `\`, "/"), "/"))
}

// ValidateObjectPath rejects NUL bytes, empty/root keys, and any ".." path segment
// before normalization, returning a login-relative POSIX path.
func ValidateObjectPath(key string) (string, error) {
	if strings.TrimSpace(key) == "" || strings.ContainsRune(key, 0) {
		return "", storageobject.ErrInvalidPath
	}
	slashed := strings.ReplaceAll(key, `\`, "/")
	for _, seg := range strings.Split(slashed, "/") {
		if seg == ".." {
			return "", storageobject.ErrInvalidPath
		}
	}
	trimmed := strings.TrimLeft(slashed, "/")
	if trimmed == "" {
		return "", storageobject.ErrInvalidPath
	}
	clean := path.Clean(trimmed)
	if clean == "" || clean == "." || clean == ".." || strings.HasPrefix(clean, "../") {
		return "", storageobject.ErrInvalidPath
	}
	return clean, nil
}

func dialAddress(host string, port int) string {
	trimmed := strings.TrimSuffix(strings.TrimPrefix(strings.TrimSpace(host), "["), "]")
	return net.JoinHostPort(trimmed, strconv.Itoa(port))
}

// FTPConfig FTP 配置结构体
type FTPConfig struct {
	Context  context.Context // Optional request lifetime for control and data connections.
	Host     string          // FTP服务器地址（如 192.168.1.100）
	Port     int             // FTP端口（默认21）
	User     string          // 用户名
	Password string          // 密码
	Timeout  int             // 连接超时时间（秒，默认5）
}

// FTP has no atomic create-if-absent. Fail closed when listing cannot establish absence.
func (f *FTPUtil) UploadCreate(ctx context.Context, rawPath string, body io.Reader) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	cleanPath, err := ValidateObjectPath(rawPath)
	if err != nil {
		return err
	}
	f.SetContext(ctx)
	client, err := f.GetClient()
	if err != nil {
		return err
	}
	defer f.WatchControl(ctx)()
	dir := path.Dir(cleanPath)
	if err := f.makeDirRecursive(client, dir); err != nil {
		return err
	}
	entries, err := client.List(dir)
	if err != nil {
		return errors.New("cannot establish FTP object absence")
	}
	base := path.Base(cleanPath)
	for _, entry := range entries {
		if entry.Name == base {
			return storageobject.ErrConflict
		}
	}
	if err := client.Stor(cleanPath, body); err != nil {
		return storageobject.ErrOutcomeUncertain
	}
	return nil
}

// FTPUtil FTP工具类
type FTPUtil struct {
	config      FTPConfig
	ctxMu       sync.Mutex
	conn        *ftp.ServerConn // FTP连接实例
	controlConn net.Conn
}

// NewFTPUtil 初始化FTP工具类
func NewFTPUtil(config FTPConfig) *FTPUtil {
	if config.Port == 0 {
		config.Port = 21
	}
	if config.Timeout == 0 {
		config.Timeout = 5
	}

	return &FTPUtil{
		config: config,
	}
}

// SetContext updates the request context used for subsequent dials/operations.
func (f *FTPUtil) SetContext(ctx context.Context) {
	f.ctxMu.Lock()
	f.config.Context = ctx
	f.ctxMu.Unlock()
}

func (f *FTPUtil) currentContext() context.Context {
	f.ctxMu.Lock()
	ctx := f.config.Context
	f.ctxMu.Unlock()
	if ctx == nil {
		return context.Background()
	}
	return ctx
}

// WatchControl binds ctx cancellation to the live control connection for the
// duration of a single operation. The returned cleanup unregisters the watcher
// before a caller's defer cancel() can tear down the pooled connection, and
// drops the cached connection if ctx actually cancelled it.
func (f *FTPUtil) WatchControl(ctx context.Context) func() {
	if ctx == nil || ctx.Done() == nil || f.controlConn == nil {
		return func() {}
	}
	conn := f.controlConn
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	return func() {
		if !stop() {
			f.conn = nil
			f.controlConn = nil
		}
	}
}

// GetClient 获取FTP客户端连接（复用已有连接，断开则重连）
func (f *FTPUtil) GetClient() (*ftp.ServerConn, error) {
	dialCtx := f.currentContext()
	if err := dialCtx.Err(); err != nil {
		return nil, err
	}
	if f.conn != nil {
		stop := f.WatchControl(dialCtx)
		err := f.conn.NoOp()
		stop()
		if err == nil {
			return f.conn, nil
		}
		if f.conn != nil {
			_ = f.conn.Quit()
			f.conn = nil
			f.controlConn = nil
		}
	}

	addr := dialAddress(f.config.Host, f.config.Port)

	dialer := &net.Dialer{Timeout: time.Duration(f.config.Timeout) * time.Second}
	var controlConn net.Conn
	var stopControlDial func() bool
	conn, err := ftp.Dial(addr,
		ftp.DialWithTimeout(time.Duration(f.config.Timeout)*time.Second),
		ftp.DialWithDialFunc(func(network, address string) (net.Conn, error) {
			opCtx := f.currentContext()
			connection, err := dialer.DialContext(opCtx, network, address)
			if err != nil {
				return nil, err
			}
			if controlConn == nil {
				controlConn = connection
				if opCtx.Done() != nil {
					stopControlDial = context.AfterFunc(opCtx, func() { _ = connection.Close() })
				}
				return connection, nil
			}
			stop := context.AfterFunc(opCtx, func() { _ = connection.Close() })
			return &requestConn{Conn: connection, stop: stop}, nil
		}),
	)
	if err != nil {
		if stopControlDial != nil {
			stopControlDial()
		}
		return nil, fmt.Errorf("FTP连接失败: %w", err)
	}

	if err := conn.Login(f.config.User, f.config.Password); err != nil {
		if stopControlDial != nil {
			stopControlDial()
		}
		_ = conn.Quit()
		return nil, fmt.Errorf("FTP登录失败: %w", err)
	}
	if stopControlDial != nil && !stopControlDial() {
		_ = conn.Quit()
		if ctxErr := dialCtx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		return nil, fmt.Errorf("FTP连接已取消")
	}

	f.conn = conn
	f.controlConn = controlConn
	return conn, nil
}

// UploadImage 上传图片到FTP服务器
// remotePath: 远程文件路径（如 /uploads/2025/01/test.webp）
// imgBytes: 图片字节流
// contentType: 图片MIME类型（可选，仅日志用）
func (f *FTPUtil) UploadImage(remotePath string, imgBytes []byte, contentType string) error {
	cleanPath, err := ValidateObjectPath(remotePath)
	if err != nil {
		return err
	}
	client, err := f.GetClient()
	if err != nil {
		return err
	}
	defer f.WatchControl(f.currentContext())()

	remoteDir := path.Dir(cleanPath)
	if err := f.makeDirRecursive(client, remoteDir); err != nil {
		return fmt.Errorf("创建远程目录失败: %w", err)
	}

	reader := bytes.NewReader(imgBytes)
	if err := client.Stor(cleanPath, reader); err != nil {
		return fmt.Errorf("上传图片失败: %w", err)
	}

	return nil
}

// DeleteImage 删除FTP服务器上的图片
// remotePath: 远程文件路径
func (f *FTPUtil) DeleteImage(remotePath string) error {
	return f.DeleteImageContext(context.Background(), remotePath)
}

// DeleteImageContext 使用指定上下文删除FTP服务器上的图片。
func (f *FTPUtil) DeleteImageContext(ctx context.Context, remotePath string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	cleanPath, err := ValidateObjectPath(remotePath)
	if err != nil {
		return err
	}
	f.SetContext(ctx)
	client, err := f.GetClient()
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		return err
	}
	defer f.WatchControl(ctx)()

	if err := client.Delete(cleanPath); err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		return classifyFTPDeleteError(ctx, client, cleanPath, err)
	}

	return nil
}

func classifyFTPDeleteError(ctx context.Context, client *ftp.ServerConn, remotePath string, err error) error {
	msg := strings.ToLower(err.Error())
	var protoErr *textproto.Error
	hasProto := errors.As(err, &protoErr)

	if (hasProto && protoErr.Code == 530) || strings.Contains(msg, "530") ||
		containsAny(msg, "permission", "denied", "forbidden", "access", "read-only", "readonly") {
		return fmt.Errorf("删除图片失败: %w", err)
	}
	if containsAny(msg, "no such file", "not found", "does not exist", "doesn't exist", "cannot find") {
		return storageobject.ErrNotFound
	}
	if (hasProto && protoErr.Code == 550) || strings.Contains(msg, "550") {
		if _, sizeErr := client.FileSize(remotePath); sizeErr == nil {
			return fmt.Errorf("删除图片失败: %w", err)
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		return storageobject.ErrNotFound
	}
	return fmt.Errorf("删除图片失败: %w", err)
}

func containsAny(value string, needles ...string) bool {
	for _, needle := range needles {
		if strings.Contains(value, needle) {
			return true
		}
	}
	return false
}

// Close 关闭FTP连接
func (f *FTPUtil) Close() error {
	if f.conn != nil {
		err := f.conn.Quit()
		f.conn = nil
		f.controlConn = nil
		return err
	}
	return nil
}

// makeDirRecursive 递归创建FTP目录
func (f *FTPUtil) makeDirRecursive(client *ftp.ServerConn, dir string) error {
	if dir == "/" || dir == "." || dir == "" {
		return nil
	}

	dir = strings.ReplaceAll(dir, `\`, "/")
	dirs := strings.Split(strings.Trim(dir, "/"), "/")
	currentPath := ""

	for _, d := range dirs {
		if d == "" {
			continue
		}

		if currentPath == "" {
			currentPath = d
		} else {
			currentPath = fmt.Sprintf("%s/%s", currentPath, d)
		}

		err := client.MakeDir(currentPath)
		if err != nil {
			errMsg := strings.ToLower(err.Error())
			if strings.Contains(errMsg, "550") || strings.Contains(errMsg, "already exists") {
				continue
			}
			if strings.Contains(errMsg, "553") {
				return fmt.Errorf("目录名被服务器禁止（%s）：%w", currentPath, err)
			}
			return fmt.Errorf("创建目录 %s 失败: %w", currentPath, err)
		}
	}

	return nil
}

// requestConn stops its cancellation callback when the FTP library closes a connection.
type requestConn struct {
	net.Conn
	stop func() bool
}

func (c *requestConn) Close() error { c.stop(); return c.Conn.Close() }
