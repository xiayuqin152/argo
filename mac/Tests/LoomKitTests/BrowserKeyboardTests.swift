import Foundation
import XCTest
@testable import LoomKit

final class BrowserKeyboardTests: XCTestCase {
    func testThePageReportsWhoHoldsItsFocus() {
        XCTAssertEqual(BrowserOverlayFocus(["rects": []]), BrowserOverlayFocus(), "an older page says nothing: nobody holds it")
        XCTAssertEqual(BrowserOverlayFocus(["focus": true, "view": NSNull()]), BrowserOverlayFocus(overlay: true))
        XCTAssertEqual(BrowserOverlayFocus(["focus": false, "view": "tab-a"]), BrowserOverlayFocus(overlay: false, view: "tab-a"))
        // Anything that is not a boolean or a short tab id is nothing.
        for bad: Any in ["yes", 1.5, ["x"], NSNull()] { XCTAssertFalse(BrowserOverlayFocus(["focus": bad]).overlay, "\(bad)") }
        for bad: Any in ["", String(repeating: "t", count: 129), 7, ["t"]] { XCTAssertNil(BrowserOverlayFocus(["view": bad]).view, "\(bad)") }
    }

    // U148 follow-up (LD): a view that holds the keyboard and goes out of sight must not keep it.
    func testAPopupThatTookFocusTakesTheKeyboardAndAToastDoesNot() {
        // The command palette or a menu: its input or first item has the page's focus.
        XCTAssertTrue(BrowserOverlayFocus(overlay: true).takesKeyboard)
        // A toast over the pane: the user keeps typing into the page behind it.
        XCTAssertFalse(BrowserOverlayFocus(overlay: false).takesKeyboard)
        XCTAssertFalse(BrowserOverlayFocus(overlay: false, view: "tab-a").takesKeyboard)
    }

    /// S7: every host's browser receives the overlay message and tab ids repeat
    /// between hosts, so only the named host's `t1` can take the keyboard back.
    func testOnlyTheNamedHostsViewTakesTheKeyboardBack() {
        let a = UUID(), b = UUID()
        let body: [String: Any] = ["hostID": a.uuidString.lowercased(), "focus": false, "view": "t1"]
        XCTAssertTrue(BrowserOverlayFocus(body, hostID: a).returnsKeyboard(to: "t1"))
        XCTAssertFalse(BrowserOverlayFocus(body, hostID: b).returnsKeyboard(to: "t1"), "the other host's t1 is not the placeholder")
        XCTAssertNil(BrowserOverlayFocus(["focus": false, "view": "t1"], hostID: a).view, "a message without a host names no view")
        // A popup holding the page's focus covers whichever host's views are on screen.
        XCTAssertTrue(BrowserOverlayFocus(["hostID": a.uuidString.lowercased(), "focus": true], hostID: b).takesKeyboard)
    }

    func testTheKeyboardGoesBackToTheViewOnlyWhenThePageFocusIsOnItsPlaceholder() {
        XCTAssertTrue(BrowserOverlayFocus(view: "tab-a").returnsKeyboard(to: "tab-a"))
        XCTAssertFalse(BrowserOverlayFocus(view: "tab-b").returnsKeyboard(to: "tab-a"), "another tab's placeholder")
        XCTAssertFalse(BrowserOverlayFocus().returnsKeyboard(to: "tab-a"), "focus went to a terminal or an input: leave it")
        XCTAssertFalse(BrowserOverlayFocus(overlay: true, view: "tab-a").returnsKeyboard(to: "tab-a"), "a popup still holds it")
    }

    func testFocusReturnEventNamesTheTab() {
        let sent = BrowserFrames.decode(BrowserFrames.encode(BrowserFrames.focusReturn(tab: "tab-a")) ?? "")
        XCTAssertEqual(sent?["type"] as? String, "focusReturn")
        XCTAssertEqual(sent?["tab"] as? String, "tab-a")
    }

    func testACoveredViewYieldsOnlyWhenAPopupTakesFocus() {
        XCTAssertEqual(BrowserOverlayKeyboard.coverSteps(focus: BrowserOverlayFocus(overlay: true), yielded: false),
                       [.yieldKeyboard])
        // A toast takes no focus: the live view keeps the keyboard.
        XCTAssertEqual(BrowserOverlayKeyboard.coverSteps(focus: BrowserOverlayFocus(), yielded: false),
                       [])
        // Already yielded: nothing to do on a later layout.
        XCTAssertEqual(BrowserOverlayKeyboard.coverSteps(focus: BrowserOverlayFocus(overlay: true), yielded: true),
                       [])
        // A new focus-taking popup still hands the keyboard over.
        XCTAssertEqual(BrowserOverlayKeyboard.coverSteps(focus: BrowserOverlayFocus(overlay: true), yielded: false),
                       [.yieldKeyboard])
    }

    func testAnUncoveredViewReclaimsOnlyWhenItsPlaceholderHasTheFocus() {
        XCTAssertEqual(BrowserOverlayKeyboard.uncoverSteps(focus: BrowserOverlayFocus(view: "tab-a"), tab: "tab-a", yielded: true),
                       [.reclaimKeyboard])
        XCTAssertEqual(BrowserOverlayKeyboard.uncoverSteps(focus: BrowserOverlayFocus(view: "tab-b"), tab: "tab-a", yielded: true), [])
        XCTAssertEqual(BrowserOverlayKeyboard.uncoverSteps(focus: BrowserOverlayFocus(view: "tab-a"), tab: "tab-a", yielded: false), [])
        XCTAssertEqual(BrowserOverlayKeyboard.uncoverSteps(focus: BrowserOverlayFocus(overlay: true, view: "tab-a"), tab: "tab-a", yielded: true), [])
    }
}
