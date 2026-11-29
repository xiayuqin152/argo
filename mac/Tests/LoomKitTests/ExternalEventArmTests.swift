import Dispatch
import Foundation
import XCTest
@testable import LoomKit

/// H1/H2: an external event that arrived while the control looked alive is
/// claimed if the probe or attempt fails. The claim must happen before the
/// failure is recorded, so the user still gets a full round.
final class ExternalEventArmTests: XCTestCase {
    private let queue = DispatchQueue(label: "external-event-arm")

    func testClaimAtTwoFailuresGivesAFullThreeAttemptRound() {
        let cycle = ReconnectCycle(maxFailures: 3, queue: queue)
        XCTAssertEqual(cycle.recordFailure(), .init(count: 1, max: 3, exhausted: false, delay: 1))
        XCTAssertEqual(cycle.recordFailure(), .init(count: 2, max: 3, exhausted: false, delay: 2))

        var arm = ExternalEventArm()
        arm.arm()
        XCTAssertTrue(arm.claim(cycle, now: 100))
        XCTAssertFalse(arm.isArmed)

        XCTAssertEqual(cycle.recordFailure(), .init(count: 1, max: 3, exhausted: false, delay: 1))
        XCTAssertEqual(cycle.recordFailure(), .init(count: 2, max: 3, exhausted: false, delay: 2))
        XCTAssertEqual(cycle.recordFailure(), .init(count: 3, max: 3, exhausted: true, delay: nil))
    }

    func testAnUnarmedFailureKeepsTheInheritedBudget() {
        let cycle = ReconnectCycle(maxFailures: 3, queue: queue)
        _ = cycle.recordFailure()
        _ = cycle.recordFailure()
        var arm = ExternalEventArm()
        XCTAssertFalse(arm.claim(cycle, now: 100))
        XCTAssertEqual(cycle.recordFailure().count, 3)
        XCTAssertTrue(cycle.isExhausted)
    }

    /// The Tunnel's hello branch forwards to `healthy()`. A later unrelated
    /// failure must not consume the gate for the event that armed it.
    func testAHelloClearsTheArm() {
        let cycle = ReconnectCycle(maxFailures: 3, queue: queue)
        _ = cycle.recordFailure()
        _ = cycle.recordFailure()
        var arm = ExternalEventArm()
        arm.arm()
        arm.healthy() // Tunnel .hello
        XCTAssertFalse(arm.claim(cycle, now: 100))
        XCTAssertEqual(cycle.recordFailure().count, 3, "no reset: the old two failures remain")
        XCTAssertTrue(cycle.isExhausted)
    }

    /// The Tunnel's pong branch forwards to the same `healthy()`.
    func testAPongClearsTheArm() {
        let cycle = ReconnectCycle(maxFailures: 3, queue: queue)
        _ = cycle.recordFailure()
        _ = cycle.recordFailure()
        var arm = ExternalEventArm()
        arm.arm()
        arm.healthy() // Tunnel .pong
        XCTAssertFalse(arm.claim(cycle, now: 100))
        XCTAssertEqual(cycle.recordFailure().count, 3)
        XCTAssertTrue(cycle.isExhausted)
    }

    /// H2: the event arrives while an attempt is in flight and the gate is
    /// still closed. The claim registers an owed round, which matures once.
    func testAClaimRefusedByTheGateIsRedeemedWhenItMatures() {
        var scheduled: [(delay: TimeInterval, work: DispatchWorkItem)] = []
        let cycle = ReconnectCycle(maxFailures: 3, queue: queue,
                                   after: { delay, work in scheduled.append((delay, work)) })
        XCTAssertTrue(cycle.restartAfterExternalEvent(now: 0))
        for _ in 0..<3 { _ = cycle.recordFailure() }
        XCTAssertTrue(cycle.isExhausted)

        var arm = ExternalEventArm()
        arm.arm()
        XCTAssertTrue(arm.claim(cycle, now: 5), "the event is claimed even though the gate refuses it")
        XCTAssertTrue(cycle.hasOwedExternalRound)
        XCTAssertEqual(scheduled.count, 1)

        var redeemed = 0
        cycle.onOwedExternalRound = { redeemed += 1 }
        scheduled[0].work.perform()
        XCTAssertEqual(redeemed, 1)
        XCTAssertFalse(cycle.hasOwedExternalRound)
        XCTAssertTrue(cycle.restartAfterExternalEvent(now: 30), "the matured round starts")
        XCTAssertFalse(cycle.isExhausted)
    }
}
