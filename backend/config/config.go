package config

import (
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"log"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/joho/godotenv"
)

type Config struct {
	// 服务器配置
	Port   string
	AppURL string

	// SQLite 数据库
	SqlitePath        string
	DBType            string
	DatabaseURL       string
	StateDir          string
	DBMaxOpenConns    int
	DBMaxIdleConns    int
	DBConnMaxLifetime time.Duration
	DBConnMaxIdleTime time.Duration

	// 默认用户
	DefaultUser string
	DefaultPass string

	// Session配置
	SessionSecret string

	// 配置加密
	ConfigSecret string

	// Passkey / WebAuthn配置
	PasskeyRPID       string
	PasskeyOrigins    []string
	PasskeyRPName     string
	TrustedProxies    []string
	ImageMaxPixels    int
	ImageMaxDimension int
}

// SecureCookies reports whether cookies need the Secure attribute, which
// browsers reject on plain HTTP deployments.
func (c *Config) SecureCookies() bool {
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(c.AppURL)), "https://")
}

// 全局配置实例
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

// 检查.env文件/目录状态
func EnvExists() bool {
	exists, err := ensureEnvPath(envFilePath())
	if err != nil {
		log.Fatalf("%v", err)
	}
	return exists
}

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

// 创建默认.env文件
func CreateDefaultEnv() {
	envPath := envFilePath()
	if err := os.MkdirAll(filepath.Dir(envPath), 0755); err != nil {
		log.Fatalf("创建配置目录失败：%v", err)
	}

	// 生成随机的SESSION_SECRET（32位base64编码）
	sessionSecret := generateRandomSecret(32)

	// 直接定义.env模板内容
	envTemplate := `# 服务器配置
SERVER_PORT=8080
APP_URL=http://localhost:8080
TRUSTED_PROXIES=
IMAGE_MAX_PIXELS=40000000
IMAGE_MAX_DIMENSION=16384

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

	// 替换模板中的密钥占位符
	envContent := strings.Replace(envTemplate, "SESSION_SECRET=", "SESSION_SECRET="+sessionSecret, 1)
	envContent = strings.Replace(envContent, "CONFIG_SECRET=", "CONFIG_SECRET="+configSecret, 1)

	// 写入.env文件
	// 确保目标路径不是目录
	if info, err := os.Stat(envPath); err == nil && info.IsDir() {
		log.Fatalf("无法写入.env文件：%s 是一个目录", envPath)
	}

	if err := os.WriteFile(envPath, []byte(envContent), 0600); err != nil {
		log.Fatalf("生成默认.env文件失败：%v", err)
	}

	absPath, err := filepath.Abs(envPath)
	if err != nil {
		absPath = envPath
	}
	log.Printf("✅ 首次启动：自动生成.env文件（路径：%s）", absPath)
}

// 生成指定长度的随机密钥（base64编码）
func generateRandomSecret(length int) string {
	bytes := make([]byte, length)
	_, err := rand.Read(bytes)
	if err != nil {
		log.Fatalf("生成随机密钥失败：%v", err)
	}
	return base64.URLEncoding.EncodeToString(bytes)
}

// 初始化配置（优先加载外部.env，无则生成默认）
func NewConfig() {
	// 1. 检查.env文件，不存在则生成
	if !EnvExists() {
		CreateDefaultEnv()
	}

	// 2. 加载.env文件（此时必存在）
	envPath := envFilePath()
	err := godotenv.Load(envPath)
	if err != nil {
		log.Fatalf("加载.env文件失败：%v", err)
	}

	// 3. 解析配置项
	port := serverPort()
	appURL := getEnv("APP_URL", "http://localhost:"+port)

	// SQLite 配置
	sqlitePath := getEnv("SQLITE_PATH", "./data/data.db")

	// 默认用户配置
	defaultUser := getEnv("DEFAULT_USER", "admin")
	defaultPass := getEnv("DEFAULT_PASS", "")

	// Session配置（读取.env中的值，无则生成）
	sessionSecret := getEnv("SESSION_SECRET", generateRandomSecret(32))
	// CONFIG_SECRET 不能使用未持久化的随机值，否则加密数据会在重启后失效。
	configSecret := strings.TrimSpace(os.Getenv("CONFIG_SECRET"))
	if configSecret == "" {
		log.Println("⚠️ CONFIG_SECRET 未设置：个人 Token、Passkey 和加密的存储凭据均不可用。从旧版本升级时，请将其设为原 SESSION_SECRET 的值，见升级指南「密钥与凭据」")
	}
	passkeyRPID := strings.TrimSpace(getEnv("PASSKEY_RP_ID", ""))
	passkeyOrigins := splitCommaSeparated(getEnv("PASSKEY_ORIGINS", ""))
	passkeyRPName := strings.TrimSpace(getEnv("PASSKEY_RP_NAME", "OneImg"))
	trustedProxies, err := ParseTrustedProxies(os.Getenv("TRUSTED_PROXIES"))
	if err != nil {
		log.Fatal(err)
	}
	pixels, err := processLimit("IMAGE_MAX_PIXELS", 40000000)
	if err != nil {
		log.Fatal(err)
	}
	dimension, err := processLimit("IMAGE_MAX_DIMENSION", 16384)
	if err != nil {
		log.Fatal(err)
	}

	// 初始化全局配置
	App = &Config{
		Port:           port,
		AppURL:         appURL,
		SqlitePath:     sqlitePath,
		DefaultUser:    defaultUser,
		DefaultPass:    defaultPass,
		SessionSecret:  sessionSecret,
		ConfigSecret:   configSecret,
		PasskeyRPID:    passkeyRPID,
		PasskeyOrigins: passkeyOrigins,
		PasskeyRPName:  passkeyRPName,
		TrustedProxies: trustedProxies,
		ImageMaxPixels: pixels, ImageMaxDimension: dimension,
	}
	if err := App.loadDatabaseEnvironment(); err != nil {
		log.Fatal(err)
	}

	log.Println("✅ 配置初始化完成")
}

func serverPort() string {
	return getEnv("SERVER_PORT", getEnv("PORT", "8080"))
}

func processLimit(key string, maximum int) (int, error) {
	value := strings.TrimSpace(os.Getenv(key))
	if value == "" {
		return maximum, nil
	}
	n, err := strconv.Atoi(value)
	if err != nil || n <= 0 || n > maximum {
		return 0, fmt.Errorf("%s must be positive and at most %d", key, maximum)
	}
	return n, nil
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

// 获取环境变量
func getEnv(key, defaultValue string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}
	return defaultValue
}
