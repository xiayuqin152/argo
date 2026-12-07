import Foundation
import XCTest
@testable import LoomKit
#if canImport(Darwin)
import Darwin
#elseif canImport(Glibc)
import Glibc
#endif

final class PortsTests: XCTestCase {
    func testListeningPortIsTaken() throws {
        let (fd, port) = try listen()
        defer { close(fd) }
        XCTAssertFalse(Ports.isFree(port))
        XCTAssertNotEqual(Ports.pick(excluding: []), port)
    }

    /// A port whose last connection is in TIME_WAIT can be bound again by
    /// ssh -L (it uses SO_REUSEADDR), so it must count as free; otherwise the
    /// host moves to another port and its page origin and layout reset.
    func testTimeWaitPortIsFree() throws {
        let (server, port) = try listen()
        let client = try connect(port)
        let conn = accept(server, nil, nil)
        XCTAssertGreaterThanOrEqual(conn, 0)
        // The side that closes first holds TIME_WAIT on the listening port.
        close(conn)
        close(server)
        usleep(100_000)
        close(client)
        usleep(100_000)
        XCTAssertTrue(Ports.isFree(port), "port \(port) in TIME_WAIT should be reusable")
    }

    func testPickSkipsExcluded() {
        let first = Ports.pick(excluding: [])
        XCTAssertTrue(Ports.range.contains(first))
        XCTAssertNotEqual(Ports.pick(excluding: [first]), first)
    }

    func testPickFallbackSkipsExcludedPortsOutsideRange() {
        let allRange = Array(Ports.range)
        let ephemeral = Ports.pick(excluding: allRange)
        XCTAssertGreaterThan(ephemeral, 0)
        XCTAssertFalse(Ports.range.contains(ephemeral))
        let second = Ports.pick(excluding: allRange + [ephemeral])
        XCTAssertGreaterThan(second, 0)
        XCTAssertFalse(Ports.range.contains(second))
        XCTAssertNotEqual(second, ephemeral)
    }

    private func listen() throws -> (Int32, Int) {
        #if canImport(Darwin)
        let fd = socket(AF_INET, SOCK_STREAM, 0)
        #else
        let fd = socket(AF_INET, Int32(SOCK_STREAM.rawValue), 0)
        #endif
        var one: Int32 = 1
        setsockopt(fd, SOL_SOCKET, SO_REUSEADDR, &one, socklen_t(MemoryLayout<Int32>.size))
        var addr = loopback(0)
        let size = socklen_t(MemoryLayout<sockaddr_in>.size)
        guard withUnsafePointer(to: &addr, { $0.withMemoryRebound(to: sockaddr.self, capacity: 1) { sysBind(fd, $0, size) } }) == 0,
              Glibc_listen(fd) == 0 else { throw LoomError.message("listen") }
        var out = sockaddr_in()
        var outSize = size
        _ = withUnsafeMutablePointer(to: &out) { $0.withMemoryRebound(to: sockaddr.self, capacity: 1) { getsockname(fd, $0, &outSize) } }
        return (fd, Int(UInt16(bigEndian: out.sin_port)))
    }

    private func connect(_ port: Int) throws -> Int32 {
        #if canImport(Darwin)
        let fd = socket(AF_INET, SOCK_STREAM, 0)
        #else
        let fd = socket(AF_INET, Int32(SOCK_STREAM.rawValue), 0)
        #endif
        var addr = loopback(port)
        let size = socklen_t(MemoryLayout<sockaddr_in>.size)
        let rc = withUnsafePointer(to: &addr) { $0.withMemoryRebound(to: sockaddr.self, capacity: 1) { sysConnect(fd, $0, size) } }
        guard rc == 0 else { throw LoomError.message("connect") }
        return fd
    }

    private func loopback(_ port: Int) -> sockaddr_in {
        var addr = sockaddr_in()
        #if canImport(Darwin)
        addr.sin_len = UInt8(MemoryLayout<sockaddr_in>.size)
        #endif
        addr.sin_family = sa_family_t(AF_INET)
        addr.sin_port = in_port_t(UInt16(port).bigEndian)
        addr.sin_addr.s_addr = inet_addr("127.0.0.1")
        return addr
    }
}

// Qualified: with AppKit visible (LoomKit imports it), a bare `bind` inside
// an XCTestCase (an NSObject) resolves to NSObject.bind(_:to:withKeyPath:options:).
func sysBind(_ fd: Int32, _ addr: UnsafePointer<sockaddr>, _ len: socklen_t) -> Int32 {
    #if canImport(Darwin)
    return Darwin.bind(fd, addr, len)
    #else
    return Glibc.bind(fd, addr, len)
    #endif
}

private func Glibc_listen(_ fd: Int32) -> Int32 {
    #if canImport(Darwin)
    return Darwin.listen(fd, 4)
    #else
    return Glibc.listen(fd, 4)
    #endif
}

private func sysConnect(_ fd: Int32, _ addr: UnsafePointer<sockaddr>, _ len: socklen_t) -> Int32 {
    #if canImport(Darwin)
    return Darwin.connect(fd, addr, len)
    #else
    return Glibc.connect(fd, addr, len)
    #endif
}
