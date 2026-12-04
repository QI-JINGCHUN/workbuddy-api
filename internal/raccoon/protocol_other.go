//go:build !windows && !darwin

// protocol_other.go 既非 Windows 也非 macOS 的退化实现（Linux / 容器）。
//
// 协议回调接管依赖平台原生的 URL scheme 注册（Windows 是注册表 + 命令行唤起，
// macOS 是 LaunchServices + Apple Event），Linux 上没有统一机制，故按
// 「不支持」处理 —— 调用方拿到 ErrProtocolUnsupported 后应引导用户改用其他
// 登录方式或本机导入。
//
// ⚠️ 本文件必须排除 darwin：macOS 有真实实现（protocol_darwin.go），
// 若这里仍用 `!windows`，两者会同时编译并因重复声明而失败。
package raccoon

// HijackProtocol 非 Windows 恒失败。
func HijackProtocol(exePath, backupFP string) error { return ErrProtocolUnsupported }

// RestoreProtocol 非 Windows 无注册表可改：恒成功且不改动任何东西。
func RestoreProtocol(backupFP string) (bool, error) { return false, nil }

// IsHijackedBy 非 Windows 恒 false。
func IsHijackedBy(exePath string) bool { return false }

// HasPendingHijack 非 Windows 恒 false。
func HasPendingHijack(stateDir string) bool { return false }

// CurrentProtocolCommand 非 Windows 恒空串。
func CurrentProtocolCommand() string { return "" }
