import Foundation
import XCTest
@testable import LoomKit

/// B-04: `ask-user --point` keeps the action outline on the control for as
/// long as the request waits.
final class BrowserPointCueTests: XCTestCase {
    private let bounds = CGRect(x: 0, y: 0, width: 800, height: 600)

    private func place(_ sample: BrowserPointSample, zoom: CGFloat = 1) -> BrowserPointPlacement {
        BrowserPointCue.place(sample, zoom: zoom, bounds: bounds, flipped: true)
    }

    /// The outline is placed like the action outline: the same CSS box, zoom
    /// and flip, clipped to the pane.
    func testOutlineIsPlacedLikeTheActionOutline() {
        let css = CGRect(x: 10, y: 20, width: 100, height: 30)
        let placed = place(.box(css))
        XCTAssertEqual(placed.state, .shown)
        XCTAssertEqual(placed.rect, BrowserActionCue.viewRect(css, zoom: 1, bounds: bounds, flipped: true))
        XCTAssertEqual(placed.why, "")
        let zoomed = BrowserPointCue.place(.box(css), zoom: 2, bounds: bounds, flipped: false)
        XCTAssertEqual(zoomed.rect, BrowserActionCue.viewRect(css, zoom: 2, bounds: bounds, flipped: false))
        // Partly outside the pane: the part that is in.
        XCTAssertEqual(place(.box(CGRect(x: -50, y: 0, width: 100, height: 10))).rect, CGRect(x: 0, y: 0, width: 52, height: 12))
    }

    /// The page scrolls or lays out again: the next read puts the outline where
    /// the control now is, and a control that scrolled out of the pane has none
    /// until it comes back.
    func testOutlineFollowsTheControl() {
        let at = { (y: CGFloat) in self.place(.box(CGRect(x: 40, y: y, width: 120, height: 30))) }
        let first = at(300)
        XCTAssertEqual(first.state, .shown)
        let scrolled = at(180)
        XCTAssertEqual(scrolled.state, .shown)
        XCTAssertEqual(try XCTUnwrap(first.rect).minY - (try XCTUnwrap(scrolled.rect).minY), 120, "moves with the control")
        XCTAssertEqual(try XCTUnwrap(first.rect).size, try XCTUnwrap(scrolled.rect).size)
        let out = at(900)
        XCTAssertEqual(out.state, .offscreen)
        XCTAssertNil(out.rect)
        XCTAssertFalse(out.why.isEmpty)
        XCTAssertEqual(at(500).state, .shown, "back in the pane")
    }

    func testNothingToOutlineIsGone() {
        let placed = place(.missing("找不到 e12：页面已变化，请重新 snapshot"))
        XCTAssertEqual(placed.state, .gone)
        XCTAssertNil(placed.rect)
        XCTAssertEqual(placed.why, "找不到 e12：页面已变化，请重新 snapshot")
    }

    /// The page hears about a state once, when it changes (it re-renders on
    /// every event); a request that showed the control at some point says so.
    func testTrackReportsChangesAndWhatTheAgentHears() {
        var track = BrowserPointTrack()
        XCTAssertNil(track.state)
        XCTAssertTrue(track.record(place(.box(CGRect(x: 0, y: 0, width: 50, height: 50)))))
        XCTAssertFalse(track.record(place(.box(CGRect(x: 0, y: 10, width: 50, height: 50)))), "following is not a change")
        XCTAssertTrue(track.record(place(.box(CGRect(x: 0, y: 900, width: 50, height: 50)))))
        XCTAssertTrue(track.record(place(.missing("找不到 e12"))))
        XCTAssertEqual(track.state, .gone)
        XCTAssertEqual(track.reply["pointed"] as? Bool, true, "it was outlined for a while")
        XCTAssertNil(track.reply["pointNote"])
    }

    /// A request that never showed the control still works and says why.
    func testNeverShownSaysWhy() {
        var empty = BrowserPointTrack()
        XCTAssertEqual(empty.reply["pointed"] as? Bool, false)
        XCTAssertFalse((empty.reply["pointNote"] as? String ?? "").isEmpty, "even before the first read")
        _ = empty.record(place(.missing("找不到 e12：页面已变化，请重新 snapshot")))
        XCTAssertEqual(empty.reply["pointed"] as? Bool, false)
        XCTAssertEqual(empty.reply["pointNote"] as? String, "找不到 e12：页面已变化，请重新 snapshot")
        var away = BrowserPointTrack()
        _ = away.record(place(.box(CGRect(x: 0, y: 5000, width: 10, height: 10))))
        XCTAssertEqual(away.reply["pointed"] as? Bool, false)
        XCTAssertTrue((away.reply["pointNote"] as? String ?? "").contains("可见区域之外"))
        // What the Agent hears is redacted like other page text and bounded.
        var long = BrowserPointTrack()
        _ = long.record(place(.missing("token=abcdef " + String(repeating: "长", count: 400))))
        let note = long.reply["pointNote"] as? String ?? ""
        XCTAssertFalse(note.contains("abcdef"))
        XCTAssertLessThanOrEqual(note.count, BrowserPointCue.maxNote)
    }

    func testRequestKeysAndDemoKeepPointOutOfReplays() async throws {
        XCTAssertTrue(BrowserRequest.argKeys["ask-user"]?.contains("point") == true)
        try await MainActor.run {
            let d = BrowserDemo(tab: "t1", ws: "w1", url: "https://a.test/")
            XCTAssertThrowsError(try d.append(["action": "command", "op": "ask-user",
                                               "args": ["message": "请改责任人", "point": "e12"]], token: "doc1"),
                                 "a ref of the recorded page means nothing to the replayed one")
            try d.append(["action": "command", "op": "ask-user", "args": ["message": "请登录"]], token: "doc1")
        }
    }
}

/// B-04 call sites of `ask-user --point`: the outline belongs to the request.
final class BrowserPointWiringTests: XCTestCase {
    func testOutlineLivesAndEndsWithTheAskLoop() throws {
        let tabs = try LoomSource.read("BrowserTabs.swift")
        let ask = try LoomSource.slice(tabs, from: "func askUser(", to: "/// Reads the control's box every")
        XCTAssertTrue(ask.contains("let pointing = point.map { startPointing(tab, request: request.id, sample: $0) }"))
        // Every way out of the request, whichever error ends it, clears the outline.
        let exit = try LoomSource.slice(ask, from: "defer {", to: "var until = ")
        XCTAssertTrue(exit.contains("pointing?.cancel()"))
        XCTAssertTrue(exit.contains("clearPoint(tab)"))
        XCTAssertTrue(exit.contains("assistance.remove(tab, id: request.id); pushAssistance(tab)"))
        // The reply says whether the control was shown, read before the clear.
        XCTAssertTrue(ask.contains("if let pointed = pointTracks[tab]?.reply { done.merge(pointed) { _, new in new } }"))
        // The page is read beside the loop: a page that stops answering must not hold the request.
        XCTAssertFalse(ask.contains("await point"), "the ask loop never waits on the page's box")
        XCTAssertFalse(ask.contains("sample()"))
        let loop = try LoomSource.slice(tabs, from: "private func startPointing(", to: "/// Puts the tab's outline")
        XCTAssertTrue(loop.contains("return Task { @MainActor [weak self] in"))
        XCTAssertTrue(loop.contains("while !Task.isCancelled {"))
        XCTAssertTrue(loop.contains("if let seen = await sample(), !Task.isCancelled { self?.showPoint(tab, request: request, seen) }"),
                      "a read that returns after the request ended must not draw")
        XCTAssertTrue(loop.contains("BrowserPointCue.interval"))
        let show = try LoomSource.slice(tabs, from: "private func showPoint(", to: "private func clearPoint(")
        XCTAssertTrue(show.contains("assistance.request(tab)?.id == request"), "only the live request draws")
        XCTAssertTrue(show.contains("!view.parked"))
        XCTAssertTrue(show.contains("BrowserPointCue.place(sample, zoom: view.pageZoom * view.magnification, bounds: view.bounds, flipped: view.isFlipped)"))
        XCTAssertTrue(show.contains("assistance.setPoint(tab, id: request, placed.state)"))
        XCTAssertTrue(show.contains("if changed {"), "the page is told only when what it shows changes")
        let clear = try LoomSource.slice(tabs, from: "private func clearPoint(", to: "// MARK: User demonstration")
        XCTAssertTrue(clear.contains("pointBoxes[tab]?.removeFromSuperview()"))
        XCTAssertTrue(clear.contains("pointTracks[tab] = nil"))
    }

    /// The outline sits above the control the user has to click: it must not take the click.
    func testOutlineTakesNoMouseInput() throws {
        let tabs = try LoomSource.read("BrowserTabs.swift")
        let view = try LoomSource.slice(tabs, from: "final class BrowserPointOutline: NSView {", to: "/// The last live frame of a pane")
        XCTAssertTrue(view.contains("override func hitTest(_ point: NSPoint) -> NSView? { nil }"))
        XCTAssertFalse(view.contains("animat"), "it stays until the request ends; nothing fades it")
    }

    /// The box comes from the cue's own read: it never scrolls or acts, and a
    /// ref it cannot box says why instead of failing the request.
    func testBoxIsReadWithoutScrollingOrFailingTheAsk() throws {
        let auto = try LoomSource.read("BrowserAutomation.swift")
        let sample = try LoomSource.slice(auto, from: "private func pointSample(", to: "/// `type` goes to whatever has focus.")
        XCTAssertTrue(sample.contains("return __loomAgent.cueOf(ref)"))
        XCTAssertFalse(sample.contains("scroll"))
        XCTAssertFalse(sample.contains("actionable"))
        XCTAssertTrue(sample.contains("guard !view.parked, view.window != nil else { return nil }"))
        XCTAssertTrue(sample.contains("guard t.token == nil else { return .missing("), "a box in another process's frame cannot be placed")
        XCTAssertTrue(sample.contains("} catch {\n            return .missing("), "a stale ref is a missing box, not an error")
        let act = try LoomSource.slice(auto, from: "case \"ask-user\":", to: "case \"goto\":")
        XCTAssertTrue(act.contains("if let ref = r.string(\"point\") {"))
    }
}
