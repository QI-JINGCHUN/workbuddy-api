//go:build darwin

// protocol_darwin.go macOS 的协议回调接管实现。
//
// 对应 Windows 的 protocol_windows.go，但机制完全不同（详见 protocol_darwin.m
// 顶部的对照表）：macOS 没有注册表，scheme 归属由 LaunchServices 按
// 「bundle id + 默认处理器」维护，深链则以 Apple Event 投递给**已运行**的 app。
//
// 因此这里的四项公开能力语义与 Windows 侧刻意保持一一对应：
//
//	HijackProtocol   让 office-raccoon:// 的默认处理器指向本 .app
//	RestoreProtocol  归还给接管前的处理器（若接管前没有则无从归还）
//	IsHijackedBy     当前默认处理器是否就是本程序
//	HasPendingHijack 上次登录是否留下未清理的接管痕迹
//
// 与 Windows 的三处关键差异，务必知情：
//
//  1. **必须跑在 .app 里**。LaunchServices 只认 bundle，裸 Mach-O 无法声明
//     scheme。命令行直接跑 dist/workbuddy-api-darwin-arm64 时本文件的所有
//     函数都会返回 ErrProtocolUnsupported（提示改用 .app）。
//  2. **必须带托盘**。深链走 Apple Event，而 Apple Event 需要 NSApplication
//     的 run loop 才会投递。--no-tray 模式没有 run loop，注册了也收不到，
//     故 InstallURLEventHandler 只在托盘分支调用。
//  3. **接管不是「临时改写」而是「改默认处理器」**。Windows 上是改写官方客户端
//     的注册表值、用完还原；macOS 上若接管前默认处理器为空（绝大多数情况 ——
//     官方小浣熊客户端只有 Windows 版），恢复动作就是「无从恢复」，
//     RestoreProtocol 返回 false 且不报错。
package raccoon

/*
#cgo LDFLAGS: -framework Cocoa -framework CoreServices

#include <stdlib.h>

void wb_install_url_handler(void);
int wb_set_default_handler(const char *scheme, const char *bundleID);
char *wb_copy_default_handler(const char *scheme);
int wb_register_bundle(const char *appPath);
*/
import "C"

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unsafe"
)

// darwinBundleID 本程序 .app 的 bundle id。
//
// 必须与 build/macos/build-app.sh 的 BUNDLE_ID 一致：LaunchServices 是按
// bundle id 而非路径记录 scheme 归属的，两边不一致会表现为「接管返回成功，
// 但回调始终发给别人」。HijackProtocol 会读 bundle 内 Info.plist 做校验并
// 以实际值为准，这里的常量只作为读不到 plist 时的回退。
const darwinBundleID = "com.workbuddy.api"

// darwinBackup 接管前的状态快照。
//
// 只需要记「原来是谁」——与 Windows 的整棵注册表树快照不同，macOS 的
// scheme 绑定就是一个 bundle id 字符串。
type darwinBackup struct {
	Scheme      string `json:"scheme"`
	PrevHandler string `json:"prevHandler"`
	BundleID    string `json:"bundleId"`
	AppPath     string `json:"appPath"`
	CreatedAt   int64  `json:"createdAt"`
}

// ---------------------------------------------------------------------------
// 深链接收（Apple Event）
// ---------------------------------------------------------------------------

var (
	urlStateMu  sync.RWMutex
	urlStateDir string
)

// export wbHandleURL 由 Objective-C 的 Apple Event handler 调用。
//
// 注意：这是运行在主线程（AppKit 的 run loop）上的 cgo 回调，**不能阻塞**。
// 落盘只是一次毫秒级的小文件写，可以接受；任何需要网络/锁竞争的活都要留给
// 主进程的 pollLogin 去做 —— 它本来就是轮询这个文件。
//
//export wbHandleURL
func wbHandleURL(curl *C.char) {
	if curl == nil {
		return
	}
	raw := C.GoString(curl)
	urlStateMu.RLock()
	dir := urlStateDir
	urlStateMu.RUnlock()
	if dir == "" {
		log.Printf("raccoon: 收到深链但未初始化数据目录，丢弃")
		return
	}
	// 解析失败也照样落盘（SaveCallback 内已处理 Err 字段）：
	// 让主进程能立刻感知「回调来过但不可用」，而不是干等到超时。
	if err := SaveCallback(dir, raw); err != nil {
		log.Printf("raccoon: 深链落盘失败：%v", err)
		return
	}
	log.Printf("raccoon: 已收到浏览器授权回调，等待主进程读取")
}

// InstallURLEventHandler 安装 kAEGetURL 处理器，让 .app 能收到 office-raccoon:// 深链。
//
// 必须在主线程、NSApplication 已初始化之后调用 —— 实际调用点是
// cmd/workbuddy-api 里 systray.Run 的 onReady 回调。重复调用幂等。
//
// stateDir 是回调载荷的落盘目录（与 Windows 侧 SaveCallback 用的是同一个）。
func InstallURLEventHandler(stateDir string) {
	urlStateMu.Lock()
	urlStateDir = StateDir(stateDir)
	dir := urlStateDir
	urlStateMu.Unlock()
	// 这条日志是排障刚需：深链链路横跨 LaunchServices → Apple Event → cgo 回调，
	// 任一环断了都表现为「点了授权没反应」，且没有任何其他可观测点。
	// 有它才能把「没安装」与「装了但事件没投递到」区分开。
	log.Printf("raccoon: 安装 URL 事件处理器，回调落盘目录=%s", dir)
	C.wb_install_url_handler()
	log.Printf("raccoon: URL 事件处理器已安装，等待 office-raccoon:// 深链")
}

// ---------------------------------------------------------------------------
// 协议接管
// ---------------------------------------------------------------------------

// HijackProtocol 把 ProtocolScheme 的默认处理器指向本程序所在 .app。
//
// 顺序：定位 .app → 校验 bundle id → 备份当前处理器 → LSRegisterURL → 设默认处理器。
// 注册（LSRegisterURL）是设默认的前提：LaunchServices 拒绝把默认处理器设给一个
// 它没索引过的 bundle（返回 -10814 kLSApplicationNotFoundErr）。
func HijackProtocol(exePath, backupFP string) error {
	appPath, err := appBundlePath(exePath)
	if err != nil {
		return err
	}
	bundleID := bundleIDOfApp(appPath)

	b := darwinBackup{
		Scheme:      ProtocolScheme,
		PrevHandler: currentHandler(),
		BundleID:    bundleID,
		AppPath:     appPath,
		CreatedAt:   time.Now().Unix(),
	}
	// 先落盘备份再动默认处理器：与 Windows 侧同一条纪律 ——
	// 后面崩了，下次启动还能靠它自愈（见 app.go 的启动自愈分支）。
	if err := writeDarwinBackup(backupFP, b); err != nil {
		return err
	}

	cApp := C.CString(appPath)
	defer C.free(unsafe.Pointer(cApp))
	if st := int(C.wb_register_bundle(cApp)); st != 0 {
		_ = os.Remove(backupFP)
		return fmt.Errorf("LaunchServices 注册 .app 失败（OSStatus %d）：%s", st, appPath)
	}

	if err := setDefaultHandler(ProtocolScheme, bundleID); err != nil {
		_ = os.Remove(backupFP)
		return err
	}
	return nil
}

// RestoreProtocol 把默认处理器还给接管前的值，并删除备份。
//
// 返回值 restored 表示是否真的改动了系统设置：
//   - 接管前没有默认处理器（macOS 上的常态，官方客户端只有 Windows 版）→ false, nil
//   - 当前默认处理器已不是本程序（例如用户手动改过）→ 不动系统，只清备份
func RestoreProtocol(backupFP string) (bool, error) {
	b, err := readDarwinBackup(backupFP)
	if err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, err
	}
	cur := currentHandler()
	if cur != "" && cur != b.BundleID {
		// 已经不是我们了：按备份回写只会覆盖用户的显式选择，只清备份即可。
		_ = os.Remove(backupFP)
		return false, nil
	}
	if strings.TrimSpace(b.PrevHandler) == "" || b.PrevHandler == b.BundleID {
		// 原本就没人接管：没有可归还的对象。
		_ = os.Remove(backupFP)
		return false, nil
	}
	if err := setDefaultHandler(b.Scheme, b.PrevHandler); err != nil {
		return false, err
	}
	if err := os.Remove(backupFP); err != nil && !os.IsNotExist(err) {
		return true, err
	}
	return true, nil
}

// IsHijackedBy 当前默认处理器是否指向给定 exe 所属的 .app。
func IsHijackedBy(exePath string) bool {
	appPath, err := appBundlePath(exePath)
	if err != nil {
		return false
	}
	cur := currentHandler()
	return cur != "" && cur == bundleIDOfApp(appPath)
}

// HasPendingHijack 是否存在未清理的接管备份（= 上次登录没走到恢复）。
//
// 与 Windows 不同，macOS 上「有备份」不等于「系统被改坏了」：默认处理器指向
// 本程序并不会破坏任何东西（我们本来就是该 scheme 的合法处理者）。这里仍
// 返回同样的判据，让 app.go 的启动自愈逻辑跨平台保持一条路径。
func HasPendingHijack(stateDir string) bool {
	_, err := os.Stat(BackupPath(stateDir))
	return err == nil
}

// CurrentProtocolCommand 当前默认处理器的 bundle id（面板诊断用，失败返回空串）。
func CurrentProtocolCommand() string {
	return currentHandler()
}

// ---------------------------------------------------------------------------
// 内部实现
// ---------------------------------------------------------------------------

// appBundlePath 从可执行文件路径反推 .app 包路径。
//
// .app 的结构固定为 <Name>.app/Contents/MacOS/<exe>，故只认这一种形态；
// 裸二进制（dist/workbuddy-api-darwin-arm64）会走到报错分支。
func appBundlePath(exePath string) (string, error) {
	exePath = strings.TrimSpace(exePath)
	if exePath == "" {
		var err error
		if exePath, err = os.Executable(); err != nil {
			return "", errors.New("无法确定自身可执行文件路径，小浣熊授权登录不可用")
		}
	}
	dir := filepath.Dir(exePath)
	if filepath.Base(dir) != "MacOS" {
		return "", fmt.Errorf("%w：当前不是以 .app 方式运行（%s）", ErrProtocolUnsupported, exePath)
	}
	contents := filepath.Dir(dir)
	if filepath.Base(contents) != "Contents" {
		return "", fmt.Errorf("%w：%s 不在 .app/Contents/MacOS 下", ErrProtocolUnsupported, exePath)
	}
	app := filepath.Dir(contents)
	if !strings.HasSuffix(app, ".app") {
		return "", fmt.Errorf("%w：%s 不是 .app 包", ErrProtocolUnsupported, app)
	}
	return app, nil
}

// bundleIDOfApp 读 .app 的 CFBundleIdentifier；读不到时回退到 darwinBundleID。
//
// 用 plutil 而不是自己解析 plist：Info.plist 可能是二进制格式，手写解析器
// 会在 Release 包里静默读出空值。每次登录只调用一次，fork 开销可忽略。
func bundleIDOfApp(appPath string) string {
	plist := filepath.Join(appPath, "Contents", "Info.plist")
	out, err := exec.Command("plutil", "-extract", "CFBundleIdentifier", "raw", "-o", "-", plist).Output()
	if err == nil {
		if id := strings.TrimSpace(string(out)); id != "" {
			return id
		}
	}
	return darwinBundleID
}

// setDefaultHandler 设 scheme 的默认处理器，失败时附带可读的原因。
func setDefaultHandler(scheme, bundleID string) error {
	cScheme := C.CString(scheme)
	cBundle := C.CString(bundleID)
	defer C.free(unsafe.Pointer(cScheme))
	defer C.free(unsafe.Pointer(cBundle))
	if st := int(C.wb_set_default_handler(cScheme, cBundle)); st != 0 {
		return fmt.Errorf("设置 %s:// 默认处理器失败（OSStatus %d，bundle=%s）", scheme, st, bundleID)
	}
	return nil
}

// currentHandler 读 scheme 当前默认处理器的 bundle id；没有则空串。
func currentHandler() string {
	cScheme := C.CString(ProtocolScheme)
	defer C.free(unsafe.Pointer(cScheme))
	p := C.wb_copy_default_handler(cScheme)
	if p == nil {
		return ""
	}
	defer C.free(unsafe.Pointer(p))
	return strings.TrimSpace(C.GoString(p))
}

// writeDarwinBackup 原子写备份（tmp + rename，0600）。
func writeDarwinBackup(fp string, b darwinBackup) error {
	raw, err := json.MarshalIndent(b, "", "  ")
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	if dir := filepath.Dir(fp); dir != "" {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return fmt.Errorf("创建备份目录失败：%w", err)
		}
	}
	tmp := fp + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return fmt.Errorf("写入协议备份失败：%w", err)
	}
	if err := os.Rename(tmp, fp); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("落盘协议备份失败：%w", err)
	}
	return nil
}

// readDarwinBackup 读备份文件（不存在时返回 os.IsNotExist 错误，由调用方判定）。
func readDarwinBackup(fp string) (darwinBackup, error) {
	var b darwinBackup
	raw, err := os.ReadFile(fp)
	if err != nil {
		return b, err
	}
	if err := json.Unmarshal(raw, &b); err != nil {
		return b, fmt.Errorf("协议备份损坏（%s）：%w", fp, err)
	}
	return b, nil
}
