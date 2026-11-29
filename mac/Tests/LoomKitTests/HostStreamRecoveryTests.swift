import XCTest
@testable import LoomKit

final class HostStreamRecoveryTests: XCTestCase {
    func testThreeFailuresStopAcrossPassivePauseAndFlappingFrames() {
        let recovery = HostStreamRecovery()
        XCTAssertEqual(recovery.failed().delay, 1)
        for time in [0.0, 1, 10, 29] { recovery.validated(now: time) }
        XCTAssertEqual(recovery.failed().delay, 2, "an initial frame is not a stable connection")
        recovery.pause()
        let last = recovery.failed()
        XCTAssertEqual(last.count, 3)
        XCTAssertNil(last.delay)
        XCTAssertTrue(recovery.isExhausted)
        recovery.pause()
        recovery.validated(now: 1000)
        recovery.validated(now: 1100)
        XCTAssertTrue(recovery.isExhausted, "wake and stale callbacks cannot revive exhaustion")
        let retry = expectation(description: "no fourth connection")
        retry.isInverted = true
        recovery.scheduleRetry(after: 0.01) { retry.fulfill() }
        wait(for: [retry], timeout: 0.1)
        recovery.manualRetry()
        XCTAssertFalse(recovery.isExhausted)
        XCTAssertEqual(recovery.failed().count, 1)
    }

    func testValidatedStableTrafficResetsButTimeSpentPausedDoesNot() {
        let recovery = HostStreamRecovery()
        _ = recovery.failed()
        recovery.validated(now: 10)
        recovery.validated(now: 40)
        XCTAssertEqual(recovery.failed().count, 1)
        recovery.validated(now: 50)
        recovery.pause()
        recovery.validated(now: 500)
        XCTAssertEqual(recovery.failed().count, 2)
        let manualConnection = HostStreamRecovery()
        XCTAssertEqual(manualConnection.failed().count, 1, "manual reconnect creates a fresh host session")
    }

    func testPauseCancelsScheduledRetry() {
        let recovery = HostStreamRecovery()
        _ = recovery.failed()
        let retry = expectation(description: "old connection must not start after stop")
        retry.isInverted = true
        recovery.scheduleRetry(after: 0.01) { retry.fulfill() }
        recovery.pause()
        wait(for: [retry], timeout: 0.1)
    }

    func testAnExhaustedStreamRecoversFromANewControlHello() {
        let recovery = HostStreamRecovery()
        for _ in 0..<3 { _ = recovery.failed() }
        XCTAssertTrue(recovery.isExhausted)
        var restarts = 0
        recovery.onExternalRestart = { restarts += 1 }

        XCTAssertTrue(recovery.restartAfterExternalEvent(now: 100),
                      "the hello of a rebuilt control stream starts a new round")
        XCTAssertFalse(recovery.isExhausted)
        XCTAssertEqual(restarts, 1, "the stream is told to reconnect now")
        XCTAssertEqual(recovery.failed().count, 1, "the new round gets the full three attempts")
    }

    func testAnExhaustedStreamRecoversFromAWakeOrNetworkEvent() {
        let recovery = HostStreamRecovery()
        for _ in 0..<3 { _ = recovery.failed() }
        XCTAssertTrue(recovery.isExhausted)
        var restarts = 0
        recovery.onExternalRestart = { restarts += 1 }

        XCTAssertTrue(recovery.restartAfterExternalEvent(now: 200))
        XCTAssertFalse(recovery.isExhausted)
        XCTAssertEqual(restarts, 1)
        XCTAssertFalse(recovery.restartAfterExternalEvent(now: 220),
                       "two wake events within 30 s start only one round")
        XCTAssertEqual(restarts, 1)
        XCTAssertTrue(recovery.restartAfterExternalEvent(now: 231))
        XCTAssertEqual(restarts, 2)
    }

    func testANewRoundThatFailsStillStopsAndIsNotRetriedWithoutAGap() {
        let recovery = HostStreamRecovery()
        for _ in 0..<3 { _ = recovery.failed() }
        XCTAssertTrue(recovery.restartAfterExternalEvent(now: 0))
        for _ in 0..<3 { _ = recovery.failed() }
        XCTAssertTrue(recovery.isExhausted, "a round started while the host is still down runs out")
        XCTAssertFalse(recovery.restartAfterExternalEvent(now: 10))
        XCTAssertTrue(recovery.isExhausted)
        XCTAssertTrue(recovery.restartAfterExternalEvent(now: 31))
    }

    /// A connected stream needs no action, so a wake/path event must not spend
    /// the 30 s gate on it (G6).
    func testAConnectedStreamDoesNotConsumeTheGate() {
        let recovery = HostStreamRecovery()
        var restarts = 0
        recovery.onExternalRestart = { restarts += 1 }
        recovery.needsRound = { false }
        XCTAssertFalse(recovery.restartAfterExternalEvent(now: 100))
        XCTAssertEqual(restarts, 0)

        recovery.needsRound = { true }
        XCTAssertTrue(recovery.restartAfterExternalEvent(now: 101),
                      "the gate was not consumed by the connected stream")
    }

    /// D53: a control hello resets the shared recovery even when no dependent
    /// is bound yet; the next consumer must be able to start.
    func testAControlHelloResetsEvenWithoutABoundConsumer() {
        let recovery = HostStreamRecovery()
        for _ in 0..<3 { _ = recovery.failed() }
        XCTAssertTrue(recovery.isExhausted)
        recovery.needsRound = { false } // the old consumer was unbound

        XCTAssertTrue(recovery.restartAfterExternalEvent(now: 100, linkRecovered: true))
        XCTAssertFalse(recovery.isExhausted)
    }
}
