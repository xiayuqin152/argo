# Mac Mission Control / Spaces 缩略图黑屏

## 已确认范围（2026-11-01）

- 用户澄清：只有 Mission Control / Spaces 的缩略图黑，点击进入 Argo 后前台始终正常。问题范围仅限“点击前的缩略图”，不扩展到前台黑屏、WebContent 崩溃或 reload。
- 用户截图（临时路径）`/tmp/orca-paste-1793529717423-e3c62f9a-af30-47d2-b69a-2aa11efde3a4.png`：Mission Control 顶部 Spaces 行中，Argo 的 fullscreen Space 缩略图整体均匀黑；同排 Orca、Chrome、Herd 正常渲染。
- Linux 环境无法复现，也没有物理 Mac 自动化。当前没有证据证明该缩略图已被修复。

## 现有修复实际做什么

`mac/Sources/Loom/LoomWindow.swift` 的 `requestDisplayRecovery()` 由三个 reveal 信号触发：

- `windowDidChangeOcclusionState`（仅当 `occlusionState` 含 `.visible`）；
- `windowDidDeminiaturize`；
- `windowDidBecomeKey`。

它在下一主线程 turn 合并执行一次 AppKit display 请求：`webView.needsDisplay = true`、`contentView?.needsDisplay = true`、`window.displayIfNeeded()`。不导航、不 reload、不 reconnect、不改 frame、不执行 JS、不切换 responder、不抢焦点。

这些调用响应窗口可见、恢复或获得键盘焦点。`windowDidBecomeKey` 也可由程序激活等操作触发；`windowDidChangeOcclusionState` 响应 occlusion 状态变化。检查的 SDK 头文件没有定义这些事件与 Dock 捕获缩略图的先后顺序。

## 缩略图捕获前的时序：待真机核验

检查的 AppKit 公开头文件（`/tmp/loom-integ-tc/MacOSX15.2.sdk`）：

- `NSWindowDidChangeOcclusionStateNotification`、`NSWindowDidDeminiaturizeNotification`、`windowDidBecomeKey` 分别响应遮挡变化、取消最小化与获得焦点；未定义与缩略图捕获的先后关系；
- `NSApplicationWillResignActiveNotification` / `DidResignActive` 在应用失去 active 时触发；Mission Control 是否会触发它、以及它是否先于 Dock 捕获，SDK 未说明，本次代码也未使用；
- `NSWorkspaceActiveSpaceDidChangeNotification` 没有对应的 will-change / capture 前变体；
- `NSWindowDidExposeNotification` 表示窗口区域被暴露，不是 capture 前信号；
- 未发现公开的 “Mission Control 将要显示” 或 “缩略图即将捕获” 通知。

检查的 WebKit 公开头文件：

- 未发现与 Electron `webContents.invalidate()` 等价的公开 repaint / invalidate API；
- `WKPreferences.inactiveSchedulingPolicy` 的文档限定为 web view “idle and detached from all windows”，窗口仍附着时不适用；
- 公开的 `reload` 会导航，禁止用于此问题。

结论：现有 reveal-only display 请求没有已证明的“缩略图捕获前”执行路径。它可能影响 reveal 后的表面提交，但不能声称修复点击前的 Mission Control 缩略图。

## Orca 参考的实际边界（Electron-specific）

- `src/main/window/createMainWindow.ts` 在 macOS 显式设置 `webContents.setBackgroundThrottling(true)`（保留隐藏窗口的省电行为），并安装 `installMacosVisibilityRepaint`。
- `src/main/window/main-window-visual-lifecycle.ts` 的 `forceRepaint` 调用 Electron `webContents.invalidate()`；在非 macOS 26、非最大化、非 fullscreen 时再加一次尺寸 nudge。
- repaint 只挂在 `restore`、`show`、`focus`、renderer `visibilitychange` relay 和 `powerMonitor.resume` 上；注释说明“stable native sizing and frame-only invalidation make wake recovery independent of the throttled viewport”。
- 这些是 Electron / Chromium 能力和 reveal 时事件；fullscreen 时 Orca 还直接跳过尺寸 nudge。Orca 也没有 Mission Control 捕获前的路径，不能直接证明或复制到 WKWebView。

## 若要继续寻找 capture 前修复：最小真机诊断

目标：确认是否存在 app-visible 事件发生在 Dock / WindowServer 捕获 fullscreen Space 缩略图之前，以及黑图是窗口 surface 已经黑，还是快照读取/合成失败。

1. 在物理 Mac 上用临时 instrumented build（不合并）记录单调时间戳：`applicationWillResignActive`、`applicationDidResignActive`、`windowDidChangeOcclusionState`、`windowDidExpose`、`NSWorkspace.activeSpaceDidChange`，以及 `requestDisplayRecovery` 实际执行时刻。
2. 切到另一个 fullscreen Space 并打开 Mission Control，不点击 Argo；同时高帧率录屏，并可选采集 Dock / WindowServer / WebKit 的 `log stream`。
3. 关联时间线：是否存在 app 事件先于缩略图出现；以及当时用 `screencapture -l <windowID>` 或 WindowServer 日志看到的窗口内容是否已经黑。

用这条时间线区分窗口 surface 失效与缩略图捕获异常，再决定修复位置；当前未确定根因。

## 物理 Mac 验收（revised）

前置：Argo 在 fullscreen Space 中打开，终端持续输出；编辑器有未保存修改；终端有选中文本或草稿。

1. 记录页面状态与窗口 frame size。
2. 不点击 Argo，切到另一个 fullscreen Space（如 Orca），再打开 Mission Control，观察 Argo 的 fullscreen Space 缩略图；重复多次。
3. 分别在 Argo 空闲（无终端输出）和活跃输出两种状态重复步骤 2。
4. 与同排 Orca、Chrome、Herd 缩略图对比。
5. 最后点击进入 Argo，确认页面状态未变：终端 scrollback 连续、选中/草稿/IDE 未保存内容仍在、无 reload、无新的 reconnect、frame size 不变。
6. 证据：点击前的 Mission Control 截图或录屏；如使用 instrumented build，附时间戳日志。

通过标准：点击前缩略图能显示页面。现有改动尚未验证能满足该标准。

## 代码状态

- 保留现有非侵入式 reveal/display 处理；本次修正不改运行时代码。
- 未使用私有 API、常驻 timer、reload、frame jiggle 或 snapshot overlay。
- 崩溃后的有限重载路径未修改；该路径与“点击后前台始终正常”的用户观察不构成本次缩略图问题的证据。

## 验证记录

2026-11-01，Linux 交叉工具链（Swift 6.0.3，`arm64-apple-macosx14.0`，macOS 15.2 SDK）：`LoomKit` emit module rc=0；`Argo` app typecheck rc=0，0 error；仅有 5 条既有 `controlDown` / `controlUp` unused-result warning。

本次仅文档修正，未改逻辑，未重跑 typecheck。物理 Mac 构建、运行与 Mission Control 复现仍未执行；LoomKit 测试在最终 Mac CI 执行。`git diff --check` 为本次提交的校验。
