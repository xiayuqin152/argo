import Foundation
import XCTest
@testable import LoomKit

final class PortForwardingTests: XCTestCase {
    private final class Clock {
        var now = Date(timeIntervalSince1970: 1_000)
    }

    private func makeTable(idle: TimeInterval = 60) -> (PortForwardTable, Clock) {
        let clock = Clock()
        let table = PortForwardTable(idleTimeout: idle, now: { clock.now }, allocate: { taken in
            for port in 40_000...65_535 where !taken.contains(port) { return port }
            return nil
        })
        return (table, clock)
    }

    func testSameRemotePortReusesLocalPort() {
        let (table, _) = makeTable()
        let first = table.reserve(8080)
        XCTAssertNotNil(first)
        XCTAssertEqual(table.reserve(8080), first)
        XCTAssertEqual(table.localPort(for: 8080), first)
        XCTAssertEqual(table.entries.count, 1)
    }

    func testDistinctRemotePortsGetDistinctLocalPorts() {
        let (table, _) = makeTable()
        guard let a = table.reserve(8080), let b = table.reserve(9090) else { return XCTFail("allocation failed") }
        XCTAssertNotEqual(a, b)
        XCTAssertEqual(table.entries.map(\.remotePort), [8080, 9090])
    }

    func testInvalidRemotePortIsRefused() {
        let (table, _) = makeTable()
        XCTAssertNil(table.reserve(0))
        XCTAssertNil(table.reserve(-1))
        XCTAssertNil(table.reserve(70_000))
        XCTAssertTrue(table.isEmpty)
    }

    func testOnlyIdleForwardsAreReclaimed() throws {
        let (table, clock) = makeTable(idle: 60)
        let remote = 8080
        let local = try XCTUnwrap(table.reserve(remote))
        table.opened(remote)
        clock.now.addTimeInterval(120)
        XCTAssertTrue(table.reap().isEmpty, "an open connection must keep the forward")
        table.closed(remote)
        clock.now.addTimeInterval(59)
        XCTAssertTrue(table.reap().isEmpty, "not idle for the full timeout yet")
        clock.now.addTimeInterval(2)
        let reaped = table.reap()
        XCTAssertEqual(reaped.map(\.remotePort), [remote])
        XCTAssertEqual(reaped.first?.localPort, local)
        XCTAssertTrue(table.isEmpty)
    }

    func testReclaimedPortCanBeAllocatedAgain() throws {
        let (table, clock) = makeTable(idle: 10)
        let first = try XCTUnwrap(table.reserve(8080))
        clock.now.addTimeInterval(20)
        XCTAssertEqual(table.reap().map(\.remotePort), [8080])
        let second = try XCTUnwrap(table.reserve(8080))
        XCTAssertEqual(second, first, "the freed local port is allocatable again")
    }

    func testRemoveAndRemoveAll() throws {
        let (table, _) = makeTable()
        let a = try XCTUnwrap(table.reserve(8080))
        _ = try XCTUnwrap(table.reserve(9090))
        XCTAssertEqual(table.remove(8080), a)
        XCTAssertNil(table.localPort(for: 8080))
        XCTAssertEqual(table.entries.map(\.remotePort), [9090])
        table.removeAll()
        XCTAssertTrue(table.isEmpty)
    }

    func testDefaultIdleTimeoutKeepsIdleForwardsAliveForTwelveHours() throws {
        XCTAssertEqual(PortForwardTable.idleTimeout, 12 * 60 * 60)
        let clock = Clock()
        let table = PortForwardTable(now: { clock.now }, allocate: { taken in
            for port in 40_000...65_535 where !taken.contains(port) { return port }
            return nil
        })
        let local = try XCTUnwrap(table.reserve(3000))
        clock.now.addTimeInterval(12 * 60 * 60 - 60)
        XCTAssertTrue(table.reap().isEmpty, "forwarded preview must stay alive well past 5 minutes")
        XCTAssertEqual(table.localPort(for: 3000), local)
        clock.now.addTimeInterval(60)
        let reaped = table.reap()
        XCTAssertEqual(reaped.map(\.remotePort), [3000])
        XCTAssertTrue(table.isEmpty)
    }
}
