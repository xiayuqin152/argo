import Foundation
import XCTest
@testable import LoomKit

/// mac_more: MAC-05, 07, 09, 10, 11, 12, 14. The decisions live in LoomKit and
/// are tested here; the AppKit call sites are pinned by reading the source.
final class MacMoreTests: XCTestCase {
    private let host = UUID(uuidString: "00000000-0000-0000-0000-0000000000AA")!

    // MARK: PageCallQueue (Dock / Services requests wait for the page)

    func testPageCallsWaitForTheNewDocumentAndKeepOrder() {
        var q = PageCallQueue<PageCall>()
        XCTAssertNil(q.offer(.command("newAgent")), "a page that never loaded holds the call")
        XCTAssertNil(q.offer(.draft("hi")))
        XCTAssertEqual(q.ready(), [.command("newAgent"), .draft("hi")])
        XCTAssertEqual(q.ready(), [], "replayed once")
        XCTAssertEqual(q.offer(.command("x")), .command("x"), "a ready page runs it now")
        q.suspend()
        for i in 0..<10 { XCTAssertNil(q.offer(.command("c\(i)"))) }
        XCTAssertEqual(q.waiting, PageCallQueue<PageCall>.limit)
        XCTAssertEqual(q.ready().first, .command("c6"), "the newest calls are kept")
    }

    // MARK: MAC-07 Dock menu

    private func question(_ run: String, title: String, agent: String = "") -> AttentionQuestion {
        AttentionQuestion(run: run, terminal: "t-\(run)", ws: "ws", workspace: "工作区", title: title,
                          agent: agent, name: "Claude Code", question: "继续吗？", questionID: "q-\(run)-\(agent)")
    }

    func testDockMenuListsWaitingAgentsHostsAndNewAgent() {
        let entries = [
            AttentionEntry(host: host, hostName: "开发机", question: question("r1", title: "修复登录")),
            AttentionEntry(host: host, hostName: "开发机", question: question("r1", title: "修复登录", agent: "sub")),
            AttentionEntry(host: host, hostName: "开发机", question: question("r2", title: "")),
        ]
        let agents = DockAgent.from(entries)
        XCTAssertEqual(agents.map(\.title), ["修复登录", "Claude Code"], "one row per run; an untitled run shows its CLI name")
        let state = MenuBarState(hosts: [MenuBarHost(id: host, name: "开发机", status: .connected, waiting: 2)])
        let rows = state.dockEntries(agents: agents, nextShortcut: "⌃⌥Space")
        let items = rows.compactMap { row -> MenuBarEntry? in if case .item(let e) = row { return e } else { return nil } }
        XCTAssertEqual(items.first?.title, "需要我处理（2）")
        XCTAssertFalse(items.first!.enabled, "the header is a label")
        XCTAssertEqual(items[1].command, .focusAgent(entries[0].target), "a click opens that exact run")
        XCTAssertEqual(items[1].title, "修复登录", "one host: no host suffix")
        XCTAssertTrue(items.contains { $0.command == .host(host) && $0.title.hasPrefix("开发机 · ") }, "host rows are the status menu's")
        XCTAssertEqual(items.last?.command, .newAgent)
        XCTAssertEqual(items.last?.title, "新建 Agent…")
        XCTAssertTrue(items.last!.enabled)
    }

    func testDockMenuSummarizesManyAgentsAndNamesHostsWhenThereAreSeveral() {
        let other = UUID()
        let entries = (0..<11).map { AttentionEntry(host: host, hostName: "甲", question: question("r\($0)", title: "任务 \($0)")) }
        let state = MenuBarState(hosts: [MenuBarHost(id: host, name: "甲", status: .connected), MenuBarHost(id: other, name: "乙")])
        let items = state.dockEntries(agents: DockAgent.from(entries), nextShortcut: "⌃⌥Space").compactMap { row -> MenuBarEntry? in
            if case .item(let e) = row { return e } else { return nil }
        }
        XCTAssertEqual(items.filter { if case .focusAgent = $0.command { return true } else { return false } }.count, MenuBarState.dockAgentLimit)
        XCTAssertTrue(items.contains { $0.title == "还有 3 个，按 ⌃⌥Space 依次打开" && !$0.enabled })
        XCTAssertTrue(items.contains { $0.title == "任务 0 · 甲" }, "several hosts: the row names its host")
        guard case .item(let create)? = MenuBarState().dockEntries(agents: [], nextShortcut: "").last else { return XCTFail("no rows") }
        XCTAssertFalse(create.enabled, "no host: nothing to create an Agent on")
    }

    func testDockMenuIsWiredThroughTheStatusMenuCommands() throws {
        let app = try LoomSource.read("AppDelegate.swift")
        XCTAssertTrue(app.contains("func applicationDockMenu(_ sender: NSApplication) -> NSMenu? { MenuBarCenter.shared.dockMenu() }"))
        let center = try LoomSource.read("MenuBarCenter.swift")
        let dock = try LoomSource.slice(center, from: "func dockMenu() -> NSMenu {", to: "private func showAttention()")
        XCTAssertTrue(dock.contains("snapshot.dockEntries(agents: DockAgent.from(AttentionCenter.shared.entries)"), "the same state as the status menu")
        XCTAssertTrue(dock.contains("#selector(performCommand(_:))"))
        XCTAssertTrue(center.contains("case .focusAgent(let target): AttentionCenter.shared.focus(target)"))
        XCTAssertTrue(center.contains("case .newAgent: AppDelegate.shared?.newAgent()"))
        XCTAssertTrue(app.contains("func newAgent() { requestInFrontWindow(.command(\"newAgent\")) }"))
    }

    // MARK: MAC-05 「继续…」 on a completion notice

    private func notice(_ kind: AgentNotificationKind, target: AttentionTarget?) -> AgentNotification {
        AgentNotification(identifier: "id", kind: kind, title: "Claude Code 完成了", body: "工作区 · 修复登录\n后台还有 1 个命令",
                          host: host, target: target, threadIdentifier: "t")
    }

    func testOnlyAManagedCompletionTakesAContinueReply() throws {
        let target = AttentionTarget(host: host, ws: "ws", run: "run-1", terminal: "term-1")
        XCTAssertTrue(notice(.done, target: target).continuable)
        XCTAssertFalse(notice(.done, target: nil).continuable, "a plain terminal signal has no run")
        XCTAssertFalse(notice(.waiting, target: target).continuable, "a question has its own reply")
        XCTAssertFalse(notice(.error, target: target).continuable)
        XCTAssertNil(AgentContinueNotice(notice(.error, target: target)))

        let c = try XCTUnwrap(AgentContinueNotice(notice(.done, target: target)))
        XCTAssertEqual(c.place, "工作区 · 修复登录")
        XCTAssertEqual(c.reply(action: AgentContinueNotice.action, text: "继续，补测试"), "继续，补测试")
        XCTAssertNil(c.reply(action: AgentContinueNotice.action, text: "  \n"))
        XCTAssertNil(c.reply(action: AttentionNotice.replyAction, text: "x"), "only the continue action")
        let entry = c.entry(hostName: "开发机")
        XCTAssertEqual(entry.target, target, "a failed reply is kept for the same run")
        XCTAssertEqual(entry.question.kind, AgentContinueNotice.kind)
        let decoded = try JSONDecoder().decode(AgentContinueNotice.self, from: JSONEncoder().encode(c))
        XCTAssertEqual(decoded, c, "the payload survives the notification's userInfo")
    }

    func testContinueGoesThroughTheAgentQueueWithEnter() throws {
        let client = AttentionClient(port: 4242, token: "tok")
        defer { client.close() }
        let r = try client.continueRequest("run/1", text: "继续")
        XCTAssertEqual(r.httpMethod, "POST")
        XCTAssertEqual(r.url?.absoluteString, "http://127.0.0.1:4242/api/agents/run%2F1/queue")
        let body = try XCTUnwrap(JSONSerialization.jsonObject(with: r.httpBody ?? Data()) as? [String: Any])
        XCTAssertEqual(body["text"] as? String, "继续")
        XCTAssertEqual(body["submit"] as? Bool, true, "a follow-up instruction is submitted")
        XCTAssertEqual(body["when"] as? String, "auto", "argo decides: paste when idle, queue while working")
        XCTAssertEqual(body["source"] as? String, "notification")
        XCTAssertEqual(r.value(forHTTPHeaderField: "Authorization"), "Bearer tok")
    }

    func testContinueReplyIsWired() throws {
        let notifier = try LoomSource.read("Notifier.swift")
        XCTAssertTrue(notifier.contains("continueNotice: AgentContinueNotice(notice),"))
        XCTAssertTrue(notifier.contains("if let continueNotice { NotifyReply.prepare(content, continuing: continueNotice) }"))
        let reply = try LoomSource.read("NotifyReply.swift")
        let prepare = try LoomSource.slice(reply, from: "private static let continueCategory", to: "/// true means")
        XCTAssertTrue(prepare.contains("UNTextInputNotificationAction("))
        XCTAssertTrue(prepare.contains("identifier: AgentContinueNotice.action, title: \"继续…\""))
        XCTAssertTrue(prepare.contains("UNUserNotificationCenter.current().setNotificationCategories(registered())"))
        XCTAssertTrue(prepare.contains("content.categoryIdentifier = continueCategory.identifier"))
        XCTAssertFalse(reply.contains("continueRegistered"), "continueCategory must be fixed in registered() rather than lazily registered")
        let registered = try LoomSource.slice(reply, from: "static func registered()", to: "}")
        XCTAssertTrue(registered.contains("continueCategory"), "other notifications after relaunch must not unregister the continue action")
        let handle = try LoomSource.slice(reply, from: "static func handle(_ response: UNNotificationResponse)", to: "guard let payload = response.notification.request.content.userInfo[payloadKey]")
        XCTAssertTrue(handle.contains("AttentionCenter.shared.reply(notice.entry(hostName: name), text: text)"))
        XCTAssertTrue(handle.contains("AttentionCenter.shared.showPanel()"), "a failed reply opens the panel with the text kept")
        let center = try LoomSource.read("AttentionCenter.swift")
        let send = try LoomSource.slice(center, from: "@discardableResult func reply(", to: "} catch {")
        XCTAssertTrue(send.contains("if entry.question.kind == AgentContinueNotice.kind {"))
        XCTAssertTrue(send.contains("host.client.continueRun(entry.question.run, text: text)"))
    }

    // MARK: MAC-09 placement and full screen

    func testAWindowOffEveryScreenComesBackCentredOnTheMainScreen() throws {
        let laptop = CGRect(x: 0, y: 0, width: 1512, height: 944)
        // Saved on an external display to the right that is gone.
        let gone = CGRect(x: 1800, y: 100, width: 1440, height: 900)
        let fixed = try XCTUnwrap(WindowPlacement.rescue(frame: gone, screens: [laptop], main: laptop))
        XCTAssertEqual(fixed, CGRect(x: 36, y: 22, width: 1440, height: 900))
        // Bigger than the screen: clamped.
        let huge = try XCTUnwrap(WindowPlacement.rescue(frame: CGRect(x: -4000, y: 0, width: 2560, height: 1400), screens: [laptop]))
        XCTAssertEqual(huge.size, laptop.size)
        // On screen, or with enough of the title bar to grab: untouched.
        XCTAssertNil(WindowPlacement.rescue(frame: CGRect(x: 100, y: 0, width: 1200, height: 800), screens: [laptop]))
        XCTAssertNil(WindowPlacement.rescue(frame: CGRect(x: 1400, y: 0, width: 1200, height: 800), screens: [laptop]), "112 px of title bar is reachable")
        // Title bar above the top of the screen: the window cannot be dragged.
        XCTAssertNotNil(WindowPlacement.rescue(frame: CGRect(x: 100, y: 960, width: 1200, height: 800), screens: [laptop]))
        XCTAssertNotNil(WindowPlacement.rescue(frame: CGRect(x: 100, y: 500, width: 1200, height: 800), screens: [laptop]),
                        "the lower half is on screen but the title bar is above it: still unreachable")
        // A second screen still there keeps the window where it is.
        let external = CGRect(x: 1512, y: 0, width: 2560, height: 1415)
        XCTAssertNil(WindowPlacement.rescue(frame: gone, screens: [laptop, external], main: laptop))
        XCTAssertEqual(WindowPlacement.fullScreenKey(host: host), "loom.window.\(host.uuidString).fullscreen")
    }

    func testPlacementAndFullScreenAreWired() throws {
        let window = try LoomSource.read("LoomWindow.swift")
        let initBody = try LoomSource.slice(window, from: "windowFrameAutosaveName = frameName", to: "bind(session)")
        XCTAssertTrue(initBody.contains("rescueFrame()"))
        XCTAssertTrue(initBody.contains("NSApplication.didChangeScreenParametersNotification"))
        let enter = try LoomSource.slice(window, from: "func windowDidEnterFullScreen(", to: "func windowDidExitFullScreen(")
        XCTAssertTrue(enter.contains("set(true, forKey: WindowPlacement.fullScreenKey(host: hostID))"))
        let exit = try LoomSource.slice(window, from: "func windowDidExitFullScreen(", to: "/// Visible again after")
        XCTAssertTrue(exit.contains("set(false, forKey: WindowPlacement.fullScreenKey(host: hostID))"))
        let app = try LoomSource.read("AppDelegate.swift")
        let open = try LoomSource.slice(app, from: "func openMain()", to: "func focusHost(")
        XCTAssertTrue(open.contains("controller.restoreFullScreen()"), "only a newly created window restores full screen")
        XCTAssertLessThan(try XCTUnwrap(open.range(of: "return main")).lowerBound,
                          try XCTUnwrap(open.range(of: "controller.restoreFullScreen()")).lowerBound)
    }

    // MARK: MAC-10 hide instead of close

    func testCloseHidesALoadedWindowUnlessSomethingSaysOtherwise() {
        XCTAssertEqual(WindowRetention.onClose(forced: false, fullScreen: false, pageLoaded: true, memoryPressure: .normal), .hide)
        XCTAssertEqual(WindowRetention.onClose(forced: false, fullScreen: false, pageLoaded: true, memoryPressure: .warning), .hide,
                       "transient warning pressure must not destroy the hidden main window")
        XCTAssertEqual(WindowRetention.onClose(forced: true, fullScreen: false, pageLoaded: true, memoryPressure: .normal), .close)
        XCTAssertEqual(WindowRetention.onClose(forced: false, fullScreen: true, pageLoaded: true, memoryPressure: .normal), .close)
        XCTAssertEqual(WindowRetention.onClose(forced: false, fullScreen: false, pageLoaded: false, memoryPressure: .normal), .close)
        XCTAssertEqual(WindowRetention.onClose(forced: false, fullScreen: false, pageLoaded: true, memoryPressure: .critical), .close)
        XCTAssertEqual(WindowRetention.keep, 24 * 60 * 60)
    }

    func testHiddenWindowsAreWired() throws {
        let window = try LoomSource.read("LoomWindow.swift")
        let shouldClose = try LoomSource.slice(window, from: "func windowShouldClose(_ sender: NSWindow) -> Bool {", to: "func windowWillClose(")
        XCTAssertTrue(shouldClose.contains("if allowClose || closed { return true }"), "Quit, removal and 重新载入 still close")
        XCTAssertTrue(shouldClose.contains("WindowRetention.onClose("))
        XCTAssertTrue(shouldClose.contains("memoryPressure: MemoryPressureCenter.shared.level"))
        XCTAssertFalse(shouldClose.contains("MemoryPressureCenter.shared.level != .normal"), "warning pressure must not force-close")
        XCTAssertTrue(shouldClose.contains("if action == .hide { self.hideForReuse(); return }"))
        let hide = try LoomSource.slice(window, from: "private func hideForReuse() {", to: "/// Opened again")
        for part in ["window.orderOut(nil)", "clearVisibleAgents()", "WindowRetention.keep(for: PerformanceModeCenter.shared.mode)", "Timer(timeInterval: keep", "isExcludedFromWindowsMenu = true", "stopWatchdog()"] {
            XCTAssertTrue(hide.contains(part), part)
        }
        let clear = try LoomSource.slice(window, from: "private func clearVisibleAgents()", to: "func unbind(")
        XCTAssertTrue(clear.contains("for id in bound.keys { AttentionCenter.shared.clearVisible(host: id, window: ObjectIdentifier(self)) }"), "hiding the shared window releases every host's visible set")
        let visible = try LoomSource.slice(window, from: "case \"visibleAgents\":", to: "case \"notifySettings\":")
        XCTAssertTrue(visible.contains("if retainedHidden {"), "a hidden window's page cannot suppress notifications")
        let key = try LoomSource.slice(window, from: "func windowDidBecomeKey(", to: "func windowDidResignKey(")
        XCTAssertTrue(key.contains("revealIfHidden()"))
        let app = try LoomSource.read("AppDelegate.swift")
        XCTAssertTrue(app.contains("UserDefaults.standard.removeObject(forKey: \"loom.openHosts\")"), "the obsolete per-host window list is retired")
        let open = try LoomSource.slice(app, from: "func openMain()", to: "let session =")
        XCTAssertTrue(open.contains("main.revealIfHidden()"))
        XCTAssertTrue(open.contains("return main"), "reopening reuses the shared window")
    }

    // MARK: MAC-11 memory pressure

    func testPressureReliefsAreReservedForCritical() {
        XCTAssertEqual(MemoryPressurePlan.reliefs(.normal), [.notifyPage], "normal only restores the page budget")
        XCTAssertEqual(MemoryPressurePlan.reliefs(.warning), [], "transient warning must not trigger destructive evictions")
        XCTAssertEqual(MemoryPressurePlan.reliefs(.critical),
                       [.sleepIdleBrowserTabs(idle: BrowserSleep.idleLimit), .notifyPage, .releaseHiddenWindows])
        XCTAssertFalse(MemoryPressurePlan.clearsOcclusionSnapshot(.normal))
        XCTAssertFalse(MemoryPressurePlan.clearsOcclusionSnapshot(.warning))
        XCTAssertTrue(MemoryPressurePlan.clearsOcclusionSnapshot(.critical))
        XCTAssertEqual(MemoryPressurePlan.pageMessage(.critical), ["type": "memoryPressure", "level": "critical"])
    }

    func testMemoryPressureGateRequiresSustainedCritical() {
        var gate = MemoryPressureGate()
        XCTAssertEqual(gate.effectiveLevel, .normal)

        // Transient warning spikes never emit or alter effective level.
        XCTAssertEqual(gate.receive(.warning), .none)
        XCTAssertEqual(gate.effectiveLevel, .normal)
        XCTAssertEqual(gate.receive(.normal), .none)
        XCTAssertEqual(gate.effectiveLevel, .normal)

        // Brief critical spikes arm the sustain timer, then cancel if pressure drops before delay.
        guard case .armCriticalTimer(let delay, let firstToken) = gate.receive(.critical) else {
            return XCTFail("entering critical should arm the sustain timer")
        }
        XCTAssertEqual(delay, MemoryPressureGate.criticalSustainDelay)
        XCTAssertEqual(gate.effectiveLevel, .normal, "not effective until sustained")
        XCTAssertEqual(gate.receive(.critical), .none, "duplicate critical event must not restart timer")
        XCTAssertEqual(gate.receive(.warning), .cancelCriticalTimer)
        XCTAssertEqual(gate.confirmCritical(token: firstToken), .none, "stale timer token must be ignored")
        XCTAssertEqual(gate.effectiveLevel, .normal)

        // Sustained critical emits once after the sustain timer fires, then recovers to normal on drop.
        guard case .armCriticalTimer(_, let secondToken) = gate.receive(.critical) else {
            return XCTFail("re-entering critical should arm a new timer")
        }
        XCTAssertEqual(gate.confirmCritical(token: secondToken), .emit(.critical))
        XCTAssertEqual(gate.effectiveLevel, .critical)
        XCTAssertEqual(gate.confirmCritical(token: secondToken), .none, "already critical")
        XCTAssertEqual(gate.receive(.warning), .emit(.normal), "leaving critical restores normal budget")
        XCTAssertEqual(gate.effectiveLevel, .normal)
        XCTAssertEqual(gate.receive(.normal), .none, "already restored to normal")

        // Reset clears pending timer and restores normal.
        guard case .armCriticalTimer(_, let resetToken) = gate.receive(.critical) else {
            return XCTFail("expected armCriticalTimer")
        }
        gate.reset()
        XCTAssertEqual(gate.effectiveLevel, .normal)
        XCTAssertEqual(gate.confirmCritical(token: resetToken), .none)
    }

    func testMemoryPressureCoalescedEventsAndLiveRecheckPreventStickyCritical() {
        // Sysctl decoding covers XNU values 1/2/4 and ignores unknown values.
        XCTAssertEqual(MemoryPressureDecoding.fromSysctl(1), .normal)
        XCTAssertEqual(MemoryPressureDecoding.fromSysctl(2), .warning)
        XCTAssertEqual(MemoryPressureDecoding.fromSysctl(4), .critical)
        XCTAssertNil(MemoryPressureDecoding.fromSysctl(0))
        XCTAssertNil(MemoryPressureDecoding.fromSysctl(99))

        // Single-bit events do not even need to consult liveLevel.
        var queried = false
        XCTAssertEqual(
            MemoryPressureDecoding.resolve(hasNormal: false, hasWarning: false, hasCritical: true) {
                queried = true
                return .normal
            },
            .critical
        )
        XCTAssertFalse(queried)

        // Coalesced [.critical, .normal] consults liveLevel so a brief spike that already
        // recovered resolves to .normal instead of arming a sticky .critical timer.
        XCTAssertEqual(
            MemoryPressureDecoding.resolve(hasNormal: true, hasWarning: false, hasCritical: true) { .normal },
            .normal
        )
        XCTAssertEqual(
            MemoryPressureDecoding.resolve(hasNormal: false, hasWarning: true, hasCritical: true) { .warning },
            .warning
        )
        XCTAssertEqual(
            MemoryPressureDecoding.resolve(hasNormal: true, hasWarning: false, hasCritical: true) { nil },
            .critical,
            "falls back to highest bit when sysctl is unavailable"
        )

        // If the system already recovered before the 20 s timer fires (e.g. missed/coalesced
        // recovery event), confirmCritical must not emit .critical and must reset rawLevel
        // so a future real .critical transition still arms a new timer.
        var gate = MemoryPressureGate()
        guard case .armCriticalTimer(_, let token) = gate.receive(.critical) else {
            return XCTFail("expected armCriticalTimer")
        }
        XCTAssertEqual(gate.confirmCritical(token: token, liveLevel: { .normal }), .none)
        XCTAssertEqual(gate.effectiveLevel, .normal)
        XCTAssertEqual(gate.rawLevel, .normal)

        guard case .armCriticalTimer(_, let nextToken) = gate.receive(.critical) else {
            return XCTFail("subsequent critical must arm cleanly after live recheck aborted")
        }
        XCTAssertEqual(gate.confirmCritical(token: nextToken, liveLevel: { .critical }), .emit(.critical))
        XCTAssertEqual(gate.effectiveLevel, .critical)
    }

    /// Critical memory pressure never shortens browser sleep to a 10-minute
    /// override; it uses BrowserSleep.idleLimit (3 hours) through the same holds.
    func testPressureUsesDefaultBrowserSleepLimitWithoutTenMinuteOverride() throws {
        var book = BrowserSleepBook()
        book.hidden("old", now: 0)
        book.hidden("recent", now: BrowserSleep.idleLimit - 100)
        book.hidden("shown", now: 0)
        book.shown("shown")
        XCTAssertEqual(book.due(now: 10 * 60), [], "10 minutes hidden is not slept under pressure")
        XCTAssertEqual(book.due(now: 30 * 60), [], "30 minutes hidden is not slept under pressure")
        XCTAssertEqual(book.due(now: BrowserSleep.idleLimit), ["old"])
        let ticket = try XCTUnwrap(book.begin("old", now: BrowserSleep.idleLimit))
        XCTAssertNil(book.begin("recent", now: BrowserSleep.idleLimit))
        XCTAssertEqual(book.commit(ticket, hold: .unsaved, record: .init(url: "u", title: "t"), now: BrowserSleep.idleLimit), .held(.unsaved),
                       "an edited page is kept under pressure too")
    }

    func testPressureIsWired() throws {
        let center = try LoomSource.read("MemoryPressureCenter.swift")
        XCTAssertTrue(center.contains("DispatchSource.makeMemoryPressureSource(eventMask: [.normal, .warning, .critical]"))
        XCTAssertTrue(center.contains("MemoryPressureGate(mode: PerformanceModeCenter.shared.mode)"))
        XCTAssertTrue(center.contains("MemoryPressureDecoding.resolve("))
        XCTAssertTrue(center.contains("kern.memorystatus_vm_pressure_level"))
        XCTAssertTrue(center.contains("gate.confirmCritical(token: token, liveLevel: Self.currentSystemLevel)"))
        XCTAssertTrue(center.contains("gate.setMode(mode, liveLevel: Self.currentSystemLevel)"))
        XCTAssertTrue(center.contains("case .emitAndArmCriticalTimer(let effective, let delay, let token):"))
        XCTAssertTrue(center.contains("RunLoop.main.add(timer, forMode: .common)"))
        XCTAssertTrue(center.contains("timer.tolerance = 1"))
        XCTAssertTrue(center.contains("ShellDiagnostics.shared.note(text)"), "every relief shows up in 性能诊断")
        let app = try LoomSource.read("AppDelegate.swift")
        let relieve = try LoomSource.slice(app, from: "private func relieveMemory(", to: "func openMain()")
        XCTAssertTrue(relieve.contains("let reliefs = MemoryPressurePlan.reliefs(level, mode: mode)"))
        XCTAssertTrue(relieve.contains("guard !reliefs.isEmpty else { return }"))
        XCTAssertTrue(relieve.contains("main?.relieveMemory(level, mode: mode)"))
        XCTAssertTrue(relieve.contains("reliefs.contains(.releaseHiddenWindows)"))
        XCTAssertTrue(relieve.contains("filter(\\.retainedHidden)"))
        XCTAssertTrue(relieve.contains("hidden.forEach { $0.endRetention() }"))
        XCTAssertTrue(relieve.contains("if level != .normal { MemoryPressureCenter.record("))
        let window = try LoomSource.read("LoomWindow.swift")
        let w = try LoomSource.slice(window, from: "func relieveMemory(_ level: MemoryPressureLevel,", to: "func windowDidBecomeKey(")
        XCTAssertTrue(w.contains("MemoryPressurePlan.clearsOcclusionSnapshot(level, mode: mode)"))
        XCTAssertTrue(w.contains("MemoryPressurePlan.pageMessage(level)"))
        XCTAssertTrue(w.contains("browsers.values.reduce(0) { $0 + $1.sleepTabs(hiddenFor: idle) }"), "all hosts use the same sleep path")
        let tabs = try LoomSource.read("BrowserTabs.swift")
        XCTAssertTrue(tabs.contains("sleepTabs(hiddenFor: BrowserSleep.idleLimit(for: PerformanceModeCenter.shared.mode))"))
        let check = try LoomSource.slice(tabs, from: "func sleepTabs(hiddenFor limit: Double) -> Int {", to: "private func putToSleep(")
        XCTAssertTrue(check.contains("BrowserSleep.hold(sleepFacts(id, view: view)) == nil"))
        XCTAssertTrue(check.contains("sleepBook.begin(id, now: now, limit: limit)"))
    }

    // MARK: MAC-12 timers

    func testShellTimersAllowCoalescing() throws {
        for (file, line) in [
            ("AppUpdateCenter.swift", "timer.tolerance = 3"),
            ("AttentionHost.swift", "ping?.tolerance = 1.5"),
            ("BrowserHost.swift", "heartbeatTimer?.tolerance = 0.5"),
            ("MacCap/MacCapHostBridge.swift", "pingTimer?.tolerance = 3"),
            ("BrowserDownloads.swift", "timer?.tolerance = 0.05"),
            ("LoomWindow.swift", "timer.tolerance = PageWatchdog.interval * 0.1"),
        ] {
            XCTAssertTrue(try LoomSource.read(file).contains(line), "\(file): \(line)")
        }
        let window = try LoomSource.read("LoomWindow.swift")
        let occlusion = try LoomSource.slice(window, from: "func windowDidChangeOcclusionState(", to: "/// Restored from the Dock.")
        XCTAssertTrue(occlusion.contains("stopWatchdog()"), "an invisible window does not wake every second")
        XCTAssertTrue(occlusion.contains("startWatchdog()"))
    }

    func testHeartbeatAndPollTimersRunInCommonRunLoopMode() throws {
        for (file, start, end, register) in [
            ("BrowserHost.swift", "private func startHeartbeat()", "    // MARK: Commands", "RunLoop.main.add(timer, forMode: .common)"),
            ("AttentionHost.swift", "private func listen(_ gen: Int)", "        do {", "RunLoop.main.add(timer, forMode: .common)"),
            ("BrowserDownloads.swift", "private func startTimer()", "private func stopTimerIfIdle()", "RunLoop.main.add(pollTimer, forMode: .common)"),
            ("MacCap/MacCapHostBridge.swift", "private func connect()", "private func ping(_ gen: Int)", "RunLoop.main.add(timer, forMode: .common)"),
        ] {
            let body = try LoomSource.slice(try LoomSource.read(file), from: start, to: end)
            XCTAssertTrue(body.contains(register), "\(file) must add timer to RunLoop.main in .common mode")
            XCTAssertFalse(body.contains("Timer.scheduledTimer"), "\(file) must not schedule only in .default mode")
        }
    }

    // MARK: MAC-14 Services

    func testServiceTextIsTrimmedAndBounded() {
        XCTAssertNil(ServiceText.clean(nil))
        XCTAssertNil(ServiceText.clean(" \n\t"))
        XCTAssertEqual(ServiceText.clean("  报错：a\u{0}b \n"), "报错：ab")
        XCTAssertEqual(ServiceText.clean(String(repeating: "字", count: ServiceText.limit + 10))?.count, ServiceText.limit)
    }

    func testServiceIsDeclaredAndOnlyDrafts() throws {
        let mac = URL(fileURLWithPath: #filePath).deletingLastPathComponent().deletingLastPathComponent().deletingLastPathComponent()
        let data = try Data(contentsOf: mac.appendingPathComponent("Resources/Info.plist"))
        let plist = try XCTUnwrap(PropertyListSerialization.propertyList(from: data, format: nil) as? [String: Any])
        let service = try XCTUnwrap((plist["NSServices"] as? [[String: Any]])?.first)
        XCTAssertEqual(service["NSMessage"] as? String, ServiceText.message)
        XCTAssertEqual((service["NSMenuItem"] as? [String: String])?["default"], "发给 Argo Agent")
        XCTAssertTrue((service["NSSendTypes"] as? [String])?.contains("public.utf8-plain-text") == true)
        XCTAssertNil(service["NSReturnTypes"], "the service never writes back into the other app")
        let app = try LoomSource.read("AppDelegate.swift")
        XCTAssertTrue(app.contains("NSApp.servicesProvider = self"))
        let provider = try LoomSource.slice(app, from: "@objc func \(ServiceText.message)(_ pboard: NSPasteboard", to: "\n    }\n")
        XCTAssertTrue(provider.contains("ServiceText.clean(pboard.string(forType: .string))"))
        XCTAssertTrue(provider.contains("requestInFrontWindow(.draft(text))"), "a draft, never a send")
        let window = try LoomSource.read("LoomWindow.swift")
        let perform = try LoomSource.slice(window, from: "private func perform(_ call: PageCall) {", to: "private func showPageCallError(")
        XCTAssertTrue(perform.contains("window.loom.draft(text)"))
        XCTAssertFalse(perform.contains("queue"), "nothing is sent to an Agent from here")
        // The page side: main.js's installKeys entry the shell calls (a merge
        // of window.loom entries once nearly dropped it unnoticed).
        let page = try String(contentsOf: mac.deletingLastPathComponent().appendingPathComponent("web/js/main.js"), encoding: .utf8)
        let keys = try LoomSource.slice(page, from: "installKeys({", to: "\n});")
        XCTAssertTrue(keys.contains("  draft: (text) => ready.then(() => {"))
        XCTAssertTrue(keys.contains("draftInsert(target.id, text.slice(0, 64 * 1024))"), "a draft, never a send")
    }
}
