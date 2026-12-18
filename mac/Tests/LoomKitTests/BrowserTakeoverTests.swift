import Foundation
import XCTest
@testable import LoomKit

final class BrowserTakeoverTests: XCTestCase {
    private func takesOver(_ characters: String, command: Bool = true, shift: Bool = false,
                           option: Bool = false, control: Bool = false) -> Bool {
        BrowserTakeover.keyDownTakesOver(command: command, shift: shift, option: option,
                                         control: control, characters: characters)
    }

    /// D51: shortcuts that only look at the page do not take it over.
    func testReadOnlyShortcutsDoNotTakeOver() {
        for (characters, shift) in [("f", false), ("g", false), ("g", true), ("=", false),
                                    ("-", false), ("0", false), ("c", false)] {
            XCTAssertFalse(takesOver(characters, shift: shift),
                           "⌘\(shift ? "⇧" : "")\(characters) 只是查看，不应触发接管")
        }
    }

    func testBareModifierDoesNotTakeOver() {
        XCTAssertFalse(BrowserTakeover.keyDownTakesOver(command: false, shift: false, option: false,
                                                        control: false, characters: ""),
                       "单独按下修饰键没有字符，不是页面输入")
    }

    /// D51: everything else still takes the page from the Agent.
    func testEveryOtherInputTakesOver() {
        // Typing, and ⌘R ⌘[ ⌘] ⌘V from the accepted list.
        for characters in ["a", "1", " ", "r", "[", "]", "v"] {
            XCTAssertTrue(takesOver(characters), "⌘\(characters) 应触发接管")
        }
        XCTAssertTrue(takesOver("x", command: false), "普通输入应触发接管")
        // Not in D51's view-only list: ⇧⌘F (editor search), ⇧⌘=, and the
        // ⌥/⌃ combinations.
        XCTAssertTrue(takesOver("f", shift: true), "⇧⌘F 不在免接管列表")
        XCTAssertTrue(takesOver("=", shift: true), "⇧⌘= 不在免接管列表")
        XCTAssertTrue(takesOver("f", option: true), "⌥⌘F 不在免接管列表")
        XCTAssertTrue(takesOver("g", control: true), "⌃⌘G 不在免接管列表")
    }

    func testCharactersAreCaseInsensitive() {
        XCTAssertFalse(takesOver("F"), "大写 F 仍是查找")
        XCTAssertFalse(takesOver("G", shift: true), "⇧⌘G 仍是查找上一个")
    }

    func testPointerTargetsViewRequiresVisibleInteractiveHit() {
        XCTAssertTrue(BrowserTakeover.pointerTargetsView(
            parked: false, hidden: false, hasOverlayHoles: false, inPreview: false, hitInView: true))
        XCTAssertFalse(BrowserTakeover.pointerTargetsView(
            parked: true, hidden: false, hasOverlayHoles: false, inPreview: false, hitInView: true),
            "parked views must not intercept clicks")
        XCTAssertFalse(BrowserTakeover.pointerTargetsView(
            parked: false, hidden: true, hasOverlayHoles: false, inPreview: false, hitInView: true),
            "hidden views must not intercept clicks")
        XCTAssertFalse(BrowserTakeover.pointerTargetsView(
            parked: false, hidden: false, hasOverlayHoles: true, inPreview: false, hitInView: true),
            "clicks while an Argo overlay masks the browser view belong to Argo")
        XCTAssertFalse(BrowserTakeover.pointerTargetsView(
            parked: false, hidden: false, hasOverlayHoles: false, inPreview: true, hitInView: true),
            "clicks on a scaled preview card expand the card instead of taking over")
        XCTAssertFalse(BrowserTakeover.pointerTargetsView(
            parked: false, hidden: false, hasOverlayHoles: false, inPreview: false, hitInView: false),
            "clicks hitting a covering native overlay must not target the browser view")
    }

    // MARK: UD-04 automatic hand-back

    private let limit = BrowserTakeoverIdle.limit

    /// The user typed in the tab and is still on it: never handed back on its
    /// own, however long it sits.
    func testTabTheUserIsOnStaysTaken() {
        var idle = BrowserTakeoverIdle()
        idle.input("t1", now: 0)
        XCTAssertFalse(idle.shouldRelease("t1", now: 10 * limit, agentWaiting: false))
    }

    /// Switched to a terminal or another tab: back after the limit counted from
    /// leaving, not from the last input.
    func testLeavingCountsFromTheSwitch() {
        var idle = BrowserTakeoverIdle()
        idle.input("t1", now: 0)
        idle.focus(nil, now: 240)
        XCTAssertFalse(idle.shouldRelease("t1", now: limit + 1, agentWaiting: false), "only 61 s after leaving")
        XCTAssertFalse(idle.shouldRelease("t1", now: 240 + limit - 1, agentWaiting: false))
        XCTAssertTrue(idle.shouldRelease("t1", now: 240 + limit, agentWaiting: false))
        idle.focus("t2", now: 250)
        XCTAssertTrue(idle.shouldRelease("t1", now: 240 + limit, agentWaiting: false), "moving between other panes keeps the first leave time")
    }

    /// BG1-15: the page reloads (or the tab goes away) while Argo's page holds
    /// the keyboard. The stale page focus must not keep the tab "focused".
    func testPageReloadOrTabRemovalEndsThePageFocus() {
        var focus = BrowserPageFocus()
        var idle = BrowserTakeoverIdle()
        focus.use("t1")
        idle.input("t1", now: 0)
        focus.pageReset()
        idle.focus(focus.tab, now: 10)
        XCTAssertTrue(idle.shouldRelease("t1", now: 10 + limit, agentWaiting: false), "handed back 5 min after the reload")
        focus.use("t2")
        focus.keep(in: ["t1", "t2"])
        XCTAssertEqual(focus.tab, "t2")
        focus.keep(in: ["t1"])
        XCTAssertNil(focus.tab, "a closed tab is not the page's focus")
    }

    /// Coming back before the limit resets the count.
    func testComingBackKeepsTheTab() {
        var idle = BrowserTakeoverIdle()
        idle.input("t1", now: 0)
        idle.focus(nil, now: 10)
        idle.focus("t1", now: 200)
        XCTAssertFalse(idle.shouldRelease("t1", now: 10 + limit, agentWaiting: false), "back on the tab")
        idle.focus(nil, now: 400)
        XCTAssertFalse(idle.shouldRelease("t1", now: 10 + limit, agentWaiting: false))
        XCTAssertTrue(idle.shouldRelease("t1", now: 400 + limit, agentWaiting: false))
    }

    /// The Agent asks: back once the user has given the tab no input for the
    /// limit, even if it still has focus; never while the user is using it.
    func testAgentAskingNeedsTheIdleLimit() {
        var idle = BrowserTakeoverIdle()
        idle.input("t1", now: 0)
        XCTAssertFalse(idle.shouldRelease("t1", now: limit - 1, agentWaiting: true))
        XCTAssertTrue(idle.shouldRelease("t1", now: limit, agentWaiting: true))
        idle.input("t1", now: limit)
        XCTAssertFalse(idle.shouldRelease("t1", now: limit + 1, agentWaiting: true), "new input")
    }

    /// Scrolling or a look-only key (D51) on the page is still use of it.
    func testAnyInputPostponesTheHandBack() {
        var idle = BrowserTakeoverIdle()
        idle.input("t1", now: 0)
        idle.focus(nil, now: 0)
        idle.input("t1", now: 200)
        idle.focus(nil, now: 200)
        XCTAssertFalse(idle.shouldRelease("t1", now: limit, agentWaiting: true))
        XCTAssertTrue(idle.shouldRelease("t1", now: 200 + limit, agentWaiting: false))
    }

    /// A takeover from before this app run (tabs.json had two) has no input
    /// seen here: it is unknown until observed, then idle from that moment.
    func testTakeoverFromBeforeTheAppRunCountsFromFirstSight() {
        var idle = BrowserTakeoverIdle()
        XCTAssertFalse(idle.shouldRelease("t9", now: 1000, agentWaiting: true), "nothing known")
        idle.observe("t9", now: 1000)
        idle.observe("t9", now: 1100)
        XCTAssertFalse(idle.shouldRelease("t9", now: 1000 + limit - 1, agentWaiting: false))
        XCTAssertTrue(idle.shouldRelease("t9", now: 1000 + limit, agentWaiting: false))
        idle.forget("t9")
        XCTAssertFalse(idle.shouldRelease("t9", now: 1000 + limit, agentWaiting: true))
    }

    /// Older servers do not send agentWaiting; the catalog still decodes, and
    /// the page gets the flag only when it is set.
    func testCatalogTabDecodesWithAndWithoutAgentWaiting() throws {
        let old = #"{"id":"t1","ws":"w","order":0,"url":"https://a/","title":"","owner":"agent:r","active":false,"takeover":true,"loading":false,"canGoBack":false,"canGoForward":false}"#
        let tab = try JSONDecoder().decode(BrowserTab.self, from: Data(old.utf8))
        XCTAssertNil(tab.agentWaiting)
        XCTAssertNil(tab.json()["agentWaiting"])
        let new = old.replacingOccurrences(of: #""takeover":true"#, with: #""takeover":true,"agentWaiting":true"#)
        let waiting = try JSONDecoder().decode(BrowserTab.self, from: Data(new.utf8))
        XCTAssertEqual(waiting.agentWaiting, true)
        XCTAssertEqual(waiting.json()["agentWaiting"] as? Bool, true)
    }

    // MARK: Pending releases (UD04-3, BG1-11)

    /// Input while an automatic release waits for its ack takes the tab back
    /// once the release lands.
    func testInputDuringAnAutomaticReleaseRetakes() {
        var book = BrowserTakeoverReleases()
        book.sent(request: "u1", tab: "t1", automatic: true)
        XCTAssertTrue(book.pending("t1"))
        XCTAssertTrue(book.input("t1"), "the tab stays taken locally until the ack")
        XCTAssertTrue(book.acknowledged(request: "u1", ok: true))
        XCTAssertFalse(book.pending("t1"))
    }

    /// BG1-11: the host drops the connection while that release is pending.
    /// The user's own 交还 afterwards must stay handed back.
    func testHostStopEndsPendingRetakes() {
        var book = BrowserTakeoverReleases()
        book.sent(request: "u1", tab: "t1", automatic: true)
        _ = book.input("t1")
        book.clear()
        XCTAssertFalse(book.pending("t1"))
        book.sent(request: "u2", tab: "t1", automatic: false)
        XCTAssertFalse(book.acknowledged(request: "u2", ok: true))
    }

    /// The user's own 交还 is never undone by a click that races its ack.
    func testInputDuringAnExplicitReleaseDoesNotRetake() {
        var book = BrowserTakeoverReleases()
        book.sent(request: "u1", tab: "t1", automatic: false)
        XCTAssertTrue(book.input("t1"))
        XCTAssertFalse(book.acknowledged(request: "u1", ok: true))
    }

    /// A failed release keeps the tab taken; a closed tab is forgotten.
    func testFailedOrClosedReleasesNeverRetake() {
        var book = BrowserTakeoverReleases()
        book.sent(request: "u1", tab: "t1", automatic: true)
        _ = book.input("t1")
        XCTAssertFalse(book.acknowledged(request: "u1", ok: false))
        book.sent(request: "u2", tab: "t2", automatic: true)
        _ = book.input("t2")
        book.forget("t2")
        XCTAssertFalse(book.pending("t2"))
        XCTAssertFalse(book.acknowledged(request: "u2", ok: true))
        XCTAssertFalse(book.input("t3"), "no release pending: ordinary input")
    }

    /// An explicit askUser/交还 release sent while an earlier automatic release
    /// is still pending keeps the tab pending until the explicit release acks,
    /// and input during the explicit release never schedules a retake.
    func testExplicitReleaseAfterAutomaticReleaseStaysPendingAndAbsorbsInput() {
        var book = BrowserTakeoverReleases()
        book.sent(request: "auto-1", tab: "t1", automatic: true)
        XCTAssertTrue(book.input("t1"))
        book.sent(request: "ask-2", tab: "t1", automatic: false)
        // Earlier automatic release acks: retake is reported for auto-1, while ask-2 remains pending.
        XCTAssertTrue(book.acknowledged(request: "auto-1", ok: true))
        XCTAssertTrue(book.pending("t1"), "explicit ask-2 release is still pending")
        // User click during ask-2 release ack is absorbed without scheduling a retake.
        XCTAssertTrue(book.input("t1"))
        XCTAssertFalse(book.acknowledged(request: "ask-2", ok: true))
        XCTAssertFalse(book.pending("t1"))
    }
}
