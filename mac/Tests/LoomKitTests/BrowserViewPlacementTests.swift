import Foundation
import XCTest
@testable import LoomKit

final class BrowserViewPlacementTests: XCTestCase {
    // The shell lays out on every tab title / URL / loading change. A frame that did
    // not change, or a banner that is already on top, must cost AppKit nothing.
    func testUnchangedFrameIsNotWritten() {
        let r = CGRect(x: 280, y: 64, width: 626, height: 912)
        XCTAssertFalse(BrowserViewPlacement.needsFrame(current: r, target: r, wasParked: false))
        XCTAssertTrue(BrowserViewPlacement.needsFrame(current: r, target: r.offsetBy(dx: 1, dy: 0), wasParked: false), "moved")
        XCTAssertTrue(BrowserViewPlacement.needsFrame(current: r, target: CGRect(x: 280, y: 64, width: 627, height: 912), wasParked: false), "resized")
        XCTAssertTrue(BrowserViewPlacement.needsFrame(current: r, target: r, wasParked: true), "a parked view is brought back even to the same frame")
    }

    func testBannerOnTopIsNotRaisedAgain() {
        XCTAssertFalse(BrowserViewPlacement.needsRaise(index: 4, count: 5))
        XCTAssertTrue(BrowserViewPlacement.needsRaise(index: 3, count: 5), "a browser view was added above it")
        XCTAssertTrue(BrowserViewPlacement.needsRaise(index: nil, count: 5), "not added yet")
        XCTAssertFalse(BrowserViewPlacement.needsRaise(index: 0, count: 1))
    }
}
