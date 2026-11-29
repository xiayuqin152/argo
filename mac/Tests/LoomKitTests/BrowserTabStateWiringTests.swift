import Foundation
import XCTest
@testable import LoomKit

/// The Loom (AppKit) target cannot be built or run on Linux, so the perf_audit M3 call-site
/// decisions (refresh asks the coalescer first, a returning host resyncs, a closed tab is
/// forgotten) are pinned by reading the source.
final class BrowserTabStateWiringTests: XCTestCase {
    func testTabRefreshAsksTheCoalescerBeforeItPublishesAnything() throws {
        let text = try LoomSource.read("BrowserTabs.swift")
        let refresh = try LoomSource.slice(text, from: "private func refresh(", to: "func recordRejectedHistory")
        let decide = try XCTUnwrap(refresh.range(of: "stateCoalescer.decide("))
        for effect in ["stateSeq[id] =", "onState?(", "pushTabs()", "layout()", "updateTab(id)", "lastState[id] ="] {
            let at = try XCTUnwrap(refresh.range(of: effect), effect)
            XCTAssertTrue(decide.lowerBound < at.lowerBound, "\(effect) comes after the decision")
        }
        XCTAssertTrue(refresh.contains("case .skip:\n            return"), "an unchanged state publishes nothing")
        XCTAssertTrue(refresh.contains("case .trailing(let wait):"), "a held title gets its timer")
        XCTAssertTrue(refresh.contains("trigger: .trailing"), "and the timer asks again when it fires")
        XCTAssertTrue(refresh.contains("stateCoalescer.forget(tab: id)"), "a tab that left the catalog is forgotten, so no timer is left pending")
    }

    func testTheHostComingBackReportsEveryTabEvenIfNothingChanged() throws {
        let text = try LoomSource.read("BrowserTabs.swift")
        let ready = try LoomSource.slice(text, from: "if becameReady {", to: "private func pushHost")
        XCTAssertTrue(ready.contains("refresh(view, trigger: .resync)"),
                      "the server missed the pages' state while the host was offline; a plain refresh would be dropped as unchanged")
    }

    func testClosingATabDropsItsTitleTimerAndWindow() throws {
        let text = try LoomSource.read("BrowserTabs.swift")
        let drop = try LoomSource.slice(text, from: "private func drop(_ view: LoomBrowserView) {", to: "private static func uptimeSeconds")
        XCTAssertTrue(drop.contains("stateTrailing.removeValue(forKey: view.tabID)?.cancel()"))
        XCTAssertTrue(drop.contains("stateCoalescer.forget(tab: view.tabID)"))
    }
}
