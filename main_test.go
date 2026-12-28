package main

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"sync"
	"testing"
	"time"
)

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
		done <- serveGracefully(ctx, srv, ln, 2*time.Second, nil)
	}()

	conn, err := ln.DialContext(context.Background(), "pipe", "in-memory")
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	// Send incomplete HTTP request headers and stall.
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
		serveDone <- serveGracefully(ctx, srv, ln, 5*time.Second, func() error {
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

	// Wait until the handler is actively processing the request, then trigger shutdown.
	<-entered
	cancel()

	// While the in-flight request is blocked, shutdown must wait and DB must stay open.
	select {
	case <-dbClosed:
		t.Fatal("closeDB called before in-flight request completed")
	case err := <-serveDone:
		t.Fatalf("serveGracefully returned early before in-flight request completed: %v", err)
	case <-time.After(80 * time.Millisecond):
	}

	// Let the in-flight request finish.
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
