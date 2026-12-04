//go:build !darwin

// urlevent_other.go 非 macOS 平台的空实现。
//
// 自定义协议深链在 Windows 上走「注册表命令行唤起独立进程」的路径
// （见 cmd/workbuddy-api 的 handleRaccoonCallback），根本不需要在常驻进程里
// 装事件处理器；Linux 不支持该机制。故除 macOS 外统一为空操作。
package raccoon

// InstallURLEventHandler 非 macOS 平台无操作。
func InstallURLEventHandler(stateDir string) {}
