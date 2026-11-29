import Foundation
import XCTest
@testable import LoomKit

/// FT8-01 帮助 menu and FT16-03 notification permission.
final class HelpNotifyTests: XCTestCase {
    // MARK: FT16-03

    func testADenialIsNotKeptForeverAndAllowingAgainNeedsNoRestart() {
        var gate = NotificationGate()
        XCTAssertEqual(gate.post(needsYou: true), .ask, "the first post asks")
        XCTAssertEqual(gate.post(needsYou: false), .hold, "posts wait for the answer")
        // The system is read while the prompt is open: it must not ask twice.
        XCTAssertEqual(gate.read(.notDetermined).flush, false)
        XCTAssertEqual(gate.post(needsYou: false), .hold)
        XCTAssertEqual(gate.answered(granted: false).flush, false)
        XCTAssertEqual(gate.post(needsYou: true), .drop(hint: true), "the first lost needs-you notice is explained")
        gate.hinted()
        XCTAssertEqual(gate.post(needsYou: true), .drop(hint: false), "once")
        XCTAssertEqual(gate.post(needsYou: false), .drop(hint: false), "a completion notice never hints")
        // Allowed in System Settings, Argo comes back to the front.
        let back = gate.read(.granted)
        XCTAssertTrue(back.changed)
        XCTAssertTrue(back.flush)
        XCTAssertEqual(gate.post(needsYou: true), .add, "delivered without a restart")
        XCTAssertFalse(gate.hintShown, "a later denial explains itself again")
        XCTAssertEqual(gate.read(.granted).changed, false, "the same answer is not pushed again")
        // Turned off again while Argo runs.
        XCTAssertEqual(gate.read(.denied).changed, true)
        XCTAssertEqual(gate.post(needsYou: true), .drop(hint: true))
        // Reset to 「未决定」 (tccutil): the next post asks again.
        _ = gate.read(.notDetermined)
        XCTAssertEqual(gate.post(needsYou: true), .ask)
    }

    func testThePageHearsThePermission() {
        XCTAssertTrue(NativeBridge.notifyAuth(.denied).contains(#"{"type":"notifyAuth","state":"denied"}"#))
        XCTAssertTrue(NativeBridge.notifyDropped().contains(#"{"type":"notifyDropped"}"#))
    }

    func testPermissionIsWired() throws {
        let notifier = try LoomSource.read("Notifier.swift")
        let post = try LoomSource.slice(notifier, from: "static func post(title: String", to: "/// Removes delivered")
        XCTAssertTrue(post.contains("switch gate.post(needsYou: needsYou) {"))
        XCTAssertTrue(post.contains("if hint, onDroppedNeedsYou?(hostID) == true {"), "the hint counts only once a page showed it")
        XCTAssertTrue(notifier.contains("needsYou: notice.kind == .waiting || notice.kind == .error || notice.kind == .budget,"))
        let refresh = try LoomSource.slice(notifier, from: "static func refreshPermission()", to: "nonisolated static func permission(")
        XCTAssertTrue(refresh.contains("notificationSettings()"))
        XCTAssertFalse(refresh.contains("requestAuthorization"), "a read never prompts")
        let app = try LoomSource.read("AppDelegate.swift")
        XCTAssertTrue(app.contains("func applicationDidBecomeActive(_ notification: Notification) { Notifier.refreshPermission() }"))
        XCTAssertTrue(app.contains("Notifier.onPermission = { [weak self] permission in self?.main?.pushNotifyAuth(permission) }"))
        let window = try LoomSource.read("LoomWindow.swift")
        let finish = try LoomSource.slice(window, from: "func webView(_ webView: WKWebView, didFinish navigation", to: "func webView(_ webView: WKWebView, didFailProvisionalNavigation")
        XCTAssertTrue(finish.contains("if let permission = Notifier.permission { pushNotifyAuth(permission) }"), "a reloaded page learns it again")
        XCTAssertTrue(window.contains(#"x-apple.systempreferences:com.apple.Notification-Settings-extension?id="#))
    }

    // MARK: FT8-01

    func testHelpMenuCommandsAndDiagnostics() {
        XCTAssertEqual(CommandMenu.help.map(\.id), ["keyboardShortcuts", "userGuide"])
        XCTAssertTrue(CommandMenu.help.allSatisfy(\.key.isEmpty), "⌘? belongs to the system's menu search")
        XCTAssertTrue(CommandMenu.isHelp("userGuide"))
        XCTAssertFalse(CommandMenu.isHelp("closeTab"))
        let text = DiagnosticsSummary.text(app: "0.1.0 build 42", macOS: "15.1",
                                           hosts: [MenuBarHost(id: UUID(), name: "", isLocal: true, status: .connected),
                                                   MenuBarHost(id: UUID(), name: " ", address: "192.0.2.3:3430", status: .reconnecting(attempt: 1, max: 3))],
                                           notes: ["偏好已备份"])
        XCTAssertEqual(text, "Argo 0.1.0 build 42\nmacOS 15.1\n远程：\n- 本地：运行中\n- 未命名远程：连接中断 · 自动重连中（1/3）\n壳记录：\n- 偏好已备份")
        XCTAssertFalse(text.contains("192.0.2.3"), "no addresses")
    }

    func testHelpMenuIsWired() throws {
        let commands = try LoomSource.read("Commands.swift")
        let help = try LoomSource.slice(commands, from: "let help = NSMenu(title: \"帮助\")", to: "return main")
        for part in ["Commands.help(overrides).forEach { help.addItem(.web($0)) }", "#selector(AppDelegate.showDoctor(_:))",
                     "#selector(AppDelegate.copyDiagnostics(_:))", "NSApp.helpMenu = help"] {
            XCTAssertTrue(help.contains(part), part)
        }
        let app = try LoomSource.read("AppDelegate.swift")
        XCTAssertTrue(app.contains("if CommandMenu.isHelp(id) { requestInFrontWindow(.command(id)) }"), "works with no Argo window in front")
        let window = try LoomSource.read("LoomWindow.swift")
        XCTAssertTrue(window.contains(#"if id == "userGuide" { showPageCallError("#), "an older page says why nothing opened")
    }
}

/// FT49-04: ⌘Q while Agents run asks first; other quits never do.
final class QuitPromptTests: XCTestCase {
    func testOnlyRunningOrWaitingAgentsAsk() {
        for (states, title) in [
            ([], nil),
            (["done", "error", "idle"], nil),
            (["working", "working", "done", "waiting", "working", "working"], "还有 5 个 Agent 在运行（1 个在等你）"),
            (["working"], "还有 1 个 Agent 在运行"),
        ] as [([String], String?)] {
            XCTAssertEqual(QuitPrompt.text(states: states)?.title, title, "\(states)")
        }
        XCTAssertTrue(QuitPrompt.text(states: ["working"])!.detail.contains("Agent 不会停"))
    }

    /// BG241-01: 「不再提示」 keeps the answer the user picked, so a remembered
    /// 「只关闭窗口」 never turns the next ⌘Q into a quit. With nothing running
    /// ⌘Q quits whatever was remembered (the question was about running Agents).
    func testDontAskAgainRemembersTheChosenAnswer() throws {
        let suite = "QuitPromptTests.\(UUID().uuidString)"
        let defaults = try XCTUnwrap(UserDefaults(suiteName: suite))
        defer { defaults.removePersistentDomain(forName: suite) }
        let running = ["working", "waiting"]
        guard case .ask = QuitPrompt.decide(states: running, defaults: defaults) else { return XCTFail("asks until told otherwise") }
        QuitPrompt.answered(.closeWindows, dontAskAgain: false, defaults: defaults)
        guard case .ask = QuitPrompt.decide(states: running, defaults: defaults) else { return XCTFail("an unticked answer is not kept") }
        for choice in [QuitPrompt.Choice.closeWindows, .quit] {
            QuitPrompt.answered(choice, dontAskAgain: true, defaults: defaults)
            XCTAssertEqual(QuitPrompt.decide(states: running, defaults: defaults), .act(choice))
            XCTAssertEqual(QuitPrompt.decide(states: ["done"], defaults: defaults), .act(.quit))
        }
        // FT49-04's bare flag says nothing about the answer: ask once more.
        defaults.removeObject(forKey: QuitPrompt.rememberKey)
        defaults.set(true, forKey: "loom.quit.noPrompt")
        guard case .ask = QuitPrompt.decide(states: running, defaults: defaults) else { return XCTFail("the old flag is not an answer") }
    }

    /// The app menu toggle 「有 Agent 在运行时 ⌘Q 先询问」 shows the kept answer, brings the
    /// question back; ticking it off keeps 「退出」 (no question = quit).
    func testTheAppMenuToggleRestoresTheQuestion() throws {
        let suite = "QuitPromptTests.\(UUID().uuidString)"
        let defaults = try XCTUnwrap(UserDefaults(suiteName: suite))
        defer { defaults.removePersistentDomain(forName: suite) }
        XCTAssertNil(QuitPrompt.remembered(defaults))
        XCTAssertFalse(QuitPrompt.toggleTitle(nil).contains("现在"))
        QuitPrompt.answered(.closeWindows, dontAskAgain: true, defaults: defaults)
        XCTAssertTrue(QuitPrompt.toggleTitle(QuitPrompt.remembered(defaults)).contains("只关闭窗口"))
        QuitPrompt.toggleAsking(defaults)
        XCTAssertNil(QuitPrompt.remembered(defaults))
        guard case .ask = QuitPrompt.decide(states: ["working"], defaults: defaults) else { return XCTFail("asks again") }
        QuitPrompt.toggleAsking(defaults)
        XCTAssertEqual(QuitPrompt.remembered(defaults), .quit)
        XCTAssertTrue(QuitPrompt.toggleTitle(.quit).contains("直接退出"))
    }

    func testOnlyTheAppMenuQuitAsksAndItStillGoesThroughTheTerminateGuard() throws {
        let commands = try LoomSource.read("Commands.swift")
        XCTAssertTrue(commands.contains(#"action: #selector(AppDelegate.quitFromMenu(_:)), keyEquivalent: "q")"#))
        XCTAssertTrue(commands.contains("#selector(AppDelegate.toggleQuitPrompt(_:))"), "the question can be brought back")
        let app = try LoomSource.read("AppDelegate.swift")
        let quit = try LoomSource.slice(app, from: "@objc func quitFromMenu(", to: "/// MAC-11:")
        XCTAssertTrue(quit.contains("QuitPrompt.decide(states: states, defaults: .standard)"))
        XCTAssertTrue(quit.contains("case .act(let kept):\n            choice = kept"), "a kept answer is acted on as is")
        XCTAssertTrue(quit.contains(#"alert.addButton(withTitle: "只关闭窗口，留在菜单栏")"#), "closing the windows is the default (first) button")
        XCTAssertTrue(quit.contains("alert.showsSuppressionButton = true"))
        XCTAssertTrue(quit.contains("QuitPrompt.answered(choice, dontAskAgain: alert.suppressionButton?.state == .on, defaults: .standard)"))
        XCTAssertTrue(quit.contains("NSApp.terminate(sender)"), "the quit runs applicationShouldTerminate (update guard, layout flush)")
        XCTAssertFalse(quit.contains("exit("))
        // The status menu's quit, the Dock and the updater keep quitting at once.
        let menu = try LoomSource.read("MenuBarCenter.swift")
        XCTAssertTrue(menu.contains("case .quit: NSApp.terminate(nil)"))
        let shouldTerminate = try LoomSource.slice(app, from: "func applicationShouldTerminate(", to: "func applicationWillTerminate(")
        XCTAssertFalse(shouldTerminate.contains("QuitPrompt"), "logout/updater quits are never asked")
    }
}
