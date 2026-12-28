package routes

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"log"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	apiV1 "oneimg/backend/api/v1"
	"oneimg/backend/app"
	"oneimg/backend/config"
	"oneimg/backend/media"
	"oneimg/backend/middlewares"

	"github.com/gin-contrib/cors"
	"github.com/gin-gonic/gin"
	"github.com/goccy/go-yaml"
)

// 设置路由
func SetupRoutes(frontendFS fs.FS, system *app.System) *gin.Engine {
	cfg := system.Config

	gin.SetMode(gin.ReleaseMode)
	r := gin.New()
	proxies, err := config.ParseTrustedProxies(strings.Join(cfg.TrustedProxies, ","))
	if err != nil {
		panic(err)
	}
	if err := r.SetTrustedProxies(proxies); err != nil {
		panic(err)
	}
	r.HandleMethodNotAllowed = true
	v1Server := apiV1.NewServer(system.Services)
	media.RequestID = apiV1.RequestID

	// 基础中间件
	r.Use(media.AbortTruncated())
	r.Use(gin.Logger())
	r.Use(gin.Recovery())
	r.Use(middlewares.SessionMiddleware(cfg))
	r.Use(apiV1.RequestIDMiddleware())
	r.Use(securityHeaders())
	r.Use(v1Server.OriginProtection())

	// 跨域配置
	r.Use(cors.New(cors.Config{
		AllowOriginFunc: func(origin string) bool {
			return allowedBrowserOrigin(origin, cfg.AppURL)
		},
		AllowMethods:     []string{"GET", "HEAD", "POST", "PUT", "PATCH", "DELETE", "OPTIONS"},
		AllowHeaders:     []string{"Origin", "Content-Type", "Accept", "Authorization", "X-Requested-With", "X-OneImg-CSRF", "X-Request-ID"},
		ExposeHeaders:    []string{"Content-Length", "Location", "Retry-After", "X-Request-ID"},
		AllowCredentials: true,
		MaxAge:           12 * time.Hour,
	}))

	distFS, err := fs.Sub(frontendFS, "frontend/dist")
	if err != nil {
		panic("加载前端文件失败：" + err.Error())
	}
	assetsFS, _ := fs.Sub(distFS, "assets")
	assetsFileServer := http.StripPrefix("/assets", http.FileServer(noDirFS{fs: http.FS(assetsFS)}))
	assetsHandler := func(c *gin.Context) {
		// Vite puts a content hash in every name here, so a name never changes its content.
		if info, err := fs.Stat(assetsFS, strings.TrimPrefix(c.Param("filepath"), "/")); err == nil && !info.IsDir() {
			c.Header("Cache-Control", "public, max-age=31536000, immutable")
		}
		assetsFileServer.ServeHTTP(c.Writer, c.Request)
	}
	r.GET("/assets/*filepath", assetsHandler)
	r.HEAD("/assets/*filepath", assetsHandler)

	// 静态资源与健康检查
	faviconHandler := func(c *gin.Context) {
		content, err := fs.ReadFile(distFS, "favicon.ico")
		if err != nil {
			c.Status(http.StatusNoContent)
			return
		}
		c.Header("Content-Type", "image/x-icon")
		http.ServeContent(c.Writer, c.Request, "favicon.ico", time.Time{}, bytes.NewReader(content))
	}
	r.GET("/favicon.ico", faviconHandler)
	r.HEAD("/favicon.ico", faviconHandler)

	healthHandler := func(c *gin.Context) {
		writeHealth := func(status int, state string) {
			c.Header("Cache-Control", "no-store")
			if c.Request.Method == http.MethodHead {
				c.Header("Content-Type", "application/json; charset=utf-8")
				c.Status(status)
				return
			}
			c.JSON(status, gin.H{"status": state})
		}
		if system.Database == nil || system.Database.DB == nil {
			writeHealth(http.StatusServiceUnavailable, "unavailable")
			return
		}
		sqlDB, err := system.Database.DB.DB()
		if err != nil {
			writeHealth(http.StatusServiceUnavailable, "unavailable")
			return
		}
		ctx, cancel := context.WithTimeout(c.Request.Context(), 3*time.Second)
		defer cancel()
		if err := sqlDB.PingContext(ctx); err != nil {
			writeHealth(http.StatusServiceUnavailable, "unavailable")
			return
		}
		writeHealth(http.StatusOK, "ok")
	}
	r.GET("/healthz", healthHandler)
	r.HEAD("/healthz", healthHandler)

	v1Server.Register(r)
	r.GET("/api/openapi.yaml", func(c *gin.Context) {
		content, err := fs.ReadFile(frontendFS, "api/openapi.yaml")
		if err != nil {
			v1Server.NotFound(c)
			return
		}
		c.Data(http.StatusOK, "application/yaml; charset=utf-8", content)
	})
	openAPIJSON := sync.OnceValues(func() ([]byte, error) {
		content, err := fs.ReadFile(frontendFS, "api/openapi.yaml")
		if err != nil {
			return nil, err
		}
		return yaml.YAMLToJSON(content)
	})
	r.GET("/api/openapi.json", func(c *gin.Context) {
		content, err := openAPIJSON()
		if errors.Is(err, fs.ErrNotExist) {
			v1Server.NotFound(c)
			return
		}
		if err != nil {
			c.String(http.StatusInternalServerError, "OpenAPI 文档转换失败")
			return
		}
		c.Data(http.StatusOK, "application/json; charset=utf-8", content)
	})
	r.GET("/api/docs", serveAPIDocs)
	r.NoMethod(v1Server.MethodNotAllowed)

	// 前端SPA路由与图片代理逻辑集成
	r.NoRoute(func(c *gin.Context) {
		// 1. API路径返回404
		if isAPIPath(c.Request.URL.Path) {
			v1Server.NotFound(c)
			return
		}
		if !media.AllowReadMethod(c) {
			return
		}

		// 2. 尝试通过图片代理识别图片路径
		if media.ImageProxy(c) {
			return
		}

		// 3. 回退到前端 SPA 页面
		indexContent, err := fs.ReadFile(distFS, "index.html")
		if err != nil {
			log.Printf("spa_error code=spa_index_read request_id=%s", apiV1.RequestID(c))
			c.String(http.StatusInternalServerError, "加载前端页面失败")
			return
		}

		pageSecurityHeaders(c.Writer.Header())
		c.Header("Content-Type", "text/html; charset=utf-8")
		c.String(http.StatusOK, string(indexContent))
	})

	return r
}

func isAPIPath(path string) bool {
	return path == "/api" || strings.HasPrefix(path, "/api/")
}

type noDirFS struct {
	fs http.FileSystem
}

func (n noDirFS) Open(name string) (http.File, error) {
	f, err := n.fs.Open(name)
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	if info.IsDir() {
		_ = f.Close()
		return nil, fs.ErrNotExist
	}
	return f, nil
}

func allowedBrowserOrigin(origin, appURL string) bool {
	if strings.TrimSpace(origin) == "" {
		return true
	}
	parsedOrigin, originErr := url.Parse(strings.TrimSpace(origin))
	parsedApp, appErr := url.Parse(strings.TrimSpace(appURL))
	if originErr == nil && appErr == nil && strings.EqualFold(parsedOrigin.Scheme, parsedApp.Scheme) && strings.EqualFold(parsedOrigin.Host, parsedApp.Host) {
		return true
	}
	return originErr == nil && isLoopbackHTTPOrigin(parsedOrigin) && isLoopbackHTTPOrigin(parsedApp)
}

func isLoopbackHTTPOrigin(parsed *url.URL) bool {
	host := strings.ToLower(parsed.Hostname())
	return (parsed.Scheme == "http" || parsed.Scheme == "https") && (host == "localhost" || host == "127.0.0.1" || host == "::1")
}
