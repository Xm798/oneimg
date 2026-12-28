package main

/**
 * 初春图床v3
 * 重构后端，标准化接口，支持更多存储方式
 */
import (
	"context"
	"embed"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"oneimg/backend/app"
	"oneimg/backend/config"
	"oneimg/backend/routes"
	"oneimg/backend/utils/dbmigrate"
	"oneimg/backend/utils/localimport"
	"oneimg/backend/utils/shutdown"
)

// 导入静态资源
//
//go:embed frontend/dist/** api/openapi.yaml
var fs embed.FS

func newHTTPServer(addr string, handler http.Handler) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
	}
}

// shutdownTimes bounds the two phases of a shutdown: grace for requests to finish
// by themselves, then hardWait for the cancelled rest to return.
type shutdownTimes struct{ grace, hardWait time.Duration }

func serveGracefully(ctx context.Context, srv *http.Server, ln net.Listener, times shutdownTimes, closeDB func() error) error {
	base, cancelRequests := context.WithCancel(context.Background())
	defer cancelRequests()
	srv.BaseContext = func(net.Listener) context.Context { return shutdown.BaseContext(base) }
	// http.Server does not wait for the handlers of closed connections.
	var running sync.RWMutex
	handler := srv.Handler
	srv.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		running.RLock()
		defer running.RUnlock()
		handler.ServeHTTP(w, r)
	})

	serveErr := make(chan error, 1)
	go func() {
		serveErr <- srv.Serve(ln)
	}()

	var runErr error
	select {
	case runErr = <-serveErr:
	case <-ctx.Done():
		log.Println("收到退出信号，正在优雅关闭服务...")
		shutdownCtx, cancel := context.WithTimeout(context.Background(), times.grace)
		runErr = srv.Shutdown(shutdownCtx)
		cancel()
	}
	if runErr != nil {
		cancelRequests()
		_ = srv.Close()
		returned := make(chan struct{})
		go func() {
			running.Lock()
			close(returned)
		}()
		select {
		case <-returned:
		case <-time.After(times.hardWait):
			log.Println("仍有请求未结束，强制关闭数据库")
		}
	}

	if err := closeDB(); err != nil && runErr == nil {
		runErr = err
	}
	return runErr
}

// checkHealth resolves the port the same way the server does, so the container
// health check follows SERVER_PORT from both the environment and data/.env.
func checkHealth() error {
	port, err := config.LoadServerPort()
	if err != nil {
		return err
	}
	// Shorter than the HEALTHCHECK timeout in the Dockerfile, so the reason reaches the health log.
	client := &http.Client{Timeout: 4 * time.Second}
	resp, err := client.Get("http://" + net.JoinHostPort("127.0.0.1", port) + "/healthz")
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("unexpected status %s", resp.Status)
	}
	return nil
}

func main() {
	if len(os.Args) > 1 && os.Args[1] == "db-migrate" {
		os.Exit(dbmigrate.RunCLI(os.Args[2:]))
	}
	if len(os.Args) > 1 && os.Args[1] == "healthcheck" {
		if err := checkHealth(); err != nil {
			fmt.Fprintln(os.Stderr, "healthcheck:", err)
			os.Exit(1)
		}
		return
	}
	system := app.Init()

	if len(os.Args) > 1 && os.Args[1] == "import-local" {
		code := localimport.RunCLI(os.Args[2:], system.Database.DB)
		if err := system.Database.Close(); err != nil {
			log.Printf("关闭数据库连接失败: %v", err)
		}
		os.Exit(code)
	}

	r := routes.SetupRoutes(fs, system)
	log.Println("应用初始化完成")

	port := system.Config.Port
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	// Restores the default handling, so that a second signal ends the process.
	context.AfterFunc(ctx, stop)

	srv := newHTTPServer(":"+port, r)
	ln, err := net.Listen("tcp", srv.Addr)
	if err != nil {
		_ = system.Database.Close()
		log.Fatalf("Server stopped: %v", err)
	}
	log.Printf("Server starting on :%s", port)
	if err := serveGracefully(ctx, srv, ln, shutdownTimes{shutdown.Grace, shutdown.HardWait}, system.Database.Close); err != nil {
		log.Fatalf("Server stopped: %v", err)
	}
}
