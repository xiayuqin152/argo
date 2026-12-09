import AppKit
import CoreFoundation
import Dispatch
import LoomKit
import SwiftUI
import UserNotifications

@main
@MainActor
final class AppDelegate: NSObject, NSApplicationDelegate, NSMenuItemValidation, UNUserNotificationCenterDelegate {
    private(set) static weak var shared: AppDelegate?

    /// The one Argo window. It shows this Mac and every dev machine; closing it
    /// leaves every connection running, and the Dock icon opens it again.
    private var main: LoomWindowController?
    private var terminating = false
    private var terminationFlushPending = false
    private var terminationFlushStarting = false
    private var terminationFlushTimer: Timer?
    private var terminationShutdownDone = false

    var isTerminating: Bool { terminating }

    static func main() {
        // Writing to a socket the other end closed must fail with EPIPE, not end Loom.
        signal(SIGPIPE, SIG_IGN)
        let app = NSApplication.shared
        let delegate = AppDelegate()
        app.delegate = delegate
        app.setActivationPolicy(.regular)
        app.run()
    }

    func applicationDidFinishLaunching(_ notification: Notification) {
        Self.shared = self
        LocalRuntimeCenter.shared.prewarm()
        // feat/custom-shortcuts: the menu reads the persisted user overrides
        // so its key equivalents match the page before the page re-sends them.
        NSApp.mainMenu = MainMenu.build(overrides: ShortcutOverrideStore.shared.overrides)
        // 界面外观: the cached setting (dark until the page says otherwise) before any window exists.
        AppearanceCenter.shared.start()
        // FT16-03: every page shows what macOS allows; the first needs-you
        // notice lost to a denial is explained once in the host's window.
        Notifier.onPermission = { [weak self] permission in self?.main?.pushNotifyAuth(permission) }
        Notifier.onDroppedNeedsYou = { [weak self] host in
            guard let self else { return false }
            return self.main?.showNotifyDroppedHint() ?? false
        }
        Notifier.setUp(delegate: self)
        // MAC-14: 「服务 › 发给 Argo Agent」 (Info.plist NSServices).
        NSApp.servicesProvider = self
        MenuBarCenter.shared.start()
        MacCapCenter.shared.start()
        MemoryPressureCenter.shared.onPressure = { [weak self] in self?.relieveMemory($0) }
        MemoryPressureCenter.shared.start()
        AttentionCenter.shared.onFocus = { [weak self] in self?.openAttention($0) }
        AttentionCenter.shared.onJump = { [weak self] in self?.jumpAttention($0, from: $1, activate: $2) }
        AttentionCenter.shared.onHandled = { [weak self] target, left, app in
            guard let window = self?.main else { AttentionCenter.shared.handledDeclined(); return }
            window.attention.handled(target, remaining: left, app: app)
        }
        AttentionCenter.shared.start()
        // Data stores of hosts removed in an earlier run that WebKit still held.
        HostDataPurge.shared.retryPending()
        KeepAwakeCenter.shared.start()
        // The local runtime is a first-class saved host from the first launch;
        // remote machines remain optional additions.
        _ = HostStore.shared.ensureLocalHost()
        // The per-host windows are gone; so are the two states that reopened them.
        UserDefaults.standard.removeObject(forKey: "loom.openHosts")
        UserDefaults.standard.removeObject(forKey: "loom.lastUsedHost")
        // Every saved host gets a session, then the one window binds them all, then
        // every host connects in the background in parallel (the local one
        // registers with the desktop router). Nobody is asked to choose a host
        // first, and a host that would have to ask the user shows its state with
        // a button instead of a prompt.
        HostSessionCenter.shared.onSession = { [weak self] session in self?.main?.bind(session) }
        HostSessionCenter.shared.start()
        openMain()
        HostSessionCenter.shared.launch()
        NSApp.activate(ignoringOtherApps: true)
    }

    /// FT125-03: argo://attention links from Shortcuts, Raycast or a browser.
    func application(_ application: NSApplication, open urls: [URL]) {
        for url in urls {
            if let link = AttentionShortcuts.link(url) { AttentionCenter.shared.handle(link) }
        }
    }

    func applicationShouldTerminateAfterLastWindowClosed(_ sender: NSApplication) -> Bool { false }

    /// Back in front, perhaps from System Settings › 通知: read the answer again.
    func applicationDidBecomeActive(_ notification: Notification) { Notifier.refreshPermission() }

    /// Dock click with nothing on screen: the one window comes back.
    func applicationShouldHandleReopen(_ sender: NSApplication, hasVisibleWindows flag: Bool) -> Bool {
        if !flag {
            openMain()
            NSApp.activate(ignoringOtherApps: true)
        }
        return true
    }

    func applicationShouldTerminate(_ sender: NSApplication) -> NSApplication.TerminateReply {
        if terminating { return .terminateNow }
        // The updater has moved the old bundle to the Trash and is about to
        // put the new one in place. Quitting mid-move could leave no app in
        // the install location, so refuse until it succeeds or rolls back.
        if AppUpdateCenter.shared.blocksTermination {
            let alert = NSAlert()
            alert.messageText = "Argo 正在安装更新"
            alert.informativeText = "请稍等，安装完成后 Argo 会自动重启。"
            alert.addButton(withTitle: "好")
            alert.runModal()
            return .terminateCancel
        }
        guard let pending = main, pending.needsLayoutFlush else { return .terminateNow }
        if terminationFlushPending { return .terminateLater }
        terminationFlushPending = true
        terminationFlushStarting = true
        terminationFlushTimer?.invalidate()
        // RunLoop.main .common-mode timers run inside NSModalPanelRunLoopMode
        // and are not gated by __CFTSDKeyIsInGCDMainQ, preventing any
        // CFRunLoop/GCD main-queue self-deadlock on .terminateLater.
        let timer = Timer(timeInterval: 1.6, repeats: false) { [weak self] _ in
            MainActor.assumeIsolated { self?.finishTerminationFlush() }
        }
        RunLoop.main.add(timer, forMode: .common)
        terminationFlushTimer = timer
        pending.flushLayout { [weak self] _ in
            if Thread.isMainThread {
                MainActor.assumeIsolated { self?.finishTerminationFlush() }
            } else {
                let mainRunLoop = CFRunLoopGetMain()
                CFRunLoopPerformBlock(mainRunLoop, CFRunLoopMode.commonModes.rawValue) {
                    MainActor.assumeIsolated { self?.finishTerminationFlush() }
                }
                CFRunLoopWakeUp(mainRunLoop)
            }
        }
        terminationFlushStarting = false
        if !terminationFlushPending {
            return .terminateNow
        }
        return .terminateLater
    }

    func applicationWillTerminate(_ notification: Notification) {
        shutdownForTerminationOnce()
    }

    /// Runs a `@MainActor` block on `CFRunLoopGetMain()` in `.commonModes` so it
    /// executes outside `_dispatch_main_queue_drain` (`__CFTSDKeyIsInGCDMainQ == 0`).
    nonisolated static func performOnMainRunLoop(_ block: @escaping @MainActor @Sendable () -> Void) {
        let mainRunLoop = CFRunLoopGetMain()
        CFRunLoopPerformBlock(mainRunLoop, CFRunLoopMode.commonModes.rawValue) {
            MainActor.assumeIsolated { block() }
        }
        CFRunLoopWakeUp(mainRunLoop)
    }

    private func finishTerminationFlush() {
        guard terminationFlushPending else { return }
        terminationFlushPending = false
        terminationFlushTimer?.invalidate()
        terminationFlushTimer = nil
        // Never reply synchronously before applicationShouldTerminate returns
        // .terminateLater; applicationShouldTerminate observes !terminationFlushPending
        // and returns .terminateNow directly.
        if !terminationFlushStarting {
            NSApp.reply(toApplicationShouldTerminate: true)
        }
    }

    /// Dismisses open menus, modals, popovers, non-modal cards, and attached
    /// sheets so AppKit cannot silently cancel `NSApp.terminate(nil)`. Uses
    /// `stopModal(withCode: .abort)` plus a synthetic `.applicationDefined`
    /// wakeup event instead of `abortModal()` because `abortModal()` throws
    /// `NSAbortModalException` across Swift frames.
    func dismissBlockingUIForTermination() {
        NSApp.mainMenu?.cancelTrackingWithoutAnimation()
        MenuBarCenter.shared.cancelTracking()
        if NSApp.modalWindow != nil {
            NSApp.stopModal(withCode: .abort)
            if let wakeup = NSEvent.otherEvent(
                with: .applicationDefined,
                location: .zero,
                modifierFlags: [],
                timestamp: 0,
                windowNumber: 0,
                context: nil,
                subtype: 0,
                data1: 0,
                data2: 0
            ) {
                NSApp.postEvent(wakeup, atStart: true)
            }
        }
        AttentionCenter.shared.closePanel()
        MacCapCard.dismissAll()
        for window in Array(NSApp.windows) {
            for sheet in window.sheets {
                window.endSheet(sheet, returnCode: .abort)
            }
            var guardCount = 0
            while let sheet = window.attachedSheet, guardCount < 16 {
                guardCount += 1
                window.endSheet(sheet, returnCode: .abort)
                if window.attachedSheet === sheet { break }
            }
        }
    }

    /// Invoked by `AppUpdateCenter.runInstall` while still in an async Task so
    /// the layout flush completes while `DispatchQueue.main` and `CFRunLoop`
    /// drain freely, and `main` is force-closed so `applicationShouldTerminate`
    /// returns `.terminateNow` with zero nested `.terminateLater` loop.
    func prepareForUpdateTermination() async {
        let hadModal = NSApp.modalWindow != nil
        dismissBlockingUIForTermination()
        if hadModal {
            await withCheckedContinuation { (continuation: CheckedContinuation<Void, Never>) in
                let gate = TerminationFlushGate(continuation)
                gate.arm(timeout: 0.25)
                let mainRunLoop = CFRunLoopGetMain()
                CFRunLoopPerformBlock(mainRunLoop, CFRunLoopMode.defaultMode.rawValue) {
                    MainActor.assumeIsolated { gate.complete() }
                }
                CFRunLoopWakeUp(mainRunLoop)
            }
        }
        if let pending = main, pending.needsLayoutFlush {
            await withCheckedContinuation { (continuation: CheckedContinuation<Void, Never>) in
                let gate = TerminationFlushGate(continuation)
                gate.arm(timeout: 1.6)
                pending.flushLayout { _ in
                    if Thread.isMainThread {
                        MainActor.assumeIsolated { gate.complete() }
                    } else {
                        Self.performOnMainRunLoop { gate.complete() }
                    }
                }
            }
        }
        dismissBlockingUIForTermination()
        main?.forceClose()
    }

    /// Enqueues `NSApp.terminate(nil)` directly on `CFRunLoopGetMain()` in
    /// `.commonModes` so `__CFTSDKeyIsInGCDMainQ == 0` when AppKit enters its
    /// termination path.
    func scheduleCleanTermination() {
        let mainRunLoop = CFRunLoopGetMain()
        CFRunLoopPerformBlock(mainRunLoop, CFRunLoopMode.commonModes.rawValue) {
            MainActor.assumeIsolated { NSApp.terminate(nil) }
        }
        CFRunLoopWakeUp(mainRunLoop)
    }

    /// Idempotent, bounded teardown shared by `applicationWillTerminate` and
    /// the post-update exit watchdog. Closes `main` first so
    /// `BrowserTabsController` flushes `addressHistory` and detaches cleanly
    /// before sockets close.
    func shutdownForTerminationOnce() {
        guard !terminationShutdownDone else { return }
        terminationShutdownDone = true
        terminating = true
        terminationFlushPending = false
        terminationFlushStarting = false
        terminationFlushTimer?.invalidate()
        terminationFlushTimer = nil
        main?.forceClose()
        main = nil
        // Only the gateway connections end; loomd keeps every terminal and agent running.
        // The bounded layout flush already completed in applicationShouldTerminate
        // (or prepareForUpdateTermination).
        MenuBarCenter.shared.stop()
        AttentionCenter.shared.stop()
        KeepAwakeCenter.shared.stop()
        HostResourceCenter.shared.stop()
        HostSessionCenter.shared.shutdown(forTermination: true)
        MacCapCenter.shared.stop(forTermination: true)
        MemoryPressureCenter.shared.stop()
    }

    /// FT49-04: the app menu's 「退出 Argo」 (⌘Q). While Agents run or wait it
    /// asks first; 「只关闭窗口」 is the default and 「不再提示」 keeps the
    /// answer picked (BG241-01). The quit itself still goes through
    /// `applicationShouldTerminate`, so the updater's guard holds.
    @objc func quitFromMenu(_ sender: Any?) {
        if AppUpdateCenter.shared.hasInstalledUpdate {
            dismissBlockingUIForTermination()
            NSApp.terminate(sender)
            return
        }
        // A loomd without per-run states still lists its open questions.
        let states = AttentionCenter.shared.orderedHosts.filter(\.online).flatMap { host in
            host.snapshot?.agents?.map(\.state)
                ?? Set((host.snapshot?.waiting ?? []).map(\.run)).map { _ in "waiting" }
        }
        let choice: QuitPrompt.Choice
        switch QuitPrompt.decide(states: states, defaults: .standard) {
        case .act(let kept):
            choice = kept
        case .ask(let text):
            let alert = NSAlert()
            alert.messageText = text.title
            alert.informativeText = text.detail
            alert.addButton(withTitle: "只关闭窗口，留在菜单栏")
            alert.addButton(withTitle: "退出")
            alert.showsSuppressionButton = true
            alert.suppressionButton?.title = "不再提示（可在「Argo」菜单里改回）"
            NSApp.activate(ignoringOtherApps: true)
            choice = alert.runModal() == .alertSecondButtonReturn ? .quit : .closeWindows
            QuitPrompt.answered(choice, dontAskAgain: alert.suppressionButton?.state == .on, defaults: .standard)
        }
        switch choice {
        case .quit:
            NSApp.terminate(sender)
        case .closeWindows:
            let visible = NSApp.windows.filter { $0.isVisible && $0.styleMask.contains([.titled, .closable]) }
            if visible.isEmpty {
                NSApp.terminate(sender)
            } else {
                for window in visible { window.performClose(nil) }
            }
        }
    }

    /// BG241-01: the app menu item that brings the ⌘Q question back.
    @objc func toggleQuitPrompt(_ sender: Any?) {
        QuitPrompt.toggleAsking(.standard)
    }

    /// MAC-11: every window gives back what the plan lists for the active
    /// performance mode and pressure level; critical also ends retained hidden windows.
    private func relieveMemory(_ level: MemoryPressureLevel) {
        let mode = PerformanceModeCenter.shared.mode
        let reliefs = MemoryPressurePlan.reliefs(level, mode: mode)
        guard !reliefs.isEmpty else { return }
        var released = [main?.relieveMemory(level, mode: mode) ?? ""].filter { !$0.isEmpty }
        if reliefs.contains(.releaseHiddenWindows) {
            let hidden = [main].compactMap { $0 }.filter(\.retainedHidden)
            hidden.forEach { $0.endRetention() }
            if !hidden.isEmpty { released.append("\(hidden.count) 个已关闭但暂留的窗口") }
        }
        if level != .normal { MemoryPressureCenter.record(level, released: released.joined(separator: "、")) }
    }

    /// Opens the window, or brings the existing one forward. There is exactly one:
    /// the page switches hosts, workspaces and contexts itself.
    @discardableResult
    func openMain() -> LoomWindowController? {
        if let main {
            main.revealIfHidden()
            if main.window?.isMiniaturized == true { main.window?.deminiaturize(nil) }
            main.showWindow(nil)
            main.window?.makeKeyAndOrderFront(nil)
            return main
        }
        let session = HostSessionCenter.shared.session(for: HostStore.shared.localHost)
        let controller = LoomWindowController(session: session)
        controller.onClose = { [weak self] closed in
            guard let self, !self.terminating else { return }
            if self.main === closed { self.main = nil }
            HostResourceCenter.shared.unregister(closed)
            self.refreshBadge()
        }
        controller.onHiddenChange = { _ in }
        main = controller
        HostResourceCenter.shared.register(controller) // v1.26 multi-host status bar
        controller.showWindow(nil)
        controller.restoreFullScreen()
        controller.connect()
        return controller
    }

    /// Show a host in the window: the status menu's host row, a notification.
    func focusHost(_ id: UUID, ws: String? = nil) {
        guard HostStore.shared.host(id) != nil else { return }
        openMain()?.focusHost(id, ws: ws)
        NSApp.activate(ignoringOtherApps: true)
    }
    func isOpen(_ id: UUID) -> Bool { main != nil && HostStore.shared.host(id) != nil }
    func applicationDockMenu(_ sender: NSApplication) -> NSMenu? { MenuBarCenter.shared.dockMenu() }
    func requestInFrontWindow(_ call: PageCall) {
        openMain()?.requestPage(call)
        NSApp.activate(ignoringOtherApps: true)
    }
    func newAgent() { requestInFrontWindow(.command("newAgent")) }
    @objc func sendToAgent(_ pboard: NSPasteboard, userData: String?, error: AutoreleasingUnsafeMutablePointer<NSString?>) {
        guard let text = ServiceText.clean(pboard.string(forType: .string)) else {
            error.pointee = "没有可发送的文字" as NSString
            return
        }
        requestInFrontWindow(.draft(text))
    }

    /// The status menu's 「待连接 · 点击连接」 row: that click is the interactive
    /// attempt the background launch skipped (a locked keychain), then the
    /// window shows the host.
    func connectHost(_ id: UUID) {
        guard HostSessionCenter.shared.existingSession(id) != nil else { return }
        let window = openMain()
        HostActions.shared.perform("connect", host: id, window: window?.window)
        focusHost(id)
    }

    /// The hung-page prompt's 「重新载入」: a window from scratch. There is one
    /// window for every host and the hung thing is the page itself, not one
    /// host's pane, so the whole window is rebuilt. Closing releases the old web
    /// view and ends its web content process (a navigation would wait behind the
    /// stuck page); every host's session stays connected and the new window
    /// attaches to all of them again.
    func rebuildWindow(for id: UUID) {
        guard HostStore.shared.host(id) != nil else { return }
        main?.forceClose()
        main = nil
        openMain()
        NSApp.activate(ignoringOtherApps: true)
    }

    /// The status menu's "重连已停止" / "连接失败" action: the same manual
    /// reconnect as the host's button in the page, including a fresh recovery
    /// budget, then the window shows that host.
    func reconnect(_ id: UUID) {
        guard let session = HostSessionCenter.shared.existingSession(id) else { return }
        session.manualReconnect()
        focusHost(id)
    }

    /// Removing a saved host revokes its desktop route and drops it from the
    /// window; the transport and native connections end, remote data stays
    /// untouched.
    func removeHost(_ id: UUID) {
        // R2-9: stop the notification monitor and release its state before the
        // window lets the host go, so unbinding cannot post a last suppression release.
        AttentionCenter.shared.removeHost(id)
        main?.unbind(id)
        BrowserTabsController.forgetStore(id)
        BrowserCookieSettings.remove(host: id)
        HostDataPurge.shared.remove(host: id, name: HostStore.shared.host(id)?.displayName ?? "远程")
        HostSessionCenter.shared.remove(id)
        refreshBadge()
    }

    /// The status menu's pairing action for a host that needs it again.
    func pair(_ id: UUID) {
        guard let window = openMain() else { return }
        HostActions.shared.perform("pair", host: id, window: window.window)
        NSApp.activate(ignoringOtherApps: true)
    }

    @objc func showDoctor(_ sender: Any?) { DoctorWindow.show() }

    /// The standard panel plus one line saying how this copy is signed
    /// (IN-03): an ad-hoc CI package cannot update in-app. Below it, the
    /// notes of this build when an in-app update installed it (FT45-01);
    /// otherwise the panel's own version line is all there is.
    @objc func showAbout(_ sender: Any?) {
        let build = Bundle.main.object(forInfoDictionaryKey: "CFBundleVersion") as? String
        let line = [AppUpdateSigningPolicy.aboutLine(AppUpdateSigning.currentSignature()),
                    AppUpdateInstalledNotes.about(build: build)].compactMap { $0 }.joined(separator: "\n\n")
        let credits = NSAttributedString(string: line, attributes: [
            .font: NSFont.systemFont(ofSize: NSFont.smallSystemFontSize),
            .foregroundColor: NSColor.secondaryLabelColor,
        ])
        NSApp.orderFrontStandardAboutPanel(options: [.credits: credits])
        NSApp.activate(ignoringOtherApps: true)
    }
    private func openAttention(_ target: AttentionTarget) {
        guard HostStore.shared.host(target.host) != nil else {
            AttentionCenter.shared.focusFailed("这台远程已移除，请重新配对；回复已保留")
            return
        }
        _ = openMain()
        main?.attention.focus(target)
        NSApp.activate(ignoringOtherApps: true)
    }
    func leaveNow() { requestInFrontWindow(.command("leaveNow")) }
    func relayAway(_ script: String, from sender: LoomWindowController) {}
    private func jumpAttention(_ target: AttentionTarget?, from: UUID?, activate: Bool) {
        guard let window = activate ? openMain() : main else { return }
        if let id = target?.host ?? from {
            guard HostStore.shared.host(id) != nil else {
                AttentionCenter.shared.focusFailed("这台远程已移除，请重新配对")
                return
            }
            // Only focus the requesting host when the queue is empty; when a
            // target exists, window.loom.jump(target) carries hostID and
            // switches hosts atomically under one navigation intent.
            if target == nil { window.focusHost(id) }
        }
        window.attention.jump(target)
        if activate { NSApp.activate(ignoringOtherApps: true) }
    }
    func openArgo() {
        _ = openMain()
        NSApp.activate(ignoringOtherApps: true)
    }

    /// 文件 → 添加远程…, and the status menu's entry.
    @objc func addHost(_ sender: Any?) {
        guard let window = openMain() else { return }
        HostActions.shared.perform("add", host: nil, window: window.window)
        NSApp.activate(ignoringOtherApps: true)
    }

    /// 管理远程…: the window's settings page of the dev machines.
    @objc func showHostSettings(_ sender: Any?) {
        guard let controller = openMain() else { return }
        controller.openSettings("hosts")
        HostActions.shared.showArchiveRecovery(window: controller.window)
        NSApp.activate(ignoringOtherApps: true)
    }

    /// Menu commands reach here when no Loom window is key (for example the
    /// doctor window): Cmd+W still closes the key window.
    @objc func runWebCommand(_ sender: NSMenuItem) {
        guard let id = sender.representedObject as? String else { return }
        if id == "closeTab" { NSApp.keyWindow?.performClose(nil) }
        if id == "settingsPanel" { openMain()?.openSettings("") }
        // FT8-01: 帮助 › 键盘快捷键 / 使用说明 open a host window for it.
        if CommandMenu.isHelp(id) { requestInFrontWindow(.command(id)) }
    }

    /// FT8-01 帮助 › 复制诊断信息: versions, connection states and the shell's
    /// own notes, for a colleague's question. No addresses or tokens.
    @objc func copyDiagnostics(_ sender: Any?) {
        let info = Bundle.main.infoDictionary
        let app = [info?["CFBundleShortVersionString"] as? String, (info?["CFBundleVersion"] as? String).map { "build \($0)" }]
            .compactMap { $0 }.joined(separator: " ")
        let text = DiagnosticsSummary.text(app: app.isEmpty ? "（开发构建）" : app,
                                           macOS: ProcessInfo.processInfo.operatingSystemVersionString,
                                           hosts: MenuBarCenter.shared.hostRows,
                                           notes: ShellDiagnostics.shared.snapshot())
        NSPasteboard.general.clearContents()
        NSPasteboard.general.setString(text, forType: .string)
    }

    func validateMenuItem(_ item: NSMenuItem) -> Bool {
        if item.action == #selector(toggleQuitPrompt(_:)) {
            let kept = QuitPrompt.remembered(.standard)
            item.title = QuitPrompt.toggleTitle(kept)
            item.state = kept == nil ? .on : .off
            return true
        }
        if item.action == #selector(runWebCommand(_:)) {
            if (item.representedObject as? String) == "settingsPanel" { return true }
            if CommandMenu.isHelp(item.representedObject as? String ?? "") { return !HostStore.shared.hosts.isEmpty }
            return (item.representedObject as? String) == "closeTab" && NSApp.keyWindow != nil
        }
        return true
    }

    /// The Dock badge is the cross-host waiting + error total (v1.22 #14).
    func refreshBadge() {
        AttentionCenter.shared.update()
    }

    // Show notifications even while Loom is in front: the waiting agent may be
    // in a workspace that is not on screen.
    nonisolated func userNotificationCenter(_ center: UNUserNotificationCenter, willPresent notification: UNNotification) async -> UNNotificationPresentationOptions {
        [.banner, .sound]
    }

    /// Clicking a notification brings the window forward and shows its host.
    nonisolated func userNotificationCenter(_ center: UNUserNotificationCenter, didReceive response: UNNotificationResponse) async {
        if await NotifyReply.handle(response) { return }
        let info = response.notification.request.content.userInfo
        if let target = NotifyReply.target(info[Notifier.targetKey]) {
            let target = target.responding(to: response.actionIdentifier)
            await MainActor.run { AttentionCenter.shared.focus(target) }
            return
        }
        let raw = info[Notifier.hostKey] as? String
        guard let raw, let id = UUID(uuidString: raw) else { return }
        await MainActor.run { self.focusHost(id) }
    }
}

@MainActor
private final class TerminationFlushGate {
    private var continuation: CheckedContinuation<Void, Never>?
    private var timer: Timer?

    init(_ continuation: CheckedContinuation<Void, Never>) {
        self.continuation = continuation
    }

    func arm(timeout: TimeInterval) {
        self.timer?.invalidate()
        let timer = Timer(timeInterval: timeout, repeats: false) { _ in
            MainActor.assumeIsolated { self.complete() }
        }
        RunLoop.main.add(timer, forMode: .common)
        self.timer = timer
    }

    func complete() {
        timer?.invalidate()
        timer = nil
        guard let continuation else { return }
        self.continuation = nil
        continuation.resume()
    }
}
