import Foundation
import XCTest
@testable import LoomKit

final class BrowserDragPlanTests: XCTestCase {
    func testEndForms() throws {
        XCTAssertEqual(try BrowserDragPlan.parse(["to": "@f2e5"]).end, .ref("f2e5", offset: nil))
        XCTAssertEqual(try BrowserDragPlan.parse(["to": "e5", "offset": [10, -4]]).end, .ref("e5", offset: CGPoint(x: 10, y: -4)))
        XCTAssertEqual(try BrowserDragPlan.parse(["to": "e5", "offset": "3, 4"]).end, .ref("e5", offset: CGPoint(x: 3, y: 4)))
        XCTAssertEqual(try BrowserDragPlan.parse(["by": [150, 0]]).end, .by(CGPoint(x: 150, y: 0)))
        for (args, message) in [
            ([:], "drag 需要终点：@eB、--to @eB 或 --by dx,dy"),
            (["to": "e5", "by": [1, 2]], "drag 的 --to 和 --by 只能用一个"),
            (["to": "10,20"], "drag 的终点要是元素引用（如 @e12）：10,20"),
            (["by": [1, 2], "offset": [1, 1]], "--offset 只和 --to 一起用"),
            (["by": [1]], "--by 应为 x,y 两个数"),
            (["by": [1, true]], "--by 应为 x,y 两个数"),
            (["by": "1,x"], "--by 应为 x,y 两个数"),
            (["to": "e1", "offset": [1, 1e9]], "--offset 应为 x,y 两个数"),
        ] as [([String: Any], String)] {
            XCTAssertThrowsError(try BrowserDragPlan.parse(args)) { error in
                XCTAssertEqual((error as? BrowserError)?.code, "usage")
                XCTAssertEqual((error as? BrowserError)?.message, message)
            }
        }
    }

    func testPathStartsWithANudgePastTheActivationDistance() {
        let path = BrowserDragPlan.path(from: CGPoint(x: 100, y: 100), to: CGPoint(x: 100, y: 220), steps: 4)
        XCTAssertEqual(path.count, 5)
        XCTAssertEqual(path[0], CGPoint(x: 100, y: 106))
        XCTAssertEqual(path.last, CGPoint(x: 100, y: 220))
        XCTAssertEqual(path[2], CGPoint(x: 100, y: 106 + 57))
        // a zero-length drag still moves past the threshold and comes back
        let still = BrowserDragPlan.path(from: CGPoint(x: 5, y: 5), to: CGPoint(x: 5, y: 5), steps: 2)
        XCTAssertEqual(still.last, CGPoint(x: 5, y: 5))
    }

    func testDragIsAWriteWithFeedback() {
        XCTAssertTrue(BrowserRequest.ops.contains("drag"))
        XCTAssertTrue(BrowserRequest.mutating.contains("drag"))
        XCTAssertTrue(BrowserFeedback.ops.contains("drag"))
        XCTAssertEqual(BrowserRequest.argKeys["drag"], ["ref", "to", "offset", "by", "timeout", "snapshot", "diff"])
        XCTAssertTrue(BrowserRequest.argKeys["scroll"]?.contains("ref") == true)
    }
}
