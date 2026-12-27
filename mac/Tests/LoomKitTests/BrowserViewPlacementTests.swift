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

    func testPreviewViewportMatchesCardAspectAndFillsAreaEdgeToEdge() {
        let area = CGRect(x: 20, y: 50, width: 354, height: 190)
        let vp = BrowserViewPlacement.previewViewport(for: area.size)
        XCTAssertGreaterThanOrEqual(vp.width, 1280)
        XCTAssertGreaterThanOrEqual(vp.height, 720)
        XCTAssertEqual(vp.height / vp.width, area.height / area.width, accuracy: 0.002)
        XCTAssertEqual(BrowserViewPlacement.previewFrame(for: vp, in: area), area,
                       "preview fills 100% of .bw-view with zero side/top letterboxing")

        let tallArea = CGRect(x: 10, y: 20, width: 300, height: 450)
        let tallVp = BrowserViewPlacement.previewViewport(for: tallArea.size)
        XCTAssertLessThanOrEqual(tallVp.height, 1600)
        XCTAssertEqual(tallVp.height / tallVp.width, tallArea.height / tallArea.width, accuracy: 0.002)
        XCTAssertEqual(BrowserViewPlacement.previewFrame(for: tallVp, in: tallArea), tallArea)
    }

    func testBannerOnTopIsNotRaisedAgain() {
        XCTAssertFalse(BrowserViewPlacement.needsRaise(index: 4, count: 5))
        XCTAssertTrue(BrowserViewPlacement.needsRaise(index: 3, count: 5), "a browser view was added above it")
        XCTAssertTrue(BrowserViewPlacement.needsRaise(index: nil, count: 5), "not added yet")
        XCTAssertFalse(BrowserViewPlacement.needsRaise(index: 0, count: 1))
    }
}
