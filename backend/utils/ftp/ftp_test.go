package ftp

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"oneimg/backend/utils/storageobject"
	"path"
	"strconv"
	"strings"
	"sync"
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
	reader, err := conn.Retr(strings.TrimPrefix(key, "/"))
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(reader)
	// The data transfer must finish before the shared control connection accepts the next command.
	_ = reader.Close()
	if err != nil || string(body) != "original" {
		t.Fatal("read did not use the created object", string(body), err)
	}
	if err := client.DeleteImageContext(context.Background(), key); err != nil {
		t.Fatal(err)
	}
	if err := client.UploadCreate(context.Background(), key, bytes.NewReader([]byte("new"))); err != nil {
		t.Fatal("delete did not remove the same object", err)
	}
}

func startMockDeleteFTPServer(t *testing.T, onDele func(arg string) string, onSize func(arg string) string, onList func(arg string) string, onStor func(arg string) string) (string, int, func()) {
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
				data, err := net.Listen("tcp", "127.0.0.1:0")
				if err != nil {
					return
				}
				defer data.Close()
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
					case "EPSV":
						reply(fmt.Sprintf("229 Entering Extended Passive Mode (|||%d|)", data.Addr().(*net.TCPAddr).Port))
					case "LIST":
						listing := onList(arg)
						if strings.HasPrefix(listing, "550 ") {
							reply(listing)
							continue
						}
						reply("150 listing")
						conn, err := data.Accept()
						if err != nil {
							return
						}
						_, _ = conn.Write([]byte(listing))
						_ = conn.Close()
						reply("226 complete")
					case "STOR":
						if resp := onStor(arg); resp != "" {
							reply(resp)
							continue
						}
						reply("150 storing")
						conn, err := data.Accept()
						if err != nil {
							return
						}
						_, _ = io.Copy(io.Discard, conn)
						_ = conn.Close()
						reply("226 complete")
					case "DELE":
						resp := onDele(arg)
						if resp == "" {
							<-stop
							return
						}
						reply(resp)
					case "SIZE":
						resp := onSize(arg)
						if resp == "" {
							return
						}
						reply(resp)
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
	const present = "-rw-r--r-- 1 owner group 6 Jan 01 00:00 a.png\r\n"
	const other = "-rw-r--r-- 1 owner group 6 Jan 01 00:00 b.png\r\n"
	cases := []struct {
		name        string
		deleResp    string
		sizeResp    string // empty drops the connection
		listResp    string
		wantNil     bool
		wantMissing bool
	}{
		{name: "deleted", deleResp: "250 deleted", wantNil: true},
		{name: "missing", deleResp: "550 No such file or directory", sizeResp: "550 Could not get file size.", listResp: other, wantMissing: true},
		{name: "empty listing", deleResp: "550 Delete operation failed.", sizeResp: "550 Could not get file size."},
		{name: "listing with an unparsable line for the file", deleResp: "550 Permission denied", sizeResp: "550 Permission denied", listResp: other + "?????????? ? ? ? ? ? a.png\r\n"},
		{name: "listing shows the file in another case", deleResp: "550 Permission denied", sizeResp: "550 Permission denied", listResp: strings.ReplaceAll(present, "a.png", "A.PNG")},
		{name: "missing without SIZE support", deleResp: "550 Delete operation failed.", sizeResp: "502 not implemented", listResp: other, wantMissing: true},
		{name: "missing directory", deleResp: "550 No such file or directory", sizeResp: "550 No such file or directory", listResp: "550 No such file or directory"},
		{name: "SIZE shows the file", deleResp: "550 Delete operation failed.", sizeResp: "213 42", listResp: other},
		{name: "listing shows the file", deleResp: "550 Delete operation failed.", sizeResp: "502 not implemented", listResp: other + present},
		{name: "SIZE refused for an existing file", deleResp: "550 Permission denied", sizeResp: "550 Permission denied", listResp: present},
		{name: "connection lost", deleResp: "550 Delete operation failed.", listResp: other},
		{name: "not logged in", deleResp: "530 Not logged in", sizeResp: "550 no", listResp: other},
		{name: "busy", deleResp: "450 File not found or busy", sizeResp: "550 no", listResp: other},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			host, port, cleanup := startMockDeleteFTPServer(t,
				func(string) string { return tc.deleResp },
				func(string) string { return tc.sizeResp },
				func(string) string { return tc.listResp },
				func(string) string { return "553 Could not create file." },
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
			func(string) string { return "" },
			nil,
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

// ftpTree is a server that, like vsftpd, answers LIST of unreadable and missing
// directories with an empty success and hides names with a leading dot.
type ftpTree struct {
	mu         sync.Mutex
	dirs       map[string]bool // login-relative path to whether it is readable
	files      map[string]bool // login-relative path to whether it can be deleted
	refuseStor bool
}

func (s *ftpTree) list(dir string) (listing string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.dirs[dir] {
		return ""
	}
	for name := range s.dirs {
		if name != "." && path.Dir(name) == dir {
			listing += "drwxr-xr-x 2 owner group 6 Jan 01 00:00 " + path.Base(name) + "\r\n"
		}
	}
	for name := range s.files {
		if path.Dir(name) == dir && !strings.HasPrefix(path.Base(name), ".") {
			listing += "-rw-r--r-- 1 owner group 6 Jan 01 00:00 " + path.Base(name) + "\r\n"
		}
	}
	return listing
}

func (s *ftpTree) delete(name string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.files[name] {
		return "550 Delete operation failed."
	}
	delete(s.files, name)
	return "250 deleted"
}

func (s *ftpTree) store(name string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, exists := s.dirs[path.Dir(name)]; !exists || s.refuseStor {
		return "553 Could not create file."
	}
	s.files[name] = true
	return ""
}

func TestDeleteTellsAMissingFileFromAnInconclusiveListing(t *testing.T) {
	for _, tc := range []struct {
		name        string
		key         string
		dirs        map[string]bool
		files       []string
		refuseStor  bool
		wantMissing bool
	}{
		{name: "directory without its last file", key: "uploads/2026/a.png",
			dirs: map[string]bool{".": true, "uploads": true, "uploads/2026": true}, wantMissing: true},
		{name: "directory without its last file on a read-only server", key: "uploads/2026/a.png",
			dirs: map[string]bool{".": true, "uploads": true, "uploads/2026": true}, refuseStor: true},
		{name: "unreadable directory", key: "uploads/2026/a.png",
			dirs: map[string]bool{".": true, "uploads": true, "uploads/2026": false}, files: []string{"uploads/2026/a.png"}},
		{name: "missing directory beside another", key: "uploads/2026/a.png",
			dirs: map[string]bool{".": true, "uploads": true, "uploads/2025": true}, wantMissing: true},
		{name: "missing directories", key: "uploads/2026/12/a.png",
			dirs: map[string]bool{".": true, "uploads": true, "uploads/2025": true}, wantMissing: true},
		{name: "missing directory below an empty one", key: "uploads/2026/12/a.png",
			dirs: map[string]bool{".": true, "uploads": true, "uploads/2026": true}},
		{name: "missing directories below an empty one", key: "uploads/media/2026/12/a.png",
			dirs: map[string]bool{".": true, "uploads": true, "uploads/media": true}},
		{name: "month without its last file", key: "uploads/2026/12/a.png",
			dirs: map[string]bool{".": true, "uploads": true, "uploads/2026": true, "uploads/2026/12": true}, wantMissing: true},
		{name: "missing month in a year with another file", key: "uploads/2026/12/a.png",
			dirs: map[string]bool{".": true, "uploads": true, "uploads/2026": true}, files: []string{"uploads/2026/any.txt"}, wantMissing: true},
		{name: "missing directory with a name outside of ASCII", key: "uploads/图/a.png",
			dirs: map[string]bool{".": true, "uploads": true, "uploads/2026": true}, wantMissing: true},
		{name: "empty mount point", key: "uploads/2026/a.png",
			dirs: map[string]bool{".": true, "uploads": true}},
		{name: "empty mount point that held the file", key: "uploads/a.png",
			dirs: map[string]bool{".": true, "uploads": true, "backup": true}},
		{name: "empty login directory", key: "uploads/a.png", dirs: map[string]bool{".": true}},
		{name: "name that the server hides", key: "uploads/.a.png",
			dirs: map[string]bool{".": true, "uploads": true}, files: []string{"uploads/b.png"}},
		{name: "missing name outside of ASCII", key: "uploads/图.png",
			dirs: map[string]bool{".": true, "uploads": true}, files: []string{"uploads/b.png"}, wantMissing: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tree := &ftpTree{dirs: tc.dirs, files: map[string]bool{}, refuseStor: tc.refuseStor}
			for _, name := range tc.files {
				tree.files[name] = false
			}
			host, port, cleanup := startMockDeleteFTPServer(t, tree.delete,
				func(string) string { return "550 Could not get file size." }, tree.list, tree.store)
			defer cleanup()
			client := NewFTPUtil(FTPConfig{Host: host, Port: port, User: "test", Password: "test-only", Timeout: 5})
			defer client.Close()

			err := client.DeleteImageContext(context.Background(), tc.key)
			if err == nil || errors.Is(err, storageobject.ErrNotFound) != tc.wantMissing {
				t.Fatalf("err = %v, want missing = %v", err, tc.wantMissing)
			}
			if len(tree.files) != len(tc.files) {
				t.Fatalf("files = %v, want %v", tree.files, tc.files)
			}
		})
	}
}

func TestListingMatchesNamesOnlyInLinesThatCouldNotBeParsed(t *testing.T) {
	const month = "drwxr-xr-x 2 owner group 4096 Dec 11 10:00 "
	for _, tc := range []struct {
		name, listing, key string
		wantErr            error
	}{
		{name: "name in the date of another entry", listing: month + "12\r\n", key: "2026/11/a.png", wantErr: storageobject.ErrNotFound},
		{name: "name in the header", listing: "total 12\r\n" + month + "11\r\n", key: "2026/12/a.png", wantErr: storageobject.ErrNotFound},
		{name: "name in the date of a link", listing: strings.Replace(month, "d", "l", 1) + "12 -> /mnt/12\r\n", key: "2026/11/a.png", wantErr: storageobject.ErrNotFound},
		{name: "name at the end of a longer one", listing: month + "in my a.png\r\n" + month + "my a.png\r\n", key: "a.png", wantErr: storageobject.ErrNotFound},
		{name: "name in the date of a line that was not parsed", listing: month + "12\r\n?????????? ? ? ? ? Dec 11 10:00 12\r\n", key: "2026/11/a.png", wantErr: errListingUnparsed},
		{name: "line that was not parsed and ends like an entry", listing: "?????????? ? ? ? ? ? my a.png\r\n" + month + "a.png\r\n", key: "my a.png", wantErr: errListingUnparsed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			host, port, cleanup := startMockDeleteFTPServer(t,
				func(string) string { return "550 Delete operation failed." },
				func(string) string { return "550 Could not get file size." },
				func(dir string) string {
					if dir == path.Dir(path.Dir(tc.key)) || dir == "." {
						return tc.listing
					}
					return ""
				}, nil)
			defer cleanup()
			client := NewFTPUtil(FTPConfig{Host: host, Port: port, User: "test", Password: "test-only", Timeout: 5})
			defer client.Close()
			if err := client.DeleteImageContext(context.Background(), tc.key); !errors.Is(err, tc.wantErr) {
				t.Fatalf("err = %v, want %v", err, tc.wantErr)
			}
		})
	}
}

func TestUploadRefusesAnUnparsableListingOfItsName(t *testing.T) {
	stored := false
	host, port, cleanup := startMockDeleteFTPServer(t, nil, nil,
		func(string) string { return "?????????? ? ? ? ? ? a.png\r\n" },
		func(string) string { stored = true; return "" })
	defer cleanup()
	client := NewFTPUtil(FTPConfig{Host: host, Port: port, User: "test", Password: "test-only", Timeout: 5})
	defer client.Close()
	if err := client.UploadCreate(context.Background(), "a.png", strings.NewReader("new")); err == nil || stored {
		t.Fatalf("err = %v, stored = %v, want a refused upload", err, stored)
	}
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

func TestMakeDirReadsTheReplyCode(t *testing.T) {
	for _, tc := range []struct{ reply, wantErr string }{
		{reply: "550 Create directory operation failed."},
		{reply: "521 Directory Already Exists"},
		{reply: "553 Not allowed", wantErr: "目录名被服务器禁止"},
		{reply: "451 Cannot create 550", wantErr: "创建目录"},
	} {
		t.Run(tc.reply, func(t *testing.T) {
			listener, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer listener.Close()
			go func() {
				conn, err := listener.Accept()
				if err != nil {
					return
				}
				defer conn.Close()
				_, _ = io.WriteString(conn, "220 test FTP\r\n")
				replies := map[string]string{"USER": "230 logged in", "MKD": tc.reply, "QUIT": "221 goodbye"}
				scanner := bufio.NewScanner(conn)
				for scanner.Scan() {
					command, _, _ := strings.Cut(scanner.Text(), " ")
					_, _ = io.WriteString(conn, cmp.Or(replies[command], "200 OK")+"\r\n")
				}
			}()
			client := NewFTPUtil(FTPConfig{Host: "127.0.0.1", Port: listener.Addr().(*net.TCPAddr).Port})
			defer client.Close()
			conn, err := client.GetClient()
			if err != nil {
				t.Fatal(err)
			}
			err = client.makeDirRecursive(conn, "uploads")
			if (err == nil) != (tc.wantErr == "") || err != nil && !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("makeDirRecursive = %v, want %q", err, tc.wantErr)
			}
		})
	}
}
