package main

/**
 * 初春图床v3
 * 重构后端，标准化接口，支持更多存储方式
 */
import (
	"context"
	"embed"
	"errors"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"oneimg/backend/app"
	"oneimg/backend/routes"
	"oneimg/backend/utils/dbmigrate"
	"oneimg/backend/utils/localimport"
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

func serveGracefully(ctx context.Context, srv *http.Server, ln net.Listener, grace time.Duration, closeDB func() error) error {
	serveErr := make(chan error, 1)
	go func() {
		var err error
		if ln != nil {
			err = srv.Serve(ln)
		} else {
			err = srv.ListenAndServe()
		}
		serveErr <- err
	}()

	var runErr error
	select {
	case err := <-serveErr:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			runErr = err
		}
	case <-ctx.Done():
		log.Println("收到退出信号，正在优雅关闭服务...")
		shutdownCtx, cancel := context.WithTimeout(context.Background(), grace)
		shutdownErr := srv.Shutdown(shutdownCtx)
		cancel()
		err := <-serveErr
		if shutdownErr != nil {
			runErr = shutdownErr
		} else if err != nil && !errors.Is(err, http.ErrServerClosed) {
			runErr = err
		}
	}

	if closeDB != nil {
		if err := closeDB(); err != nil && runErr == nil {
			runErr = err
		}
	}
	return runErr
}

func main() {
	if len(os.Args) > 1 && os.Args[1] == "db-migrate" {
		os.Exit(dbmigrate.RunCLI(os.Args[2:]))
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

	srv := newHTTPServer(":"+port, r)
	log.Printf("Server starting on :%s", port)
	if err := serveGracefully(ctx, srv, nil, 30*time.Second, system.Database.Close); err != nil {
		log.Fatal("Failed to start server:", err)
	}
}
