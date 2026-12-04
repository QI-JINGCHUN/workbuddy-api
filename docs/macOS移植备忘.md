# macOS 移植备忘

> 目标：让 workbuddy-api 在 macOS 上**真正可用**，而不只是「能编译」。
> 状态：**已完成并端到端实测通过**（macOS 26.7.1 / Apple Silicon / Go 1.25.1）。
> 版本：v0.1.2 首次移植 → **v0.1.6 已同步升级**（2026-10-23，见第 9 节）。
>
> 一句话结论：源码本来就带 `_darwin` 分支与 `.app` 打包脚本，但**构建脚本是坏的、
> 三处平台实现是空壳**。本次把这些补齐，并对「Windows 专有机制」做了 macOS 等价实现。

---

## 1. 移植前状态盘点

仓库里已有 macOS 痕迹，容易误判为「已经支持」：

| 已有 | 实际可用性 |
|---|---|
| `internal/platform/platform_darwin.go` | 大部分可用，但 `AcquireSingleInstance` 是 `return true` 的空壳 |
| `build/macos/build-app.sh` | 可用，但产物名与 `build_release.sh` 对不上，串不起来 |
| `.github/workflows/build.yml` 的 macos 矩阵 | 可用（`CGO_ENABLED=1` + 打包 .app/.dmg） |
| `scripts/build_release.sh` 的 `darwin-*` 分支 | **坏的**，见下 |
| `internal/auth/secure_other.go` | 明文落盘（注释里把 macOS 和 Linux 混为一谈） |
| `internal/raccoon/protocol_other.go` | 小浣熊授权登录在 macOS 上直接返回「不支持」 |

### 三个必须先修的硬伤

1. **`CGO_ENABLED=0` 编不出 darwin**
   `build_release.sh` 对 darwin 用 `CGO_ENABLED=0`，但托盘库 `energye/systray` 的
   macOS 实现（`systray_darwin.go`）用 cgo 直接调 AppKit。关掉 CGO 后该文件被整体排除，
   编译期报一串 `undefined: nativeLoop / setOnClick / registerSystray`。
   这与「运行时用不用托盘」无关——托盘包是**编译期强依赖**，`--no-tray` 也绕不开。

2. **`set -e` 把脚本中断在 ldflags 那行**
   `[ "$GOOS" = "windows" ] && LDFLAGS=...` 在非 Windows 上整体返回 1，
   开了 `set -e` 的脚本直接退出——darwin 构建到此为止，连编译都没开始。

3. **产物名与打包脚本对不上**
   `build_release.sh` 输出固定名 `dist/workbuddy-api`，而 `build-app.sh` 找的是
   `dist/workbuddy-api-darwin-<arch>`。「先构建、再打包」这条最自然的顺序会断在第二步。

---

## 2. 与 Windows 的机制对照

移植的难点集中在三个 Windows 专有能力。逐个给 macOS 等价实现：

### 2.1 凭据加密：DPAPI → Keychain + AES-GCM

| | Windows | macOS（本次实现） |
|---|---|---|
| 密钥管理 | `CryptProtectData`，密钥与登录用户绑定 | Keychain 里一条 generic password（主密钥，32 字节） |
| 加密方式 | 系统 API 一次性完成 | 主密钥 + AES-256-GCM，每条独立随机 nonce |
| 落盘形态 | `dpapi:<base64>` | `kc:<base64(nonce‖ciphertext)>` |
| 换机后 | 解不开 | 解不开（Keychain 条目不随文件走） |

为什么不是「像 Linux 那样明文直通 + 依赖文件权限」：macOS 有真正的系统级密钥管理，
放着不用而退回明文，等于让 `auths/*.json` 一旦被同步盘/备份/误打包带走就直接泄露，
而里面是等同账号密码的 token。

为什么不把每个 token 单独存 Keychain、JSON 里只留引用：那样 Parse/Save/导入/迁移全链路都要改，
且账号文件不再自包含（拷到另一台机器会全空）。当前方案保持文件自包含，只把明文换成密文，
与 Windows 侧完全同构。

**安全边界**：主密钥条目用 `security add-generic-password -A` 添加（不绑定具体应用 ACL），
否则每次读写都会弹「xxx 想要使用钥匙串中的机密信息」，常驻托盘程序无法接受。
代价是同用户下的其它进程也能读到主密钥——但这仍强于明文。
Keychain 不可用时（无 GUI 会话、`security` 被策略限制）按设计降级为明文并打日志，
绝不因为加密失败而拒绝保存账号。

### 2.2 调度器保活：注册表 Run 键 → LaunchAgent

`platform_darwin.go` 原本就用 `~/Library/LaunchAgents/com.workbuddy.api.plist`，
本次未改动。

### 2.3 自定义协议深链：注册表命令行 → LaunchServices + Apple Event

这是两边差异最大的一处：

```
Windows                                  macOS
---------------------------------------  ------------------------------------------
HKCU\Software\Classes\office-raccoon     LaunchServices 的 scheme → bundle 绑定
键下 shell\open\command 指向 exe         LSSetDefaultHandlerForURLScheme(scheme, id)
系统以命令行 "exe --raccoon-callback …"  Apple Event（kInternetEventClass/kAEGetURL）
唤起**新进程**，参数里带深链             投递给**已在运行**的 app，无命令行参数
```

因此 macOS 上**不能靠 `os.Args` 拿深链**，必须在 NSApplication 起来之后注册
`NSAppleEventManager` 的 `kAEGetURL` handler。本次实现：

- `internal/raccoon/protocol_darwin.m`：ObjC 薄封装，装 handler、设/读默认处理器、
  让 LaunchServices 重新扫描 bundle
- `internal/raccoon/protocol_darwin.go`：接管/恢复/诊断，语义与 `protocol_windows.go` 一一对应
- `.app` 的 `Info.plist` 增加 `CFBundleURLTypes` 声明 `office-raccoon`

两个由此推导出的**硬约束**（不是缺陷，是机制决定的）：

1. **必须跑在 `.app` 里**。LaunchServices 只认 bundle，裸 Mach-O 无法声明 scheme。
2. **必须带托盘**。Apple Event 需要 NSApplication 的 run loop；`--no-tray` 没有 run loop，
   注册了也收不到回调。

---

## 3. 改动清单

| 文件 | 改动 | 原因 |
|---|---|---|
| `scripts/build_release.sh` | darwin 改 `CGO_ENABLED=1`；`\|\| true` 修 `set -e`；产物名带 `${GOOS}-${GOARCH}` | §1 的三个硬伤 |
| `internal/platform/platform_darwin.go` | `AcquireSingleInstance` 用 `flock(2)` 实现 | 原为空壳，双击两次会起两个进程 |
| `internal/auth/secure_darwin.go` | **新增**：Keychain 主密钥 + AES-256-GCM | 原走 Linux 分支明文落盘 |
| `internal/auth/secure_other.go` | build tag 改 `!windows && !darwin`；识别 `kc:` 前缀 | 避免与 darwin 实现重复声明 |
| `internal/raccoon/protocol_darwin.go` | **新增**：接管/恢复/诊断 | 原返回 `ErrProtocolUnsupported` |
| `internal/raccoon/protocol_darwin.m` | **新增**：Apple Event + LaunchServices | 同上 |
| `internal/raccoon/urlevent_other.go` | **新增**：非 darwin 的空实现 | `InstallURLEventHandler` 跨平台符号 |
| `internal/raccoon/protocol_other.go` | build tag 加 `!darwin` | 同 auth |
| `internal/systray/systray.go` | `Actions` 增加 `Ready` 钩子 | 需要在 AppKit 就绪后装 URL handler |
| `cmd/workbuddy-api/main.go` | 按平台选托盘图标；托盘分支注入 `Ready` | macOS 用 PNG，Windows 用 ICO |
| `cmd/workbuddy-api/build/trayicon_darwin.png` | **新增**：64×64 PNG | ICO 在菜单栏易取错档位、高分屏发虚 |
| `build/macos/build-app.sh` | Info.plist 增 URL scheme、AppleEvents 用途、区域 | 协议回调的前提 |

### 顺带修掉的三处测试缺陷

这些测试在 Linux/Windows 上「碰巧能过」，在 macOS 上必然误报。都不涉及产品逻辑：

1. `internal/auth/secure_test.go` — 先断言「落盘值 == 明文就报错」、后补一个
   `platformEncrypts()` 分支。非加密平台（Linux/macOS）必然误报。改为按平台分支。
2. `internal/config/deploy_contract_test.go` — 用「退出码 == 1 即护栏拒绝」判断，
   隐含 Linux 语义：放行分支 `exec` 一个容器内才有的二进制，dash 返回 127、
   macOS 的 bash 返回 1，与护栏的 `exit 1` 撞车。改用输出里的拒绝标记。
3. `internal/cdp/hang_test.go` — 等 12s 判定「写操作挂死」，但实现的 `writeTimeout` 是 15s。
   逻辑上自相矛盾：即便超时保护完全正常也必然失败。Linux 上能过只是因为默认 TCP 缓冲
   一口吞下了 4MB、写根本不阻塞——那验证的是「缓冲够大」而非「有超时保护」。

---

## 4. 构建与打包

```bash
# 环境要求：Xcode Command Line Tools（cgo 需要）、Go 1.25+
xcode-select --install

# 1) 编译（darwin 必须 CGO_ENABLED=1）
bash scripts/build_release.sh darwin-arm64     # 或 darwin-amd64

# 2) 打成 .app + .dmg
bash build/macos/build-app.sh                  # ARCH 默认取 uname -m

# 产物
#   dist/WorkBuddyAPI.app
#   dist/WorkBuddyAPI-<version>-<arch>.dmg
```

`.app` 做的是 **ad-hoc 签名**（`codesign -s -`）。arm64 二进制必须有至少 ad-hoc 签名才能执行，
但 ad-hoc 不是开发者 ID：从网络下载的副本会被 Gatekeeper 拦。
本机构建、或把整个目录直接拷贝过去，都没有这个问题。

数据目录：`.app` 内的 `Contents/MacOS` 对普通用户只读，故 `workDir()` 检测到自身位于
`.app/Contents/MacOS` 内时会自动切到 `~/Library/Application Support/WildWork`：

```
~/Library/Application Support/WildWork/
├── config.json      # 权限 600，首次启动生成（含随机 API Key，打印在日志里）
├── auths/           # 账号凭据（kc: 密文）
└── data/            # 状态、流水、日志
```

单实例锁文件在 `~/Library/Caches/WorkBuddyAPI/`。**锁文件常驻是有意的**：
判断依据是「能否拿到 flock」而非「文件在不在」，删除反而会引入 inode 竞态。

---

## 5. 能力对照

| 功能 | macOS | 说明 |
|---|---|---|
| OpenAI / Responses / Anthropic 三协议 | ✅ | 与平台无关 |
| 12 个渠道的 API 转发 | ✅ | 与平台无关 |
| 账号池调度、粘性路由、冷却 | ✅ | 与平台无关 |
| 自动签到、保活、成长任务 | ✅ | 与平台无关 |
| 浏览器 OAuth 登录（workbuddy/traework/qoder 等） | ✅ | 打开系统默认浏览器 |
| **小浣熊浏览器授权（深链回调）** | ✅ | 需 `.app` + 托盘，见 §2.3 |
| 小浣熊「从本机客户端导入」 | ❌ | 官方客户端只有 Windows 版 |
| MonkeyCode / Loomy 本机导入 | ❌ | 同上 |
| 智谱 CDP 自动捕获 | ⚠️ | 依赖 Chrome 调试端口，逻辑与平台无关但未实测 |
| 开机自启 | ✅ | LaunchAgent |
| 托盘常驻 | ✅ | `LSUIElement`，不占 Dock |
| 系统通知 / 确认弹窗 | ✅ | 走 `osascript` |

---

## 6. 实测记录

```
$ bash scripts/build_release.sh darwin-arm64
完成: dist/workbuddy-api-darwin-arm64 (9 MB)
自检通过：无本机路径、无 token。

$ bash build/macos/build-app.sh
完成：dist/WorkBuddyAPI.app (9.8M) / dist/WorkBuddyAPI-0.1.2-arm64.dmg (4.6M)
    签名校验通过

$ open -a dist/WorkBuddyAPI.app
$ curl --noproxy '*' -o /dev/null -w "%{http_code}" http://127.0.0.1:7863/
200

# 数据目录自动创建
~/Library/Application Support/WildWork/{config.json,auths,data}

# 单实例锁：第二个实例自行退出
$ ./WorkBuddyAPI.app/Contents/MacOS/WorkBuddyAPI --no-tray
已有实例在运行，本实例退出        # 退出码 0

# 应用身份
CFBundleIdentifier = com.workbuddy.api
ApplicationType    = UIElement

# 深链端到端（LaunchServices → AppleEvent → cgo → Go → 落盘）
$ open "office-raccoon://auth/callback?code=__probe__&state=probe"
$ cat data/raccoon-callback.json
{"code":"__probe__","state":"probe","receivedAt":...}

# 协议接管 / 恢复（幂等）
初始默认处理器: com.workbuddy.api → 接管后: com.workbuddy.api → 恢复: restored=false（本就无需改）

# 单元测试
$ go test ./...
全部通过（含新增的 4 条 Keychain 用例）
```

> ⚠️ 唯一无法自动化确认的是**菜单栏图标的外观**（屏幕截取在受控环境下被系统拒绝）。
> 但 `onReady` 里的 `systray.SetIcon` 与 `InstallURLEventHandler` 是同一个回调函数体，
> 深链能落盘即证明该函数体完整执行、未崩溃 —— NSStatusItem 已创建成功。

---

## 7. 首次使用

1. 双击 `WorkBuddyAPI.app`（或 `open -a`）—— 菜单栏出现图标，无 Dock 图标
2. **首次启动的 API Key 在日志里**：`~/Library/Application Support/WildWork/data/` 下的日志，
   或托盘菜单「查看日志」；也可在面板顶栏点击复制
3. 托盘单击 → 浏览器打开 `http://127.0.0.1:7863/` 面板
4. 面板里逐个渠道登录账号；小浣熊渠道点「浏览器授权」后，
   授权完成会自动回流（需保持托盘运行）
5. AI 客户端填：Base URL `http://127.0.0.1:7863/v1`、上面那个 Key、模型名见 `GET /v1/models`

---

## 8. 已知限制

- **Gatekeeper**：ad-hoc 签名的 `.app` 从网络分发会被拦。自用构建不受影响；
  要分发给他人需 Apple Developer ID 签名 + 公证。
- **跨平台迁移凭据**：`dpapi:` / `kc:` 密文各自绑定平台密钥，换平台必须重新登录。
  这是设计使然（与 Windows 一致），不是缺陷。
- **`--no-tray` 收不到深链**：Apple Event 需要 run loop。无头模式请用其它登录方式。
- **Docker 入口脚本的契约测试**在 macOS 上依赖 shell 行为差异，已按输出判定修复；
  但该脚本本身是给容器用的，macOS 桌面不涉及。
- **同 bundle ID 的副本只能留一份**（见第 9.3 节）：多个 `WorkBuddyAPI.app` 副本
  会让 LaunchServices 把深链投递给错误的那个。

---

## 9. 升级到 v0.1.6（2026-10-23）

### 9.1 上游到底改了什么

`v0.1.2 → v0.1.6` 共 6 个提交，但**没有一个是 darwin 平台实现**：

| 版本 | 内容 | 与 macOS 的关系 |
|---|---|---|
| v0.1.3 | 脱敏 DSH 身份句，修 11-128 拦截 | 无关 |
| v0.1.4 | **修 CI 里 macOS dmg 上传的通配前缀** | 这才是「官方推出 macOS 端」的实质 |
| v0.1.5 | DeepSeek Harness 桌面版 11128 | 无关 |
| v0.1.6 | 绑端口失败直接退出，不再留僵尸进程 | 调用 `platform.Notify`，darwin 已有实现 |

v0.1.4 之前，workflow 里 dmg 的通配前缀写成项目改名前的 `WildWork-*`，
匹配不到文件 → `if-no-files-found: error` 让 macOS job 挂掉 → release job 被
`needs` 跳过。结果是 **tag 推了却没有任何 release**（v0.1.1/v0.1.2 均如此）。
修好前缀后，release 里才终于有 dmg。

所以：**上游只是让「已有代码能发出 dmg」，并没有补任何 macOS 能力**。
第 1~6 节的三块补丁（Keychain / LaunchServices 深链 / flock 单实例锁）
全部仍需保留，一个都不能丢。

顺带确认：CI 对 darwin 用的是 `CGO_ENABLED=1`（绕开 `build_release.sh`），
所以 CI 从未暴露脚本里 `CGO_ENABLED=0` 的缺陷——**该脚本本地仍然会失败**，
修复继续保留。

### 9.2 迁移方式

本地 20 项改动未提交，用 `git stash` + `reset --hard origin/main` + `stash pop`
迁移，与上游改动区域互不重叠，**零冲突**。

顺手修了一个上游既有缺陷：`internal/stats/persist_test.go` 把历史日期写成
字面量 `"2026-09-20"`，而断言用的 `Days30` 是 30 日窗口 —— 距该日期超过 30 天
后 `days30` 恒为 0，测试从 2026-10-20 起必然失败且永不自愈。已改为相对
「今天」生成日期（`-3` 天）。`internal/session` 那条是 flaky（全量并行时
偶发，单独重跑 5 次全绿），未改动。

### 9.3 ⚠️ 深链验证的坑：必须在 LS 认定的那个实例上测

升级时遇到「深链点了没反应」，排查一轮后确认**不是回归**，是验证方式错了：

LaunchServices 按 **bundle ID** 而非路径记录 scheme 归属。机器上只要存在过
多个 `WorkBuddyAPI.app`（`dist/` 下的构建产物、`/Applications` 里的安装版、
废纸篓里的旧副本、dmg 挂载点），LS 数据库里就会有**一堆同 bundle ID 的条目**。
此时 `open office-raccoon://...` 会被投递给 LS 挑中的那个——通常不是你正在
调试的那个进程。表现就是：handler 装好了、默认处理器也指向自己，但事件
永远不到，且**没有任何报错**。

本次实测：深链被投递给了 `/Applications/WorkBuddyAPI.app`（v0.1.2 的旧版），
而我一直在 `dist/` 的副本上验证，当然收不到。

因此升级后的正确做法是**把新版装进 `/Applications` 并从那里运行**：

```bash
bash scripts/build_release.sh darwin-arm64   # 注意：darwin 必须 CGO_ENABLED=1
bash build/macos/build-app.sh                 # 产出 dist/WorkBuddyAPI.app + .dmg

# 备份旧版，再替换（可回滚）
mv /Applications/WorkBuddyAPI.app /tmp/wb-api-backup-<旧版本>.app
cp -R dist/WorkBuddyAPI.app /Applications/

# 重新注册，并注销陈旧条目（废纸篓里的、已卸载 dmg 挂载点的）
LSREG=/System/Library/Frameworks/CoreServices.framework/Frameworks/LaunchServices.framework/Support/lsregister
"$LSREG" -R -f /Applications/WorkBuddyAPI.app
"$LSREG" -u "/Users/<你>/.Trash/WorkBuddyAPI.app 21-18-08-128.app"   # 逐个陈旧路径

open -a /Applications/WorkBuddyAPI.app
```

自查手段（唯一能区分「没安装」与「装了但事件没到」的办法）：
`InstallURLEventHandler` 会打日志 `raccoon: URL 事件处理器已安装，等待 office-raccoon:// 深链`。
有这条 = 处理器装好了；再投递深链看 `data/raccoon-callback.json` 是否落盘。
**两条都没有 = 事件被投递去了别的副本。**

排掉陈旧条目后，LS 里应只剩一条 `/Applications/WorkBuddyAPI.app`。

### 9.4 升级后验证结果

| 项目 | 结果 |
|---|---|
| 全量单元测试 | 29 个包全通过 |
| 构建 / 打包 | v0.1.6，`.app` + `.dmg` |
| 面板 `http://127.0.0.1:7863/` | HTTP 200 |
| 运行身份 | `ApplicationType=UIElement`（托盘常驻，不占 Dock） |
| 进程路径 | `/Applications/WorkBuddyAPI.app/Contents/MacOS/WorkBuddyAPI` |
| 既有凭据 | 3 个账号的 `kc:` 密文原样沿用，无需重新登录 |
| 深链回调 | `office-raccoon://...` 正确落盘 |
