# Mac 能力调研与设计稿（2026-10-31，基于 SSH 通道写成；连接部分以 api.md v1.14 网关为准）

# Loom v1.13「Mac 能力」设计稿

开发机上的 Agent 不直接拿到 Mac 上的任何 socket。所有调用都走一条路：`loomd mac|phone|channel` 发命令，经现有隧道里的 WebSocket（`/api/mac/host`，复用 v1.8 浏览器宿主的连接方式）到达 Mac 壳。壳负责鉴权、按策略放行、写审计、选择执行方式。只有手机和端口通道是真正的端口转发，但开发机那一端也由 loomd 监听并做过滤。

## 0. 与现有文档的冲突（已核实）

- 用户要的是「一键开启、不逐项弹窗」（api.md v1.13 预告），所以默认档就是总开关一开、所有能力「一直允许」。四档权限（含 D67 的「不允许」）只放在高级设置里；总开关是紧急关停，再开时恢复关停前的档位（D67）。
- v1.8 写过「不开放 Mac 文件、剪贴板」。v1.13 改为：开启后开放，关闭时维持 v1.8 的行为。
- 任务里说「三份调研」，实际只收到两份（bg-computer-use、phone）。端口通道部分是我按 OpenSSH 机制推断的。
- 手机调研的结论是 adb 用 `tcp:127.0.0.1:15037`，不用 unix socket（AOSP 源码已核实：`localfilesystem:` 在隧道断开时，adb 会在开发机上自己起一个 server，把路径占住）。本设计默认用 unix socket，靠第 3 节的 loomd 常驻监听消解这个问题。

## 1. 权限模型

- 能力共 7 项：文件目录、浏览器、电脑操作、手机、端口通道、剪贴板、通知。权限按主机分开存（多台开发机互不继承）。
- 每项三档：
  - 每次询问：Loom 内弹非模态卡片，同时发一条系统通知，60 秒没响应就拒绝。
  - 本次会话允许：隧道断开、App 退出或总开关关掉即失效。卡片上点的只对提出请求的那个 Agent 和这一项能力有效（SEC-L2）。
  - 一直允许：直到用户关闭。
  - 不允许（D67）：直接拒绝，不弹卡片。
- 文件按目录授权。默认是主目录，并强制排除 `~/Library`、`~/.ssh`、Keychains、`~/.gnupg`、各类 `.env` 和凭据文件。路径先做 realpath 再比对，防止软链逃逸。删除操作和覆盖已有文件单列，属于「高风险子动作」。
- 不受档位影响的规则：
  - 前台接管每次都要用户处理（第 2 节）。这正是用户最在意的「别打扰我」。
  - 端口通道的 TCP 绑定每次都要确认。
  - 往密码框（Secure Input）输入一律拒绝。
- 一键全关有三个入口：菜单栏、状态栏、全局快捷键（建议 ⌃⌥⌘⎋）。关闭后会撤销全部授权，中止正在执行的操作，拆掉通道的 ssh master。
- 审计：每条记录包含主机、`agent:<run>`/CLI、时间、能力、动作、目标（App/路径/URL）、执行方式、结果、是否升级。存在 `~/Library/Application Support/Loom/audit/<host>.jsonl`，轮转，Loom 里有面板可以查看。
- 可见指示分三层：
  - 菜单栏图标三种状态：开启 / 正在操作 / 前台接管中。
  - 侧栏的 Agent 徽标沿用 v1.8 `browserActivity` 的做法，扩展为 `macActivity`。
  - 目标窗口上叠一层光标和高亮，不移动真实光标。
- 信任边界（推断）：开发机上同一个 uid 的任何进程都能调用 `loomd mac`，Agent 读网页时还可能被提示注入，诱导它去读文件。总开关就是这条边界，引导页要写清楚。

## 2. 不打扰用户：仅后台执行（2026-11-12修订）

当前行为与调研来源见 [MAC-COMPUTER-USE.md](MAC-COMPUTER-USE.md)。本节取代原 L1→L2→L3 自动升级设计。

| 级别 | 当前执行方式 | 边界 |
| --- | --- | --- |
| L0 | 文件、显式剪贴板/通知、请求后台打开 | 已运行 App 直接返回 PID，不发送 reopen；新 App、URL、文件仍由 App 自己决定是否显示窗口 |
| L1 | AX 语义动作/设值/只读树；SCK 单窗口截图 | 不主动激活/置前/写焦点；第三方 App 可能因自己的动作显示界面，需逐 App 验收 |
| L2 | 键盘按 PID 投递；实验像素单击按 PID/窗口投递 | 用户输入或目标 App 在前台时暂停；键盘只用已有焦点；私有接口缺失就返回不可用 |
| L3 | 已移除 | `allowForeground:true` 拒绝；后台做不了交给用户操作 |
| L4 | 独立 macOS VM（后续） | 宿主光标、焦点完全隔离；登录态需要单独配置 |

实验像素点击默认关闭，在设置里手动开启，仅本次启动有效；不降级到真实鼠标/HID。最小化、其他 Space、右键和多击暂不开放。动作返回执行路径和核验状态，只有值已读回相同时标记 verified。默认先读200节点树，按需截单窗口，截图长边1280。Mac和手机指示在最后一次命令后保持30秒。

虚拟显示器仍共用全局鼠标/焦点，不能替代隔离VM。Orca的激活/HID/paste路径不采用。Cua核心Driver许可MIT，AGPL视觉扩展与FSL组件不采用。更早章节的未实测假设与本文不符时，以本节及当前实现为准。

## 3. 通道

- 所有转发都由一条独立的 ssh master 承载：`-M -S <Loom 私有目录>/ch-<host>.sock -o ControlPath=...`，按需用 `ssh -S … -O forward/-O cancel` 增删转发。不合进 loomd 主隧道，因为主隧道带了 `ExitOnForwardFailure=yes`（`mac/Sources/LoomKit/SSH.swift`），一条转发失败会连累整条隧道。`-O forward` 失败后 master 能否存活需要实测。
- 开发机端由 loomd 常驻监听，ssh 只把流量转到 loomd 的私有路径，链路是：Mac 服务 ← `-R ~/.local/state/loom/ch/<id>.raw`（目录 0700）← loomd 代理 ← 对外 socket `<id>.sock`（0600）。好处有三个：
  - 隧道断开时 loomd 照样在监听，adb 能连上，只是收到 FAIL，不会在开发机上自己起 server。
  - 可以过滤 adb 的 `host:kill`。adb 协议是 4 位十六进制长度加字符串，过滤很简单。
  - 每条连接都能写审计。
- Android：
  - Mac 侧先执行 `adb start-server`（Mac 本机的 5037）。开发机上新开的终端注入 `ADB_SERVER_SOCKET=localfilesystem:<id>.sock`（`internal/ptyd` 已支持 `spec.Env`，已核实）。
  - adbutils、droidrun、uiautomator2 只认 TCP（已核实）。要用它们，就在开启 TCP 模式时由 loomd 监听 `127.0.0.1:15037`，并注入 `ADB_SERVER_SOCKET=tcp:127.0.0.1:15037` 和 `ANDROID_ADB_SERVER_PORT=15037`。TCP 端口对开发机上所有用户可达，所以 loomd 对每个 TCP 连接按内核 sock_diag 查客户端 socket 的属主 uid，不是本用户就断开（审计 M1）；开启前的确认卡片提示：本账号下的任何程序都能用它。
  - 版本匹配：客户端发现与 server 版本不一致时会杀掉 server（已核实）。所以 `loomd adb install` 按固定版本下载 platform-tools 37.0.1 并校验 sha256（做法同 v1.8 的 rg）。`loomd phone doctor` 比对两端 `host:version`（当前是 41），不一致时拒绝开通道并提示升级 Mac 端。
  - `adb forward` 开出的端口在 Mac 上，所以 scrcpy、uiautomator2、Appium 直接用会失败（已核实）。`loomd phone forward <手机端口>` 会再追加一条 `-R`。
- iOS（二期）：Mac 上需要 Xcode 签名 WDA，iOS 17 及以上跑 `go-ios tunnel`，然后 `-R` 到 WDA 的 8100，开发机端同样由 loomd 代理。Agent 可以用 `loomd phone ios …`，也可以 `curl --unix-socket`；midscene 需要 TCP，走 TCP 确认流程。iproxy 在 iOS 17 上是否可用还没实测。
- 通用通道：
  - `loomd channel open --from-mac 127.0.0.1:3000`：在开发机上访问 Mac 的服务（`-R`），默认生成 unix socket。
  - `--to-mac <开发机端口>`：在 Mac 上访问开发机的服务（`-L`），Mac 端强制绑 `127.0.0.1`。
  - `--tcp <端口>` 需要确认。`list`/`close` 管理已开的通道，通道生命周期跟随总开关。

## 4. 开发机侧命令

- `loomd mac`：
  - `status`、`apps`、`windows`
  - `tree <app|win>`（AX 树，带 ref）
  - `screenshot <win>`
  - `click|press|setvalue|type|key <ref|x,y>`（后台执行，`--allow-foreground` 已停用）
  - `open <url|app|path>`（用系统默认浏览器或 App 打开，`activates=false`）
  - `fs ls|stat|read|write|find`（有大小上限）
  - `clip get|set`
  - `mcp`：stdio MCP，映射到同一组 RPC，给 Codex/Claude 接入
- `loomd phone`：`devices`、`doctor`、`forward`、`mcp`、`ios …`。日常操作就是原生 `adb`，不再做二次封装；`mcp` 是给 Argo 启动的 Agent 的 stdio 工具服务（`phone_devices`、`phone_screenshot`、`phone_ui_tree`、`phone_tap`、`phone_swipe`、`phone_text`、`phone_key`、`phone_shell`、`phone_install`、`phone_logcat`），直接说 adb smart-socket 协议：开发机不需要 adb，Mac 上仍需要 Android platform-tools。
- `loomd channel`：`open`、`list`、`close`。
- 和 v1.8 浏览器的分工：
  - `loomd browser` 操作的是 Loom 内嵌的 WKWebView。可见、可接管、出网走开发机、登录态按主机隔离。网页操作首选它。
  - `loomd mac open` 只负责「用我的 Safari/Chrome 打开」，那边用的是用户自己的登录态。
  - 要操作系统浏览器里的页面，只能走 L1–L3。Chrome 136 起默认 profile 禁用 `--remote-debugging-port`，这条凭记忆，没有核实，所以不规划 CDP 方案。
- 通知直接复用 `loomd ui notify`。
- 壳未连接时退出码 3（与 v1.8 一致）。

## 5. 实现分工、权限与实测点

- Mac 壳（Swift）：
  - `LoomKit/Channels.swift`：ssh master 和转发管理
  - `Loom/MacCap/Policy`、`Audit`、`HostBridge`：把浏览器宿主的 WebSocket 泛化
  - `FileService`
  - `Control`：AX、ScreenCaptureKit、pid 事件、L3 现场保存与恢复、空闲检测
  - `Indicator`：菜单栏和光标叠层
  - `Phone`：adb/WDA 的启动与版本检查
  - L2 后台像素点击：评估以 Embedded 模式内嵌 Cua Driver（MIT，daemon 继承壳的 TCC 授权，这是它的文档说法，未实测），但只当执行器用。备选是 Peekaboo（MIT，要求 macOS 15+）。cua-perception 含 AGPL 成分，`cuabot` 官方标了安全问题，都不用。
- loomd（Go）：
  - `internal/mac`：RPC 客户端、CLI、MCP
  - `internal/channel`：unix/TCP 监听、adb 代理（过滤 `host:kill`）、WDA 代理
  - `ptyd`：环境变量注入
  - `adb install`
  - `/api/health` 的 `capabilities` 增加 `mac`、`phone`、`channel`
- macOS 权限：
  - 辅助功能：`AXIsProcessTrustedWithOptions`
  - 屏幕录制：`CGRequestScreenCaptureAccess`
  - 文件与文件夹：Info.plist 加 `NSDesktopFolderUsageDescription`、`NSDocumentsFolderUsageDescription`、`NSDownloadsFolderUsageDescription`、`NSRemovableVolumesUsageDescription`、`NSNetworkVolumesUsageDescription`
  - 只有用 Apple Events 时才加 `NSAppleEventsUsageDescription`
  - 无线 adb 需要 `NSLocalNetworkUsageDescription`
  - 通知走 `UNUserNotificationCenter` 授权
  - 不申请输入监控
- 风险：
  - 签名（已核实）：`mac/build.sh:60` 用的是 `codesign --sign -` ad-hoc 签名。TCC 授权绑定代码签名，每次重新构建授权都会失效，用户得反复去系统设置里勾选。需要换成固定证书（Developer ID 或自签证书），这是落地的前置条件。
  - 屏幕录制授权在 macOS 15 上会周期性重新确认（凭记忆，未核实）。
  - SkyLight 是私有 API，系统升级后可能失效。
  - adb/WDA 本身没有鉴权。
  - 并发上限：Apple 限制同时运行 2 个 macOS 客体，这条凭记忆，没有查到来源。
- 需要在 Mac 上实测：
  - L1 在 Electron、Catalyst、其他 Space 上的 SwiftUI 窗口里是否「写入有回显但没生效」
  - L2 对 Chrome、VS Code、飞书的覆盖面
  - `-O forward` 失败后 master 是否存活
  - 远端 unix socket 的权限位
  - adb `localfilesystem:` 在 loomd 代理返回 FAIL 时不会自启 server
  - 空闲检测不需要额外权限
  - 内嵌 daemon 是否继承 TCC 授权
  - ad-hoc 签名重建后授权是否丢失

## 来源

- `docs/api.md`：v1.8 第 516–600 行，v1.10 `loomd ui` 第 704 行，v1.13 预告第 789 行
- `mac/Sources/LoomKit/SSH.swift`
- `mac/build.sh`
- `mac/Resources/Info.plist`
- 其余结论引自两份输入调研，即 Orca 源码、AOSP adb、scrcpy、Cua、Peekaboo、Lume 的原始出处。标为「推断」或「凭记忆」的部分都没有实测。
