package auth

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	dataio "quant-trading-v2/internal/data"
)

// mfa_crypto.go — §EVAL07-20261220 MFA 种子静态加密（AES-256-GCM）。
//
// 密钥文件：<dataDir>/mfa.key（32 字节随机，0600，首次录入时才原子创建）。
// auth.json 只落密文（前缀 v1: + Base64(nonce||ciphertext)）；AAD 绑定用户 ID，
// 防止密文被复制到另一个账号记录下重放。明文种子/恢复码绝不落盘/不写日志。
const (
	mfaKeyFile   = "mfa.key"
	mfaKeySize   = 32
	mfaEncPrefix = "v1:"
)

// mfaAAD 生成绑定用户的 GCM 附加认证数据。
func mfaAAD(userID string) []byte {
	return []byte("quant-mfa-v1:" + userID)
}

// loadOrCreateMFAKeyLocked 读取（或首次创建）MFA 主密钥；调用方须持有 m.mu 写锁。
// 密钥文件权限 0600，经 dataio.AtomicWrite 原子落盘（fsync+唯一临时名）。
func (m *Manager) loadOrCreateMFAKeyLocked(create bool) ([]byte, error) {
	path := filepath.Join(m.dataDir, mfaKeyFile)
	b, err := os.ReadFile(path)
	if err == nil {
		if len(b) != mfaKeySize {
			return nil, fmt.Errorf("invalid mfa key length: %d", len(b))
		}
		return b, nil
	}
	if !os.IsNotExist(err) {
		return nil, fmt.Errorf("read mfa key: %w", err)
	}
	if !create {
		return nil, errors.New("mfa key missing")
	}
	if err := os.MkdirAll(m.dataDir, 0o755); err != nil {
		return nil, fmt.Errorf("create data dir: %w", err)
	}
	key := make([]byte, mfaKeySize)
	if _, err := rand.Read(key); err != nil {
		return nil, fmt.Errorf("generate mfa key: %w", err)
	}
	if err := dataio.AtomicWrite(path, key, 0o600); err != nil {
		return nil, fmt.Errorf("write mfa key: %w", err)
	}
	return key, nil
}

// encryptSecretLocked 用 AES-256-GCM 加密 TOTP 种子；调用方须持有写锁。
func (m *Manager) encryptSecretLocked(secret, userID string) (string, error) {
	key, err := m.loadOrCreateMFAKeyLocked(true)
	if err != nil {
		return "", err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return "", fmt.Errorf("create mfa cipher: %w", err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", fmt.Errorf("create mfa gcm: %w", err)
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", fmt.Errorf("generate mfa nonce: %w", err)
	}
	ct := gcm.Seal(nil, nonce, []byte(secret), mfaAAD(userID))
	out := append(nonce, ct...)
	return mfaEncPrefix + base64.StdEncoding.EncodeToString(out), nil
}

// decryptSecretLocked 解密 AES-256-GCM 密文；调用方须持有写锁（或读锁，仅读文件）。
func (m *Manager) decryptSecretLocked(enc, userID string) (string, error) {
	if !strings.HasPrefix(enc, mfaEncPrefix) {
		return "", errors.New("invalid mfa ciphertext prefix")
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(enc, mfaEncPrefix))
	if err != nil {
		return "", fmt.Errorf("decode mfa ciphertext: %w", err)
	}
	key, err := m.loadOrCreateMFAKeyLocked(false)
	if err != nil {
		return "", err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return "", fmt.Errorf("create mfa cipher: %w", err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", fmt.Errorf("create mfa gcm: %w", err)
	}
	if len(raw) < gcm.NonceSize() {
		return "", errors.New("mfa ciphertext too short")
	}
	nonce := raw[:gcm.NonceSize()]
	ct := raw[gcm.NonceSize():]
	pt, err := gcm.Open(nil, nonce, ct, mfaAAD(userID))
	if err != nil {
		return "", errors.New("mfa ciphertext authentication failed")
	}
	return string(pt), nil
}
