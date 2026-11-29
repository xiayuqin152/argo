import Foundation
import XCTest
@testable import LoomKit

/// EX1-03: the 「疑似卡住」 group of the menu bar and the 「等你回答」 panel. It
/// lists working runs loomd suspects stuck or looping, longest first, and
/// never notifies.
final class StuckAgentsTests: XCTestCase {
    private let h1 = UUID(uuidString: "11111111-1111-1111-1111-111111111111")!
    private let h2 = UUID(uuidString: "22222222-2222-2222-2222-222222222222")!
    private let now = Date(timeIntervalSince1970: 1_800_000_000)

    private func iso(_ minutesAgo: Double) -> String {
        ISO8601DateFormatter().string(from: now.addingTimeInterval(-minutesAgo * 60))
    }

    private func agent(_ run: String, state: String = "working", stuck: Double? = nil, title: String? = nil) -> AttentionAgent {
        AttentionAgent(run: run, terminal: "t-" + run, ws: "w", workspace: "支付", title: title ?? run,
                       state: state, stuckSince: stuck.map(iso))
    }

    func testOnlyStuckWorkingRunsAreListedLongestFirst() {
        let list = StuckAgents.list([
            (h1, "devbox", [agent("ok"), agent("s5", stuck: 5), agent("done", state: "done", stuck: 30), agent("bad", stuck: nil)]),
            (h2, "devbox-2", [agent("s40", stuck: 40)]),
        ])
        XCTAssertEqual(list.map(\.target.run), ["s40", "s5"])
        XCTAssertEqual(list.first?.target, AttentionTarget(host: h2, ws: "w", run: "s40", terminal: "t-s40"))
        XCTAssertEqual(list.first?.hostName, "devbox-2")
        let garbled = AttentionAgent(run: "x", terminal: "t", ws: "w", workspace: "", title: "x", state: "working", stuckSince: "not a date")
        XCTAssertEqual(StuckAgents.list([(h1, "devbox", [garbled])]), [], "an unreadable time is not a stuck run")
        let goTime = AttentionAgent(run: "g", terminal: "t", ws: "w", workspace: "", title: "g", state: "working",
                                    stuckSince: "2027-01-15T08:00:00.123456789Z")
        XCTAssertEqual(StuckAgents.list([(h1, "devbox", [goTime])]).first?.since.timeIntervalSince1970 ?? 0, 1_800_000_000.123, accuracy: 0.001,
                       "argo writes RFC 3339 with nanoseconds")
    }

    func testElapsedText() {
        for (minutes, want) in [(0.2, "疑似卡住 1 分"), (12.9, "疑似卡住 12 分"), (59, "疑似卡住 59 分"), (61, "疑似卡住 1 小时 1 分"), (120, "疑似卡住 2 小时")] {
            XCTAssertEqual(StuckAgents.elapsed(since: now.addingTimeInterval(-minutes * 60), now: now), want, "\(minutes)")
        }
    }

    func testTheMenuGroupListsThemAfterTheNextAttentionRow() throws {
        let stuck = StuckAgents.list([(h1, "devbox", [agent("s1", stuck: 15, title: "修构建"), agent("s2", stuck: 3, title: "跑单测")])])
        let state = MenuBarState(hosts: [MenuBarHost(id: h1, name: "devbox", status: .connected, waiting: 0, errors: 0)],
                                 stuck: StuckAgents.menuRows(stuck, now: now))
        let rows = state.menuEntries.compactMap { row -> MenuBarEntry? in if case .item(let e) = row { return e } else { return nil } }
        let next = try XCTUnwrap(rows.firstIndex { $0.command == .nextAttention })
        XCTAssertEqual(rows[next + 1], MenuBarEntry(title: "疑似卡住（2）", command: .stuckHeader, enabled: false,
                                                    accessibilityLabel: "疑似卡住的 Agent，2 个，只列出，不发通知"))
        XCTAssertEqual(rows[next + 2].title, "修构建 · devbox · 疑似卡住 15 分")
        XCTAssertEqual(rows[next + 2].command, .stuckAgent(stuck[0].target))
        XCTAssertEqual(rows[next + 3].command, .stuckAgent(stuck[1].target))
        XCTAssertFalse(MenuBarState().menuEntries.contains { if case .item(let e) = $0 { return e.command == .stuckHeader } else { return false } },
                       "no group without a stuck run")
        XCTAssertTrue(state.tooltip.contains("2 个疑似卡住"))
    }

    /// Listing only: a run turning stuck, staying stuck or recovering posts
    /// and withdraws nothing.
    func testAStuckRunNeverNotifies() {
        var n = AgentNotifier(host: h1)
        func update(_ agents: [AttentionAgent], at minutes: Double) -> [AgentNotificationEffect] {
            n.update(agents, questions: [], visible: [], settings: .init(), now: now.addingTimeInterval(minutes * 60),
                     complete: true, unreadable: [], fresh: true, visibleTerminals: [])
        }
        XCTAssertEqual(update([agent("r")], at: 0), [])
        XCTAssertEqual(update([agent("r", stuck: 0)], at: 1), [])
        XCTAssertEqual(update([agent("r", stuck: 0)], at: 30), [])
        XCTAssertEqual(update([agent("r")], at: 31), [])
    }
}
