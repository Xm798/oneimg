package ftp

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"oneimg/backend/utils/storageobject"
	"path"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestCreateReadDeleteUseLoginRelativeKeys(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	done := make(chan struct{})
	go func() {
		defer close(done)
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
		reply := func(value string) { _, _ = fmt.Fprintf(conn, "%s\r\n", value) }
		reply("220 test FTP")
		files := map[string][]byte{}
		var passive net.Listener
		defer func() {
			if passive != nil {
				_ = passive.Close()
			}
		}()
		scanner := bufio.NewScanner(conn)
		for scanner.Scan() {
			command, arg, _ := strings.Cut(scanner.Text(), " ")
			switch command {
			case "USER":
				reply("331 password required")
			case "PASS":
				reply("230 logged in")
			case "FEAT":
				reply("211 no extensions")
			case "TYPE", "OPTS", "NOOP":
				reply("200 OK")
			case "PWD":
				reply(`257 "/home/test"`)
			case "EPSV", "PASV":
				passive, err = net.Listen("tcp", "127.0.0.1:0")
				if err != nil {
					t.Error(err)
					return
				}
				port := passive.Addr().(*net.TCPAddr).Port
				if command == "EPSV" {
					reply(fmt.Sprintf("229 Entering Extended Passive Mode (|||%d|)", port))
				} else {
					reply(fmt.Sprintf("227 Entering Passive Mode (127,0,0,1,%d,%d)", port/256, port%256))
				}
			case "MKD", "LIST", "STOR", "RETR", "DELE":
				if strings.HasPrefix(arg, "/") {
					t.Error("object operation escaped the login directory", command, arg)
					reply("550 absolute paths are not writable")
					continue
				}
				if command == "MKD" {
					reply(`257 "created"`)
					continue
				}
				if command == "DELE" {
					delete(files, arg)
					reply("250 deleted")
					continue
				}
				if passive == nil {
					t.Error("no passive data connection")
					return
				}
				reply("150 transferring")
				data, err := passive.Accept()
				if err != nil {
					t.Error(err)
					return
				}
				_ = data.SetDeadline(time.Now().Add(5 * time.Second))
				switch command {
				case "LIST":
					for key, body := range files {
						if path.Dir(key) == arg {
							_, _ = fmt.Fprintf(data, "-rw-r--r-- 1 owner group %d Jan 01 00:00 %s\r\n", len(body), path.Base(key))
						}
					}
				case "STOR":
					files[arg], err = io.ReadAll(data)
					if err != nil {
						t.Error(err)
					}
				case "RETR":
					_, _ = data.Write(files[arg])
				}
				_ = data.Close()
				_ = passive.Close()
				passive = nil
				reply("226 complete")
			case "QUIT":
				reply("221 goodbye")
				return
			default:
				t.Errorf("unexpected FTP command: %s", scanner.Text())
				reply("502 unsupported")
			}
		}
	}()
	host, port, _ := net.SplitHostPort(listener.Addr().String())
	portNumber, _ := strconv.Atoi(port)
	client := NewFTPUtil(FTPConfig{Host: host, Port: portNumber, User: "test", Password: "test-only", Timeout: 5})
	defer func() {
		_ = client.Close()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Error("test FTP server did not stop")
		}
	}()
	key := "/uploads/2026/photo.png"
	if err := client.UploadCreate(context.Background(), key, bytes.NewReader([]byte("original"))); err != nil {
		t.Fatal(err)
	}
	if err := client.UploadCreate(context.Background(), key, bytes.NewReader([]byte("replacement"))); err == nil {
		t.Fatal("existing object was overwritten")
	}
	conn, err := client.GetClient()
	if err != nil {
		t.Fatal(err)
	}
	reader, err := conn.Retr(ObjectPath(key))
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(reader)
	// The data transfer must finish before the shared control connection accepts the next command.
	_ = reader.Close()
	if err != nil || string(body) != "original" {
		t.Fatal("read did not use the created object", string(body), err)
	}
	if err := client.DeleteImage(key); err != nil {
		t.Fatal(err)
	}
	if err := client.UploadCreate(context.Background(), key, bytes.NewReader([]byte("new"))); err != nil {
		t.Fatal("delete did not remove the same object", err)
	}
}

func startMockDeleteFTPServer(t *testing.T, onDele func(arg string) string, onSize func(arg string) string) (string, int, func()) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	stop := make(chan struct{})
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				_ = c.SetDeadline(time.Now().Add(10 * time.Second))
				reply := func(value string) { _, _ = fmt.Fprintf(c, "%s\r\n", value) }
				reply("220 test FTP")
				scanner := bufio.NewScanner(c)
				for scanner.Scan() {
					command, arg, _ := strings.Cut(scanner.Text(), " ")
					switch command {
					case "USER":
						reply("331 password required")
					case "PASS":
						reply("230 logged in")
					case "FEAT":
						reply("211 no extensions")
					case "TYPE", "OPTS", "NOOP":
						reply("200 OK")
					case "DELE":
						resp := onDele(arg)
						if resp == "" {
							<-stop
							return
						}
						reply(resp)
					case "SIZE":
						reply(onSize(arg))
					case "QUIT":
						reply("221 goodbye")
						return
					default:
						reply("502 unsupported")
					}
				}
			}(conn)
		}
	}()
	host, portStr, _ := net.SplitHostPort(listener.Addr().String())
	port, _ := strconv.Atoi(portStr)
	cleanup := func() {
		close(stop)
		_ = listener.Close()
	}
	return host, port, cleanup
}

func TestDeleteImageContextClassificationAndCancellation(t *testing.T) {
	cases := []struct {
		name        string
		deleResp    string
		sizeResp    string
		wantNil     bool
		wantMissing bool
	}{
		{name: "deleted ok", deleResp: "250 deleted", wantNil: true},
		{name: "550 no such file", deleResp: "550 No such file or directory", wantMissing: true},
		{name: "550 permission denied", deleResp: "550 Permission denied", wantMissing: false},
		{name: "530 auth failure", deleResp: "530 Not logged in", wantMissing: false},
		{name: "generic 550 but SIZE confirms exists", deleResp: "550 Delete operation failed.", sizeResp: "213 42", wantMissing: false},
		{name: "generic 550 and SIZE fails", deleResp: "550 Delete operation failed.", sizeResp: "550 Could not get file size.", wantMissing: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			host, port, cleanup := startMockDeleteFTPServer(t,
				func(string) string { return tc.deleResp },
				func(string) string { return tc.sizeResp },
			)
			defer cleanup()
			client := NewFTPUtil(FTPConfig{Host: host, Port: port, User: "test", Password: "test-only", Timeout: 5})
			defer client.Close()

			err := client.DeleteImageContext(context.Background(), "/uploads/a.png")
			if tc.wantNil {
				if err != nil {
					t.Fatalf("err = %v, want nil", err)
				}
				return
			}
			if err == nil {
				t.Fatal("err = nil, want non-nil")
			}
			if got := errors.Is(err, storageobject.ErrNotFound); got != tc.wantMissing {
				t.Fatalf("ErrNotFound = %v (err=%v), want %v", got, err, tc.wantMissing)
			}
		})
	}

	t.Run("pre-cancelled context", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		client := NewFTPUtil(FTPConfig{Host: "127.0.0.1", Port: 1, User: "test", Password: "test-only", Timeout: 5})
		err := client.DeleteImageContext(ctx, "/uploads/a.png")
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
	})

	t.Run("mid-flight context cancellation", func(t *testing.T) {
		host, port, cleanup := startMockDeleteFTPServer(t,
			func(string) string { return "" }, // hang until server stops
			func(string) string { return "550 unsupported" },
		)
		defer cleanup()
		client := NewFTPUtil(FTPConfig{Host: host, Port: port, User: "test", Password: "test-only", Timeout: 5})
		defer client.Close()

		ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
		defer cancel()
		start := time.Now()
		err := client.DeleteImageContext(ctx, "/uploads/hanging.png")
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("err = %v, want context.DeadlineExceeded", err)
		}
		if elapsed := time.Since(start); elapsed > 2*time.Second {
			t.Fatalf("cancellation took too long: %v", elapsed)
		}
	})
}

func TestValidateObjectPathAndTraversalRejection(t *testing.T) {
	valid := map[string]string{
		"/uploads/2026/a.png": "uploads/2026/a.png",
		"uploads/2026/a.png":  "uploads/2026/a.png",
		`uploads\2026\a.png`:  "uploads/2026/a.png",
		"photo.png":           "photo.png",
	}
	for input, want := range valid {
		got, err := ValidateObjectPath(input)
		if err != nil || got != want {
			t.Fatalf("ValidateObjectPath(%q) = (%q, %v), want (%q, nil)", input, got, err, want)
		}
	}

	client := NewFTPUtil(FTPConfig{Host: "127.0.0.1", Port: 1, User: "u", Password: "p", Timeout: 1})
	badPaths := []string{
		"",
		"   ",
		"/",
		".",
		"/.",
		"..",
		"../etc/passwd",
		"uploads/../../secret",
		`a\..\b`,
		"uploads/a\x00.png",
	}
	for _, p := range badPaths {
		if _, err := ValidateObjectPath(p); !errors.Is(err, storageobject.ErrInvalidPath) {
			t.Fatalf("ValidateObjectPath(%q) = %v, want ErrInvalidPath", p, err)
		}
		if err := client.UploadCreate(context.Background(), p, bytes.NewReader([]byte("x"))); !errors.Is(err, storageobject.ErrInvalidPath) {
			t.Fatalf("UploadCreate(%q) = %v, want ErrInvalidPath", p, err)
		}
		if err := client.UploadImage(p, []byte("x"), "image/png"); !errors.Is(err, storageobject.ErrInvalidPath) {
			t.Fatalf("UploadImage(%q) = %v, want ErrInvalidPath", p, err)
		}
		if err := client.DeleteImageContext(context.Background(), p); !errors.Is(err, storageobject.ErrInvalidPath) {
			t.Fatalf("DeleteImageContext(%q) = %v, want ErrInvalidPath", p, err)
		}
	}
}

func TestDialAddressIPv6Formatting(t *testing.T) {
	cases := []struct {
		host string
		port int
		want string
	}{
		{"127.0.0.1", 21, "127.0.0.1:21"},
		{"ftp.example.com", 2121, "ftp.example.com:2121"},
		{"::1", 21, "[::1]:21"},
		{"2001:db8::1", 2121, "[2001:db8::1]:2121"},
		{"[2001:db8::1]", 21, "[2001:db8::1]:21"},
	}
	for _, tc := range cases {
		if got := dialAddress(tc.host, tc.port); got != tc.want {
			t.Fatalf("dialAddress(%q, %d) = %q, want %q", tc.host, tc.port, got, tc.want)
		}
	}
}

func TestFTPUtilReuseSurvivesPriorOperationContextCancel(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()

	done := make(chan struct{})
	go func() {
		defer close(done)
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
		reply := func(value string) { _, _ = fmt.Fprintf(conn, "%s\r\n", value) }
		reply("220 test FTP")
		files := map[string][]byte{}
		var passive net.Listener
		defer func() {
			if passive != nil {
				_ = passive.Close()
			}
		}()
		scanner := bufio.NewScanner(conn)
		for scanner.Scan() {
			command, arg, _ := strings.Cut(scanner.Text(), " ")
			switch command {
			case "USER":
				reply("331 password required")
			case "PASS":
				reply("230 logged in")
			case "FEAT":
				reply("211 no extensions")
			case "TYPE", "OPTS", "NOOP":
				reply("200 OK")
			case "PWD":
				reply(`257 "/home/test"`)
			case "EPSV", "PASV":
				passive, err = net.Listen("tcp", "127.0.0.1:0")
				if err != nil {
					t.Error(err)
					return
				}
				port := passive.Addr().(*net.TCPAddr).Port
				if command == "EPSV" {
					reply(fmt.Sprintf("229 Entering Extended Passive Mode (|||%d|)", port))
				} else {
					reply(fmt.Sprintf("227 Entering Passive Mode (127,0,0,1,%d,%d)", port/256, port%256))
				}
			case "MKD":
				reply(`257 "created"`)
			case "DELE":
				delete(files, arg)
				reply("250 deleted")
			case "LIST", "STOR", "RETR":
				reply("150 transferring")
				data, err := passive.Accept()
				if err != nil {
					t.Error(err)
					return
				}
				switch command {
				case "LIST":
					for key, body := range files {
						if path.Dir(key) == arg {
							_, _ = fmt.Fprintf(data, "-rw-r--r-- 1 owner group %d Jan 01 00:00 %s\r\n", len(body), path.Base(key))
						}
					}
				case "STOR":
					files[arg], _ = io.ReadAll(data)
				case "RETR":
					_, _ = data.Write(files[arg])
				}
				_ = data.Close()
				_ = passive.Close()
				passive = nil
				reply("226 complete")
			case "QUIT":
				reply("221 goodbye")
				return
			default:
				reply("502 unsupported")
			}
		}
	}()

	host, portStr, _ := net.SplitHostPort(listener.Addr().String())
	port, _ := strconv.Atoi(portStr)
	client := NewFTPUtil(FTPConfig{Host: host, Port: port, User: "test", Password: "test-only", Timeout: 5})
	defer func() {
		_ = client.Close()
		<-done
	}()

	// First operation opens the control connection with a short-lived context, then cancels it.
	opCtx, cancel := context.WithCancel(context.Background())
	if err := client.UploadCreate(opCtx, "/uploads/first.png", bytes.NewReader([]byte("one"))); err != nil {
		cancel()
		t.Fatalf("first UploadCreate failed: %v", err)
	}
	cancel()

	// Subsequent operations with a fresh context must reuse the live control connection cleanly.
	if err := client.UploadCreate(context.Background(), "/uploads/second.png", bytes.NewReader([]byte("two"))); err != nil {
		t.Fatalf("second UploadCreate failed after prior context cancel: %v", err)
	}
	client.SetContext(context.Background())
	conn, err := client.GetClient()
	if err != nil {
		t.Fatalf("GetClient after prior cancel: %v", err)
	}
	stream, err := conn.Retr("uploads/second.png")
	if err != nil {
		t.Fatalf("Retr after prior cancel: %v", err)
	}
	got, err := io.ReadAll(stream)
	_ = stream.Close()
	if err != nil || string(got) != "two" {
		t.Fatalf("read after prior cancel = (%q, %v), want (two, nil)", string(got), err)
	}
	if err := client.DeleteImageContext(context.Background(), "/uploads/second.png"); err != nil {
		t.Fatalf("DeleteImageContext after prior cancel failed: %v", err)
	}
}
