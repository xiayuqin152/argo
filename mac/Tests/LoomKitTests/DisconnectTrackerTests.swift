import Foundation
import XCTest
@testable import LoomKit

/// UD-08: the Mac's record of its last drop, as the next hello carries it.
final class DisconnectTrackerTests: XCTestCase {
    /// Seconds on both clocks; `awake` lags `wall` by the sleep so far.
    private func at(_ wall: TimeInterval, slept: TimeInterval = 0) -> DisconnectTracker.Instant {
        .init(wall: wall, awake: wall - slept, unixMs: 1_762_400_000_000 + Int64(wall * 1000))
    }

    private enum Step {
        case connected(TimeInterval), alive(TimeInterval), path(TimeInterval, slept: TimeInterval = 0)
        case drop(DisconnectTracker.Cause, TimeInterval, slept: TimeInterval = 0)
    }

    private func run(_ steps: [Step]) -> DisconnectTracker {
        let t = DisconnectTracker()
        for s in steps {
            switch s {
            case .connected(let w): t.connected(at(w))
            case .alive(let w): t.alive(at(w))
            case .path(let w, let slept): t.pathChanged(at(w, slept: slept))
            case .drop(let c, let w, let slept): t.dropped(c, detail: "x", at(w, slept: slept))
            }
        }
        return t
    }

    func testReasonAndDurationPerKindOfDrop() throws {
        let cases: [(String, [Step], reportAt: DisconnectTracker.Instant, reason: String, offline: Int64, slept: Int64)] = [
            // Lid closed for ~30 min; the heartbeat timer notices after wake.
            ("sleep, then timeout", [.connected(100), .drop(.heartbeatTimeout, 1900, slept: 1770)], at(1903, slept: 1770),
             "sleep", 1_803_000, 1_770_000),
            ("Wi-Fi switch, probe fails", [.connected(100), .path(101), .drop(.probeTimeout, 104)], at(110), "network", 10_000, 0),
            ("path update right after the error", [.connected(100), .drop(.networkError, 110), .path(113)], at(115), "network", 5_000, 0),
            ("path update much later", [.connected(100), .drop(.networkError, 110), .path(120)], at(125), "network_error", 15_000, 0),
            ("a path change the link survived", [.connected(90), .path(99), .alive(100), .drop(.serverClosed, 110)], at(111),
             "server_closed", 1_000, 0),
            // Awake at the drop, asleep for an hour after: the cause stays.
            ("sleep only after the drop", [.connected(100), .drop(.networkError, 105)], at(3705, slept: 3600),
             "network_error", 3_600_000, 3_600_000),
        ]
        for c in cases {
            let r = try XCTUnwrap(run(c.1).report(c.reportAt), c.0)
            XCTAssertEqual(r.reason, c.reason, c.0)
            XCTAssertEqual(r.offlineMs, c.offline, c.0)
            XCTAssertEqual(r.sleptMs, c.slept, c.0)
        }
    }

    /// Only a stream the gateway said hello on drops, and the failed attempts
    /// of the same outage do not replace its first drop.
    func testOnlyTheFirstDropAfterAHelloCounts() throws {
        XCTAssertNil(run([.drop(.networkError, 10)]).report(at(20)), "a first connect that failed is not a drop")
        let t = run([.connected(100), .drop(.probeTimeout, 110), .drop(.networkError, 112), .drop(.localStop, 113)])
        let r = try XCTUnwrap(t.report(at(120)))
        XCTAssertEqual(r.cause, "probe_timeout")
        XCTAssertEqual(r.at, at(110).unixMs)
    }

    /// The control carrying the record dies before the gateway answered the
    /// ping behind it: the next hello sends the same drop again, longer; a
    /// pong for another record clears nothing.
    func testRecordRepeatsUntilAHelloWithItWasAnswered() throws {
        let t = run([.connected(100), .drop(.serverClosed, 110)])
        let first = try XCTUnwrap(t.report(at(111)))
        t.connected(at(111))
        t.dropped(.networkError, detail: "y", at(112))
        let again = try XCTUnwrap(t.report(at(130)))
        XCTAssertEqual(again.at, first.at)
        XCTAssertEqual(again.cause, "server_closed")
        XCTAssertEqual(again.offlineMs, 20_000)
        t.delivered(first.at + 1)
        XCTAssertNotNil(t.report(at(131)))
        t.delivered(first.at)
        XCTAssertNil(t.report(at(132)))
        t.connected(at(132))
        t.dropped(.manual, detail: "", at(140))
        XCTAssertEqual(t.report(at(141))?.reason, "manual", "the next outage is recorded afresh")
    }

    /// The hello's shape is the one internal/gateway's test sends (shared
    /// fixture); an owed-nothing hello has no lastDisconnect member, like A2's.
    func testHelloCarriesTheRecord() throws {
        let fixture = try Data(contentsOf: URL(fileURLWithPath: #filePath).deletingLastPathComponent()
            .appendingPathComponent("Fixtures/hello-last-disconnect.json"))
        let report = DisconnectTracker.Report(at: 1_762_400_000_000, offlineMs: 1_803_000, sleptMs: 1_770_000,
                                              reason: "sleep", cause: "heartbeat_timeout", detail: "心跳超时：35 秒没有收到远程的消息")
        let object = { (d: Data) in try JSONSerialization.jsonObject(with: d) as? NSDictionary }
        XCTAssertEqual(try object(ControlMessage.clientHello(version: "2.0", lastDisconnect: report)), try object(fixture))
        XCTAssertNil(try object(ControlMessage.clientHello(version: "2.0"))?["lastDisconnect"])
    }

    /// Tunnel.swift is compiled out on Linux: pin each call into the tracker.
    func testTunnelFeedsTheTracker() throws {
        let src = try LoomSource.read("Tunnel.swift", target: "LoomKit")
        let read = try LoomSource.slice(src, from: "private func readControl", to: "private func drainControl")
        XCTAssertTrue(read.contains("drops.alive("), "every inbound line keeps the link alive")
        XCTAssertTrue(read.contains("cause: error == nil ? .serverClosed : .networkError"))
        let up = try LoomSource.slice(src, from: "private func controlUp", to: "private func readControl")
        XCTAssertTrue(up.contains("clientHello(version: version, lastDisconnect: owed)") && up.contains("dropAck = (sendPing(), owed.at)"))
        let handle = try LoomSource.slice(src, from: "private func handle(", to: "private func send(")
        XCTAssertTrue(handle.contains("drops.connected(") && handle.contains("drops.delivered(ack.at)"))
        let down = try LoomSource.slice(src, from: "private func controlDown", to: "if error.isFatal")
        XCTAssertTrue(down.contains("drops.dropped(cause"), "recorded before a fatal error halts")
        let beat = try LoomSource.slice(src, from: "private func beat(", to: "private func dropControl")
        XCTAssertTrue(beat.contains("cause: .heartbeatTimeout"))
        let probe = try LoomSource.slice(src, from: "private func probeNow", to: "// MARK: Wake and network changes")
        XCTAssertTrue(probe.contains("cause: .probeTimeout"))
        XCTAssertTrue(try LoomSource.slice(src, from: "public func restart()", to: "public func probe()").contains("drops.dropped(.manual"))
        XCTAssertTrue(try LoomSource.slice(src, from: "private func shutDown", to: "private func notify").contains("drops.dropped(.localStop"))
        XCTAssertTrue(try LoomSource.slice(src, from: "private func watchNetwork", to: "monitor.start(").contains("drops.pathChanged("))
        XCTAssertTrue(try LoomSource.read("HostSession.swift").contains("disconnects: core.transportDrops"),
                      "replacement tunnels share the host's record")
    }
}
