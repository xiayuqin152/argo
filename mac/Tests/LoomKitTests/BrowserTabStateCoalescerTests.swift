import Foundation
import XCTest
@testable import LoomKit

/// Plays the shell side of `BrowserTabsController.refresh`: a KVO callback asks
/// the coalescer, `.send` publishes the live state, `.trailing` arms the tab's
/// one timer, and the timer calls back with `.trailing` when it is due.
private final class ShellModel {
    var coalescer = BrowserTabStateCoalescer()
    var live: BrowserTabObservation
    var sent: [(at: Double, state: BrowserTabObservation)] = []
    var timerDue: Double?
    var timersArmed = 0
    let tab: String

    init(_ live: BrowserTabObservation, tab: String = "t1") {
        self.live = live
        self.tab = tab
    }

    func kvo(at time: Double, _ change: (inout BrowserTabObservation) -> Void) {
        runTimers(until: time)
        change(&live)
        handle(coalescer.decide(tab: tab, live, at: time), at: time)
    }

    func resync(at time: Double) {
        runTimers(until: time)
        handle(coalescer.decide(tab: tab, live, at: time, trigger: .resync), at: time)
    }

    /// Fires every timer that is due by `time`, in order.
    func runTimers(until time: Double) {
        while let due = timerDue, due <= time {
            timerDue = nil
            handle(coalescer.decide(tab: tab, live, at: due, trigger: .trailing), at: due)
        }
    }

    private func handle(_ decision: BrowserTabStateCoalescer.Decision, at time: Double) {
        switch decision {
        case .send:
            sent.append((time, live))
            timerDue = nil
        case .skip:
            break
        case .trailing(let after):
            XCTAssertNil(timerDue, "the coalescer asks for one timer per window")
            timerDue = time + after
            timersArmed += 1
        }
    }
}

final class BrowserTabStateCoalescerTests: XCTestCase {
    private func page(title: String = "Inbox", url: String = "https://mail.example.com/",
                      loading: Bool = false, back: Bool = false, forward: Bool = false) -> BrowserTabObservation {
        BrowserTabObservation(url: url, title: title, loading: loading, canGoBack: back, canGoForward: forward)
    }

    func testTheFirstStateAndEachChangedStateIsSentAndAnUnchangedOneIsDropped() {
        var c = BrowserTabStateCoalescer()
        XCTAssertEqual(c.decide(tab: "t", page(), at: 0), .send)
        for i in 1...5 { XCTAssertEqual(c.decide(tab: "t", page(), at: Double(i) * 0.01), .skip, "same state again") }
        XCTAssertEqual(c.decide(tab: "t", page(loading: true), at: 1), .send)
        XCTAssertEqual(c.decide(tab: "t", page(loading: true), at: 1.001), .skip)
    }

    func testNavigationStateIsNeverHeldBackEvenInsideTheTitleWindow() {
        let shell = ShellModel(page(title: "A"))
        shell.kvo(at: 0) { _ in }              // first state
        shell.kvo(at: 1) { $0.title = "B" }    // leading title edge: opens the window
        let afterTitle = shell.sent.count
        // 10 ms into the window, every navigation field flips and is sent at once.
        shell.kvo(at: 1.010) { $0.loading = true }
        shell.kvo(at: 1.020) { $0.canGoBack = true }
        shell.kvo(at: 1.030) { $0.canGoForward = true }
        shell.kvo(at: 1.040) { $0.url = "https://mail.example.com/thread/9" }
        XCTAssertEqual(shell.sent.count, afterTitle + 4, "url, loading, back and forward are not throttled")
        XCTAssertEqual(shell.sent.map(\.at).suffix(4), [1.010, 1.020, 1.030, 1.040])
    }

    func testAFlappingTitleAtTenHertzIsPublishedAtMostFourTimesASecond() {
        let shell = ShellModel(page(title: "t0"))
        shell.kvo(at: 0) { _ in }
        let raw = 31
        for i in 1...raw { shell.kvo(at: 1 + Double(i) * 0.1) { $0.title = "(\(i)) Inbox" } }
        shell.runTimers(until: 10)
        let titleFrames = shell.sent.dropFirst()
        // 3.1 s of changes: the leading edge plus one per 250 ms window, not 31.
        XCTAssertLessThanOrEqual(titleFrames.count, Int(ceil(3.1 / 0.25)) + 1)
        XCTAssertGreaterThanOrEqual(titleFrames.count, 12)
        for (a, b) in zip(titleFrames, titleFrames.dropFirst()) {
            XCTAssertGreaterThanOrEqual(b.at - a.at, BrowserTabStateCoalescer.titleInterval - 1e-9, "title frames are at least 250 ms apart")
        }
        XCTAssertEqual(shell.sent.last?.state.title, "(31) Inbox", "the last title is the one the page ends on")
        XCTAssertNil(shell.timerDue, "nothing is left pending")
    }

    func testTheTrailingPublishAlwaysHappensAndCarriesTheNewestTitle() throws {
        let shell = ShellModel(page(title: "A"))
        shell.kvo(at: 0) { _ in }
        shell.kvo(at: 5) { $0.title = "B" }      // leading: sent at once
        shell.kvo(at: 5.05) { $0.title = "C" }   // held
        shell.kvo(at: 5.10) { $0.title = "D" }   // still the same single timer
        shell.kvo(at: 5.15) { $0.title = "E" }
        XCTAssertEqual(shell.sent.map(\.state.title), ["A", "B"], "inside the window nothing more goes out")
        XCTAssertEqual(shell.timersArmed, 1)
        XCTAssertEqual(try XCTUnwrap(shell.timerDue), 5.25, accuracy: 1e-9, "due when the window of the last title ends")
        shell.runTimers(until: 5.25)
        XCTAssertEqual(shell.sent.map(\.state.title), ["A", "B", "E"], "the trailing frame is sent, with the last title and not the first held one")
        XCTAssertEqual(try XCTUnwrap(shell.sent.last).at, 5.25, accuracy: 1e-9)
        // And the page is quiet afterwards: no further frame, no timer.
        shell.runTimers(until: 60)
        XCTAssertEqual(shell.sent.count, 3)
        XCTAssertNil(shell.timerDue)
    }

    func testTheTrailingPublishFiresEvenWhenTheNextEventNeverComes() {
        // A single held change and then silence: only the timer can deliver it.
        var c = BrowserTabStateCoalescer()
        XCTAssertEqual(c.decide(tab: "t", page(title: "A"), at: 0), .send)
        XCTAssertEqual(c.decide(tab: "t", page(title: "B"), at: 10), .send)
        guard case .trailing(let after) = c.decide(tab: "t", page(title: "C"), at: 10.1) else { return XCTFail("held") }
        XCTAssertEqual(after, 0.15, accuracy: 1e-9)
        XCTAssertEqual(c.decide(tab: "t", page(title: "C"), at: 10.25, trigger: .trailing), .send)
    }

    func testATitleThatComesBackBeforeTheWindowEndsPublishesNothing() {
        let shell = ShellModel(page(title: "A"))
        shell.kvo(at: 0) { _ in }
        shell.kvo(at: 3) { $0.title = "B" }
        shell.kvo(at: 3.05) { $0.title = "C" }
        shell.kvo(at: 3.10) { $0.title = "B" }   // back to what the page was already told
        shell.runTimers(until: 4)
        XCTAssertEqual(shell.sent.map(\.state.title), ["A", "B"])
        XCTAssertNil(shell.timerDue)
    }

    func testANavigationFrameCarriesTheLatestTitleAndEndsTheWait() {
        let shell = ShellModel(page(title: "A", loading: true))
        shell.kvo(at: 0) { _ in }
        shell.kvo(at: 2) { $0.title = "B" }
        shell.kvo(at: 2.05) { $0.title = "Loaded" }  // held
        XCTAssertNotNil(shell.timerDue)
        shell.kvo(at: 2.10) { $0.loading = false }   // the load finishes: sent now, with the held title
        XCTAssertEqual(shell.sent.last?.state.title, "Loaded")
        XCTAssertEqual(shell.sent.last?.state.loading, false)
        XCTAssertEqual(shell.sent.last?.at, 2.10)
        XCTAssertNil(shell.timerDue, "the held title went out with it")
        shell.runTimers(until: 9)
        XCTAssertEqual(shell.sent.count, 3, "the old timer sends nothing")
    }

    func testTheFirstTitleOfAFreshPageIsNotDelayed() {
        // open → didCommit (url, loading) → title arrives a moment later: the
        // title is the first title change after a quiet period, so it is leading.
        let shell = ShellModel(page(title: "", url: "about:blank"))
        shell.kvo(at: 0) { _ in }
        shell.kvo(at: 0.01) { $0.url = "https://example.com/"; $0.loading = true }
        shell.kvo(at: 0.12) { $0.title = "Example" }
        XCTAssertEqual(shell.sent.last?.state.title, "Example")
        XCTAssertEqual(shell.sent.last?.at, 0.12, "no wait before the first real title")
        XCTAssertEqual(shell.timersArmed, 0)
    }

    func testAResyncReportsAnUnchangedStateAndResetsTheWindow() {
        let shell = ShellModel(page())
        shell.kvo(at: 0) { _ in }
        shell.resync(at: 1)
        XCTAssertEqual(shell.sent.count, 2, "the host came back: the server has not seen this state")
        XCTAssertEqual(shell.sent.last?.at, 1)
        shell.kvo(at: 1.5) { $0.title = "New" }
        XCTAssertEqual(shell.sent.last?.state.title, "New", "a resync that did not change the title does not open a window")
    }

    func testInitialResyncOnAdoptPublishesImmediatelyWithoutThrottlingNextTitle() {
        // Provisional/popup tab redirected and loaded while adopt was in flight:
        // adopt calls refresh(view, trigger: .resync) as the tab's first entry.
        let shell = ShellModel(page(title: "", url: "https://sso.example.com/callback", loading: false, back: true), tab: "t_adopt")
        shell.resync(at: 10.0)
        XCTAssertEqual(shell.sent.count, 1)
        XCTAssertEqual(shell.sent[0].state.url, "https://sso.example.com/callback")
        XCTAssertEqual(shell.sent[0].state.canGoBack, true)
        // A real title arriving 10 ms later must not be throttled by the 250 ms title window.
        shell.kvo(at: 10.01) { $0.title = "Signed In" }
        XCTAssertEqual(shell.sent.count, 2)
        XCTAssertEqual(shell.sent[1].state.title, "Signed In")
        XCTAssertEqual(shell.sent[1].at, 10.01)
        XCTAssertEqual(shell.timersArmed, 0)
    }

    func testForgetStartsFreshAndTabsAreIndependent() {
        var c = BrowserTabStateCoalescer()
        XCTAssertEqual(c.decide(tab: "a", page(title: "1"), at: 0), .send)
        XCTAssertEqual(c.decide(tab: "b", page(title: "1"), at: 0), .send)
        XCTAssertEqual(c.decide(tab: "a", page(title: "2"), at: 1), .send)
        guard case .trailing = c.decide(tab: "a", page(title: "3"), at: 1.05) else { return XCTFail("a is inside its window") }
        XCTAssertEqual(c.decide(tab: "b", page(title: "2"), at: 1.05), .send, "b has its own window")
        c.forget(tab: "a")
        XCTAssertEqual(c.decide(tab: "a", page(title: "3"), at: 1.06), .send, "a closed tab's window is gone")
        XCTAssertEqual(c.decide(tab: "a", page(title: "3"), at: 1.07), .skip)
    }
}
