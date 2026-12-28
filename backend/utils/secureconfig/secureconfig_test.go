package secureconfig

import (
	"errors"
	"strings"
	"testing"

	"oneimg/backend/config"
)

func TestConfigSecretRequiredWithoutFallback(t *testing.T) {
	original := config.App
	t.Cleanup(func() { config.App = original })

	config.App = &config.Config{ConfigSecret: "initial-secret", SessionSecret: "session-secret"}
	encrypted, err := EncryptBytes([]byte("top-secret"))
	if err != nil {
		t.Fatal(err)
	}
	encryptedBucket, err := EncryptBucketConfigValues(map[string]any{
		"webdav_url":  "https://dav.example.test",
		"webdav_user": "alice",
		"webdav_pass": "s3cr3t",
	})
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name string
		cfg  *config.Config
	}{
		{"nil app config", nil},
		{"empty config secret with session secret set", &config.Config{ConfigSecret: "", SessionSecret: "session-secret"}},
		{"whitespace config secret with session secret set", &config.Config{ConfigSecret: "   ", SessionSecret: "session-secret"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			config.App = tc.cfg
			if _, err := EncryptBytes([]byte("hello")); !errors.Is(err, ErrConfigSecretRequired) {
				t.Fatalf("EncryptBytes err = %v, want ErrConfigSecretRequired", err)
			}
			if _, err := DecryptBytes(encrypted); !errors.Is(err, ErrConfigSecretRequired) {
				t.Fatalf("DecryptBytes err = %v, want ErrConfigSecretRequired", err)
			}
			if _, err := EncryptBucketConfigValues(map[string]any{"webdav_pass": "plain"}); !errors.Is(err, ErrConfigSecretRequired) {
				t.Fatalf("EncryptBucketConfigValues err = %v, want ErrConfigSecretRequired", err)
			}
			if _, err := DecryptBucketConfigValues(encryptedBucket); !errors.Is(err, ErrConfigSecretRequired) {
				t.Fatalf("DecryptBucketConfigValues err = %v, want ErrConfigSecretRequired", err)
			}
			if _, err := GetStringValue(encryptedBucket, "webdav_pass"); !errors.Is(err, ErrConfigSecretRequired) {
				t.Fatalf("GetStringValue err = %v, want ErrConfigSecretRequired", err)
			}
			if got := GetString(encryptedBucket, "webdav_pass"); got != "" {
				t.Fatalf("GetString leaked ciphertext or non-empty value: %q", got)
			}
		})
	}
}

func TestDecryptTrimsWhitespaceAndRejectsCorruptedCiphertext(t *testing.T) {
	original := config.App
	t.Cleanup(func() { config.App = original })
	config.App = &config.Config{ConfigSecret: "secret-one"}

	encrypted, err := EncryptBytes([]byte("my-password"))
	if err != nil {
		t.Fatal(err)
	}
	padded := "  " + encrypted + "\n"
	if !IsEncryptedValue(padded) {
		t.Fatal("IsEncryptedValue did not recognize padded ciphertext")
	}
	plain, err := DecryptBytes(padded)
	if err != nil || string(plain) != "my-password" {
		t.Fatalf("DecryptBytes(padded) = (%q, %v), want (my-password, nil)", string(plain), err)
	}
	cfg := map[string]any{"webdav_pass": padded, "webdav_url": "https://dav.example.test"}
	got, err := GetStringValue(cfg, "webdav_pass")
	if err != nil || got != "my-password" {
		t.Fatalf("GetStringValue(padded) = (%q, %v), want (my-password, nil)", got, err)
	}
	decryptedMap, err := DecryptBucketConfigValues(cfg)
	if err != nil || decryptedMap["webdav_pass"] != "my-password" {
		t.Fatalf("DecryptBucketConfigValues(padded) = (%#v, %v)", decryptedMap, err)
	}

	// Wrong key must fail and never return enc:v1:... ciphertext.
	config.App = &config.Config{ConfigSecret: "secret-two"}
	if _, err := DecryptBytes(encrypted); err == nil {
		t.Fatal("DecryptBytes succeeded with wrong key")
	}
	if _, err := GetStringValue(cfg, "webdav_pass"); err == nil {
		t.Fatal("GetStringValue succeeded with wrong key")
	}
	if got := GetString(cfg, "webdav_pass"); got != "" || strings.HasPrefix(got, encryptedPrefix) {
		t.Fatalf("GetString returned %q with wrong key, want empty string", got)
	}

	// Corrupted ciphertext must fail everywhere, including EncryptBucketConfigValues pass-through.
	corrupted := map[string]any{"s3_secret_key": "enc:v1:not-valid-base64!!!"}
	if _, err := GetStringValue(corrupted, "s3_secret_key"); err == nil {
		t.Fatal("GetStringValue accepted corrupted ciphertext")
	}
	if got := GetString(corrupted, "s3_secret_key"); got != "" {
		t.Fatalf("GetString returned %q for corrupted ciphertext, want empty string", got)
	}
	if _, err := EncryptBucketConfigValues(corrupted); err == nil {
		t.Fatal("EncryptBucketConfigValues passed through corrupted ciphertext")
	}
	if _, err := DecryptBytes("plain-without-prefix"); err == nil {
		t.Fatal("DecryptBytes accepted value without enc:v1: prefix")
	}
}
