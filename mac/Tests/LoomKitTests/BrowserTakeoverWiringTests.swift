import Foundation
import XCTest

/// UD-04 call sites in the AppKit target, which Linux `swift test` cannot
/// build: what counts as use, what may never be handed back, and when the
/// server hears that a tab is idle.
final class BrowserTakeoverWiringTests: XCTestCase {
    func testEveryPageInputIsRecordedBeforeTheTakeoverDecision() throws {
        let text = try LoomSource.read("BrowserTabs.swift")
        XCTAssertTrue(text.contains("matching: [.leftMouseDown, .rightMouseDown, .otherMouseDown, .keyDown]"), "discrete input monitor watches clicks and keys")
        XCTAssertTrue(text.contains("matching: [.scrollWheel, .mouseMoved, .leftMouseDragged, .magnify]"), "pointer monitor watches scrolling, moves, drags, and pinches during takeover")
        let notice = try LoomSource.slice(text, from: "private func noticeUserInput(", to: "// MARK: WKNavigationDelegate")
        let use = try XCTUnwrap(notice.range(of: "noticeTakeoverUse(event, in: window)"))
        let d51 = try XCTUnwrap(notice.range(of: "BrowserTakeover.keyDownTakesOver("))
        XCTAssertTrue(use.lowerBound < d51.lowerBound, "look-only keys count as use too")
        let scroll = try XCTUnwrap(notice.range(of: "case .scrollWheel, .mouseMoved, .leftMouseDragged, .magnify:"))
        XCTAssertTrue(use.lowerBound < scroll.lowerBound && scroll.lowerBound < d51.lowerBound,
                      "scrolling is use but never takes a page over")
        let take = try LoomSource.slice(text, from: "private func setTakeover(", to: "private func releaseTakeover(")
        XCTAssertTrue(take.contains("takeoverIdle.input(id, now: Self.uptimeSeconds())"), "taking over is use")
    }

    func testHelpRequestsDemosAndPendingReleasesAreNeverHandedBack() throws {
        let text = try LoomSource.read("BrowserTabs.swift")
        let may = try LoomSource.slice(text, from: "private func mayReleaseOnItsOwn(", to: "private func armTakeoverTimer(")
        for guardText in ["hostReady", "catalog.tab(id)?.takeover == true", "assistance.request(id) == nil", "demo?.tab != id",
                          "!takeoverReleases.pending(id)"] {
            XCTAssertTrue(may.contains(guardText), guardText)
        }
        let tick = try LoomSource.slice(text, from: "private func releaseIdleTakeovers(", to: "/// A short ring where the Agent")
        XCTAssertTrue(tick.contains("takeoverIdle.focus(focusedTab(), now: now)"))
        XCTAssertTrue(tick.contains("takeoverIdle.observe(tab.id, now: now)"))
        XCTAssertTrue(tick.contains("let may = mayReleaseOnItsOwn(tab.id)"))
        XCTAssertTrue(tick.contains("if may, takeoverIdle.shouldRelease(tab.id, now: now, agentWaiting: tab.agentWaiting == true) {\n                releaseTakeover(tab.id, automatic: true)"),
                      "the explicit hand-back path, not a local flag flip")
        XCTAssertTrue(tick.contains("let idle = may && takeoverIdle.shouldRelease(tab.id, now: now, agentWaiting: true)"),
                      "a help request or demo is never reported idle")
        XCTAssertTrue(tick.contains("onTakeoverIdle?(tab.id, idle)"))
    }

    func testIdleReportsFollowUseAndTheConnection() throws {
        let text = try LoomSource.read("BrowserTabs.swift")
        let use = try LoomSource.slice(text, from: "private func noteTabUse(", to: "private func focusedTab(")
        XCTAssertTrue(use.contains("if idleReported.remove(tab) != nil { onTakeoverIdle?(tab, false) }"),
                      "input withdraws the report at once")
        let apply = try LoomSource.slice(text, from: "func applyCatalog(_ next: BrowserCatalog", to: "for source in next.tabs where oldWSByID[source.id]")
        XCTAssertTrue(apply.contains("if epochChanged { idleReported.removeAll() }"), "a new connection gets the reports again")
        XCTAssertTrue(apply.contains("for source in next.tabs where !source.takeover {\n            takeoverIdle.forget(source.id)\n            idleReported.remove(source.id)"),
                      "a server-side release ends the record")
        let host = try LoomSource.read("BrowserHost.swift")
        let send = try LoomSource.slice(host, from: "tabs.onTakeoverIdle = {", to: "\n        }")
        XCTAssertTrue(send.contains("self.ready, !self.epoch.isEmpty"))
        XCTAssertTrue(send.contains("[\"type\": \"takeoverIdle\", \"epoch\": self.epoch, \"tab\": tab, \"idle\": idle]"))
        XCTAssertTrue(text.contains("        onTakeoverIdle = nil\n"), "detached with the host")
    }

    func testTheCheckRunsOnlyWhileATabIsTakenAndStopsWithTheWindow() throws {
        let text = try LoomSource.read("BrowserTabs.swift")
        let push = try LoomSource.slice(text, from: "private func pushTabs() {", to: "private func pushEvent(")
        let arming = try XCTUnwrap(push.range(of: "        armTakeoverTimer()\n"))
        let guardWS = try XCTUnwrap(push.range(of: "guard !ws.isEmpty else { return }"))
        XCTAssertTrue(arming.lowerBound < guardWS.lowerBound, "before the workspace guard")
        let arm = try LoomSource.slice(text, from: "private func armTakeoverTimer(", to: "private func releaseIdleTakeovers(")
        XCTAssertTrue(arm.contains("catalog.tabs.contains { $0.takeover }"))
        XCTAssertTrue(arm.contains("takeoverTimer?.invalidate(); takeoverTimer = nil"))
        let shutdown = try LoomSource.slice(text, from: "func shutdown() {", to: "// No `closed` frame here")
        XCTAssertTrue(shutdown.contains("takeoverTimer?.invalidate(); takeoverTimer = nil"))
        let ack = try LoomSource.slice(text, from: "func uiResult(requestId:", to: "// MARK: Provisional / adoption")
        XCTAssertTrue(ack.contains("takeoverIdle.forget(tab)"))
    }

    // MARK: review_batch4

    /// UD04-1: the address bar, back/forward/reload/stop, find and zoom are
    /// Argo's page, not the tab's view, but they operate the tab.
    func testToolbarOperationsAreUseOfTheirTab() throws {
        let text = try LoomSource.read("BrowserTabs.swift")
        let command = try LoomSource.slice(text, from: "private func pageCommand(_ body: [String: Any]) {", to: "switch op {")
        XCTAssertTrue(command.contains("if let tab, Self.tabUseOps.contains(op) { noteTabUse(tab) }"))
        let ops = try LoomSource.slice(text, from: "static let tabUseOps: Set<String> = [", to: "]")
        for op in ["navigate", "back", "forward", "reload", "stop", "zoom", "find", "keyboard", "activate", "pick", "record", "history"] {
            XCTAssertTrue(ops.contains("\"\(op)\""), op)
        }
        for op in ["close", "release", "releaseTakeover", "assistAnswer", "reorder"] {
            XCTAssertFalse(ops.contains("\"\(op)\""), "\(op) is not using the page")
        }
        let page = try LoomSource.slice(text, from: "case \"use\":", to: "case \"open\":")
        XCTAssertTrue(page.contains("pageFocus.use(tab)"), "the page says which tab its keyboard is on")
        XCTAssertTrue(page.contains("if let tab { noteTabUse(tab) } else { takeoverIdle.focus(nil, now: Self.uptimeSeconds()) }"))
        let note = try LoomSource.slice(text, from: "private func noteTabUse(", to: "/// The tab whose page has keyboard focus")
        XCTAssertTrue(note.contains("takeoverIdle.input(tab, now: Self.uptimeSeconds())"))
        XCTAssertTrue(note.contains("if idleReported.remove(tab) != nil { onTakeoverIdle?(tab, false) }"), "and withdraws the idle report at once")
    }

    /// UD04-1: with Argo's page holding the keyboard, the tab is the one the
    /// page reported; a click on Argo's page is the page's to report.
    func testArgoPageFocusIsAttributedByThePage() throws {
        let text = try LoomSource.read("BrowserTabs.swift")
        let focused = try LoomSource.slice(text, from: "private func focusedTab() -> String? {", to: "/// A help request and a demonstration")
        XCTAssertTrue(focused.contains("if responder === page || responder.isDescendant(of: page) { return pageFocus.tab }"))
        let use = try LoomSource.slice(text, from: "private func noticeTakeoverUse(", to: "private func noteTabUse(")
        XCTAssertFalse(use.contains("takeoverIdle.focus("), "a page click or key no longer means the user left")
        XCTAssertTrue(use.contains("guard let target"), "only events on a tab's own view are attributed here")
    }

    /// UD04-2: moving, dragging and pinching on the page are use too, never takeover.
    func testPointerMovesDragsAndPinchesAreUse() throws {
        let text = try LoomSource.read("BrowserTabs.swift")
        let arm = try LoomSource.slice(text, from: "private func armTakeoverTimer(", to: "private func releaseIdleTakeovers(")
        XCTAssertTrue(arm.contains("pointerMonitor = NSEvent.addLocalMonitorForEvents(matching: [.scrollWheel, .mouseMoved, .leftMouseDragged, .magnify])"),
                      "pointer monitor is installed only while a tab is taken over")
        XCTAssertTrue(arm.contains("if let pointerMonitor { NSEvent.removeMonitor(pointerMonitor) }"))
        let shutdown = try LoomSource.slice(text, from: "func shutdown() {", to: "// No `closed` frame here")
        XCTAssertTrue(shutdown.contains("if let pointerMonitor { NSEvent.removeMonitor(pointerMonitor) }"))
        let notice = try LoomSource.slice(text, from: "private func noticeUserInput(", to: "// MARK: WKNavigationDelegate")
        XCTAssertTrue(notice.contains("case .scrollWheel, .mouseMoved, .leftMouseDragged, .magnify:\n            return"),
                      "reading the page never takes it over")
        let use = try LoomSource.slice(text, from: "private func noticeTakeoverUse(", to: "private func noteTabUse(")
        XCTAssertTrue(use.contains("guard takeoverTimer != nil else { return }"), "pointer moves cost nothing while no tab is taken over")
        XCTAssertTrue(use.contains("if idleReported.isEmpty"), "throttle is bypassed when an idle report needs immediate withdrawal")
    }

    /// UD04-3, BG1-11: pending releases live in BrowserTakeoverReleases,
    /// which the connection's end clears and which marks only automatic ones.
    func testPendingReleasesFollowTheBook() throws {
        let text = try LoomSource.read("BrowserTabs.swift")
        let stopped = try LoomSource.slice(text, from: "func hostStopped(reason: String) {", to: "pushHost(reason: reason)")
        XCTAssertTrue(stopped.contains("takeoverReleases.clear()"))
        let take = try LoomSource.slice(text, from: "private func setTakeover(", to: "private func releaseTakeover(")
        XCTAssertTrue(take.contains("if on, tab.takeover, takeoverReleases.input(id) { return }"))
        XCTAssertTrue(take.contains("previousTakeover: tab.takeover, automatic: automatic)"))
        let send = try LoomSource.slice(text, from: "private func sendUI(action:", to: "onUI?(request)")
        XCTAssertTrue(send.contains("if action == \"takeover\", active == false, let tab {\n            takeoverReleases.sent(request: request.requestId, tab: tab, automatic: automatic)"),
                      "recorded before onUI, which may answer synchronously")
        let ack = try LoomSource.slice(text, from: "func uiResult(requestId:", to: "// MARK: Provisional / adoption")
        XCTAssertTrue(ack.contains("takeoverReleases.acknowledged(request: requestId, ok: ok)"))
        XCTAssertTrue(ack.contains("if retakeAfter { setTakeover(tab, true, notify: true) }"))
        let tick = try LoomSource.slice(text, from: "private func releaseIdleTakeovers(", to: "/// A short ring where the Agent")
        XCTAssertTrue(tick.contains("releaseTakeover(tab.id, automatic: true)"), "only the idle check is automatic")
        XCTAssertEqual(text.components(separatedBy: "automatic: true").count - 1, 1)
        XCTAssertFalse(text.contains("retake.insert"), "no second record outside the book")
        let vanished = try LoomSource.slice(text, from: "for id in Array(views.keys) where !incoming.contains(id)", to: "// A sleeping tab")
        let sleeping = try LoomSource.slice(text, from: "for id in sleepBook.sleeping where !incoming.contains(id)", to: "var merged:")
        let closed = try LoomSource.slice(text, from: "func closedAck(tab:", to: "private func showNativeError(")
        XCTAssertTrue(vanished.contains("takeoverReleases.forget(id)"), "a vanished visible tab is forgotten")
        XCTAssertTrue(sleeping.contains("takeoverReleases.forget(id)"), "a vanished sleeping tab is forgotten")
        XCTAssertTrue(closed.contains("takeoverReleases.forget(tab)"), "an acknowledged close is forgotten")
    }

    func testUserInputAndTakeoverUseRequireInteractiveHitTarget() throws {
        let text = try LoomSource.read("BrowserTabs.swift")
        let use = try LoomSource.slice(text, from: "private func noticeTakeoverUse(", to: "private func noteTabUse(")
        XCTAssertTrue(use.contains("let target = inputTargetTab(for: event, in: window)"))
        XCTAssertFalse(use.contains("bounds.contains("), "noticeTakeoverUse must not use raw geometric bounds containment")

        let viewTab = try LoomSource.slice(text, from: "private func viewTab(", to: "/// A help request and a demonstration")
        XCTAssertTrue(viewTab.contains("!$0.value.parked"))
        XCTAssertTrue(viewTab.contains("!$0.value.isHidden"))
        XCTAssertTrue(viewTab.contains("$0.value.previewSurface == nil"))

        let target = try LoomSource.slice(text, from: "private func inputTargetTab(", to: "private func noticeUserInput(")
        XCTAssertTrue(target.contains("contentView.hitTest(point)"))
        XCTAssertTrue(target.contains("BrowserTakeover.pointerTargetsView("))
        XCTAssertTrue(target.contains("parked: view.parked"))
        XCTAssertTrue(target.contains("hidden: view.isHidden"))
        XCTAssertTrue(target.contains("hasOverlayHoles: !view.overlayHoles.isEmpty"))
        XCTAssertTrue(target.contains("inPreview: view.previewSurface != nil"))
        XCTAssertTrue(target.contains("hitInView: hit.isDescendant(of: view)"))

        let notice = try LoomSource.slice(text, from: "private func noticeUserInput(", to: "// MARK: WKNavigationDelegate")
        XCTAssertTrue(notice.contains("guard let id = inputTargetTab(for: event, in: window), id != pick?.tab, let view = views[id] else { return }"))
        XCTAssertFalse(notice.contains("bounds.contains("), "noticeUserInput must not use raw geometric bounds containment")
    }
}
