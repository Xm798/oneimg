package config

import (
	"bytes"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/joho/godotenv"
)

func TestCreateDefaultEnvUsesDataDirectory(t *testing.T) {
	originalWorkingDirectory, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	tempDirectory := t.TempDir()
	t.Cleanup(func() {
		_ = os.Chdir(originalWorkingDirectory)
	})
	if err := os.Chdir(tempDirectory); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ONEIMG_ENV_FILE", "")

	CreateDefaultEnv()
	envPath := filepath.Join("data", ".env")
	values, err := godotenv.Read(envPath)
	if err != nil {
		t.Fatal(err)
	}
	if values["SESSION_SECRET"] == "" || values["CONFIG_SECRET"] == "" {
		t.Fatal("generated environment file is missing persistent secrets")
	}
	if values["SQLITE_PATH"] != "./data/data.db" {
		t.Fatalf("SQLITE_PATH = %q, want ./data/data.db", values["SQLITE_PATH"])
	}
	if values["PASSKEY_RP_ID"] != "" || values["PASSKEY_ORIGINS"] != "" || values["PASSKEY_RP_NAME"] != "OneImg" {
		t.Fatalf("generated environment file has unexpected Passkey defaults")
	}
	for _, key := range []string{
		"DB_HOST",
		"DB_PORT",
		"DB_USER",
		"DB_PASSWORD",
		"DB_NAME",
		"DB_CA_CERT_PATH",
		"DB_SKIP_CERT_VERIFY",
		"MAX_FILE_SIZE",
		"ALLOWED_TYPES",
		"JWT_SECRET",
	} {
		if _, exists := values[key]; exists {
			t.Fatalf("generated environment file still contains removed setting %s", key)
		}
	}
	if _, err := os.Stat(".env"); !os.IsNotExist(err) {
		t.Fatalf("unexpected root environment file: %v", err)
	}
}

func TestTrustedProxiesValidation(t *testing.T) {
	for _, value := range []string{"localhost", "invalid/24", "0.0.0.0/0", "::/0", "::ffff:0.0.0.0/96"} {
		if _, err := ParseTrustedProxies(value); err == nil {
			t.Fatalf("accepted %q", value)
		}
	}
	for _, value := range []string{"", "127.0.0.1,192.0.2.0/24,2001:db8::/32"} {
		if _, err := ParseTrustedProxies(value); err != nil {
			t.Fatal(err)
		}
	}
}

func TestExistingRootEnvTakesPrecedence(t *testing.T) {
	originalWorkingDirectory, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	tempDirectory := t.TempDir()
	t.Cleanup(func() {
		_ = os.Chdir(originalWorkingDirectory)
	})
	if err := os.Chdir(tempDirectory); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ONEIMG_ENV_FILE", "")
	if err := os.WriteFile(".env", []byte("CONFIG_SECRET=existing\n"), 0600); err != nil {
		t.Fatal(err)
	}

	if got := envFilePath(); got != ".env" {
		t.Fatalf("envFilePath() = %q, want .env", got)
	}
}

func TestNewConfigDoesNotInventEphemeralConfigSecret(t *testing.T) {
	originalWorkingDirectory, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	tempDirectory := t.TempDir()
	t.Cleanup(func() {
		_ = os.Chdir(originalWorkingDirectory)
	})
	if err := os.Chdir(tempDirectory); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ONEIMG_ENV_FILE", filepath.Join(tempDirectory, ".env"))
	t.Setenv("CONFIG_SECRET", "")
	content := "SERVER_PORT=8080\nAPP_URL=http://localhost:8080\nSQLITE_PATH=./data/data.db\nSESSION_SECRET=stable-session-secret\nCONFIG_SECRET=\n"
	if err := os.WriteFile(".env", []byte(content), 0600); err != nil {
		t.Fatal(err)
	}

	var logged bytes.Buffer
	previous := log.Writer()
	log.SetOutput(&logged)
	t.Cleanup(func() { log.SetOutput(previous) })

	NewConfig()
	if App.ConfigSecret != "" {
		t.Fatal("missing CONFIG_SECRET was replaced by an ephemeral secret")
	}
	if !strings.Contains(logged.String(), "CONFIG_SECRET 未设置") {
		t.Fatalf("missing CONFIG_SECRET was not reported: %q", logged.String())
	}
	if strings.Contains(logged.String(), App.SessionSecret) {
		t.Fatal("startup log exposed SESSION_SECRET")
	}

	logged.Reset()
	t.Setenv("CONFIG_SECRET", "configured-secret")
	NewConfig()
	if strings.Contains(logged.String(), "CONFIG_SECRET") || strings.Contains(logged.String(), "configured-secret") {
		t.Fatalf("configured CONFIG_SECRET was reported: %q", logged.String())
	}
}

func TestEnsureEnvPathHandlesDirectoriesSafely(t *testing.T) {
	t.Run("missing path", func(t *testing.T) {
		target := filepath.Join(t.TempDir(), ".env")
		exists, err := ensureEnvPath(target)
		if err != nil || exists {
			t.Fatalf("ensureEnvPath(missing) = (%v, %v), want (false, nil)", exists, err)
		}
	})

	t.Run("regular file", func(t *testing.T) {
		target := filepath.Join(t.TempDir(), ".env")
		if err := os.WriteFile(target, []byte("SERVER_PORT=8080\n"), 0600); err != nil {
			t.Fatal(err)
		}
		exists, err := ensureEnvPath(target)
		if err != nil || !exists {
			t.Fatalf("ensureEnvPath(file) = (%v, %v), want (true, nil)", exists, err)
		}
	})

	t.Run("empty directory is removed", func(t *testing.T) {
		target := filepath.Join(t.TempDir(), ".env")
		if err := os.Mkdir(target, 0755); err != nil {
			t.Fatal(err)
		}
		exists, err := ensureEnvPath(target)
		if err != nil || exists {
			t.Fatalf("ensureEnvPath(empty dir) = (%v, %v), want (false, nil)", exists, err)
		}
		if _, err := os.Stat(target); !os.IsNotExist(err) {
			t.Fatalf("empty directory still exists: %v", err)
		}
	})

	t.Run("non-empty directory fails and preserves contents", func(t *testing.T) {
		target := filepath.Join(t.TempDir(), ".env")
		if err := os.Mkdir(target, 0755); err != nil {
			t.Fatal(err)
		}
		sentinel := filepath.Join(target, "keep.txt")
		if err := os.WriteFile(sentinel, []byte("important"), 0600); err != nil {
			t.Fatal(err)
		}
		exists, err := ensureEnvPath(target)
		if err == nil || exists {
			t.Fatalf("ensureEnvPath(non-empty dir) = (%v, %v), want (false, error)", exists, err)
		}
		data, readErr := os.ReadFile(sentinel)
		if readErr != nil || string(data) != "important" {
			t.Fatalf("sentinel file was modified or removed: data=%q err=%v", string(data), readErr)
		}
	})

	t.Run("symlink to directory fails and preserves symlink", func(t *testing.T) {
		root := t.TempDir()
		realDir := filepath.Join(root, "realdir")
		if err := os.Mkdir(realDir, 0755); err != nil {
			t.Fatal(err)
		}
		link := filepath.Join(root, ".env")
		if err := os.Symlink(realDir, link); err != nil {
			t.Fatal(err)
		}
		exists, err := ensureEnvPath(link)
		if err == nil || exists {
			t.Fatalf("ensureEnvPath(symlink dir) = (%v, %v), want (false, error)", exists, err)
		}
		if _, statErr := os.Lstat(link); statErr != nil {
			t.Fatalf("symlink was removed: %v", statErr)
		}
	})
}
