package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"image"
	"image/png"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"net/textproto"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"oneimg/backend/config"
	"oneimg/backend/database"
	"oneimg/backend/models"
	"oneimg/backend/services"
)

const runMainEnv = "ONEIMG_TEST_RUN_MAIN"

// TestMain lets tests run the real main() in a child process, where it can exit and receive signals.
func TestMain(m *testing.M) {
	if os.Getenv(runMainEnv) == "1" {
		main()
		os.Exit(0)
	}
	os.Exit(m.Run())
}

type pipeAddr string

func (a pipeAddr) Network() string { return "pipe" }
func (a pipeAddr) String() string  { return string(a) }

type pipeListener struct {
	ch     chan net.Conn
	closed chan struct{}
	once   sync.Once
}

func newPipeListener() *pipeListener {
	return &pipeListener{
		ch:     make(chan net.Conn, 16),
		closed: make(chan struct{}),
	}
}

func (l *pipeListener) Accept() (net.Conn, error) {
	select {
	case conn := <-l.ch:
		return conn, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}

func (l *pipeListener) Close() error {
	l.once.Do(func() { close(l.closed) })
	return nil
}

func (l *pipeListener) Addr() net.Addr { return pipeAddr("in-memory") }

func (l *pipeListener) DialContext(ctx context.Context, _, _ string) (net.Conn, error) {
	client, server := net.Pipe()
	select {
	case <-l.closed:
		_ = client.Close()
		_ = server.Close()
		return nil, net.ErrClosed
	case <-ctx.Done():
		_ = client.Close()
		_ = server.Close()
		return nil, ctx.Err()
	case l.ch <- server:
		return client, nil
	}
}

func TestNewHTTPServerConfiguresSafeTimeouts(t *testing.T) {
	srv := newHTTPServer(":8080", http.NotFoundHandler())
	if srv.Addr != ":8080" {
		t.Fatalf("Addr = %q, want :8080", srv.Addr)
	}
	if srv.ReadHeaderTimeout <= 0 {
		t.Fatalf("ReadHeaderTimeout = %v, want > 0", srv.ReadHeaderTimeout)
	}
	if srv.IdleTimeout <= 0 {
		t.Fatalf("IdleTimeout = %v, want > 0", srv.IdleTimeout)
	}
	if srv.WriteTimeout != 0 {
		t.Fatalf("WriteTimeout = %v, want 0 (streaming uploads/proxy)", srv.WriteTimeout)
	}
	if srv.ReadTimeout != 0 {
		t.Fatalf("ReadTimeout = %v, want 0 (streaming uploads)", srv.ReadTimeout)
	}
}

func TestHTTPServerReadHeaderTimeoutDisconnectsSlowClient(t *testing.T) {
	ln := newPipeListener()
	defer ln.Close()

	srv := newHTTPServer("", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	srv.ReadHeaderTimeout = 50 * time.Millisecond

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := make(chan error, 1)
	go func() {
		done <- serveGracefully(ctx, srv, ln, shutdownTimes{2 * time.Second, time.Second}, func() error { return nil })
	}()

	conn, err := ln.DialContext(context.Background(), "pipe", "in-memory")
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	// The blank line that ends the headers is missing.
	if _, err := conn.Write([]byte("GET / HTTP/1.1\r\nHost: localhost\r\n")); err != nil {
		t.Fatal(err)
	}

	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	buf := make([]byte, 64)
	n, readErr := conn.Read(buf)
	if readErr == nil {
		t.Fatalf("expected slow header connection to be closed, read %d bytes: %q", n, string(buf[:n]))
	}
	var netErr net.Error
	if errors.As(readErr, &netErr) && netErr.Timeout() {
		t.Fatalf("server did not close slow-header connection before deadline: %v", readErr)
	}

	cancel()
	if err := <-done; err != nil {
		t.Fatalf("serveGracefully() = %v", err)
	}
}

func TestServeGracefullyDrainsInFlightRequestBeforeClosingDB(t *testing.T) {
	ln := newPipeListener()
	defer ln.Close()

	entered := make(chan struct{})
	release := make(chan struct{})

	var mu sync.Mutex
	var events []string
	record := func(event string) {
		mu.Lock()
		events = append(events, event)
		mu.Unlock()
	}

	srv := newHTTPServer("", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		close(entered)
		<-release
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "drained")
		record("handler_done")
	}))

	dbClosed := make(chan struct{})
	ctx, cancel := context.WithCancel(context.Background())
	serveDone := make(chan error, 1)
	go func() {
		serveDone <- serveGracefully(ctx, srv, ln, shutdownTimes{5 * time.Second, time.Second}, func() error {
			record("db_closed")
			close(dbClosed)
			return nil
		})
	}()

	client := &http.Client{
		Transport: &http.Transport{
			DialContext:       ln.DialContext,
			DisableKeepAlives: true,
		},
	}

	type respResult struct {
		status int
		body   string
		err    error
	}
	respCh := make(chan respResult, 1)
	go func() {
		resp, err := client.Get("http://in-memory/slow")
		if err != nil {
			respCh <- respResult{err: err}
			return
		}
		defer resp.Body.Close()
		body, readErr := io.ReadAll(resp.Body)
		respCh <- respResult{status: resp.StatusCode, body: string(body), err: readErr}
	}()

	<-entered
	cancel()

	select {
	case <-dbClosed:
		t.Fatal("closeDB called before in-flight request completed")
	case err := <-serveDone:
		t.Fatalf("serveGracefully returned early before in-flight request completed: %v", err)
	case <-time.After(80 * time.Millisecond):
	}

	close(release)

	res := <-respCh
	if res.err != nil || res.status != http.StatusOK || res.body != "drained" {
		t.Fatalf("in-flight response = (%d, %q, %v), want (200, \"drained\", nil)", res.status, res.body, res.err)
	}

	select {
	case err := <-serveDone:
		if err != nil {
			t.Fatalf("serveGracefully() = %v, want nil", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("serveGracefully did not return after in-flight request drained")
	}

	select {
	case <-dbClosed:
	default:
		t.Fatal("closeDB was not called after server shutdown")
	}

	mu.Lock()
	defer mu.Unlock()
	if len(events) != 2 || events[0] != "handler_done" || events[1] != "db_closed" {
		t.Fatalf("shutdown event order = %v, want [handler_done db_closed]", events)
	}
}

func TestServeCancelsRequestsAfterTheGracePeriodAndWaitsForThem(t *testing.T) {
	for _, tc := range []struct {
		name          string
		ignoresCancel bool
		hardWait      time.Duration
	}{
		{"returns after the cancellation", false, 30 * time.Second},
		{"ignores the cancellation", true, 100 * time.Millisecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ln := newPipeListener()
			defer ln.Close()
			entered, release := make(chan struct{}), make(chan struct{})
			defer close(release)
			var returned atomic.Bool
			srv := newHTTPServer("", http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
				close(entered)
				<-r.Context().Done()
				if tc.ignoresCancel {
					<-release
				}
				time.Sleep(50 * time.Millisecond)
				returned.Store(true)
			}))
			returnedBeforeClose := make(chan bool, 1)
			ctx, stop := context.WithCancel(context.Background())
			done := make(chan error, 1)
			go func() {
				done <- serveGracefully(ctx, srv, ln, shutdownTimes{100 * time.Millisecond, tc.hardWait}, func() error {
					returnedBeforeClose <- returned.Load()
					return nil
				})
			}()
			client := &http.Client{Transport: &http.Transport{DialContext: ln.DialContext}}
			go func() {
				if response, err := client.Get("http://in-memory/"); err == nil {
					_ = response.Body.Close()
				}
			}()
			<-entered
			stop()
			select {
			case err := <-done:
				if !errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("serveGracefully() = %v, want context.DeadlineExceeded", err)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("shutdown did not end")
			}
			if got := <-returnedBeforeClose; got == tc.ignoresCancel {
				t.Fatalf("database closed with the handler returned = %v", got)
			}
		})
	}
}

func unsetEnv(t *testing.T, key string) {
	t.Helper()
	// Setenv registers the restore; the dotenv loader only fills variables that are absent.
	t.Setenv(key, "")
	if err := os.Unsetenv(key); err != nil {
		t.Fatal(err)
	}
}

func writeEnvFile(t *testing.T, dir, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(dir, "data"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "data", ".env"), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestCheckHealthFollowsServerPort(t *testing.T) {
	status := http.StatusOK
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/healthz" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.WriteHeader(status)
	}))
	defer srv.Close()
	_, port, err := net.SplitHostPort(srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	const closedPort = "1"

	for _, tc := range []struct {
		name, file, env string
		status          int
		healthy         bool
	}{
		{name: "port from data/.env", file: port, status: http.StatusOK, healthy: true},
		{name: "environment overrides data/.env", file: closedPort, env: port, status: http.StatusOK, healthy: true},
		{name: "environment without a file", env: port, status: http.StatusOK, healthy: true},
		{name: "unavailable server", file: port, status: http.StatusServiceUnavailable},
		{name: "nothing listening", file: closedPort, status: http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			t.Chdir(dir)
			for _, key := range []string{"ONEIMG_ENV_FILE", "PORT", "SERVER_PORT"} {
				unsetEnv(t, key)
			}
			if tc.file != "" {
				writeEnvFile(t, dir, "SERVER_PORT="+tc.file+"\n")
			}
			if tc.env != "" {
				t.Setenv("SERVER_PORT", tc.env)
			}
			status = tc.status
			if err := checkHealth(); (err == nil) != tc.healthy {
				t.Fatalf("checkHealth() = %v, want healthy = %v", err, tc.healthy)
			}
			if tc.file == "" {
				if _, err := os.Stat(filepath.Join(dir, "data")); !os.IsNotExist(err) {
					t.Fatalf("health check created configuration: %v", err)
				}
			}
		})
	}
}

func mainCommand(dir string, args ...string) *exec.Cmd {
	cmd := exec.Command(os.Args[0], args...)
	cmd.Dir = dir
	cmd.Env = []string{runMainEnv + "=1", "PATH=" + os.Getenv("PATH"), "HOME=" + dir, "TMPDIR=" + os.TempDir()}
	return cmd
}

func assertNoWAL(t *testing.T, dbPath string) {
	t.Helper()
	if info, err := os.Stat(dbPath + "-wal"); err == nil && info.Size() > 0 {
		t.Fatalf("WAL holds %d bytes after exit", info.Size())
	} else if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
}

func encodedPNG(t *testing.T, size int) []byte {
	t.Helper()
	var encoded bytes.Buffer
	if err := png.Encode(&encoded, image.NewRGBA(image.Rect(0, 0, size, size))); err != nil {
		t.Fatal(err)
	}
	return encoded.Bytes()
}

func TestInvalidAppURLStopsStartup(t *testing.T) {
	dir := t.TempDir()
	writeEnvFile(t, dir, "APP_URL=127.0.0.1:8080\nSESSION_SECRET=main-test-session\nCONFIG_SECRET=main-test-config-secret\n")
	output, err := mainCommand(dir).CombinedOutput()
	if err == nil || !strings.Contains(string(output), "APP_URL") {
		t.Fatalf("error = %v, output:\n%s", err, output)
	}
	if _, err := os.Stat(filepath.Join(dir, "data", "data.db")); !os.IsNotExist(err) {
		t.Fatalf("database was created before validation: %v", err)
	}
}

func TestSecondSignalEndsTheServerAtOnce(t *testing.T) {
	dir := t.TempDir()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := ln.Addr().String()
	_, port, _ := net.SplitHostPort(address)
	_ = ln.Close()
	writeEnvFile(t, dir, "SERVER_PORT="+port+"\nSESSION_SECRET=main-test-session\nCONFIG_SECRET=main-test-config-secret\n")
	server := mainCommand(dir)
	if err := server.Start(); err != nil {
		t.Fatal(err)
	}
	exited := make(chan error, 1)
	go func() { exited <- server.Wait() }()
	t.Cleanup(func() { _ = server.Process.Kill() })

	var conn net.Conn
	for deadline := time.Now().Add(30 * time.Second); conn == nil; time.Sleep(20 * time.Millisecond) {
		if conn, err = net.Dial("tcp", address); err != nil && time.Now().After(deadline) {
			t.Fatal("server did not start")
		}
	}
	defer conn.Close()
	// The missing body keeps the request running.
	if _, err := io.WriteString(conn, "POST /api/v1/auth/login HTTP/1.1\r\nHost: localhost\r\nContent-Type: application/json\r\nContent-Length: 100\r\nExpect: 100-continue\r\n\r\n"); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Read(make([]byte, 1)); err != nil {
		t.Fatal(err)
	}

	signal := func() {
		if err := server.Process.Signal(syscall.SIGTERM); err != nil {
			t.Fatal(err)
		}
	}
	signal()
	select {
	case err := <-exited:
		t.Fatalf("server did not wait for the running request: %v", err)
	case <-time.After(500 * time.Millisecond):
	}
	signal()
	select {
	case <-exited:
	case <-time.After(5 * time.Second):
		t.Fatal("second signal did not end the server")
	}
}

func TestImportAndTerminatedServerLeaveNoPendingWork(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "data", "data.db")
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := ln.Addr().String()
	_, port, _ := net.SplitHostPort(address)
	_ = ln.Close()
	const secret = "main-test-config-secret"
	writeEnvFile(t, dir, "SERVER_PORT="+port+"\nSESSION_SECRET=main-test-session\nCONFIG_SECRET="+secret+"\n")
	if err := os.MkdirAll(filepath.Join(dir, "uploads"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "uploads", "existing.png"), encodedPNG(t, 8), 0o644); err != nil {
		t.Fatal(err)
	}

	if output, err := mainCommand(dir, "import-local").CombinedOutput(); err != nil {
		t.Fatalf("import-local: %v\n%s", err, output)
	}
	assertNoWAL(t, dbPath)

	db, err := database.Open(&config.Config{SqlitePath: dbPath})
	if err != nil {
		t.Fatal(err)
	}
	countImages := func(db *database.Database) (count int64) {
		t.Helper()
		if err := db.DB.Model(&models.Image{}).Count(&count).Error; err != nil {
			t.Fatal(err)
		}
		return count
	}
	if count := countImages(db); count != 1 {
		t.Fatalf("imported images = %d, want 1", count)
	}
	if err := db.DB.Model(&models.User{}).Where("id = ?", models.SuperAdminID).Update("password_change_required", false).Error; err != nil {
		t.Fatal(err)
	}
	var admin models.User
	if err := db.DB.First(&admin, models.SuperAdminID).Error; err != nil {
		t.Fatal(err)
	}
	token, err := services.NewTokenService(db.DB, secret).Create(admin.ID, services.CreateTokenInput{AuthVersion: admin.AuthVersion, Name: "upload", Scopes: []string{"images:write"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	var output bytes.Buffer
	server := mainCommand(dir)
	server.Stdout, server.Stderr = &output, &output
	if err := server.Start(); err != nil {
		t.Fatal(err)
	}
	exited := make(chan error, 1)
	go func() { exited <- server.Wait() }()
	t.Cleanup(func() { _ = server.Process.Kill() })
	healthy := false
	for deadline := time.Now().Add(30 * time.Second); !healthy && time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		healthy = mainCommand(dir, "healthcheck").Run() == nil
	}
	if !healthy {
		t.Fatal("server did not become healthy")
	}

	body, bodyWriter := io.Pipe()
	form := multipart.NewWriter(bodyWriter)
	request, err := http.NewRequest(http.MethodPost, "http://"+address+"/api/v1/images", body)
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Content-Type", form.FormDataContentType())
	request.Header.Set("Authorization", "Bearer "+token.Plain)
	request.Header.Set("Expect", "100-continue")
	// The server answers 100 when the handler starts reading the body.
	reading := make(chan struct{})
	request = request.WithContext(httptrace.WithClientTrace(t.Context(), &httptrace.ClientTrace{Got100Continue: func() { close(reading) }}))
	type result struct {
		status int
		body   []byte
		err    error
	}
	uploaded := make(chan result, 1)
	go func() {
		client := &http.Client{Transport: &http.Transport{ExpectContinueTimeout: 30 * time.Second}, Timeout: 60 * time.Second}
		response, err := client.Do(request)
		if err != nil {
			uploaded <- result{err: err}
			return
		}
		defer response.Body.Close()
		content, err := io.ReadAll(response.Body)
		uploaded <- result{response.StatusCode, content, err}
	}()
	select {
	case <-reading:
	case got := <-uploaded:
		t.Fatalf("upload ended before its body was sent: %d %s %v", got.status, got.body, got.err)
	}

	if err := server.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	stoppedListening := false
	for deadline := time.Now().Add(10 * time.Second); !stoppedListening && time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		conn, err := net.Dial("tcp", address)
		if stoppedListening = err != nil; !stoppedListening {
			_ = conn.Close()
		}
	}
	if !stoppedListening {
		t.Fatal("server kept accepting connections after SIGTERM")
	}

	part, err := form.CreatePart(textproto.MIMEHeader{
		"Content-Disposition": {`form-data; name="images"; filename="slow.png"`},
		"Content-Type":        {"image/png"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := part.Write(encodedPNG(t, 24)); err != nil {
		t.Fatal(err)
	}
	_ = form.Close()
	_ = bodyWriter.Close()

	got := <-uploaded
	var envelope struct {
		Data struct {
			Files []struct{ Success bool }
		}
	}
	if got.err != nil || got.status != http.StatusOK || json.Unmarshal(got.body, &envelope) != nil || len(envelope.Data.Files) != 1 || !envelope.Data.Files[0].Success {
		t.Fatalf("upload during shutdown = %d %s %v", got.status, got.body, got.err)
	}
	if err := <-exited; err != nil {
		t.Fatalf("server exit: %v\n%s", err, output.String())
	}
	if strings.Contains(output.String(), secret) {
		t.Fatal("startup log exposed CONFIG_SECRET")
	}
	assertNoWAL(t, dbPath)

	db, err = database.Open(&config.Config{SqlitePath: dbPath})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if count := countImages(db); count != 2 {
		t.Fatalf("images after shutdown = %d, want 2", count)
	}
}
