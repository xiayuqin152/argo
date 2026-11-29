import Foundation
import XCTest
@testable import LoomKit

final class StreamBurstTests: XCTestCase {
    func testAllOpenedQuicklyIsFine() {
        let c = StreamBurst.check(StreamBurstResult(requested: 12, seconds: (1...12).map { 0.3 + Double($0) * 0.01 }, errors: []))
        XCTAssertEqual(c.id, "mac.streams")
        XCTAssertEqual(c.status, .ok)
        XCTAssertTrue(c.detail.contains("成功 12，失败 0"), c.detail)
        XCTAssertTrue(c.detail.contains("最慢 420 ms"), c.detail)
        XCTAssertNil(c.remedy)
    }

    func testAnySlowOpenIsAWarning() {
        let c = StreamBurst.check(StreamBurstResult(requested: 3, seconds: [0.4, 0.5, 3.2], errors: []))
        XCTAssertEqual(c.status, .warn)
        XCTAssertTrue(c.detail.contains("最慢 3200 ms"), c.detail)
    }

    func testAFailedOpenIsAnErrorThatNamesTheReasonAndTheUsualCauses() throws {
        let c = StreamBurst.check(StreamBurstResult(requested: 12, seconds: Array(repeating: 0.6, count: 9),
                                                    errors: ["TLS 握手失败（-9806）", "TLS 握手失败（-9806）", "连接开发机网关 192.0.2.1:6779 超时（8 秒）"]))
        XCTAssertEqual(c.status, .error)
        XCTAssertTrue(c.detail.contains("成功 9，失败 3"), c.detail)
        XCTAssertTrue(c.detail.contains("首个错误：TLS 握手失败（-9806）"), c.detail)
        let remedy = try XCTUnwrap(c.remedy)
        XCTAssertTrue(remedy.contains("16 条"), remedy)
        XCTAssertTrue(remedy.contains("Clash TUN"), remedy)
    }

    func testNothingOpenedAtAllStillReports() {
        let c = StreamBurst.check(StreamBurstResult(requested: 12, seconds: [], errors: Array(repeating: "网络不可达", count: 12)))
        XCTAssertEqual(c.status, .error)
        XCTAssertTrue(c.detail.contains("成功 0，失败 12"), c.detail)
        XCTAssertFalse(c.detail.contains("中位"), c.detail)
    }
}
