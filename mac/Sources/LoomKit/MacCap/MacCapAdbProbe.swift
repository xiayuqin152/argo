import Foundation
#if canImport(Darwin)
import Darwin
#elseif canImport(Glibc)
import Glibc
#endif

/// Asks the adb server on 127.0.0.1:<port> for its protocol version
/// (`host:version`), without starting one. Blocking; call off the main thread.
public enum MacCapAdbProbe {
    public static func serverVersion(port: Int, timeout: TimeInterval) -> Int? {
        #if canImport(Darwin)
        let fd = socket(AF_INET, SOCK_STREAM, 0)
        #else
        let fd = socket(AF_INET, Int32(SOCK_STREAM.rawValue), 0)
        #endif
        guard fd >= 0 else { return nil }
        defer { close(fd) }
        var tv = timeval()
        tv.tv_sec = .init(Int(timeout))
        tv.tv_usec = .init(Int((timeout - Double(Int(timeout))) * 1_000_000))
        setsockopt(fd, SOL_SOCKET, SO_RCVTIMEO, &tv, socklen_t(MemoryLayout<timeval>.size))
        setsockopt(fd, SOL_SOCKET, SO_SNDTIMEO, &tv, socklen_t(MemoryLayout<timeval>.size))
        #if canImport(Darwin)
        var one: Int32 = 1
        setsockopt(fd, SOL_SOCKET, SO_NOSIGPIPE, &one, socklen_t(MemoryLayout<Int32>.size))
        #endif
        var addr = sockaddr_in()
        #if canImport(Darwin)
        addr.sin_len = UInt8(MemoryLayout<sockaddr_in>.size)
        #endif
        addr.sin_family = sa_family_t(AF_INET)
        addr.sin_port = in_port_t(UInt16(port).bigEndian)
        addr.sin_addr.s_addr = in_addr_t(0x7F00_0001).bigEndian
        let connected = withUnsafePointer(to: &addr) {
            $0.withMemoryRebound(to: sockaddr.self, capacity: 1) { connect(fd, $0, socklen_t(MemoryLayout<sockaddr_in>.size)) }
        }
        guard connected == 0 else { return nil }
        let request = MacCapAdb.request("host:version")
        let sent = request.withUnsafeBytes { buf in send(fd, buf.baseAddress, buf.count, Int32(MSG_NOSIGNAL_FLAG)) }
        guard sent == request.count else { return nil }
        var reply = Data()
        var buf = [UInt8](repeating: 0, count: 64)
        while reply.count < 12 {
            let n = recv(fd, &buf, buf.count, 0)
            if n <= 0 { break }
            reply.append(contentsOf: buf[0..<n])
        }
        return MacCapAdb.parseHostVersion(reply)
    }

    #if canImport(Darwin)
    private static let MSG_NOSIGNAL_FLAG: Int32 = 0
    #else
    private static let MSG_NOSIGNAL_FLAG = Int32(MSG_NOSIGNAL)
    #endif
}
