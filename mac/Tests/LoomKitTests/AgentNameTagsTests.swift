import Foundation
import XCTest
@testable import LoomKit

/// FT67-02: the shell half of the same-title suffix rule. The page half runs
/// the same fixture in web/dev/test/name-tags.test.mjs.
final class AgentNameTagsTests: XCTestCase {
    private struct Case: Decodable { let name: String; let items: [AgentNameItem]; let want: [String: String] }
    private struct Fixture: Decodable { let contexts: [[String]]; let cases: [Case] }

    private func fixture() throws -> Fixture {
        try JSONDecoder().decode(Fixture.self, from: Data(contentsOf: URL(fileURLWithPath: #filePath)
            .deletingLastPathComponent().appendingPathComponent("Fixtures/name-tags.json")))
    }

    func testSharedCases() throws {
        let f = try fixture()
        for pair in f.contexts { XCTAssertEqual(AgentNameTags.contextName(pair[0]), pair[1], pair[0]) }
        for c in f.cases { XCTAssertEqual(AgentNameTags.tags(c.items), c.want, c.name) }
    }

    func testClockReadsGoTimesInTheGivenZone() {
        let shanghai = TimeZone(identifier: "Asia/Shanghai")!
        XCTAssertEqual(AgentNameTags.clock("2026-11-06T02:02:07.123456789Z", zone: shanghai), "10:02")
        XCTAssertEqual(AgentNameTags.clock("2026-11-06T02:02:07Z", zone: shanghai), "10:02")
        XCTAssertEqual(AgentNameTags.clock("0001-01-01T00:00:00Z", zone: shanghai), "")
        XCTAssertEqual(AgentNameTags.clock("", zone: shanghai), "")
    }

    func testClockRespectsTimezoneOffsetAndDST() {
        let newYork = TimeZone(identifier: "America/New_York")!
        // Summer (EDT, UTC-4) vs winter (EST, UTC-5) and midnight wrap-around.
        XCTAssertEqual(AgentNameTags.clock("2026-07-01T03:30:00Z", zone: newYork), "23:30")
        XCTAssertEqual(AgentNameTags.clock("2026-01-15T03:30:00Z", zone: newYork), "22:30")
        XCTAssertEqual(AgentNameTags.clock("2026-07-01T04:05:00+00:00", zone: newYork), "00:05")
    }

    func testUniqueTitlesSkipClockAndReturnEmptyTags() {
        let agents = [
            AttentionAgent(run: "a", terminal: "t-a", ws: "ws-1", workspace: "支付", title: "登录",
                           label: "Claude Code", profile: "claude", state: "working", created: "2026-11-06T02:00:00Z"),
            AttentionAgent(run: "b", terminal: "t-b", ws: "ws-1", workspace: "支付", title: "导出",
                           label: "Claude Code", profile: "claude", state: "working", created: "2026-11-06T02:05:00Z"),
            AttentionAgent(run: "c", terminal: "t-c", ws: "ws-2", workspace: "订单", title: "登录",
                           label: "Claude Code", profile: "claude", state: "working", created: "2026-11-06T02:10:00Z"),
        ]
        XCTAssertEqual(AgentNameTags.tags(for: agents, zone: TimeZone(secondsFromGMT: 0)!), [:])
    }

    /// The notification body names the worktree of a same-titled Agent; a
    /// unique title stays as it was.
    func testDoneNoticeBodyCarriesTheSuffix() {
        let host = UUID(uuidString: "11111111-1111-1111-1111-111111111111")!
        let t0 = Date(timeIntervalSince1970: 1_700_000_000)
        func agent(_ run: String, _ state: String, title: String = "修复 | 登录页 500", context: String) -> AttentionAgent {
            AttentionAgent(run: run, terminal: "t-\(run)", ws: "ws-1", workspace: "支付", title: title,
                           label: "Claude Code", profile: "claude", state: state, stateStartedAt: "2026-11-06T02:00:00Z",
                           context: context, created: "2026-11-06T02:00:00Z")
        }
        var n = AgentNotifier(host: host)
        _ = n.update([agent("a", "working", context: "task:feat-a"), agent("b", "working", context: "task:feat-b"),
                      agent("c", "working", title: "导出", context: "task:feat-a")],
                     questions: [], visible: [], settings: .init(), now: t0)
        _ = n.update([agent("a", "done", context: "task:feat-a"), agent("b", "working", context: "task:feat-b"),
                      agent("c", "done", title: "导出", context: "task:feat-a")],
                     questions: [], visible: [], settings: .init(), now: t0)
        let bodies = n.tick(now: t0.addingTimeInterval(2)).compactMap { effect -> String? in
            if case .post(let notice) = effect { return notice.body } else { return nil }
        }
        XCTAssertEqual(bodies.sorted(), ["支付 · 修复 | 登录页 500 · feat-a", "支付 · 导出"])
    }
}
