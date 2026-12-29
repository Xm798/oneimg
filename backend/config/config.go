package config

import (
	"cmp"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"log"
	"net/netip"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/caarlos0/env/v11"
	"github.com/joho/godotenv"
)

// Config is filled from the environment variables named in the env tags.
// Fields without a tag have fallbacks that depend on other variables.
type Config struct {
	Port   string
	AppURL string `env:"APP_URL"`

	SqlitePath        string        `env:"SQLITE_PATH" envDefault:"./data/data.db"`
	DBType            string        `env:"DB_TYPE" envDefault:"sqlite"`
	DatabaseURL       string        `env:"DATABASE_URL"`
	StateDir          string        `env:"STATE_DIR"`
	DBMaxOpenConns    int           `env:"DB_MAX_OPEN_CONNS" envDefault:"10"`
	DBMaxIdleConns    int           `env:"DB_MAX_IDLE_CONNS" envDefault:"5"`
	DBConnMaxLifetime time.Duration `env:"DB_CONN_MAX_LIFETIME" envDefault:"30m"`
	DBConnMaxIdleTime time.Duration `env:"DB_CONN_MAX_IDLE_TIME" envDefault:"5m"`

	DefaultUser string `env:"DEFAULT_USER" envDefault:"admin"`
	DefaultPass string `env:"DEFAULT_PASS"`

	SessionSecret string `env:"SESSION_SECRET"`

	// ConfigSecret has no random fallback: data encrypted with one would be
	// unreadable after a restart.
	ConfigSecret string `env:"CONFIG_SECRET"`

	PasskeyRPID       string   `env:"PASSKEY_RP_ID"`
	PasskeyOrigins    []string `env:"PASSKEY_ORIGINS"`
	PasskeyRPName     string   `env:"PASSKEY_RP_NAME" envDefault:"OneImg"`
	TrustedProxies    []string `env:"TRUSTED_PROXIES"`
	ImageMaxPixels    int      `env:"IMAGE_MAX_PIXELS" envDefault:"40000000"`
	ImageMaxDimension int      `env:"IMAGE_MAX_DIMENSION" envDefault:"16384"`
	WebPCacheMaxMB    int      `env:"WEBP_CACHE_MAX_MB" envDefault:"1024"`
}

const (
	maxImagePixels    = 40000000
	maxImageDimension = 16384
	maxWebPCacheMB    = 1 << 20
)

var App *Config

func envFilePath() string {
	if configured := strings.TrimSpace(os.Getenv("ONEIMG_ENV_FILE")); configured != "" {
		return configured
	}
	if _, err := os.Stat(".env"); err == nil {
		return ".env"
	}
	return filepath.Join("data", ".env")
}

// ensureEnvPath also removes an empty directory that it finds in place of the file.
func ensureEnvPath(envPath string) (bool, error) {
	info, err := os.Stat(envPath)
	if os.IsNotExist(err) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("检查配置文件 %s 失败: %w", envPath, err)
	}
	if info.IsDir() {
		linfo, lerr := os.Lstat(envPath)
		if lerr != nil {
			return false, fmt.Errorf("检查配置文件 %s 失败: %w", envPath, lerr)
		}
		if !linfo.IsDir() {
			return false, fmt.Errorf("配置路径 %s 指向目录，拒绝删除", envPath)
		}
		log.Printf("发现 %s 是空目录候选，正在尝试删除...", envPath)
		if err := os.Remove(envPath); err != nil {
			return false, fmt.Errorf("配置路径 %s 是非空或无法删除的目录，请修正配置路径后重试: %w", envPath, err)
		}
		return false, nil
	}
	return true, nil
}

func createDefaultEnv(envPath string) error {
	if err := os.MkdirAll(filepath.Dir(envPath), 0755); err != nil {
		return fmt.Errorf("创建配置目录失败：%w", err)
	}

	sessionSecret := generateRandomSecret(32)

	envTemplate := `# 服务器配置
SERVER_PORT=8080
APP_URL=http://localhost:8080
TRUSTED_PROXIES=
IMAGE_MAX_PIXELS=40000000
IMAGE_MAX_DIMENSION=16384
WEBP_CACHE_MAX_MB=1024

# 数据库（postgres 使用 DATABASE_URL，默认验证 TLS 证书及主机名）
DB_TYPE=sqlite
SQLITE_PATH=./data/data.db
DATABASE_URL=
STATE_DIR=
DB_MAX_OPEN_CONNS=10
DB_MAX_IDLE_CONNS=5
DB_CONN_MAX_LIFETIME=30m
DB_CONN_MAX_IDLE_TIME=5m

# 默认用户配置
DEFAULT_USER=admin
DEFAULT_PASS=

# Session配置
SESSION_SECRET=

# 配置加密密钥（用于敏感配置字段加密存储）
CONFIG_SECRET=

# Passkey配置（留空时根据APP_URL自动推导）
PASSKEY_RP_ID=
PASSKEY_ORIGINS=
PASSKEY_RP_NAME=OneImg
`

	configSecret := generateRandomSecret(32)

	envContent := strings.Replace(envTemplate, "SESSION_SECRET=", "SESSION_SECRET="+sessionSecret, 1)
	envContent = strings.Replace(envContent, "CONFIG_SECRET=", "CONFIG_SECRET="+configSecret, 1)

	if info, err := os.Stat(envPath); err == nil && info.IsDir() {
		return fmt.Errorf("无法写入.env文件：%s 是一个目录", envPath)
	}

	if err := os.WriteFile(envPath, []byte(envContent), 0600); err != nil {
		return fmt.Errorf("生成默认.env文件失败：%w", err)
	}

	absPath, err := filepath.Abs(envPath)
	if err != nil {
		absPath = envPath
	}
	log.Printf("✅ 首次启动：自动生成.env文件（路径：%s）", absPath)
	return nil
}

// length counts random bytes, before base64 encoding.
func generateRandomSecret(length int) string {
	bytes := make([]byte, length)
	_, _ = rand.Read(bytes) // crypto/rand.Read never returns an error
	return base64.URLEncoding.EncodeToString(bytes)
}

// NewConfig loads the server configuration, generating the environment file on
// the first start.
func NewConfig() (*Config, error) {
	envPath := envFilePath()
	exists, err := ensureEnvPath(envPath)
	if err != nil {
		return nil, err
	}
	if !exists {
		if err := createDefaultEnv(envPath); err != nil {
			return nil, err
		}
	}
	if err := godotenv.Load(envPath); err != nil {
		return nil, fmt.Errorf("加载.env文件失败：%w", err)
	}

	c, err := parseEnvironment()
	if err != nil {
		return nil, err
	}
	if err := c.validate(); err != nil {
		return nil, err
	}
	if c.SessionSecret == "" {
		c.SessionSecret = generateRandomSecret(32)
	}
	if c.ConfigSecret == "" {
		log.Println("⚠️ CONFIG_SECRET 未设置：个人 Token、Passkey 和加密的存储凭据均不可用。从旧版本升级时，请将其设为原 SESSION_SECRET 的值，见升级指南「密钥与凭据」")
	}
	log.Println("✅ 配置初始化完成")
	return c, nil
}

// verbatimKeys may contain significant surrounding spaces.
var verbatimKeys = []string{"DEFAULT_USER", "DEFAULT_PASS", "SESSION_SECRET", "SQLITE_PATH"}

// parseEnvironment treats empty variables as unset.
func parseEnvironment() (*Config, error) {
	environment := env.ToMap(os.Environ())
	for key, value := range environment {
		if !slices.Contains(verbatimKeys, key) {
			environment[key] = strings.TrimSpace(value)
		}
	}
	c := &Config{}
	err := env.ParseWithOptions(c, env.Options{
		Environment: environment,
		FuncMap: map[reflect.Type]env.ParserFunc{
			reflect.TypeFor[[]string](): func(value string) (any, error) { return splitCommaSeparated(value), nil },
		},
	})
	if err != nil {
		return nil, nameVariables(err)
	}
	c.Port = serverPort()
	c.AppURL = cmp.Or(c.AppURL, "http://localhost:"+c.Port)
	return c, nil
}

// nameVariables reports parse errors by variable, since the library names the
// struct field instead.
func nameVariables(err error) error {
	var aggregate env.AggregateError
	if !errors.As(err, &aggregate) {
		return err
	}
	var named []error
	for _, item := range aggregate.Errors {
		var parse env.ParseError
		if errors.As(item, &parse) {
			if field, ok := reflect.TypeFor[Config]().FieldByName(parse.Name); ok {
				item = fmt.Errorf("%s is invalid: %w", field.Tag.Get("env"), parse.Err)
			}
		}
		named = append(named, item)
	}
	return errors.Join(named...)
}

func (c *Config) validate() error {
	var appURLErr error
	if _, ok := parseHTTPURL(c.AppURL); !ok {
		appURLErr = errors.New("APP_URL 必须是以 http:// 或 https:// 开头的完整地址，例如 https://oneimg.example.com")
	}
	_, proxyErr := ParseTrustedProxies(strings.Join(c.TrustedProxies, ","))
	return errors.Join(
		appURLErr,
		proxyErr,
		validateLimit("IMAGE_MAX_PIXELS", c.ImageMaxPixels, maxImagePixels),
		validateLimit("IMAGE_MAX_DIMENSION", c.ImageMaxDimension, maxImageDimension),
		validateLimit("WEBP_CACHE_MAX_MB", c.WebPCacheMaxMB, maxWebPCacheMB),
		c.validateDatabase(),
	)
}

func serverPort() string {
	return cmp.Or(os.Getenv("SERVER_PORT"), os.Getenv("PORT"), "8080")
}

func validateLimit(key string, value, maximum int) error {
	if value <= 0 || value > maximum {
		return fmt.Errorf("%s must be positive and at most %d", key, maximum)
	}
	return nil
}

// ParseTrustedProxies accepts explicit addresses only, never hostnames or the entire Internet.
func ParseTrustedProxies(value string) ([]string, error) {
	result := splitCommaSeparated(value)
	for _, item := range result {
		if prefix, err := netip.ParsePrefix(item); err == nil {
			if prefix.Bits() == 0 || (prefix.Addr().Is4In6() && prefix.Bits() <= 96) {
				return nil, fmt.Errorf("TRUSTED_PROXIES must not trust all addresses")
			}
			continue
		}
		if _, err := netip.ParseAddr(item); err != nil {
			return nil, fmt.Errorf("TRUSTED_PROXIES contains an invalid IP/CIDR")
		}
	}
	return result, nil
}

func splitCommaSeparated(value string) []string {
	parts := strings.Split(value, ",")
	result := make([]string, 0, len(parts))
	for _, part := range parts {
		if trimmed := strings.TrimSpace(part); trimmed != "" {
			result = append(result, trimmed)
		}
	}
	return result
}
