package ftp

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/textproto"
	"oneimg/backend/utils/storageobject"
	"path"
	"slices"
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
	if err := f.makeDirRecursive(client, path.Dir(cleanPath)); err != nil {
		return err
	}
	exists, err := listed(client, cleanPath)
	if err != nil {
		return fmt.Errorf("cannot establish FTP object absence: %w", err)
	}
	if exists {
		return storageobject.ErrConflict
	}
	if err := client.Stor(cleanPath, body); err != nil {
		return fmt.Errorf("%w: %w", storageobject.ErrOutcomeUncertain, err)
	}
	return nil
}

// FTPUtil FTP工具类
type FTPUtil struct {
	config      FTPConfig
	ctxMu       sync.Mutex
	conn        *ftp.ServerConn
	controlConn net.Conn
	// knownDirs holds directories that exist, so that a batch creates each one once.
	knownDirs map[string]bool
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
		config:    config,
		knownDirs: map[string]bool{},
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

// DeleteImageContext returns storageobject.ErrNotFound when the file is already absent.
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
		err = verifyAbsent(client, cleanPath, err)
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		if errors.Is(err, storageobject.ErrNotFound) {
			return err
		}
		return fmt.Errorf("删除图片失败: %w", err)
	}

	return nil
}

// verifyAbsent returns storageobject.ErrNotFound when the server shows that
// remotePath does not exist, and refusal when a DELE failed for another reason.
// A 550 reply means both "no such file" and "permission denied".
func verifyAbsent(client *ftp.ServerConn, remotePath string, refusal error) error {
	var reply *textproto.Error
	if !errors.As(refusal, &reply) || reply.Code != ftp.StatusFileUnavailable {
		return refusal
	}
	_, err := client.FileSize(remotePath)
	if err == nil {
		return refusal
	}
	if !errors.As(err, &reply) {
		return err
	}
	// Servers also refuse SIZE for existing files, or do not implement it.
	found, err := listed(client, remotePath)
	if err != nil {
		return fmt.Errorf("cannot establish FTP object absence: %w", err)
	}
	if found {
		return refusal
	}
	return storageobject.ErrNotFound
}

func listed(client *ftp.ServerConn, remotePath string) (bool, error) {
	entries, err := client.List(path.Dir(remotePath))
	if err != nil {
		return false, err
	}
	name := path.Base(remotePath)
	return slices.ContainsFunc(entries, func(entry *ftp.Entry) bool { return entry.Name == name }), nil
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
	if dir == "/" || dir == "." || dir == "" || f.knownDirs[dir] {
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
	f.knownDirs[dir] = true
	return nil
}

// requestConn stops its cancellation callback when the FTP library closes a connection.
type requestConn struct {
	net.Conn
	stop func() bool
}

func (c *requestConn) Close() error { c.stop(); return c.Conn.Close() }
