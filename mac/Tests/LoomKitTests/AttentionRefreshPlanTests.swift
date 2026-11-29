import Foundation
import XCTest
@testable import LoomKit

/// O1 / BH-NEXT-02: the order of a host monitor's snapshot reloads, driven the
/// way AttentionHost and AttentionCenter use the plan and the state machine.
final class AttentionRefreshPlanTests: XCTestCase {
    private let host = UUID(uuidString: "22222222-2222-2222-2222-222222222222")!

    private func snapshot(_ state: String) throws -> AttentionSnapshot {
        let waiting = state == "waiting"
            ? #"[{"questionID":"q1","run":"r","terminal":"t","ws":"w","workspace":"支付","title":"修复登录","agent":"","name":"","kind":"question","question":"继续？","options":[]}]"#
            : "[]"
        let json = #"{"waiting":\#(waiting),"errors":0,"agents":[{"run":"r","terminal":"t","ws":"w","workspace":"支付","title":"修复登录","profile":"fake","state":"\#(state)","interrupted":false,"stateText":"","stateStartedAt":"2026-11-05T10:00:00Z"}],"unreadable":[]}"#
        return try JSONDecoder().decode(AttentionSnapshot.self, from: Data(json.utf8))
    }

    /// One response through the plan into the state machine, as
    /// AttentionHost.reload and AttentionCenter.reevaluate do it.
    private func arrive(_ plan: inout AttentionRefreshPlan, _ center: inout AgentNotificationCenter,
                        ticket: Int, _ state: String, visible: Set<String>) throws -> [AgentNotificationEffect]? {
        guard case .apply(let fresh) = plan.accept(ticket) else { return nil }
        return center.update(host: host, snapshot: try snapshot(state), visible: visible,
                             settings: .init(), now: Date(), fresh: fresh)
    }

    private func posts(_ effects: [AgentNotificationEffect]?) -> Int {
        (effects ?? []).filter { if case .post = $0 { return true } else { return false } }.count
    }

    /// O1: refresh #1 was requested while the user watched (before answering);
    /// the user answers and leaves while it is in flight. Its waiting answer
    /// must not be delivered; the refresh the leave asked for runs after it.
    func testAResponseRequestedBeforeLeavingDoesNotFlashTheAnsweredQuestion() throws {
        var plan = AttentionRefreshPlan()
        var center = AgentNotificationCenter()
        _ = try arrive(&plan, &center, ticket: plan.ticket(), "working", visible: ["r"])
        XCTAssertEqual(posts(try arrive(&plan, &center, ticket: plan.ticket(), "waiting", visible: ["r"])), 0,
                       "suppressed while watching")

        plan.inputsChanged()                      // the page reported the run on screen
        XCTAssertTrue(plan.requestRefresh())
        let inFlight = plan.ticket()              // still shows the question
        plan.inputsChanged()                      // the user answered and left
        XCTAssertFalse(plan.requestRefresh(), "one refresh is in flight")

        XCTAssertEqual(posts(try arrive(&plan, &center, ticket: inFlight, "waiting", visible: [])), 0,
                       "a response requested before leaving cannot release")
        XCTAssertTrue(plan.refreshFinished(), "the leave's refresh was kept, not dropped")
        let after = plan.ticket()
        XCTAssertFalse(plan.refreshFinished())
        XCTAssertEqual(posts(try arrive(&plan, &center, ticket: after, "working", visible: [])), 0)
    }

    /// The viewed question remains answerable, with its reminder acknowledged.
    func testTheRefreshAfterLeavingKeepsAViewedQuestionAcknowledged() throws {
        var plan = AttentionRefreshPlan()
        var center = AgentNotificationCenter()
        _ = try arrive(&plan, &center, ticket: plan.ticket(), "working", visible: ["r"])
        _ = try arrive(&plan, &center, ticket: plan.ticket(), "waiting", visible: ["r"])
        XCTAssertTrue(plan.requestRefresh())
        let inFlight = plan.ticket()
        plan.inputsChanged()
        XCTAssertFalse(plan.requestRefresh())
        XCTAssertEqual(posts(try arrive(&plan, &center, ticket: inFlight, "waiting", visible: [])), 0)
        XCTAssertTrue(plan.refreshFinished())
        XCTAssertEqual(posts(try arrive(&plan, &center, ticket: plan.ticket(), "waiting", visible: [])), 0)
        XCTAssertFalse(plan.refreshFinished())
    }

    /// A later visibility report does not replay a question already viewed.
    func testAVisibilityRefreshDoesNotReplayAViewedQuestion() throws {
        var plan = AttentionRefreshPlan()
        var center = AgentNotificationCenter()
        _ = try arrive(&plan, &center, ticket: plan.ticket(), "working", visible: ["r"])
        // The question arrives; the page has not reported the blur yet.
        XCTAssertEqual(posts(try arrive(&plan, &center, ticket: plan.ticket(), "waiting", visible: ["r"])), 0)
        // The report arrives: AttentionCenter.setVisible → refreshSnapshot.
        plan.inputsChanged()
        XCTAssertTrue(plan.requestRefresh())
        XCTAssertEqual(posts(try arrive(&plan, &center, ticket: plan.ticket(), "waiting", visible: [])), 0)
    }

    /// O1: a slow response must not overwrite a newer one.
    func testAResponseOlderThanTheAppliedOneIsDropped() throws {
        var plan = AttentionRefreshPlan()
        var center = AgentNotificationCenter()
        _ = try arrive(&plan, &center, ticket: plan.ticket(), "working", visible: [])
        let old = plan.ticket()                   // requested while waiting
        let new = plan.ticket()                   // requested after the answer
        XCTAssertEqual(posts(try arrive(&plan, &center, ticket: new, "working", visible: [])), 0)
        XCTAssertNil(try arrive(&plan, &center, ticket: old, "waiting", visible: []), "older state is dropped")
        XCTAssertEqual(plan.accept(old), .drop)
    }

    func testRefreshesCoalesceIntoOneMoreAfterTheInFlightOne() {
        var plan = AttentionRefreshPlan()
        XCTAssertTrue(plan.requestRefresh())
        XCTAssertFalse(plan.requestRefresh())
        XCTAssertFalse(plan.requestRefresh())
        XCTAssertTrue(plan.refreshFinished(), "the requests during the flight run once")
        XCTAssertFalse(plan.refreshFinished())
        XCTAssertTrue(plan.requestRefresh(), "idle again")
    }

    /// BH-NEXT-13: one queued entry per identifier; the limit counts
    /// identifiers.
    func testPendingNotificationsKeepOneEntryPerIdentifier() {
        var queue = PendingNotifications<String>(limit: 3)
        queue.add("a", "a1"); queue.add("a", "a2"); queue.add("b", "b1"); queue.add("a", "a3")
        XCTAssertEqual(queue.items.map(\.identifier), ["a", "b"])
        XCTAssertEqual(queue.items.first?.content, "a3", "the latest content")
        queue.add("c", "c1"); queue.add("d", "d1")
        XCTAssertEqual(queue.items.map(\.identifier), ["a", "b", "c"], "a new identifier beyond the limit is dropped")
        queue.add("c", "c2")
        XCTAssertEqual(queue.items.last?.content, "c2", "a queued identifier still updates at the limit")
        queue.remove(["b"])
        XCTAssertEqual(queue.drain().map(\.identifier), ["a", "c"])
        XCTAssertTrue(queue.items.isEmpty)
    }
}
