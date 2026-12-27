import Foundation
import XCTest
@testable import LoomKit

/// FT65-02: when a hidden web tab may release its view, and what the shell
/// does with that decision.
final class BrowserSleepTests: XCTestCase {
    private let limit = BrowserSleep.idleLimit
    private let page = BrowserSleep.Record(url: "https://example.test/a", title: "A", scrollX: 0, scrollY: 640)

    func testEachExclusionKeepsTheTabAwake() {
        let cases: [(String, BrowserSleep.Facts, BrowserSleep.Hold)] = [
            ("switch off", .init(enabled: false), .disabled),
            ("workspace granted to an Agent", .init(agentGranted: true), .agent),
            ("Agent command running or just ended", .init(agentActing: true), .agent),
            ("user took the tab over", .init(takeover: true), .agent),
            ("demo or element pick on the tab", .init(demoOrPick: true), .agent),
            ("Agent render hold", .init(renderHeld: true), .agent),
            ("download running", .init(downloading: true), .download),
            ("dialog or file chooser open", .init(dialogOpen: true), .dialog),
            ("user recording errors", .init(recording: true), .recording),
            ("beforeunload or edited field", .init(unsaved: true), .unsaved),
        ]
        for (name, facts, hold) in cases { XCTAssertEqual(BrowserSleep.hold(facts), hold, name) }
        XCTAssertNil(BrowserSleep.hold(.init()), "nothing holds a clean, unused tab")
    }

    func testDueExactlyAtThreeHoursHidden() {
        XCTAssertEqual(BrowserSleep.idleLimit, 3 * 60 * 60)
        var book = BrowserSleepBook()
        book.hidden("t", now: 100)
        book.hidden("t", now: 900)  // repeated layouts do not restart the clock
        XCTAssertEqual(book.due(now: 100 + 30 * 60), [], "30 minutes hidden must not sleep")
        XCTAssertEqual(book.due(now: 100 + limit - 0.001), [])
        XCTAssertEqual(book.due(now: 100 + limit), ["t"])
    }

    func testShowingRestartsTheClock() {
        var book = BrowserSleepBook()
        book.hidden("t", now: 0)
        book.shown("t")
        book.hidden("t", now: 1000)
        XCTAssertEqual(book.due(now: limit), [])
        XCTAssertEqual(book.due(now: 1000 + limit), ["t"])
    }

    func testCommitSleepsAndWakeHandsTheRecordBackOnce() throws {
        var book = BrowserSleepBook()
        book.hidden("t", now: 0)
        let ticket = try XCTUnwrap(book.begin("t", now: limit))
        XCTAssertNil(book.begin("t", now: limit), "one capture per tab at a time")
        XCTAssertEqual(book.commit(ticket, hold: nil, record: page, now: limit), .slept)
        XCTAssertEqual(book.sleeping, ["t"])
        XCTAssertEqual(book.wake("t"), page)
        XCTAssertNil(book.wake("t"))
        XCTAssertFalse(book.isAsleep("t"))
    }

    /// Confirm-then-execute: everything that can change during the capture.
    func testChangesDuringTheCaptureRefuseTheCommit() throws {
        func started() throws -> (BrowserSleepBook, BrowserSleepBook.Ticket) {
            var book = BrowserSleepBook()
            book.hidden("t", now: 0)
            let ticket = try XCTUnwrap(book.begin("t", now: limit))
            return (book, ticket)
        }
        var (book, ticket) = try started()
        book.shown("t")
        XCTAssertEqual(book.commit(ticket, hold: nil, record: page, now: limit + 1), .stale, "shown while capturing")
        XCTAssertFalse(book.isAsleep("t"))

        (book, ticket) = try started()
        book.shown("t")
        book.hidden("t", now: limit + 1)
        XCTAssertEqual(book.commit(ticket, hold: nil, record: page, now: limit + 2), .stale, "shown and hidden again while capturing")
        XCTAssertEqual(book.due(now: limit + 2), [], "its clock starts over")

        (book, ticket) = try started()
        book.forget("t")
        XCTAssertEqual(book.commit(ticket, hold: nil, record: page, now: limit + 1), .stale, "closed while capturing")
        XCTAssertEqual(book.sleeping, [])
        XCTAssertEqual(book.due(now: 10 * limit), [], "a closed tab leaves nothing behind")

        (book, ticket) = try started()
        XCTAssertEqual(book.commit(ticket, hold: .download, record: page, now: limit + 1), .held(.download))
        XCTAssertFalse(book.isAsleep("t"))
        XCTAssertEqual(book.due(now: limit + 60), ["t"], "a passing hold is checked again next time")

        (book, ticket) = try started()
        XCTAssertEqual(book.commit(ticket, hold: .unsaved, record: page, now: limit + 5), .held(.unsaved))
        XCTAssertEqual(book.due(now: 2 * limit + 4.999), [], "an edited page is only parked, probed again a full limit later")
        XCTAssertEqual(book.due(now: 2 * limit + 5), ["t"])
    }

    /// Injected failure: a probe or snapshot error keeps nothing and retries.
    func testFailedCaptureRetriesWithoutLeftovers() throws {
        var book = BrowserSleepBook()
        book.hidden("t", now: 0)
        let failed = try XCTUnwrap(book.begin("t", now: limit))
        book.abort(failed)
        XCTAssertEqual(book.sleeping, [])
        XCTAssertEqual(book.due(now: limit + 60), ["t"])
        let retry = try XCTUnwrap(book.begin("t", now: limit + 60))
        book.abort(failed)  // a late abort of the old ticket does not void the retry
        XCTAssertEqual(book.commit(failed, hold: nil, record: page, now: limit + 61), .stale)
        XCTAssertEqual(book.commit(retry, hold: nil, record: page, now: limit + 61), .slept)
    }

    func testStateChangesWhileAsleep() throws {
        var book = BrowserSleepBook()
        book.hidden("t", now: 0)
        _ = book.commit(try XCTUnwrap(book.begin("t", now: limit)), hold: nil, record: page, now: limit)
        book.hidden("t", now: limit + 1)
        XCTAssertEqual(book.due(now: 5 * limit), [], "an asleep tab has no clock to cross again")
        // An Agent command wakes it without showing it: a fresh full limit.
        XCTAssertNotNil(book.wake("t"))
        book.hidden("t", now: 5 * limit)
        XCTAssertEqual(book.due(now: 6 * limit - 1), [])
        XCTAssertEqual(book.due(now: 6 * limit), ["t"])
        // Closed while asleep: the record goes with it.
        _ = book.commit(try XCTUnwrap(book.begin("t", now: 6 * limit)), hold: nil, record: page, now: 6 * limit)
        book.forget("t")
        XCTAssertNil(book.wake("t"))
    }

    func testScrollFromProbe() {
        XCTAssertTrue(BrowserSleep.scroll(["x": 12, "y": 640.5]) == (12, 640.5))
        XCTAssertTrue(BrowserSleep.scroll(["x": -3, "y": Double.nan]) == (0, 0))
        XCTAssertTrue(BrowserSleep.scroll("junk") == (0, 0))
        XCTAssertEqual(BrowserSleep.restoreScript(page), "window.scrollTo(0.0, 640.0);")
    }

    func testSwitchIsOffByDefaultAndReachesThePage() throws {
        let defaults = try XCTUnwrap(UserDefaults(suiteName: "browser-sleep-\(UUID().uuidString)"))
        let settings = BrowserSleepSettings(defaults: defaults)
        XCTAssertFalse(settings.enabled)
        settings.enabled = true
        XCTAssertTrue(BrowserSleepSettings(defaults: defaults).enabled)
        XCTAssertEqual(BrowserSleepSettings.requested(["enabled": true]), true)
        XCTAssertNil(BrowserSleepSettings.requested(["enabled": "yes"]))
        let script = NativeBridge.browserSleep(enabled: false)
        XCTAssertTrue(script.contains(#""type":"browserSleep","enabled":false"#))
        XCTAssertTrue(script.contains(#"n.browserSleep={enabled:m.enabled}"#), "window.loomNative carries the state")
    }

    func testForgetClearsAsleepFrameAndPendingOrHiddenState() throws {
        var book = BrowserSleepBook()
        let framed = BrowserSleep.Record(url: "https://example.test/framed", title: "Framed", scrollX: 4, scrollY: 80, frame: Data([0xff, 0xd8, 0xff, 0xd9]))
        book.hidden("sleeping-tab", now: 0)
        let sleptTicket = try XCTUnwrap(book.begin("sleeping-tab", now: limit))
        XCTAssertEqual(book.commit(sleptTicket, hold: nil, record: framed, now: limit), .slept)
        XCTAssertEqual(book.record("sleeping-tab")?.frame, framed.frame)

        book.hidden("pending-tab", now: 0)
        let pendingTicket = try XCTUnwrap(book.begin("pending-tab", now: limit))

        book.forget("sleeping-tab")
        XCTAssertFalse(book.isAsleep("sleeping-tab"))
        XCTAssertNil(book.record("sleeping-tab"))
        XCTAssertNil(book.wake("sleeping-tab"))
        XCTAssertEqual(book.sleeping, [])

        book.forget("pending-tab")
        XCTAssertEqual(book.commit(pendingTicket, hold: nil, record: page, now: limit + 1), .stale)
        XCTAssertFalse(book.hasHidden)
        XCTAssertEqual(book.due(now: 10 * limit), [])
    }
}

/// The AppKit call sites that turn the model into behaviour (not compiled on Linux).
final class BrowserSleepWiringTests: XCTestCase {
    private func tabs() throws -> String { try LoomSource.read("BrowserTabs.swift") }

    func testLayoutStartsAndStopsTheClock() throws {
        let layout = try LoomSource.slice(tabs(), from: "    private func layout() {", to: "    private func cover(")
        XCTAssertTrue(layout.contains("sleepBook.shown(id)"))
        XCTAssertTrue(layout.contains("sleepBook.hidden(id, now: now)"))
    }

    func testCommitRechecksFactsAfterTheCapture() throws {
        let body = try LoomSource.slice(tabs(), from: "    private func putToSleep(", to: "    private static func sleepFrame(")
        let snapshot = try XCTUnwrap(body.range(of: "takeSnapshot"))
        let recheck = try XCTUnwrap(body.range(of: "BrowserSleep.hold(sleepFacts(id, view: view, unsaved: unsaved))"))
        XCTAssertLessThan(snapshot.lowerBound, recheck.lowerBound, "holds are read again once the capture is done")
        XCTAssertTrue(body.contains("views[id] === view"))
        XCTAssertTrue(body.contains("sleepBook.abort(ticket)"))
        // Sleeping releases the view only; the tab keeps its history and Agent state.
        XCTAssertTrue(body.contains("release(view)"))
        XCTAssertFalse(body.contains("drop(view)"))
        let release = try LoomSource.slice(tabs(), from: "    private func release(_ view: LoomBrowserView) {", to: "    private static func uptimeSeconds()")
        XCTAssertFalse(release.contains("history.clear"))
    }

    func testFactsCoverEveryExclusion() throws {
        let facts = try LoomSource.slice(tabs(), from: "    private func sleepFacts(", to: "    private func sleepCheck()")
        for needle in ["sleepSettings.enabled", "BrowserGrant.scope(observedWorkspace", "actors.agentRecent", "takeover",
                       "demo?.tab == id || pick?.tab == id", "view.reveal.active", "downloads?.running(tab: id)",
                       "view.modals > 0", "dialogs.pending(id)", "uploadReservations.isReserved(id)", "remoteChoosers", "userObserved.contains(id)"] {
            XCTAssertTrue(facts.contains(needle), needle)
        }
        // Every page dialog and chooser counts while it is open.
        XCTAssertEqual(try tabs().components(separatedBy: "modal?.modals += 1").count - 1, 4)
    }

    func testWakeOnlyWhenShownAndBackWhereItWas() throws {
        let text = try tabs()
        let frame = try LoomSource.slice(text, from: "    private func handleFrame(", to: "    private func handleControl(")
        XCTAssertTrue(frame.contains("!sleepBook.isAsleep(tab) || panes.shownPane(for: tab, ws: t.ws) != nil"))
        let wake = try LoomSource.slice(text, from: "    func webView(for id: String, load: Bool = true)", to: "    private func loadInitial(")
        XCTAssertTrue(wake.contains("sleepBook.wake(id)"))
        XCTAssertTrue(wake.contains("view.restoredLoad = true"), "a wake is not a new visit")
        XCTAssertTrue(wake.contains("loadInitial(view, tab: tab, url: woken?.url)"))
        let finish = try LoomSource.slice(text, from: "    func webView(_ webView: WKWebView, didFinish navigation:", to: "    func webView(_ webView: WKWebView, didFailProvisionalNavigation")
        XCTAssertTrue(finish.contains("BrowserSleep.restoreScript(woken)"))
        XCTAssertTrue(finish.contains("removeSleepCover(view)"))
        let failed = try LoomSource.slice(text, from: "    private func navigationFailed(", to: "        view.reloading = false")
        XCTAssertTrue(failed.contains("removeSleepCover(view)"))
    }

    func testClosedWhileAsleepIsForgotten() throws {
        let apply = try LoomSource.slice(tabs(), from: "    func applyCatalog(", to: "    private func updateTab(")
        XCTAssertTrue(apply.contains("for id in sleepBook.sleeping where !incoming.contains(id)"))
        let drop = try LoomSource.slice(tabs(), from: "    private func drop(_ view: LoomBrowserView) {", to: "    private func release(")
        XCTAssertTrue(drop.contains("sleepBook.forget(view.tabID)"))
    }

    func testPageMessagesReachTheController() throws {
        let window = try LoomSource.read("LoomWindow.swift")
        let route = try LoomSource.slice(window, from: #"case "browserFrame", "browserOverlay""#, to: #"case "away":"#)
        // The settings switches of Settings › 浏览器 (browserDownloads was never routed before).
        XCTAssertTrue(route.contains(#""browserSleep""#))
        XCTAssertTrue(route.contains(#""browserDownloads""#))
        XCTAssertTrue(route.contains("routeBrowser(type, body, host: target)"))
        let dispatch = try LoomSource.slice(window, from: "private func routeBrowser(", to: "// MARK: WKNavigationDelegate")
        XCTAssertTrue(dispatch.contains("guard let host, let tabs = browsers[host] else { return }"), "settings reach only the named host's browser")
        XCTAssertTrue(dispatch.contains("tabs.handlePage(type, body)"))
    }

    func testUploadStagingAndSleepingTabBookkeepingAreCleanedAcrossSleepCloseAndShutdown() throws {
        let text = try tabs()

        // 1) Sleeping a tab deletes its staged upload dirs once commit == .slept.
        let sleep = try LoomSource.slice(text, from: "    private func putToSleep(", to: "    private static func sleepFrame(")
        XCTAssertTrue(sleep.contains("!pendingClose.contains(id)"), "putToSleep must not sleep a tab awaiting closedAck")
        let commitRange = try XCTUnwrap(sleep.range(of: "sleepBook.commit(ticket, hold: hold, record: record, now: Self.uptimeSeconds()) == .slept"))
        let removeUploadRange = try XCTUnwrap(sleep.range(of: "removeUploadDirs(for: id)"))
        let releaseRange = try XCTUnwrap(sleep.range(of: "release(view)"))
        XCTAssertLessThan(commitRange.lowerBound, removeUploadRange.lowerBound)
        XCTAssertLessThan(removeUploadRange.lowerBound, releaseRange.lowerBound,
                          "putToSleep must clean staged uploadDirs once sleep commits and WKWebView is released")

        // 2) Shared non-view cleanup helper covers sleepBook, sleepCovers, armedUploads, uploadDirs, and per-tab state.
        let forget = try LoomSource.slice(text, from: "    private func forgetTabState(_ id: String) {", to: "    private func refresh(")
        for needle in ["sleepBook.forget(id)", "sleepCovers.removeValue(forKey: id)?.removeFromSuperview()",
                       "armedUploads.removeValue(forKey: id)", "uploadReservations.forget(id)", "removeUploadDirs(for: id)",
                       "history.clear(id)", "userObserved.remove(id)", "shownProblems[id] = nil",
                       "observeBuffers[id] = nil", "dialogs.take(id)", "remoteChoosers",
                       "actors.forget(id)", "crashNotes.forget(id)",
                       "stateTrailing.removeValue(forKey: id)?.cancel()", "stateCoalescer.forget(tab: id)",
                       "lastState[id] = nil", "stateSeq[id] = nil", "pendingClose.remove(id)",
                       "closingInfo[id] = nil", "takeoverReleases.forget(id)",
                       "takeoverIdle.forget(id)", "idleReported.remove(id)", "syncSleepTimer()"] {
            XCTAssertTrue(forget.contains(needle), "forgetTabState missing: \(needle)")
        }
        let removeHelper = try LoomSource.slice(text, from: "    private func removeUploadDirs(for id: String) {", to: "    private func refresh(")
        XCTAssertTrue(removeHelper.contains("for dir in uploadDirs.removeValue(forKey: id) ?? []"))
        XCTAssertTrue(removeHelper.contains("removeStaging(dir)"))

        // 3) Live view drop uses removeUploadDirs and clears uploadReservations.
        let drop = try LoomSource.slice(text, from: "    private func drop(_ view: LoomBrowserView) {", to: "    private func release(")
        XCTAssertTrue(drop.contains("uploadReservations.forget(view.tabID)"))
        XCTAssertTrue(drop.contains("removeUploadDirs(for: view.tabID)"))

        // 4) applyCatalog cleans sleeping tabs and sweeps any orphaned non-view upload/sleep/armed entries.
        let apply = try LoomSource.slice(text, from: "    func applyCatalog(", to: "    private func updateTab(")
        let sleepingLoop = try LoomSource.slice(apply, from: "for id in sleepBook.sleeping where !incoming.contains(id)", to: "var merged:")
        XCTAssertTrue(sleepingLoop.contains("forgetTabState(id)"), "applyCatalog sleeping loop must forget all sleeping tab state and uploadDirs")
        XCTAssertTrue(sleepingLoop.contains("Set(uploadDirs.keys).union(sleepCovers.keys).union(armedUploads.keys).union(uploadReservations.tabs)"),
                      "applyCatalog must sweep any remaining non-view uploadDirs/sleepCovers/armedUploads/uploadReservations for vanished tabs")

        // 5) closedAck cleans sleeping tab state before removing the tab from catalog.
        let ack = try LoomSource.slice(text, from: "    func closedAck(tab: String, ok: Bool", to: "    private func showNativeError(")
        let forgetInAck = try XCTUnwrap(ack.range(of: "forgetTabState(tab)"))
        let removeCatalog = try XCTUnwrap(ack.range(of: "catalog.tabs.removeAll { $0.id == tab }"))
        XCTAssertLessThan(forgetInAck.lowerBound, removeCatalog.lowerBound,
                          "closedAck must forget sleeping tab state and uploadDirs before removing catalog metadata")
        XCTAssertTrue(ack.contains("takeoverIdle.forget(tab)"))
        XCTAssertTrue(ack.contains("idleReported.remove(tab)"))

        // 6) closeAgentTab / closeUncommitted (also used by offline confirmGroupClosed) clean sleeping tabs.
        let agentClose = try LoomSource.slice(text, from: "    func closeAgentTab(_ id: String) {", to: "    func state(for id: String)")
        XCTAssertEqual(agentClose.components(separatedBy: "forgetTabState(id)").count - 1, 2,
                       "both closeAgentTab and closeUncommitted must forget non-view tab state")

        // 7) shutdown() (window close, app quit, host deletion via unbind) drains sleeping tabs, sleepCovers, armedUploads, and uploadDirs.
        let shutdown = try LoomSource.slice(text, from: "    func shutdown() {", to: "// No `closed` frame here")
        XCTAssertTrue(shutdown.contains("for id in Array(sleepBook.sleeping) { forgetTabState(id) }"))
        XCTAssertTrue(shutdown.contains("sleepBook = BrowserSleepBook()"))
        XCTAssertTrue(shutdown.contains("for cover in sleepCovers.values { cover.removeFromSuperview() }"))
        XCTAssertTrue(shutdown.contains("sleepCovers.removeAll()"))
        XCTAssertTrue(shutdown.contains("for armed in armedUploads.values where armed.outcome == nil"))
        XCTAssertTrue(shutdown.contains("armedUploads.removeAll()"))
        XCTAssertTrue(shutdown.contains("uploadReservations.clearAll()"))
        XCTAssertTrue(shutdown.contains("for id in Array(uploadDirs.keys) { removeUploadDirs(for: id) }"))
    }
}
