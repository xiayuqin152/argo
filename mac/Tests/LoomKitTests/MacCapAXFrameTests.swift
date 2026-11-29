import Foundation
import XCTest
@testable import LoomKit

final class MacCapAXFrameTests: XCTestCase {
    func testFiniteFrameIsFormattedInWindowCoordinates() {
        let frame = CGRect(x: 110, y: 245, width: 300, height: 40)
        XCTAssertEqual(MacCapAXFrame.windowRelative(frame, origin: CGPoint(x: 100, y: 200)),
                       "@10,45 300x40")
    }

    func testFractionalCoordinatesTruncateAsBefore() {
        let frame = CGRect(x: 109.9, y: 240.2, width: 300.8, height: 40.4)
        XCTAssertEqual(MacCapAXFrame.windowRelative(frame, origin: CGPoint(x: 100, y: 200)),
                       "@9,40 300x40")
    }

    func testNonFiniteComponentsAreRefusedInsteadOfTrapping() {
        let origin = CGPoint(x: 10, y: 10)
        XCTAssertNil(MacCapAXFrame.windowRelative(CGRect(x: CGFloat.nan, y: 20, width: 30, height: 40), origin: origin))
        XCTAssertNil(MacCapAXFrame.windowRelative(CGRect(x: 20, y: CGFloat.infinity, width: 30, height: 40), origin: origin))
        XCTAssertNil(MacCapAXFrame.windowRelative(CGRect(x: 20, y: 20, width: CGFloat.infinity, height: 40), origin: origin))
        XCTAssertNil(MacCapAXFrame.windowRelative(CGRect(x: 20, y: 20, width: 30, height: -CGFloat.infinity), origin: origin))
        // An infinite origin (CGRectNull's) makes the subtraction non-finite too.
        XCTAssertNil(MacCapAXFrame.windowRelative(CGRect(x: 20, y: 20, width: 30, height: 40),
                                                  origin: CGPoint(x: -CGFloat.infinity, y: 0)))
    }

    func testHugeFiniteValuesClampInsteadOfTrapping() {
        let origin = CGPoint.zero
        XCTAssertEqual(MacCapAXFrame.windowRelative(CGRect(x: 1e300, y: -1e300, width: 1e300, height: 1e300), origin: origin),
                       "@1000000000,-1000000000 1000000000x1000000000")
    }
}
