import XCTest
@testable import LoomKit

final class ExternalEventPolicyTests: XCTestCase {
    func testAWakeWhileTheNetworkIsDownIsHeldUntilThePathComesBack() {
        var policy = ExternalEventPolicy()
        XCTAssertNil(policy.path(false), "the first snapshot is not a change")
        XCTAssertNil(policy.wake(), "a wake without a network must not start a round")
        XCTAssertTrue(policy.hasDeferredWake)
        XCTAssertNil(policy.path(false))
        XCTAssertEqual(policy.path(true), .recovered,
                       "the path returning is the wake's one round")
        XCTAssertFalse(policy.hasDeferredWake)
        XCTAssertEqual(policy.path(true), .pathChanged,
                       "a following satisfied update is only a probe")
    }

    func testAWakeWithANetworkStartsARecoveryAtOnce() {
        var policy = ExternalEventPolicy()
        XCTAssertNil(policy.path(true))
        XCTAssertEqual(policy.wake(), .recovered)
    }

    func testAPathThatStaysSatisfiedOnlyAsksForAProbe() {
        var policy = ExternalEventPolicy()
        _ = policy.path(true)
        XCTAssertEqual(policy.path(true), .pathChanged,
                       "a Wi-Fi/VPN switch probes the control stream but starts no round")
        XCTAssertEqual(policy.path(true), .pathChanged)
    }

    func testANetworkThatComesBackWithoutAWakeStillStartsARound() {
        var policy = ExternalEventPolicy()
        _ = policy.path(false)
        XCTAssertEqual(policy.path(true), .recovered)
    }

    func testAnUnavailablePathUpdateDoesNothing() {
        var policy = ExternalEventPolicy()
        _ = policy.path(true)
        XCTAssertNil(policy.path(false))
        XCTAssertNil(policy.path(false))
    }

    func testAMonitorThatAlreadySeesADeadPathCanDeferTheWake() {
        var policy = ExternalEventPolicy()
        policy.deferWake()
        XCTAssertTrue(policy.hasDeferredWake)
        XCTAssertEqual(policy.path(true), .recovered,
                       "the deferred wake is merged into the path recovery")
    }

    /// H4: the wake grace expires while the live path is still down. The wake
    /// must stay deferred for the path's false→true update, not burn a round.
    func testTheWakeGraceExpiryDefersWhenThePathIsStillUnavailable() {
        var policy = ExternalEventPolicy()
        XCTAssertNil(policy.wakeGraceExpired(pathSatisfied: false))
        XCTAssertTrue(policy.hasDeferredWake)
        XCTAssertEqual(policy.path(true), .recovered,
                       "the deferred wake is redeemed by the path recovery")
    }

    func testTheWakeGraceExpiryStartsSinceThePathIsAvailable() {
        var policy = ExternalEventPolicy()
        XCTAssertEqual(policy.wakeGraceExpired(pathSatisfied: true), .recovered)
        XCTAssertFalse(policy.hasDeferredWake)
    }

    func testAnAlreadyDeferredWakeIsNotRedeemedAtGraceExpiry() {
        var policy = ExternalEventPolicy()
        policy.deferWake()
        XCTAssertNil(policy.wakeGraceExpired(pathSatisfied: true),
                     "a path update already deferred it; only false→true redeems")
    }
}
