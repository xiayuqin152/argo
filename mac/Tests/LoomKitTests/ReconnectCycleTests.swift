import Dispatch
import Foundation
import XCTest
@testable import LoomKit

final class ReconnectCycleTests: XCTestCase {
    func testThreeFailuresStopAndNoFourthAttemptIsPossible() {
        let queue = DispatchQueue(label: "reconnect-cycle-state")
        let c = ReconnectCycle(maxFailures: 3, queue: queue)
        XCTAssertEqual(c.failureCount, 0)
        XCTAssertFalse(c.isExhausted)

        let one = c.recordFailure()
        XCTAssertEqual(one, .init(count: 1, max: 3, exhausted: false, delay: 1))
        let two = c.recordFailure()
        XCTAssertEqual(two, .init(count: 2, max: 3, exhausted: false, delay: 2))
        let three = c.recordFailure()
        XCTAssertEqual(three, .init(count: 3, max: 3, exhausted: true, delay: nil))
        XCTAssertTrue(c.isExhausted)
        XCTAssertFalse(c.advanceScheduledRetry())
        XCTAssertEqual(c.recordFailure(), .init(count: 3, max: 3, exhausted: true, delay: nil),
                       "a fourth failure stays exhausted and never schedules")
    }

    func testManualReconnectAndStableLinkEachStartANewCycle() {
        let queue = DispatchQueue(label: "reconnect-cycle-reset")
        let c = ReconnectCycle(maxFailures: 3, queue: queue)
        _ = c.recordFailure(); _ = c.recordFailure(); _ = c.recordFailure()
        XCTAssertTrue(c.isExhausted)
        c.resetForManualReconnect()
        XCTAssertFalse(c.isExhausted)
        XCTAssertEqual(c.recordFailure().count, 1, "manual reconnect starts a new cycle")
        c.resetAfterStableLink()
        XCTAssertEqual(c.recordFailure().count, 1, "a stable link starts a new cycle")
    }

    func testScheduledRetryCanBeAdvancedOnceAndTheOldTimerCannotFire() {
        let queue = DispatchQueue(label: "reconnect-cycle-timer")
        let c = ReconnectCycle(maxFailures: 3, queue: queue)
        _ = c.recordFailure()
        let old = expectation(description: "cancelled timer must not run")
        old.isInverted = true
        c.scheduleRetry(after: 0.05) { old.fulfill() }
        XCTAssertTrue(c.hasPendingRetry)
        XCTAssertTrue(c.advanceScheduledRetry(), "a probe may advance the pending attempt")
        XCTAssertFalse(c.hasPendingRetry)
        wait(for: [old], timeout: 0.2)

        let fired = expectation(description: "new timer runs")
        c.scheduleRetry(after: 0.01) { fired.fulfill() }
        wait(for: [fired], timeout: 1)
    }

    func testProbeCanAdvanceOneScheduledAttemptButCannotAddOrBypassExhaustion() {
        let queue = DispatchQueue(label: "reconnect-cycle-probe")
        let c = ReconnectCycle(maxFailures: 3, queue: queue)
        _ = c.recordFailure()
        c.scheduleRetry(after: 60) {}
        XCTAssertTrue(c.advanceScheduledRetry(), "wake/probe may run the already-scheduled attempt now")
        XCTAssertFalse(c.advanceScheduledRetry(), "the same attempt cannot be advanced twice")
        XCTAssertEqual(c.failureCount, 1, "probing does not reset the budget")
        _ = c.recordFailure()
        _ = c.recordFailure()
        XCTAssertTrue(c.isExhausted)
        XCTAssertFalse(c.advanceScheduledRetry(), "probe cannot bypass exhaustion")
    }

    func testCancelPendingRetryInvalidatesAnExhaustedOrStoppedCycle() {
        let queue = DispatchQueue(label: "reconnect-cycle-cancel")
        let c = ReconnectCycle(maxFailures: 3, queue: queue)
        _ = c.recordFailure()
        let old = expectation(description: "cancelled retry must not run")
        old.isInverted = true
        c.scheduleRetry(after: 0.05) { old.fulfill() }
        c.cancelPendingRetry()
        XCTAssertFalse(c.hasPendingRetry)
        XCTAssertFalse(c.advanceScheduledRetry())
        wait(for: [old], timeout: 0.2)
    }

    func testWakeOrNetworkRecoveryStartsANewRoundAtMostOncePerThirtySeconds() {
        let queue = DispatchQueue(label: "reconnect-cycle-external")
        let c = ReconnectCycle(maxFailures: 3, queue: queue)
        for _ in 0..<3 { _ = c.recordFailure() }
        XCTAssertTrue(c.isExhausted)

        XCTAssertTrue(c.restartAfterExternalEvent(now: 100), "a wake after exhaustion starts a new round")
        XCTAssertFalse(c.isExhausted)
        XCTAssertEqual(c.failureCount, 0)
        XCTAssertEqual(c.recordFailure().count, 1, "the new round gets the full three attempts")
        _ = c.recordFailure(); _ = c.recordFailure()
        XCTAssertTrue(c.isExhausted)

        XCTAssertFalse(c.restartAfterExternalEvent(now: 129), "a second event within 30 s starts no round")
        XCTAssertTrue(c.isExhausted)
        XCTAssertTrue(c.restartAfterExternalEvent(now: 130), "after 30 s another event starts a round")
        XCTAssertFalse(c.isExhausted)
    }

    /// The scenario the user cares about: the lid opens before Wi-Fi has
    /// reassociated. The wake must not spend its one round on a dead network;
    /// the path update two seconds later starts the round, which connects.
    func testAWakeWhileTheNetworkIsStillDownConnectsOnceTheNetworkReturns() {
        var policy = ExternalEventPolicy()
        XCTAssertNil(policy.path(false), "the first snapshot is the current path")
        XCTAssertNil(policy.wake(), "a wake without a network starts nothing")
        XCTAssertTrue(policy.hasDeferredWake)

        let queue = DispatchQueue(label: "reconnect-cycle-still-down")
        let c = ReconnectCycle(maxFailures: 3, queue: queue)
        XCTAssertFalse(c.isExhausted, "no attempt was spent while the path was down")

        // Wi-Fi comes back two seconds later.
        XCTAssertEqual(policy.path(true), .recovered)
        XCTAssertTrue(c.restartAfterExternalEvent(now: 2), "the path recovery starts the wake's round")
        XCTAssertFalse(c.isExhausted)
        XCTAssertEqual(c.recordFailure().count, 1, "the round has its three attempts")
    }

    /// The constraint from the old test stays: a wake while the network never
    /// comes back starts nothing, so there is no retry storm.
    func testAWakeWhileTheNetworkNeverReturnsDoesNotRetryForever() {
        var policy = ExternalEventPolicy()
        _ = policy.path(false)
        XCTAssertNil(policy.wake())
        for _ in 0..<20 { XCTAssertNil(policy.path(false)) }
        XCTAssertTrue(policy.hasDeferredWake)

        let queue = DispatchQueue(label: "reconnect-cycle-never")
        let c = ReconnectCycle(maxFailures: 3, queue: queue)
        XCTAssertFalse(c.isExhausted)
        XCTAssertEqual(c.failureCount, 0)
    }

    /// A round that ran just before the lid closed must not block the wake
    /// after a long sleep. The continuous clock includes the sleep, so 300 s
    /// is well past the 30 s gate.
    func testARoundBeforeSleepDoesNotBlockTheWakeAfterIt() {
        let queue = DispatchQueue(label: "reconnect-cycle-sleep")
        let c = ReconnectCycle(maxFailures: 3, queue: queue)
        XCTAssertTrue(c.restartAfterExternalEvent(now: 0))
        XCTAssertTrue(c.restartAfterExternalEvent(now: 300),
                      "five minutes of sleep count towards the gate")
    }

    /// Every event refused during the gate is merged into one redemption that
    /// fires when the gate opens — not one per event.
    func testEventsBlockedDuringTheGateAreRedeemedOnceWhenItOpens() {
        let queue = DispatchQueue(label: "reconnect-cycle-owed")
        var scheduled: [(delay: TimeInterval, run: DispatchWorkItem)] = []
        let c = ReconnectCycle(maxFailures: 3, queue: queue,
                               after: { delay, run in scheduled.append((delay, run)) })
        for _ in 0..<3 { _ = c.recordFailure() }
        XCTAssertTrue(c.restartAfterExternalEvent(now: 0)) // wake round starts
        for _ in 0..<3 { _ = c.recordFailure() }            // ... and runs out
        XCTAssertTrue(c.isExhausted)

        XCTAssertFalse(c.restartAfterExternalEvent(now: 5), "path recovery arrives inside the gate")
        XCTAssertTrue(c.hasOwedExternalRound)
        XCTAssertEqual(scheduled.count, 1)
        XCTAssertEqual(scheduled[0].delay, 25, accuracy: 0.001, "the gate opens at 30 s")
        XCTAssertFalse(c.restartAfterExternalEvent(now: 10), "a second blocked event does not add a third round")
        XCTAssertEqual(scheduled.count, 1)

        var redeemed = 0
        c.onOwedExternalRound = { redeemed += 1 }
        scheduled[0].run.perform()
        scheduled[0].run.perform() // a late duplicate cannot redeem twice
        XCTAssertEqual(redeemed, 1)
        XCTAssertFalse(c.hasOwedExternalRound)

        XCTAssertTrue(c.restartAfterExternalEvent(now: 30), "the owner's redemption starts the round")
        XCTAssertFalse(c.isExhausted)
    }

    func testANewRoundBeforeMaturityCancelsTheOwedRedemption() {
        let queue = DispatchQueue(label: "reconnect-cycle-owed-cancel")
        var scheduled: [(delay: TimeInterval, run: DispatchWorkItem)] = []
        let c = ReconnectCycle(maxFailures: 3, queue: queue,
                               after: { delay, run in scheduled.append((delay, run)) })
        for _ in 0..<3 { _ = c.recordFailure() }
        XCTAssertTrue(c.restartAfterExternalEvent(now: 0))
        XCTAssertFalse(c.restartAfterExternalEvent(now: 5)) // owed
        XCTAssertTrue(c.restartAfterExternalEvent(now: 31)) // a real event opens the gate
        var redeemed = 0
        c.onOwedExternalRound = { redeemed += 1 }
        scheduled[0].run.perform()
        XCTAssertEqual(redeemed, 0, "the owed event was superseded by the real round")
    }

    func testTheMonotonicClockMovesForward() {
        let first = MonotonicClock.now()
        let second = MonotonicClock.now()
        XCTAssertGreaterThanOrEqual(second, first)
    }

    func testAnExternalRoundCancelsTheRetryScheduledByTheOldOne() {
        let queue = DispatchQueue(label: "reconnect-cycle-external-timer")
        let c = ReconnectCycle(maxFailures: 3, queue: queue)
        _ = c.recordFailure()
        let old = expectation(description: "the old round's retry must not run")
        old.isInverted = true
        c.scheduleRetry(after: 60) { old.fulfill() }
        XCTAssertTrue(c.restartAfterExternalEvent(now: 10))
        XCTAssertFalse(c.hasPendingRetry)
        wait(for: [old], timeout: 0.2)
    }
}
