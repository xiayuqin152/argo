import Foundation

/// Native capabilities this Mac shell offers a page. They are injected before
/// page scripts as `window.loom.shell = {build, caps}` so a new page can turn
/// an entry off instead of posting an operation an old shell silently drops
/// (S-2). A shell built before this object existed has no `shell`; the page
/// treats every capability as missing there.
public enum ShellCapability {
    /// In-page find bar (⌘F / ⌘G / ⇧⌘G): the page's bar posts `find` and
    /// receives the shell's match result.
    public static let browserFind = "browser.find"
    /// Page zoom (⌘= / ⌘- / ⌘0, the toolbar pill): the shell applies the level
    /// and reports it back as a `zoom` event.
    public static let browserZoom = "browser.zoom"
    /// Address-bar completion and 「清除浏览历史」: the shell owns the per-host
    /// visit history and answers `browserHistory` operations.
    public static let browserHistory = "browser.history"
    /// The shell can install a published Argo package and relaunch itself.
    /// Also the loomd health capability the app-update check requires.
    public static let appUpdate = "app.update"
    public static let appUpdateCheck = "app.update.check"
    public static let deviceTools = "device.tools"
    public static let localPorts = "local.ports"
    public static let hostMetricsRequest = "host.metrics.request-id"
    /// `layoutSave` may carry only the saved workspace's record with
    /// `merge: true`; the shell folds it into its snapshot. A page sends the
    /// complete set to a shell without this, which would replace its snapshot
    /// with a partial one.
    public static let layoutPatch = "layout.patch"
    /// The shell posts Agent system notifications itself (D54/D57). A page
    /// seeing this missing must ask the user to upgrade the Mac App; it never
    /// falls back to posting its own notifications.
    public static let agentNotify = "agent.notify"
    /// Per-kind macOS sounds, volumes, explicit previews and real test notices.
    public static let agentNotifySound = "agent.notify.sound"

    /// MAC-01: the shell writes OSC 52 text (`clipboardWrite`) to the Mac
    /// clipboard. Without it the page drops the write.
    public static let clipboardWrite = "clipboard.write"
    /// MAC-02: the shell answers `clipboardImage` after a ⌃V. Without it an
    /// Agent terminal's ⌃V goes to the terminal unchanged.
    public static let clipboardImage = "clipboard.image"
    /// The shell keeps the page's user keys per host (`HostPageStateStore`):
    /// it injects `window.loomNative.pageState` and accepts `pageStateSave`.
    /// A page without this keeps those keys in its origin's localStorage only.
    public static let pageState = "page.state"

    /// FT22-03: the shell answers `screenCapture` with a region the user
    /// selects on screen (`screencapture -i`).
    public static let screenCapture = "screen.capture"
    /// Download rows take actions (`browser` op `download`: cancel, reveal,
    /// open, clear, agent, path) and the shell answers `downloadSent` (B-07/B-08).
    public static let browserDownloads = "browser.downloads"

    /// The shell keeps the web tabs the user closed (in memory) and answers
    /// `browser` ops `closedTabs` / `reopenClosed` (FT46-02).
    public static let browserReopen = "browser.reopen"

    /// 「我先走了」 (FT23-01): the shell takes `away {on, notify, keepAwake}`,
    /// keeps local Agents awake (the FT5-03 hold) and relays it to the other
    /// hosts' windows. A page without this offers no keep-awake choice.
    public static let away = "away"

    /// `fileDownload` (FT3-02 「下载到 Mac」): the shell saves one dev-machine
    /// file into 下载 under a free name and selects it in Finder. A page
    /// without this asks the user to upgrade instead of posting it.
    public static let fileDownload = "file.download"

    /// 「导出配置…」「导入配置…」 (FT28-01): the shell answers `configExport`
    /// with the host list and the other hosts' exports, and the page's file
    /// input opens a panel.
    public static let configTransfer = "config.transfer"

    /// The shell pushes `problems` counts per tab and answers `browser` op
    /// `problems` (record, list, state) for the toolbar's 报错 (FT119-01).
    public static let browserProblems = "browser.problems"

    /// `fileDownload` with `dir` (FT131-03 「打包下载到 Mac」): the shell saves
    /// a dev-machine directory as one zip from /api/download/dir.
    public static let fileDownloadDir = "file.download.dir"

    /// `browser` op `quote` (FT42-02): the shell reads the tab's selection in
    /// the agent world and answers one `quote` event (B-05's), the page itself
    /// when nothing is selected.
    public static let browserQuote = "browser.quote"

    /// 「演示中」 (FT124-02): the page's palette command posts `presentation`
    /// {on}; the shell reports the state back as `window.loomNative.presentation`.
    public static let presentation = "presentation"

    /// 「导出诊断包…」 in the page's palette posts `diagBundle`; the shell opens
    /// 体检 with the range sheet and builds the bundle for every host (FT27-01).
    public static let diagBundle = "diag.bundle"

    /// 「下一个等你处理的 Agent」 (D81): the page's ⌃⌘J posts `nextAttention`
    /// and the shell answers with `window.loom.jump(target)` from its one
    /// cross-host queue, the same one ⌃⌥Space walks.
    public static let attentionNext = "attention.next"

    /// `pastedPath` / `pastedPathUpload` (FT59-07): a Mac path pasted as text
    /// into a remote host's terminal can be uploaded after a Mac-side confirm.
    public static let pastedPath = "paste.path"

    /// 「连接远程…」 on the page's first-run state (WOW-04) posts
    /// `showConnections`; the shell opens its 添加/管理远程 window.
    public static let hostsManage = "hosts.manage"

    /// feat/custom-shortcuts: the page posts `shortcutOverrides` and the
    /// shell rebuilds the native menu from the same id → key map.
    public static let shortcutOverrides = "shortcut.overrides"

    /// 「在 Mac 上打开」: the shell answers `openInAppsQuery`/`openInAppsSave`
    /// with the installed apps and opens a workspace/file in one of them,
    /// using the user's ssh config for a remote host. A page without this
    /// capability offers no external-app entries.
    public static let openInApps = "open.in.apps"

    /// Dark Reader runs in its own content world; the toolbar's page menu
    /// stores global and per-site choices in the page's synchronized settings.
    public static let browserDark = "browser.dark"

    /// `browserDark` carries Argo's `appearance` and the modes 跟随 Argo 外观 /
    /// 始终暗色 / 跟随网站. A page that gates on this one never sends a mode an
    /// older shell would drop; `browser.dark` stays announced for older pages.
    public static let browserDarkAppearance = "browser.dark.appearance"

    /// The window's NSAppearance follows the page's 界面外观: `appearance`
    /// messages carry dark, light or system.
    public static let appearance = "appearance"

    /// Settings › Agent 「防止 Mac 休眠」: pages report {online, working};
    /// the shell owns auto/on/off and one per-window-scoped IOPM assertion.
    public static let keepAwake = "agent.keepawake"

    /// Settings › 终端与显示 「性能模式」: `performanceMode` messages carry
    /// high or eco and the shell pushes its persisted mode on load.
    public static let performanceMode = "performance.mode"

    public static let all = [browserFind, browserZoom, browserHistory, appUpdate, appUpdateCheck, deviceTools, localPorts, hostMetricsRequest, layoutPatch, agentNotify, agentNotifySound,
                             clipboardWrite, clipboardImage, pageState, screenCapture, browserDownloads, browserReopen,
                             fileDownload, away, browserProblems, fileDownloadDir, configTransfer, diagBundle, presentation,
                             browserQuote, attentionNext, pastedPath, hostsManage, shortcutOverrides, openInApps, browserDark, browserDarkAppearance, appearance, keepAwake, performanceMode]
}
