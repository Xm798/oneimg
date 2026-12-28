package secureconfig

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"

	"oneimg/backend/config"
)

const encryptedPrefix = "enc:v1:"

var ErrConfigSecretRequired = errors.New("CONFIG_SECRET 不能为空")

var bucketSensitiveKeys = map[string]struct{}{
	"s3_access_key": {},
	"s3_secret_key": {},
	"r2_access_key": {},
	"r2_secret_key": {},
	"ftp_user":      {},
	"ftp_pass":      {},
	"webdav_user":   {},
	"webdav_pass":   {},
}

func EncryptBucketConfigValues(configMap map[string]any) (map[string]any, error) {
	return encryptMapValues(configMap, bucketSensitiveKeys)
}

func DecryptBucketConfigValues(configMap map[string]any) (map[string]any, error) {
	return decryptMapValues(configMap, bucketSensitiveKeys)
}

func MaskBucketConfigValues(configMap map[string]any) map[string]any {
	return maskMapValues(configMap, bucketSensitiveKeys)
}

func IsBucketSensitiveKey(key string) bool {
	_, ok := bucketSensitiveKeys[key]
	return ok
}

func IsEncryptedValue(value string) bool {
	return strings.HasPrefix(strings.TrimSpace(value), encryptedPrefix)
}

// EncryptBytes encrypts opaque application data with CONFIG_SECRET.
func EncryptBytes(plainText []byte) (string, error) {
	return encryptString(string(plainText))
}

// DecryptBytes decrypts opaque application data encrypted by EncryptBytes.
func DecryptBytes(cipherText string) ([]byte, error) {
	plainText, err := decryptString(cipherText)
	if err != nil {
		return nil, err
	}
	return []byte(plainText), nil
}

func GetStringValue(configMap map[string]any, key string) (string, error) {
	if configMap == nil {
		return "", nil
	}
	value := toString(configMap[key])
	if value == "" {
		return "", nil
	}

	if IsBucketSensitiveKey(key) && IsEncryptedValue(value) {
		return decryptString(value)
	}

	return value, nil
}

func GetString(configMap map[string]any, key string) string {
	value, err := GetStringValue(configMap, key)
	if err != nil {
		return ""
	}
	return value
}

func GetInt(configMap map[string]any, key string) int {
	if configMap == nil {
		return 0
	}
	switch value := configMap[key].(type) {
	case int:
		return value
	case int32:
		return int(value)
	case int64:
		return int(value)
	case float64:
		return int(value)
	case float32:
		return int(value)
	case string:
		parsed, err := strconv.Atoi(strings.TrimSpace(value))
		if err == nil {
			return parsed
		}
	}
	return 0
}

func encryptMapValues(configMap map[string]any, sensitiveKeys map[string]struct{}) (map[string]any, error) {
	result := make(map[string]any, len(configMap))
	for key, value := range configMap {
		result[key] = value
		if _, ok := sensitiveKeys[key]; !ok {
			continue
		}
		stringValue := strings.TrimSpace(toString(value))
		if stringValue == "" {
			result[key] = stringValue
			continue
		}
		if IsEncryptedValue(stringValue) {
			if _, err := decryptString(stringValue); err != nil {
				return nil, err
			}
			result[key] = stringValue
			continue
		}
		encrypted, err := encryptString(stringValue)
		if err != nil {
			return nil, err
		}
		result[key] = encrypted
	}
	return result, nil
}

func decryptMapValues(configMap map[string]any, sensitiveKeys map[string]struct{}) (map[string]any, error) {
	result := make(map[string]any, len(configMap))
	for key, value := range configMap {
		result[key] = value
		if _, ok := sensitiveKeys[key]; !ok {
			continue
		}
		stringValue := toString(value)
		if stringValue == "" || !IsEncryptedValue(stringValue) {
			result[key] = stringValue
			continue
		}
		decrypted, err := decryptString(stringValue)
		if err != nil {
			return nil, err
		}
		result[key] = decrypted
	}
	return result, nil
}

func maskMapValues(configMap map[string]any, sensitiveKeys map[string]struct{}) map[string]any {
	result := make(map[string]any, len(configMap))
	for key, value := range configMap {
		result[key] = value
		if _, ok := sensitiveKeys[key]; ok {
			strVal := strings.TrimSpace(toString(value))
			if strVal != "" {
				result[key] = ""
				result[key+"_configured"] = true
			} else {
				result[key] = ""
				result[key+"_configured"] = false
			}
		}
	}
	return result
}

func encryptString(plainText string) (string, error) {
	secret, err := getSecretKey()
	if err != nil {
		return "", err
	}
	block, err := aes.NewCipher(secret)
	if err != nil {
		return "", err
	}

	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}

	nonce := make([]byte, gcm.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return "", err
	}

	cipherText := gcm.Seal(nonce, nonce, []byte(plainText), nil)
	return encryptedPrefix + base64.StdEncoding.EncodeToString(cipherText), nil
}

func decryptString(cipherText string) (string, error) {
	secret, err := getSecretKey()
	if err != nil {
		return "", err
	}
	trimmed := strings.TrimSpace(cipherText)
	if !strings.HasPrefix(trimmed, encryptedPrefix) {
		return "", errors.New("密文格式无效")
	}
	encoded := strings.TrimPrefix(trimmed, encryptedPrefix)
	raw, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return "", err
	}

	block, err := aes.NewCipher(secret)
	if err != nil {
		return "", err
	}

	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}

	nonceSize := gcm.NonceSize()
	if len(raw) < nonceSize {
		return "", errors.New("密文格式无效")
	}

	nonce, cipherBytes := raw[:nonceSize], raw[nonceSize:]
	plain, err := gcm.Open(nil, nonce, cipherBytes, nil)
	if err != nil {
		return "", err
	}
	return string(plain), nil
}

func getSecretKey() ([]byte, error) {
	if config.App == nil {
		return nil, ErrConfigSecretRequired
	}
	secret := strings.TrimSpace(config.App.ConfigSecret)
	if secret == "" {
		return nil, ErrConfigSecretRequired
	}
	sum := sha256.Sum256([]byte(secret))
	return sum[:], nil
}

func toString(value any) string {
	switch val := value.(type) {
	case nil:
		return ""
	case string:
		return val
	case fmt.Stringer:
		return val.String()
	case float64:
		return strconv.FormatFloat(val, 'f', -1, 64)
	case float32:
		return strconv.FormatFloat(float64(val), 'f', -1, 32)
	case int:
		return strconv.Itoa(val)
	case int64:
		return strconv.FormatInt(val, 10)
	case int32:
		return strconv.FormatInt(int64(val), 10)
	case uint64:
		return strconv.FormatUint(val, 10)
	case uint32:
		return strconv.FormatUint(uint64(val), 10)
	case bool:
		return strconv.FormatBool(val)
	default:
		return fmt.Sprintf("%v", val)
	}
}

func ConstantTimeEqual(a, b string) bool {
	if len(a) == 0 || len(b) == 0 {
		return false
	}
	macA := hmac.New(sha256.New, []byte("oneimg-constant-time"))
	macA.Write([]byte(a))
	macB := hmac.New(sha256.New, []byte("oneimg-constant-time"))
	macB.Write([]byte(b))
	return subtle.ConstantTimeCompare(macA.Sum(nil), macB.Sum(nil)) == 1
}
