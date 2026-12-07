import Foundation
#if canImport(Darwin)
import Darwin
#elseif canImport(Glibc)
import Glibc
#endif

/// Local tunnel ports. All of these do a syscall; call them off the main thread.
public enum Ports {
    public static let range = 34300..<35000

    /// Whether 127.0.0.1:port can be bound right now. SO_REUSEADDR matches
    /// what the tunnel's listeners do (allowLocalEndpointReuse), so a port whose
    /// last connection sits in TIME_WAIT counts as free and the host keeps its
    /// port (and its page origin).
    public static func isFree(_ port: Int) -> Bool { bind(port) != nil }

    /// The first free port in `range` not in `taken`, else any free ephemeral port not in `taken`.
    public static func pick(excluding taken: [Int]) -> Int {
        let excluded = Set(taken)
        for port in range where !excluded.contains(port) && isFree(port) {
            return port
        }
        for _ in 0..<64 {
            guard let port = bind(0), port > 0 else { return 0 }
            if !excluded.contains(port) { return port }
        }
        return 0
    }

    /// Binds a TCP socket on 127.0.0.1 and returns the bound port, nil on failure.
    static func bind(_ port: Int) -> Int? {
        guard (0...65535).contains(port) else { return nil }
        #if canImport(Darwin)
        let fd = socket(AF_INET, SOCK_STREAM, 0)
        #else
        let fd = socket(AF_INET, Int32(SOCK_STREAM.rawValue), 0)
        #endif
        guard fd >= 0 else { return nil }
        defer { close(fd) }
        var one: Int32 = 1
        guard setsockopt(fd, SOL_SOCKET, SO_REUSEADDR, &one, socklen_t(MemoryLayout<Int32>.size)) == 0 else { return nil }
        var addr = sockaddr_in()
        #if canImport(Darwin)
        addr.sin_len = UInt8(MemoryLayout<sockaddr_in>.size)
        #endif
        addr.sin_family = sa_family_t(AF_INET)
        addr.sin_port = in_port_t(UInt16(port).bigEndian)
        addr.sin_addr.s_addr = inet_addr("127.0.0.1")
        let size = socklen_t(MemoryLayout<sockaddr_in>.size)
        let bound = withUnsafePointer(to: &addr) {
            $0.withMemoryRebound(to: sockaddr.self, capacity: 1) { sysBind(fd, $0, size) }
        }
        guard bound == 0 else { return nil }
        var out = sockaddr_in()
        var outSize = size
        let named = withUnsafeMutablePointer(to: &out) {
            $0.withMemoryRebound(to: sockaddr.self, capacity: 1) { getsockname(fd, $0, &outSize) }
        }
        guard named == 0 else { return nil }
        return Int(UInt16(bigEndian: out.sin_port))
    }
}

private func sysBind(_ fd: Int32, _ addr: UnsafePointer<sockaddr>, _ len: socklen_t) -> Int32 {
    #if canImport(Darwin)
    return Darwin.bind(fd, addr, len)
    #else
    return Glibc.bind(fd, addr, len)
    #endif
}
