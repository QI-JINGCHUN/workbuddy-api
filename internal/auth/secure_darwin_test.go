//go:build darwin

package auth

import (
	"strings"
	"testing"
)

// TestKeychainEncryptRoundTrip 主密钥来自 Keychain 的 AES-GCM 加解密往返。
//
// Keychain 不可用时（无 GUI 会话、`security` 被策略禁用、CI 里的匿名会话）
// EncryptSecret 会按设计降级为明文 —— 那种情况下 Skip，而不是判失败：
// 降级本身是有意为之的可用性保障，不是缺陷。
func TestKeychainEncryptRoundTrip(t *testing.T) {
	plain := "eyJhbGciOiJIUzI1NiJ9.fake-payload.signature-中文测试"
	enc := EncryptSecret(plain)
	if enc == plain {
		t.Skip("Keychain 不可用，EncryptSecret 已按设计降级为明文")
	}
	if !strings.HasPrefix(enc, keychainPrefix) {
		t.Fatalf("加密值缺少 %s 前缀：%q", keychainPrefix, enc)
	}
	if got := DecryptSecret(enc); got != plain {
		t.Errorf("往返不一致：got %q, want %q", got, plain)
	}
}

// TestKeychainCiphertextIsRandomized 同一明文两次加密结果必须不同。
// 拼错 nonce（或误用 ECB）时这条会挂 —— 那是「看起来加密了、其实等价于明文库」
// 的典型缺陷。
func TestKeychainCiphertextIsRandomized(t *testing.T) {
	plain := "same-plaintext"
	a, b := EncryptSecret(plain), EncryptSecret(plain)
	if a == plain || b == plain {
		t.Skip("Keychain 不可用，EncryptSecret 已按设计降级为明文")
	}
	if a == b {
		t.Error("两次加密结果相同：nonce 没有随机化")
	}
}

// TestKeychainRejectsTamperedCiphertext 篡改密文必须解不出来（GCM 认证失败）。
func TestKeychainRejectsTamperedCiphertext(t *testing.T) {
	plain := "tamper-me"
	enc := EncryptSecret(plain)
	if enc == plain {
		t.Skip("Keychain 不可用，EncryptSecret 已按设计降级为明文")
	}
	// 翻掉 base64 载荷的最后一个字符，触发 GCM tag 校验失败。
	body := strings.TrimPrefix(enc, keychainPrefix)
	last := body[len(body)-1]
	repl := byte('A')
	if last == 'A' {
		repl = 'B'
	}
	tampered := keychainPrefix + body[:len(body)-1] + string(repl)
	if got := DecryptSecret(tampered); got != "" {
		t.Errorf("被篡改的密文应解为空串，got %q", got)
	}
}

// TestDecryptSecretRejectsDPAPIOnDarwin Windows 生成的 dpapi: 密文在 macOS 上
// 必须解为空串并提示重新登录，不能原样当 token 用。
func TestDecryptSecretRejectsDPAPIOnDarwin(t *testing.T) {
	if got := DecryptSecret("dpapi:AQAAANCMfakeciphertext"); got != "" {
		t.Errorf("dpapi: 密文应解为空串，got %q", got)
	}
	if got := DecryptSecret("plain-token"); got != "plain-token" {
		t.Errorf("明文应原样返回，got %q", got)
	}
}
