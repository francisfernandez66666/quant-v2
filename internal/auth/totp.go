package auth

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base32"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"net/url"
	"strings"
	"time"
	"unicode"
)

// totp.go — §EVAL07-20261220 完整 RFC 6238 TOTP（HMAC-SHA1 / 6 位 / 30s / ±1 step）。
//
// 安全边界：
//   - 只使用 Go 标准库（crypto/hmac、crypto/sha1）实现 RFC 6238 / RFC 4226；
//   - 种子 20 字节（160-bit）随机、Base32 无填充；不写日志、不落明文；
//   - 校验比较一律常量时间（crypto/subtle）；
//   - 恢复码 8 枚，只落 SHA-256 哈希，一次使用即失效。
//
// English: full RFC 6238 TOTP (HMAC-SHA1, 6 digits, 30s step, ±1 skew) using only the
// standard library, plus one-time hashed recovery codes.
const (
	totpDigits = 6
	totpPeriod = 30
	totpSkew   = 1
	// recoveryCodeCount 恢复码数量（一次性）。
	recoveryCodeCount = 8
	// recoveryCodeBytes 每枚恢复码的随机熵（80-bit，Base32 后 16 字符）。
	recoveryCodeBytes = 10
	// MFAIssuer otpauth URI 的发行方显示名。
	MFAIssuer = "Quant"
)

// GenerateTOTPSecret 生成 20 字节随机种子并编码为无填充 Base32（32 字符）。
func GenerateTOTPSecret() (string, error) {
	b := make([]byte, 20)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("generate totp secret: %w", err)
	}
	return base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(b), nil
}

// decodeTOTPSecret 把用户/配置中的 Base32 种子解码为原始字节（容忍大小写与空格/填充）。
func decodeTOTPSecret(secret string) ([]byte, error) {
	s := strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) {
			return -1
		}
		return unicode.ToUpper(r)
	}, secret)
	s = strings.TrimRight(s, "=")
	if s == "" {
		return nil, fmt.Errorf("empty totp secret")
	}
	b, err := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(s)
	if err != nil {
		return nil, fmt.Errorf("decode totp secret: %w", err)
	}
	return b, nil
}

// BuildOTPAuthURI 构造标准 otpauth:// 配置 URI（供二维码/手动录入使用）。
// 格式：otpauth://totp/Quant:<username>?secret=<base32>&issuer=Quant
func BuildOTPAuthURI(account, secret string) string {
	return fmt.Sprintf("otpauth://totp/%s:%s?secret=%s&issuer=%s",
		url.PathEscape(MFAIssuer), url.PathEscape(account), url.QueryEscape(secret), url.QueryEscape(MFAIssuer))
}

// hotpSHA1 RFC 4226 动态截断（digits 位十进制，支持测试用 6/8 位）。
func hotpSHA1(key []byte, counter uint64, digits int) string {
	var buf [8]byte
	binary.BigEndian.PutUint64(buf[:], counter)
	mac := hmac.New(sha1.New, key)
	mac.Write(buf[:])
	sum := mac.Sum(nil)
	offset := int(sum[len(sum)-1] & 0x0f)
	bin := (uint32(sum[offset]&0x7f) << 24) |
		(uint32(sum[offset+1]) << 16) |
		(uint32(sum[offset+2]) << 8) |
		uint32(sum[offset+3])
	mod := uint32(1)
	for i := 0; i < digits; i++ {
		mod *= 10
	}
	return fmt.Sprintf("%0*d", digits, bin%mod)
}

// TOTPCodeAt 按 RFC 6238（HMAC-SHA1、30s 步长、6 位）生成指定时刻的动态码。
func TOTPCodeAt(secret string, at time.Time) (string, error) {
	key, err := decodeTOTPSecret(secret)
	if err != nil {
		return "", err
	}
	step := at.Unix() / totpPeriod
	if step < 0 {
		step = 0
	}
	return hotpSHA1(key, uint64(step), totpDigits), nil
}

// totpCodeAtStep 生成指定步长的 6 位码（测试/内部使用）。
func totpCodeAtStep(secret string, step int64) (string, error) {
	key, err := decodeTOTPSecret(secret)
	if err != nil {
		return "", err
	}
	if step < 0 {
		step = 0
	}
	return hotpSHA1(key, uint64(step), totpDigits), nil
}

// cleanTOTPCode 去空白；只接受纯数字（长度必须为 6）。
func cleanTOTPCode(code string) (string, bool) {
	c := strings.TrimSpace(code)
	if len(c) != totpDigits {
		return "", false
	}
	for i := 0; i < len(c); i++ {
		if c[i] < '0' || c[i] > '9' {
			return "", false
		}
	}
	return c, true
}

// VerifyTOTPCode 校验 6 位 TOTP，允许 ±1 步时钟偏移（共 3 个窗口），
// 返回命中步长与是否通过；内部比较为常量时间。不负责重放（由 Manager 记录 lastStep）。
func VerifyTOTPCode(secret, code string, at time.Time) (int64, bool) {
	c, ok := cleanTOTPCode(code)
	if !ok {
		return 0, false
	}
	key, err := decodeTOTPSecret(secret)
	if err != nil {
		return 0, false
	}
	current := at.Unix() / totpPeriod
	matched := false
	var matchedStep int64
	for delta := int64(-totpSkew); delta <= totpSkew; delta++ {
		step := current + delta
		if step < 0 {
			continue
		}
		expected := hotpSHA1(key, uint64(step), totpDigits)
		if subtle.ConstantTimeCompare([]byte(expected), []byte(c)) == 1 && !matched {
			matched = true
			matchedStep = step
		}
	}
	return matchedStep, matched
}

// ── 恢复码（一次性）──

// generateRecoveryCodes 生成 8 枚恢复码（展示格式 XXXX-XXXX-XXXX-XXXX）与对应 SHA-256 哈希。
func generateRecoveryCodes() (codes []string, hashes []string, err error) {
	enc := base32.StdEncoding.WithPadding(base32.NoPadding)
	for i := 0; i < recoveryCodeCount; i++ {
		b := make([]byte, recoveryCodeBytes)
		if _, e := rand.Read(b); e != nil {
			return nil, nil, fmt.Errorf("generate recovery code: %w", e)
		}
		raw := enc.EncodeToString(b) // 16 字符
		formatted := raw[0:4] + "-" + raw[4:8] + "-" + raw[8:12] + "-" + raw[12:16]
		codes = append(codes, formatted)
		hashes = append(hashes, hashRecoveryCode(normalizeRecoveryCode(formatted)))
	}
	return codes, hashes, nil
}

// normalizeRecoveryCode 归一恢复码：去连字符/空白并转大写。
func normalizeRecoveryCode(code string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) || r == '-' {
			return -1
		}
		return unicode.ToUpper(r)
	}, code)
}

// hashRecoveryCode 计算归一化恢复码的 SHA-256 hex（落盘只存该值）。
func hashRecoveryCode(normalized string) string {
	sum := sha256.Sum256([]byte(normalized))
	return hex.EncodeToString(sum[:])
}
