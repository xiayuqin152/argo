import Foundation
import XCTest

/// MAC-04: LoomWindow (AppKit, not compiled on Linux) keeps a loaded page on
/// screen while the session reconnects. These pin the call sites.
final class ReconnectSurfaceWiringTests: XCTestCase {
    private func window() throws -> String { try LoomSource.read("LoomWindow.swift") }

    func testStatusGoesToThePageStripWhenAPageIsLoaded() throws {
        let show = try LoomSource.slice(try window(), from: "private func showStatus(", to: "private func clearPageStatus(")
        XCTAssertTrue(show.contains("guard !pageLoaded else {"), show)
        XCTAssertTrue(show.contains("pageStatusHosts.insert(target)"), show)
        XCTAssertTrue(show.contains("NativeBridge.shellStatus(text, busy: busy, retry: retry, hostID: target)"), show)
        XCTAssertTrue(show.contains("guard target == self.hostID else { return }"), show)
        XCTAssertFalse(show.contains("overlay.isHidden = false"), "the overlay is only reached through showOverlay:\n\(show)")

        let clear = try LoomSource.slice(try window(), from: "private func clearPageStatus(", to: "private func showOverlay(")
        XCTAssertTrue(clear.contains("guard pageStatusHosts.remove(target) != nil else { return }"), clear)
        XCTAssertTrue(clear.contains("NativeBridge.shellStatus(nil, hostID: target)"), clear)
    }

    func testAConnectPassDoesNotCoverOrSuspendALoadedPage() throws {
        let begin = try LoomSource.slice(try window(), from: "session.onBeginConnect = {", to: "session.onPage =")
        let guardAt = try XCTUnwrap(begin.range(of: "guard !self.pageLoaded else { return }"), begin)
        let overlayAt = try XCTUnwrap(begin.range(of: "self.overlay.isHidden = false"), begin)
        XCTAssertLessThan(guardAt.lowerBound, overlayAt.lowerBound, begin)
        XCTAssertLessThan(guardAt.lowerBound, try XCTUnwrap(begin.range(of: "self.attention.suspend()")).lowerBound, begin)
    }

    func testThePassEndsWithANavigationOnlyWhenTheRecoveryRuleSaysSo() throws {
        let page = try LoomSource.slice(try window(), from: "session.onPage = {", to: "session.onHello =")
        XCTAssertTrue(page.contains("pageCredential?.requiresReauth(port: port, token: token) ?? true"), page)
        XCTAssertTrue(page.contains("switch self.pageRecovery.afterConnect(credentialChanged: changed) {"), page)
        let keep = try LoomSource.slice(page, from: "case .keep:", to: "case .waitForNavigation:")
        XCTAssertTrue(keep.contains("self.session.pageDidLoad()"), "a kept page still gets the post-load work:\n\(keep)")
        XCTAssertTrue(keep.contains("self.attention.ready(self.webView)"),
                      "clicks parked by a stopped transport reach the kept page:\n\(keep)")
        let waitAt = try XCTUnwrap(page.range(of: "case .waitForNavigation:"), page)
        let wait = String(page[waitAt.lowerBound...])
        XCTAssertFalse(wait.contains("attention.ready") || wait.contains("pageDidLoad"),
                       "BG1-14: a document being replaced must not take parked clicks:\n\(wait)")
    }

    func testTheTransportNoticeAndTheRecoveryClearReachTheStrip() throws {
        let source = try window()
        let notice = try LoomSource.slice(source, from: "session.onTransportNotice = {", to: "session.onTransportStopped")
        XCTAssertFalse(notice.contains("!self.pageLoaded"), "a loaded page now hears the tunnel's own retries:\n\(notice)")
        let page = try LoomSource.slice(source, from: "session.onPage = {", to: "session.onHello =")
        let kept = try LoomSource.slice(page, from: "case .keep:", to: "case .waitForNavigation:")
        XCTAssertTrue(kept.contains("self.clearPageStatus()"), "the verified recovery clears the retained document's strip")
        let changed = try LoomSource.slice(source, from: "private func sessionChanged(_ id: UUID)", to: "private func setFocusedHost(")
        XCTAssertFalse(changed.contains("clearPageStatus()"), "an unrelated host state change cannot clear a live status")
        let load = try LoomSource.slice(source, from: "private func load()", to: "webView.load(")
        XCTAssertTrue(load.contains("showOverlay(\"正在打开工作区…\""), "replacing the document is the one covered case:\n\(load)")
        XCTAssertTrue(load.contains("pageCredential = LocalRuntimePageCredential(port: session.localPort, token: token)"),
                      "remote pages record their credential too:\n\(load)")
    }

    func testPageWatchdogPausesDuringJSModalPanelsAndResetsOnLoad() throws {
        let source = try window()
        XCTAssertTrue(source.contains("private var jsModalPanelCount = 0"), "tracks active JS modal sheets")
        let active = try LoomSource.slice(source, from: "private var watchdogActive: Bool", to: "private func watchdogTick()")
        XCTAssertTrue(active.contains("pageLoaded") && active.contains("jsModalPanelCount == 0"), active)
        let load = try LoomSource.slice(source, from: "private func load()", to: "webView.load(")
        XCTAssertTrue(load.contains("handleWatchdog(watchdog.reset(now: Date()))"), load)
        let jsPanels = try LoomSource.slice(source, from: "runJavaScriptAlertPanelWithMessage", to: "private func showAlert(_ alert: NSAlert")
        XCTAssertTrue(jsPanels.contains("showJSModalAlert(alert)"), jsPanels)
        XCTAssertEqual(jsPanels.components(separatedBy: "showJSModalAlert(alert)").count - 1, 3,
                       "alert, confirm and prompt must all pause the watchdog:\n\(jsPanels)")
        XCTAssertTrue(jsPanels.contains("jsModalPanelCount += 1"), jsPanels)
        XCTAssertTrue(jsPanels.contains("if jsModalPanelCount == 1"), jsPanels)
        XCTAssertTrue(jsPanels.contains("handleWatchdog(watchdog.tick(now: Date(), active: false))"), jsPanels)
        XCTAssertTrue(jsPanels.contains("defer { jsModalPanelCount = max(0, jsModalPanelCount - 1) }"), jsPanels)
    }
}
