import Foundation
import XCTest
@testable import LoomKit

/// FT44-01/02: the shell writes a question's wait like the page does, with
/// now and zone injected.
final class WhenTextTests: XCTestCase {
    private let shanghai = TimeZone(identifier: "Asia/Shanghai")!
    private func date(_ s: String) -> Date { WhenText.parse(s)! }

    /// The exact field loomd sends (Go RFC 3339, nine fractional digits);
    /// an older loomd sends none.
    func testWaitingQuestionDecodesLoomdAskTime() throws {
        let data = Data(#"""
        {"waiting":[{"questionID":"q","run":"r","terminal":"t","ws":"w","workspace":"支付","title":"任务","agent":"","name":"主 Agent","kind":"question","question":"要不要改成 5","options":["改"],"at":"2026-11-05T19:10:00.123456789+08:00"},
                    {"questionID":"q2","run":"r2","terminal":"t2","ws":"w","workspace":"支付","title":"旧","agent":"","name":"","kind":"question","question":"","options":[]}],"errors":0}
        """#.utf8)
        let snapshot = try JSONDecoder().decode(AttentionSnapshot.self, from: data)
        XCTAssertEqual(WhenText.parse(snapshot.waiting[0].at), date("2026-11-05T11:10:00Z"))
        XCTAssertNil(WhenText.parse(snapshot.waiting[1].at))
    }

    func testWhenCrossesMidnightAndTheYearInTheGivenZone() {
        let now = date("2026-11-06T09:00:00+08:00")
        let cases: [(String, String)] = [
            ("2026-11-06T00:30:00+08:00", "00:30"),
            ("2026-11-05T23:59:00+08:00", "昨天 23:59"),
            ("2026-11-07T09:00:00+08:00", "明天 09:00"),
            ("2026-11-04T14:02:00+08:00", "11 月 4 日 14:02"),
            ("2025-12-31T23:59:00+08:00", "2025-12-31"),
        ]
        for (at, want) in cases { XCTAssertEqual(WhenText.when(date(at), now: now, timeZone: shanghai), want, at) }
        XCTAssertEqual(WhenText.when(date("2025-12-31T22:00:00+08:00"), now: date("2026-01-01T08:00:00+08:00"), timeZone: shanghai), "昨天 22:00")
        // 01:30 on the 6th in Shanghai is 09:30 on the 5th in Los Angeles, where now is the 5th too.
        XCTAssertEqual(WhenText.when(date("2026-11-05T17:30:00Z"), now: now, timeZone: TimeZone(identifier: "America/Los_Angeles")!), "09:30")
    }

    func testWaitSaysHowLongAndIsOvernightAfterEightHours() {
        let now = date("2026-11-06T09:00:00+08:00")
        XCTAssertEqual(WhenText.wait(date("2026-11-05T19:10:00+08:00"), now: now, timeZone: shanghai), "隔夜 · 等了 13 小时（昨天 19:10）")
        XCTAssertEqual(WhenText.wait(date("2026-11-06T08:58:00+08:00"), now: now, timeZone: shanghai), "等了 2 分钟（08:58）")
        XCTAssertFalse(WhenText.overnight(now.addingTimeInterval(-8 * 3600), now: now))
        XCTAssertTrue(WhenText.overnight(now.addingTimeInterval(-8 * 3600 - 1), now: now))
    }

    /// The panel's question row (AppKit, not compiled here) shows the wait
    /// from the question's own time and rewrites it each minute.
    func testAttentionPanelRowShowsTheWait() throws {
        let row = try LoomSource.slice(LoomSource.read("AttentionPanel.swift"), from: "struct AttentionQuestionRow", to: "private func send")
        XCTAssertTrue(row.contains("WhenText.parse(q.at)"))
        XCTAssertTrue(row.contains("TimelineView(.periodic(from: .now, by: 60))"))
        XCTAssertTrue(row.contains("WhenText.wait(asked, now: context.date)"))
    }
}
