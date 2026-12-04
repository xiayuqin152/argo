import Foundation
import XCTest
@testable import LoomKit

/// D81: ⌃⌘J (the page), ⌃⌥Space, the panel's 「下一个」 and the status menu row
/// all step the shell's one cross-host queue; the only difference is that the
/// page's request does not bring Argo forward. The AppKit call sites cannot run
/// on Linux, so they are pinned by reading the source.
final class NextAttentionWiringTests: XCTestCase {
    func testEveryEntryStepsTheOneQueueAndOnlyThePageSkipsActivation() throws {
        let center = try LoomSource.read("AttentionCenter.swift")
        XCTAssertTrue(center.contains("AttentionHotKey.register { [weak self] in self?.focusNext() }"))
        let step = try LoomSource.slice(center, from: "func focusNext(", to: "func focus(_ target")
        XCTAssertTrue(step.contains("cursor.next(queue, current: current)"))
        XCTAssertTrue(step.contains("onJump?(next, host, activate)"))
        XCTAssertTrue(try LoomSource.read("MenuBarCenter.swift").contains("case .nextAttention: AttentionCenter.shared.focusNext()"))
        let window = try LoomSource.slice(LoomSource.read("LoomWindow.swift"), from: "case \"nextAttention\":", to: "case \"agentNotice\":")
        XCTAssertTrue(window.contains("guard let target else { return }"))
        XCTAssertTrue(window.contains("\"\\(target.uuidString)/\\($0)\""), "the cursor is scoped to the requesting host")
        XCTAssertTrue(window.contains("focusNext(current: current, from: target, activate: false)"))
        XCTAssertTrue(ShellCapability.all.contains(ShellCapability.attentionNext), "a page asks this shell, not an old one")
    }

    func testTheTargetHostsWindowTakesTheJumpAndAnEmptyQueueIsSaidWhereAsked() throws {
        let app = try LoomSource.slice(LoomSource.read("AppDelegate.swift"), from: "private func jumpAttention(", to: "func openArgo()")
        XCTAssertTrue(app.contains("guard let window = activate ? openMain() : main else { return }"), "a page request keeps the existing window without bringing it forward")
        XCTAssertTrue(app.contains("let id = target?.host ?? from"), "BG211-01: the target wins; an empty queue keeps the requesting host")
        XCTAssertTrue(app.contains("guard HostStore.shared.host(id) != nil"), "a removed host is refused")
        XCTAssertTrue(app.contains("if target == nil { window.focusHost(id) }"), "only empty queue focuses host separately; non-nil targets switch host inside window.loom.jump")
        XCTAssertTrue(app.contains("window.attention.jump(target)"))
        XCTAssertFalse(app.contains("\n            focusHost(id)"), "the AppDelegate shortcut activates unconditionally; use the shared window's route")
        XCTAssertTrue(app.contains("if activate { NSApp.activate(ignoringOtherApps: true) }"))

        let open = try LoomSource.slice(LoomSource.read("AppDelegate.swift"), from: "private func openAttention(", to: "func leaveNow()")
        XCTAssertFalse(open.contains("focusHost("), "openAttention must not issue a separate focusHost that cancels window.loom.attention")
        XCTAssertTrue(open.contains("_ = openMain()"))
        XCTAssertTrue(open.contains("main?.attention.focus(target)"))
        XCTAssertTrue(open.contains("NSApp.activate(ignoringOtherApps: true)"))
    }

    func testAJumpMadeWhileThePageLoadsRunsOnceWhenItIsReady() throws {
        let text = try LoomSource.read("AttentionNavigation.swift")
        let jump = try LoomSource.slice(text, from: "func jump(", to: "private func runJump(")
        XCTAssertTrue(jump.contains("guard page != nil else { heldJump = .some(target); return }"))
        let ready = try LoomSource.slice(text, from: "func ready(_ page: WKWebView)", to: "func focus(")
        XCTAssertTrue(ready.contains("else if let jump = heldJump { heldJump = nil; runJump(jump) }"))
        XCTAssertTrue(ready.contains("if let target = delivery.ready() { heldJump = nil; deliver(target) }"), "a held notification target wins")
        let run = try LoomSource.slice(text, from: "private func runJump(", to: "private func deliver(")
        XCTAssertTrue(run.contains("\"hostID\": $0.host.uuidString.lowercased()"), "cross-host jump carries hostID for atomic host switching")
        XCTAssertTrue(run.contains("if let tab = $0.tab { fields[\"tab\"] = tab }"), "browser ask-user jump preserves tab")
        XCTAssertTrue(run.contains("return await window.loom.jump(target);"))
        XCTAssertTrue(run.contains("AttentionCenter.shared.focusFailed("), "a page without the entry reports instead of doing nothing")
    }

    func testAttentionQueuePreservesBrowserAskUserTab() throws {
        let host = UUID(uuidString: "11111111-1111-1111-1111-111111111111")!
        let now = ISO8601DateFormatter().date(from: "2026-11-06T10:00:00Z")!
        let browserAgent = AttentionAgent(run: "run-browser", terminal: "term-1", ws: "ws-1", workspace: "支付", title: "登录",
                                          state: "waiting", stateStartedAt: "2026-11-06T09:50:00Z", unread: true)
        let normalAgent = AttentionAgent(run: "run-normal", terminal: "term-2", ws: "ws-1", workspace: "支付", title: "问答",
                                         state: "waiting", stateStartedAt: "2026-11-06T09:55:00Z", unread: true)
        let errorAgent = AttentionAgent(run: "run-err", terminal: "term-3", ws: "ws-1", workspace: "支付", title: "报错",
                                        state: "error", stateStartedAt: "2026-11-06T09:56:00Z", unread: true)
        let waiting: [AttentionQuestion] = [
            AttentionQuestion(run: "run-browser", terminal: "term-1", ws: "ws-1", workspace: "支付", title: "登录",
                              kind: "browser", question: "请登录", tab: "tab-42"),
            AttentionQuestion(run: "run-normal", terminal: "term-2", ws: "ws-1", workspace: "支付", title: "问答",
                              kind: "question", question: "继续吗？", tab: "ignored-non-browser"),
            AttentionQuestion(run: "run-err", terminal: "term-3", ws: "ws-1", workspace: "支付", title: "报错",
                              kind: "browser", question: "旧弹窗", tab: "ignored-non-waiting"),
        ]
        let queue = AttentionQueue.order([(host, true, [browserAgent, normalAgent, errorAgent], waiting)], now: now)
        XCTAssertEqual(queue.map(\.run), ["run-browser", "run-normal", "run-err"])
        XCTAssertEqual(queue[0].tab, "tab-42")
        XCTAssertNil(queue[1].tab)
        XCTAssertNil(queue[2].tab)

        // Read browser question does not attach a stale tab.
        let readWaiting = [
            AttentionQuestion(run: "run-browser", terminal: "term-1", ws: "ws-1", workspace: "支付", title: "登录",
                              kind: "browser", question: "请登录", tab: "tab-42", unread: false),
        ]
        let afterRead = AttentionQueue.order([(host, true, [browserAgent], readWaiting)], now: now)
        XCTAssertNil(afterRead.first?.tab)

        let center = try LoomSource.read("AttentionCenter.swift")
        XCTAssertTrue(center.contains("$0.snapshot?.waiting ?? []"))
        XCTAssertTrue(center.contains("host.snapshot?.waiting ?? []"))
    }

    // FT62-04: the answered question is reported to its host's page, which may
    // decline; an empty queue after a walk sends ⌃⌥Space back to the App.
    func testAnsweredQuestionIsToldToItsPageAndTheEmptyQueueReturnsToTheApp() throws {
        let center = try LoomSource.read("AttentionCenter.swift")
        let step = try LoomSource.slice(center, from: "func focusNext(", to: "private func isWaiting(")
        XCTAssertTrue(step.contains("if activate, let app = back.takeApp(queue)"))
        XCTAssertTrue(step.contains("running.activate()"))
        XCTAssertTrue(step.contains("back.jumped(to: next, waiting: isWaiting(next), from: activate ? frontApp() : nil)"))
        XCTAssertTrue(try LoomSource.slice(center, from: "func focus(_ target", to: "func focusFailed(").contains("back.jumped(to: target"))
        XCTAssertTrue(try LoomSource.slice(center, from: "func update()", to: "func closePanel()").contains("back.handled(queue, live:"))
        let app = try LoomSource.read("AppDelegate.swift")
        XCTAssertTrue(app.contains("window.attention.handled(target, remaining: left, app: app)"))
        let nav = try LoomSource.slice(LoomSource.read("AttentionNavigation.swift"), from: "func handled(", to: "private func runJump(")
        XCTAssertTrue(nav.contains("window.loom?.attentionHandled?.(info) === true"))
        XCTAssertTrue(nav.contains("AttentionCenter.shared.handledDeclined()"), "a page that did not tell the user forgets the way back")
    }
}
