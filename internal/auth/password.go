// Package auth 提供零第三方依赖的密码哈希、会话管理与登录限流能力。
package auth

import (
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"fmt"
	"strconv"
	"strings"
)

const (
	// DefaultIterations 是 PBKDF2-SHA256 默认迭代次数。
	DefaultIterations = 210000
	minIterations     = 10000
	maxIterations     = 2000000
	saltSize          = 16
	keySize           = 32

	// MinPasswordLen / MaxPasswordLen 限定管理员密码长度边界。
	MinPasswordLen = 6
	MaxPasswordLen = 128
)

// HashPassword 使用 PBKDF2-SHA256 生成随机盐密码哈希。
// 编码格式为 pbkdf2$sha256$<iter>$<salt_b64>$<dk_b64>。
func HashPassword(password string) (string, error) {
	if len(password) < MinPasswordLen {
		return "", fmt.Errorf("密码长度至少为 %d 位", MinPasswordLen)
	}
	if len(password) > MaxPasswordLen {
		return "", fmt.Errorf("密码长度不能超过 %d 位", MaxPasswordLen)
	}
	salt := make([]byte, saltSize)
	if _, err := rand.Read(salt); err != nil {
		return "", fmt.Errorf("生成随机盐失败: %w", err)
	}
	dk, err := pbkdf2.Key(sha256.New, password, salt, DefaultIterations, keySize)
	if err != nil {
		return "", fmt.Errorf("派生密码哈希失败: %w", err)
	}
	return fmt.Sprintf(
		"pbkdf2$sha256$%d$%s$%s",
		DefaultIterations,
		base64.RawStdEncoding.EncodeToString(salt),
		base64.RawStdEncoding.EncodeToString(dk),
	), nil
}

// VerifyPassword 校验明文密码是否匹配编码后的 PBKDF2-SHA256 哈希。
func VerifyPassword(password, encoded string) bool {
	if password == "" || len(password) > MaxPasswordLen {
		return false
	}
	iter, salt, expectedDK, ok := parseHash(encoded)
	if !ok {
		return false
	}
	dk, err := pbkdf2.Key(sha256.New, password, salt, iter, len(expectedDK))
	if err != nil {
		return false
	}
	return subtle.ConstantTimeCompare(dk, expectedDK) == 1
}

// IsValidHash 校验密码哈希字符串格式是否合法。
func IsValidHash(encoded string) bool {
	_, _, _, ok := parseHash(encoded)
	return ok
}

func parseHash(encoded string) (iter int, salt, dk []byte, ok bool) {
	parts := strings.Split(encoded, "$")
	if len(parts) != 5 || parts[0] != "pbkdf2" || parts[1] != "sha256" {
		return 0, nil, nil, false
	}
	n, err := strconv.Atoi(parts[2])
	if err != nil || n < minIterations || n > maxIterations {
		return 0, nil, nil, false
	}
	salt, err = base64.RawStdEncoding.DecodeString(parts[3])
	if err != nil || len(salt) < 8 || len(salt) > 64 {
		return 0, nil, nil, false
	}
	dk, err = base64.RawStdEncoding.DecodeString(parts[4])
	if err != nil || len(dk) != keySize {
		return 0, nil, nil, false
	}
	return n, salt, dk, true
}

// GenerateAPIKey 生成高熵 API Key（用于脚本 Bearer Token 鉴权）。
func GenerateAPIKey() (string, error) {
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", fmt.Errorf("生成 API Key 失败: %w", err)
	}
	return "sgk_" + base64.RawURLEncoding.EncodeToString(raw), nil
}
