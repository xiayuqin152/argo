import Foundation
import XCTest
@testable import LoomKit

final class StreamOpenLogTests: XCTestCase {
    private let now = Date(timeIntervalSince1970: 2_000_000)

    func testNothingRecentMeansNoSummary() {
        var log = StreamOpenLog()
        XCTAssertNil(log.summary(now: now))
        log.record(.direct, seconds: 1, error: nil, at: now.addingTimeInterval(-600))
        XCTAssertNil(log.summary(now: now), "results older than the window are not news")
    }

    func testSummaryCountsResultsAndNamesTheLastFailure() throws {
        var log = StreamOpenLog()
        log.record(.direct, seconds: 0.8, error: nil, at: now.addingTimeInterval(-30))
        log.record(.direct, seconds: 1.4, error: nil, at: now.addingTimeInterval(-20))
        log.record(.direct, seconds: 10, error: "连接开发机网关 192.0.2.1:6779 超时（10 秒）", at: now.addingTimeInterval(-9))
        log.record(.warm, seconds: 0.2, error: "TLS 握手失败（-9806）", at: now.addingTimeInterval(-4))
        let text = try XCTUnwrap(log.summary(now: now))
        XCTAssertTrue(text.contains("4 次"), text)
        XCTAssertTrue(text.contains("成功 2 次"), text)
        XCTAssertTrue(text.contains("失败 2 次"), text)
        XCTAssertTrue(text.contains("最慢 1.4 秒"), text)
        XCTAssertTrue(text.contains("4 秒前"), text)
        XCTAssertTrue(text.contains("TLS 握手失败（-9806）"), "the newest failure is the one named: \(text)")
        XCTAssertFalse(text.contains("超时"), text)
    }

    func testOnlyTheNewestRecordsAreKept() {
        var log = StreamOpenLog(capacity: 3)
        for i in 0..<10 { log.record(.direct, seconds: 1, error: i == 0 ? "old" : nil, at: now) }
        XCTAssertEqual(log.report(now: now).opened, 3)
        XCTAssertEqual(log.report(now: now).failed, 0, "the oldest record fell out")
    }
}
