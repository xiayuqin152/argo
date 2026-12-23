import Foundation
import XCTest

/// BH-NEXT-12: a fit loop that wakes while its view is parked or closed must not measure
/// or zoom it. The Loom (AppKit) target cannot run on Linux, so the gates are pinned by
/// reading the source; dropping one turns these red.
final class BrowserFitWiringTests: XCTestCase {
    func testAParkedOrDetachedViewIsNeverMeasuredAndIsFittedWhenShown() throws {
        let tabs = try LoomSource.read("BrowserTabs.swift")
        let fit = try LoomSource.slice(tabs, from: "private func fitOnce(", to: "private func measurePage(")
        let guardLine = try LoomSource.slice(fit, from: "guard ", to: "else {")
        XCTAssertTrue(guardLine.contains("!view.parked"), "a parked view is not measured")
        XCTAssertTrue(guardLine.contains("view.window != nil"), "a view out of the window is not measured")
        let skip = try LoomSource.slice(fit, from: "else {", to: "}")
        XCTAssertTrue(skip.contains("view.fitWidth = 0") && skip.contains("return false"),
                      "the skipped view forgets its fitted width so showing it fits again")
        let gate = try XCTUnwrap(fit.range(of: "!view.parked"))
        let measure = try XCTUnwrap(fit.range(of: "measurePage(view)"))
        XCTAssertTrue(gate.lowerBound < measure.lowerBound, "the gate runs before the page script")
        // Shown again: the width no longer matches fitWidth (0), so the loop restarts.
        let shown = try LoomSource.slice(tabs, from: "view.parked = false", to: "continue")
        XCTAssertTrue(shown.contains("abs(placed.width - view.fitWidth) > 0.5")
                      && shown.contains("scheduleFit(view, delays: [Self.fitDebounce])"))
    }

    func testClosingAViewCancelsItsFitLoop() throws {
        let drop = try LoomSource.slice(try LoomSource.read("BrowserTabs.swift"),
                                        from: "private func drop(_ view: LoomBrowserView)", to: "private static func uptimeSeconds")
        XCTAssertTrue(drop.contains("view.fitTask?.cancel()") && drop.contains("view.fitTask = nil"))
        XCTAssertTrue(drop.contains("view.fitCoordinator.cancelled()"))
    }

    /// BH-NEXT-14: the zoom hold is released when the command's body returns, so nothing the
    /// body starts may outlive it. The body awaits every step (the screenshot's detached encode
    /// is awaited through `.value`, pinned by BrowserScreenshotWiringTests).
    func testTheZoomHoldBodyStartsNoUnstructuredTask() throws {
        let run = try LoomSource.slice(try LoomSource.read("BrowserAutomation.swift"),
                                       from: "await BrowserZoomHoldPolicy.withZoomHold(", to: "if tracked { tabsRef?.recordHistory(")
        XCTAssertNil(run.range(of: "Task {"), "no fire-and-forget task inside the hold")
        XCTAssertNil(run.range(of: "Task.detached"), "no detached task inside the hold")
        XCTAssertTrue(run.contains("release: { self.tabsRef?.releaseZoom($0) }"))
    }

    /// F-N4: a released tab follows the site's level a sibling set during the hold, before the
    /// user's deferred commands, so they step from the site's level and not the stale one.
    func testAReleasedTabCatchesUpWithItsSiteBeforeTheDeferredCommands() throws {
        let release = try LoomSource.slice(try LoomSource.read("BrowserTabs.swift"),
                                           from: "func releaseZoom(_ view: LoomBrowserView?)", to: "func webView(")
        let catchUp = try XCTUnwrap(release.range(of: "if released.catchUp, let level = view.tabZoom.hostChanged(host: zoomHost(view), prefs: zoomSettings.prefs)"))
        let deferred = try XCTUnwrap(release.range(of: "for action in released.deferred"))
        XCTAssertTrue(catchUp.lowerBound < deferred.lowerBound)
        XCTAssertTrue(release.contains("applyZoom(view, level)"))
    }
}
