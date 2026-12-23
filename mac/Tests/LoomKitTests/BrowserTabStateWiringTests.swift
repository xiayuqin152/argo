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
        for effect in ["stateSeq[id] =", "onState?(", "pushTabs()", "updateTab(id)", "lastState[id] ="] {
            let at = try XCTUnwrap(refresh.range(of: effect), effect)
            XCTAssertTrue(decide.lowerBound < at.lowerBound, "\(effect) comes after the decision")
        }
        XCTAssertFalse(refresh.contains("layout()"), "KVO metadata refresh must not trigger an unconditional layout pass")
        XCTAssertTrue(refresh.contains("if tab.ws == effectiveWorkspace { pushTabs() }"), "background workspace KVO updates must not push tabs")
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

    func testCatalogHostDedupeAndParallelFramesWiring() throws {
        let tabs = try LoomSource.read("BrowserTabs.swift")
        XCTAssertTrue(tabs.contains("private static let isoFormatter = ISO8601DateFormatter()"))
        XCTAssertTrue(tabs.contains("private var effectiveWorkspace: String"))
        XCTAssertTrue(tabs.contains("private var lastSleepingPushed:"))
        XCTAssertTrue(tabs.contains("private var lastHostPushed: HostPushKey?"))
        XCTAssertTrue(tabs.contains("static let observeEval: String? = observe.map { $0 + \"\\n;0\" }"))

        let apply = try LoomSource.slice(tabs, from: "func applyCatalog(_ next: BrowserCatalog", to: "private func updateTab(")
        XCTAssertTrue(apply.contains("var oldWSByID: [String: String] = [:]"))
        XCTAssertTrue(apply.contains("let membershipChanged = oldWSByID.count != merged.count || merged.contains { oldWSByID[$0.id] != $0.ws }"))
        XCTAssertTrue(apply.contains("if epochChanged || droppedView || membershipChanged { layout() }"))
        XCTAssertTrue(apply.contains("(epochChanged || oldWSByID[tab.id] != tab.ws) && !history.list(tab.id).isEmpty"))

        let host = try LoomSource.read("BrowserHost.swift")
        XCTAssertTrue(host.contains("private static let jsonDecoder = JSONDecoder()"))
        XCTAssertTrue(host.contains("private struct CatalogEnvelope: Decodable"))
        XCTAssertTrue(host.contains("private struct AdoptedTabEnvelope: Decodable"))
        XCTAssertFalse(host.contains("private func decode<T: Decodable>"), "double JSON re-serialization decode helper must be removed")

        let frames = try LoomSource.read("BrowserPageFrames.swift")
        XCTAssertTrue(frames.contains("struct BrowserPageFrames: Sendable"))
        XCTAssertTrue(frames.contains("struct FeedbackMark: Sendable"))
        XCTAssertTrue(frames.contains("private struct MainActorBox<Value>: @unchecked Sendable"))
        XCTAssertTrue(frames.contains("withTaskGroup(of: FeedbackStartOutcome.self)"))
        XCTAssertTrue(frames.contains("view.evaluateJavaScript(source, in: frame, contentWorld: BrowserTabsController.agentWorld, timeout: timeout())"))
    }
}
