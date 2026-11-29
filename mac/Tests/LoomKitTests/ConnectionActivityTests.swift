import Foundation
import XCTest
@testable import LoomKit

/// MAC-03: the App Nap activity is held exactly while a link is live, and the
/// heartbeat cadence log tells a late timer from system sleep.
final class ConnectionActivityTests: XCTestCase {
    func testActivityIsHeldOnlyWhileALinkIsLive() {
        var begun = 0, ended: [Int] = []
        let activity = ConnectionActivity<Int>(begin: { begun += 1; return begun }, end: { ended.append($0) })
        XCTAssertFalse(activity.update(live: false), "no link: nothing to release")
        XCTAssertTrue(activity.update(live: true))
        XCTAssertFalse(activity.update(live: true), "a second live host does not begin a second activity")
        XCTAssertEqual(begun, 1)
        XCTAssertTrue(activity.isHeld)
        XCTAssertTrue(activity.update(live: false), "the last link going down releases it")
        XCTAssertEqual(ended, [1])
        XCTAssertFalse(activity.isHeld)
        XCTAssertFalse(activity.update(live: false))
        XCTAssertTrue(activity.update(live: true), "a recovered link takes a fresh activity")
        XCTAssertEqual(begun, 2)
    }

    // BG1-16: the reconnect itself (backoff, stream opens, health wait) also
    // runs on timers, so a host that is retrying keeps the activity.
    func testHostsThatAreLiveOrReconnectingHoldTheActivity() {
        let cases: [(HostSessionState, Bool)] = [
            (.online, true), (.connecting(attempt: 1, max: 3), true), (.reconnecting(attempt: 2, max: 3), true),
            (.idle, false), (.reconnectStopped(attempt: 3, max: 3), false), (.failed(reason: "x"), false),
            (.needsPairing(reason: "x"), false), (.deferred(reason: "x"), false), (.stopped, false),
        ]
        for (state, want) in cases { XCTAssertEqual(state.holdsConnectionActivity, want, "\(state)") }
    }

    func testOnTimeBeatsOnlyProduceThePeriodicSummary() {
        var cadence = HeartbeatCadence()
        XCTAssertEqual(cadence.beat(wall: 0, awake: 0), [], "the first tick is the origin")
        var reports: [HeartbeatCadence.Report] = []
        for i in 1...HeartbeatCadence.summaryEvery {
            reports += cadence.beat(wall: Double(i) * 15.2, awake: Double(i) * 15.2)
        }
        XCTAssertEqual(reports.count, 1)
        guard case .summary(let beats, let maxGap, let maxAwake, let late) = reports[0] else { return XCTFail("\(reports)") }
        XCTAssertEqual(beats, HeartbeatCadence.summaryEvery)
        XCTAssertEqual(maxGap, 15.2, accuracy: 0.001)
        XCTAssertEqual(maxAwake, 15.2, accuracy: 0.001)
        XCTAssertEqual(late, 0)
    }

    func testALateTickIsReportedAndToldApartFromSleep() {
        var cadence = HeartbeatCadence()
        _ = cadence.beat(wall: 100, awake: 50)
        // Awake the whole time, timer 32 s late: App Nap / coalescing.
        XCTAssertEqual(cadence.beat(wall: 147, awake: 97), [.late(gap: 47, awakeGap: 47)])
        // Ten minutes of lid-closed sleep: long on the wall, short awake.
        XCTAssertEqual(cadence.beat(wall: 760, awake: 99), [.late(gap: 613, awakeGap: 2)])
        XCTAssertEqual(cadence.beat(wall: 775, awake: 114), [])

        let nap = HeartbeatCadence.line(.late(gap: 47, awakeGap: 47), label: "transport-abcd")
        XCTAssertTrue(nap.contains("47.0s") && nap.contains("醒着时定时器被推迟"), nap)
        let sleep = HeartbeatCadence.line(.late(gap: 613, awakeGap: 2), label: "transport-abcd")
        XCTAssertTrue(sleep.contains("系统睡眠"), sleep)
        XCTAssertTrue(sleep.hasPrefix("Argo 心跳[transport-abcd]"), sleep)
    }

    func testTheSummaryCountsLateTicksAndStartsOver() {
        var cadence = HeartbeatCadence()
        _ = cadence.beat(wall: 0, awake: 0)
        var t = 0.0
        var last: [HeartbeatCadence.Report] = []
        for i in 1...HeartbeatCadence.summaryEvery {
            t += i == 3 ? 30 : 15
            last = cadence.beat(wall: t, awake: t)
        }
        XCTAssertEqual(last, [.summary(beats: HeartbeatCadence.summaryEvery, maxGap: 30, maxAwakeGap: 30, late: 1)])
        t += 15
        XCTAssertEqual(cadence.beat(wall: t, awake: t), [], "the next window starts empty")
    }

    // MARK: wiring (AppKit and Network.framework code is not compiled on Linux)

    private func read(_ relative: String) throws -> String {
        let mac = URL(fileURLWithPath: #filePath).deletingLastPathComponent().deletingLastPathComponent().deletingLastPathComponent()
        return try String(contentsOf: mac.appendingPathComponent(relative), encoding: .utf8)
    }

    func testTheAppHoldsTheActivityForLiveRemoteLinksWithoutBlockingSleep() throws {
        let center = try read("Sources/Loom/HostSessionCenter.swift")
        XCTAssertTrue(center.contains("options: .userInitiatedAllowingIdleSystemSleep"), "App Nap opt-out that still lets the Mac sleep")
        XCTAssertFalse(center.contains(".idleSystemSleepDisabled"), "MAC-03: never keep the Mac awake")
        let publish = try LoomSource.slice(center, from: "private func publish()", to: "\n    }\n")
        XCTAssertTrue(publish.contains("napActivity.update(live: remoteSessions.contains { $0.state.holdsConnectionActivity })"),
                      "every session change re-evaluates the hold:\n\(publish)")
    }

    func testEveryHeartbeatTickIsMeasuredFromAFreshOrigin() throws {
        let tunnel = try read("Sources/LoomKit/Tunnel.swift")
        let up = try LoomSource.slice(tunnel, from: "private func controlUp(", to: "guard drainControl(g)")
        XCTAssertTrue(up.contains("cadence = HeartbeatCadence()"), "a new control starts a new origin")
        let beat = try LoomSource.slice(tunnel, from: "private func beat(_ g: Int)", to: "sendPing()")
        XCTAssertTrue(beat.contains("cadence.beat(wall: MonotonicClock.now(), awake: Self.awakeNow())"), beat)
        XCTAssertTrue(beat.contains("NSLog"), beat)
    }
}
