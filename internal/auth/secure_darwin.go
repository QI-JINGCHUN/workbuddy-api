//go:build darwin

// Package auth 在 macOS 上的凭证保护实现。
//
// 与 Windows DPAPI 的对应关系：
//
//	Windows                          macOS
//	-------------------------------  ------------------------------------------
//	CryptProtectData（用户绑定密钥）  Keychain 里的一条 generic password（主密钥）
//	"CryptProtectData 自动加密"      主密钥 + AES-256-GCM 逐条加密
//	dpapi:<base64> 前缀              kc:<base64> 前缀
//
// 为什么不是「像 Linux 那样明文直通 + 依赖文件权限」：
// macOS 有真正的系统级密钥管理（Keychain），且钥匙串访问受登录口令与
// Secure Enclave 保护、可跨机器隔离。放着不用而退回明文，等于让
// auths/*.json 一旦被同步盘/备份/误打包带走就直接泄露，而里面是
// 等同账号密码的 token。
//
// 为什么不把每个 token 单独存进 Keychain、JSON 里只留引用：
// 那样 Parse/Save/导入/迁移全链路都要改，且账号文件不再自包含
// （拷到另一台机器会全空）。这里用「Keychain 存主密钥、文件里存密文」，
// 保持文件自包含的形态不变，只把明文换成密文 —— 与 Windows 侧完全同构。
//
// 安全边界（部署者须知情）：
//   - 主密钥条目用 -A 添加（不绑定具体应用 ACL），否则每次读写都会弹
//     「xxx 想要使用钥匙串中的机密信息」，常驻托盘程序无法接受。代价是
//     同用户下的其它进程也能读到主密钥 —— 但这仍强于明文：文件被拷走、
//     被同步到云盘、被误提交到仓库时，密文在别的机器上解不开
//     （Keychain 条目不随文件走）。
//   - Keychain 不可用（无 GUI 会话、锁屏且未授权、`security` 被限制）时
//     降级为明文落盘并打日志，绝不因为加密失败而拒绝保存账号。
package auth

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"log"
	"os/exec"
	"strings"
	"sync"
)

// keychainPrefix macOS 加密值前缀，用于识别加密 token。
const keychainPrefix = "kc:"

// dpapiPrefix 跨平台保留：用于识别「来自 Windows 的加密值」，把它与
// 本平台的密文区分开，给出可读的迁移提示而不是笼统的解密失败。
const dpapiPrefix = "dpapi:"

// Keychain 条目坐标：service 固定为本程序，account 为固定的主密钥槽位。
const (
	keychainService = "com.workbuddy.api"
	keychainAccount = "auth-master-key"
)

var (
	masterKeyOnce sync.Once
	masterKeyVal  []byte
	masterKeyErr  error
)

// EncryptSecret 用主密钥 AES-256-GCM 加密敏感串，返回 "kc:" + base64(nonce||密文)。
//
// 入参为空、已是密文、或加密失败时原样返回 —— 与 Windows 侧同一条降级纪律：
// 加密不可用不能让用户存不了账号。
func EncryptSecret(plain string) string {
	if plain == "" || strings.HasPrefix(plain, keychainPrefix) || strings.HasPrefix(plain, dpapiPrefix) {
		return plain
	}
	key, err := masterKey()
	if err != nil {
		log.Printf("auth: 取 Keychain 主密钥失败，本次以明文落盘：%v", err)
		return plain
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return plain
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return plain
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return plain
	}
	sealed := gcm.Seal(nil, nonce, []byte(plain), nil)
	return keychainPrefix + base64.StdEncoding.EncodeToString(append(nonce, sealed...))
}

// DecryptSecret 解密 "kc:" 密文。
//
//   - 明文（无前缀）→ 原样返回
//   - kc: 密文 → 解密；失败返回空串并告警
//   - dpapi: 密文（来自 Windows 的 auths 文件）→ 返回空串并告警
//
// 失败一律返回空串而不是密文：上层会把空 token 判为「凭证不可用」，
// 比拿密文去请求上游换回一堆 401 更容易排查。
func DecryptSecret(s string) string {
	if strings.HasPrefix(s, dpapiPrefix) {
		log.Printf("auth: 检测到 Windows DPAPI 密文，当前平台无法解密 —— " +
			"该账号凭证不可用，请在当前平台的管理面板里重新登录")
		return ""
	}
	if !strings.HasPrefix(s, keychainPrefix) {
		return s
	}
	key, err := masterKey()
	if err != nil {
		log.Printf("auth: 取 Keychain 主密钥失败，无法解密凭证：%v", err)
		return ""
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(s, keychainPrefix))
	if err != nil {
		log.Printf("auth: 凭证密文不是合法 base64，已置为不可用")
		return ""
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return ""
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return ""
	}
	if len(raw) < gcm.NonceSize() {
		log.Printf("auth: 凭证密文长度异常，已置为不可用")
		return ""
	}
	plain, err := gcm.Open(nil, raw[:gcm.NonceSize()], raw[gcm.NonceSize():], nil)
	if err != nil {
		// 最常见的成因：换了机器 / 换了登录用户 / 钥匙串条目被删 —— 主密钥变了。
		log.Printf("auth: 凭证解密失败（主密钥已变更或密文来自其它机器）—— " +
			"该账号凭证不可用，请重新登录")
		return ""
	}
	return string(plain)
}

// masterKey 取（必要时创建）Keychain 中的 32 字节主密钥，进程内缓存。
func masterKey() ([]byte, error) {
	masterKeyOnce.Do(func() {
		masterKeyVal, masterKeyErr = loadOrCreateMasterKey()
	})
	return masterKeyVal, masterKeyErr
}

// loadOrCreateMasterKey 读 Keychain 主密钥；不存在则随机生成并写入。
func loadOrCreateMasterKey() ([]byte, error) {
	out, err := exec.Command("security", "find-generic-password",
		"-s", keychainService, "-a", keychainAccount, "-w").Output()
	if err == nil {
		raw, derr := base64.StdEncoding.DecodeString(strings.TrimSpace(string(out)))
		if derr == nil && len(raw) == 32 {
			return raw, nil
		}
		return nil, errors.New("Keychain 中的主密钥格式异常（长度或编码不符）")
	}

	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		return nil, err
	}
	enc := base64.StdEncoding.EncodeToString(key)
	// -U 覆盖同名条目；-A 不绑定应用 ACL（见文件头「安全边界」）。
	// 注意：密钥以命令行参数传入，同用户进程在写入的瞬间可从 ps 看到，
	// 但条目本身随后只受 Keychain 保护。这是 security(1) 的固有限制。
	if out, err := exec.Command("security", "add-generic-password",
		"-s", keychainService, "-a", keychainAccount,
		"-w", enc, "-U", "-A").CombinedOutput(); err != nil {
		return nil, errors.New("写入 Keychain 失败：" + strings.TrimSpace(string(out)))
	}
	return key, nil
}
