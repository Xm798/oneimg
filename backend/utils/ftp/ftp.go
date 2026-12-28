package ftp

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"log"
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
	listing, err := f.list(client, path.Dir(cleanPath))
	if err != nil {
		return fmt.Errorf("cannot establish FTP object absence: %w", err)
	}
	// An empty listing is what a new directory looks like.
	exists, err := listing.contains(path.Base(cleanPath))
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
	// listingCopy receives the raw data of the listing in progress.
	listingCopy *bytes.Buffer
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
			return &requestConn{Conn: connection, stop: stop, copy: f.listingCopy}, nil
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
		err = f.verifyAbsent(client, cleanPath, err)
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

// Exists returns an error when the server shows neither the file nor its absence.
func (f *FTPUtil) Exists(ctx context.Context, remotePath string) (bool, error) {
	cleanPath, err := ValidateObjectPath(remotePath)
	if err != nil {
		return false, err
	}
	f.SetContext(ctx)
	client, err := f.GetClient()
	if err != nil {
		return false, err
	}
	defer f.WatchControl(ctx)()
	return f.exists(client, cleanPath)
}

// verifyAbsent returns storageobject.ErrNotFound when the server shows that
// remotePath does not exist, and refusal when a DELE failed for another reason.
// A 550 reply means both "no such file" and "permission denied".
func (f *FTPUtil) verifyAbsent(client *ftp.ServerConn, remotePath string, refusal error) error {
	var reply *textproto.Error
	if !errors.As(refusal, &reply) || reply.Code != ftp.StatusFileUnavailable {
		return refusal
	}
	exists, err := f.exists(client, remotePath)
	if err != nil {
		return err
	}
	if exists {
		return refusal
	}
	return storageobject.ErrNotFound
}

func (f *FTPUtil) exists(client *ftp.ServerConn, remotePath string) (bool, error) {
	_, err := client.FileSize(remotePath)
	if err == nil {
		return true, nil
	}
	var reply *textproto.Error
	if !errors.As(err, &reply) {
		return false, err
	}
	// Servers also refuse SIZE for existing files, or do not implement it.
	exists, err := f.listed(client, remotePath, true)
	if err != nil {
		return false, fmt.Errorf("cannot establish FTP object absence: %w", err)
	}
	return exists, nil
}

var (
	errListingInconclusive = fmt.Errorf("%w: the directory listing is empty, unreadable or incomplete", storageobject.ErrAbsenceUnproven)
	errListingUnparsed     = errors.New("the directory listing shows the name in a line that cannot be parsed")
)

// listed reports whether remotePath exists according to the listings of the
// directories above it. Servers can answer LIST of an unreadable or missing
// directory with an empty success, so a name counts as absent only when a listing
// shows other entries in its place. In the empty directory of a file itself, a probe
// can be that entry.
func (f *FTPUtil) listed(client *ftp.ServerConn, remotePath string, isFile bool) (bool, error) {
	dir, name := path.Dir(remotePath), path.Base(remotePath)
	listing, listErr := f.list(client, dir)
	var reply *textproto.Error
	if listErr != nil && !errors.As(listErr, &reply) {
		return false, listErr
	}
	if exists, err := listing.contains(name); exists || err != nil {
		return exists, err
	}
	if len(listing.names) > 0 && listsReliably(name) {
		return false, nil
	}
	if len(listing.names) == 0 {
		if dir == "." {
			return false, errListingInconclusive
		}
		if exists, err := f.listed(client, dir, false); !exists || err != nil {
			return false, err
		}
		// An empty directory at the top or above the file's own can be the mount point
		// of a missing volume, where a new file would prove nothing about the old ones.
		if listErr != nil || !isFile || !strings.Contains(dir, "/") {
			return false, errListingInconclusive
		}
	}
	return f.listedBesideProbe(client, remotePath)
}

// listsReliably reports whether servers show name unchanged. They commonly hide
// names with a leading dot and convert characters outside of ASCII.
func listsReliably(name string) bool {
	return !strings.HasPrefix(name, ".") && !strings.ContainsFunc(name, func(r rune) bool { return r < ' ' || r > '~' })
}

// listedBesideProbe settles an inconclusive listing, such as that of a directory
// that lost its last file, by adding a file with a similar name for a moment.
func (f *FTPUtil) listedBesideProbe(client *ftp.ServerConn, remotePath string) (bool, error) {
	probe := remotePath + "." + strings.ToLower(rand.Text()[:10]) + ".tmp"
	storeErr := client.Stor(probe, strings.NewReader("oneimg"))
	var listing dirListing
	var listErr error
	if storeErr == nil {
		listing, listErr = f.list(client, path.Dir(remotePath))
	}
	// A failed STOR can leave a partial file.
	if err := client.Delete(probe); err != nil && storeErr == nil {
		log.Printf("FTP 探测文件清理失败，可手动删除 key=%q", probe)
	}
	if err := cmp.Or(storeErr, listErr); err != nil {
		var reply *textproto.Error
		if !errors.As(err, &reply) {
			return false, err
		}
		return false, fmt.Errorf("%w: %w", errListingInconclusive, err)
	}
	if exists, err := listing.contains(path.Base(remotePath)); exists || err != nil {
		return exists, err
	}
	if !slices.Contains(listing.names, path.Base(probe)) {
		return false, errListingInconclusive
	}
	return false, nil
}

// dirListing holds the names in a directory, and the lines without one, because the
// FTP library drops those that it cannot parse.
type dirListing struct {
	names    []string
	unparsed []string
}

func (f *FTPUtil) list(client *ftp.ServerConn, dir string) (dirListing, error) {
	var raw bytes.Buffer
	f.listingCopy = &raw
	entries, err := client.List(dir)
	f.listingCopy = nil
	if err != nil {
		return dirListing{}, err
	}
	listing := dirListing{unparsed: unparsedLines(raw.String(), entries)}
	for _, entry := range entries {
		if name := path.Base(entry.Name); name != "." && name != ".." {
			listing.names = append(listing.names, name)
		}
	}
	return listing, nil
}

// unparsedLines returns the lines of a listing that are not certain to have produced
// one of entries, which the library returns in the order of their lines.
func unparsedLines(raw string, entries []*ftp.Entry) []string {
	lines := strings.Split(strings.ReplaceAll(raw, "\r\n", "\n"), "\n")
	produced := func(line string, entry *ftp.Entry) bool {
		name := entry.Name
		if entry.Target != "" {
			name += " -> " + entry.Target
		}
		return strings.HasSuffix(line, " "+name)
	}
	latest := make([]int, len(entries))
	line := len(lines) - 1
	for i, entry := range slices.Backward(entries) {
		for line >= 0 && !produced(lines[line], entry) {
			line--
		}
		latest[i] = line
		line--
	}
	// An entry whose earliest and latest possible lines agree has only that line.
	parsed := make(map[int]bool, len(entries))
	line = 0
	for i, entry := range entries {
		for line < len(lines) && !produced(lines[line], entry) {
			line++
		}
		if line == latest[i] {
			parsed[line] = true
		}
		line++
	}
	var unparsed []string
	for i, text := range lines {
		// "total 12" is the header of ls and describes no entry.
		if !parsed[i] && !strings.HasPrefix(text, "total ") {
			unparsed = append(unparsed, text)
		}
	}
	return unparsed
}

// contains ignores case, as some servers do. It returns an error when name
// appears only in a line that could not be parsed.
func (l dirListing) contains(name string) (bool, error) {
	if slices.ContainsFunc(l.names, func(entry string) bool { return strings.EqualFold(entry, name) }) {
		return true, nil
	}
	if slices.ContainsFunc(l.unparsed, func(line string) bool { return strings.Contains(line, name) }) {
		return false, errListingUnparsed
	}
	return false, nil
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
	copy *bytes.Buffer
}

func (c *requestConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	if c.copy != nil {
		c.copy.Write(p[:n])
	}
	return n, err
}

func (c *requestConn) Close() error { c.stop(); return c.Conn.Close() }
