import Foundation

/// The SOCKS5 server side (RFC 1928) that browser tabs use to reach the web
/// through the dev machine (api.md v1.14 `connect`, replacing `ssh -D`).
/// Only CONNECT without authentication: the listener is on 127.0.0.1 only,
/// like the `ssh -D` it replaces.
public enum Socks5 {
    public enum Reply: UInt8, Sendable {
        case succeeded = 0
        case generalFailure = 1
        case notAllowed = 2
        case hostUnreachable = 4
        case connectionRefused = 5
        case commandNotSupported = 7
        case addressTypeNotSupported = 8
    }

    public enum Parse<T: Equatable>: Equatable {
        case needMore
        /// The client is not speaking SOCKS5 we support; answer with the
        /// given bytes (may be empty) and close.
        case invalid(Data)
        case done(T, consumed: Int)
    }

    /// The method-selection message. Done means "no authentication" was
    /// offered; the answer to send is `methodAccepted`.
    public static func parseGreeting(_ data: Data) -> Parse<Bool> {
        let b = [UInt8](data.prefix(257))
        guard b.count >= 2 else { return b.first.map { $0 == 5 } == false ? .invalid(Data()) : .needMore }
        guard b[0] == 5 else { return .invalid(Data()) }
        let n = Int(b[1])
        guard n > 0 else { return .invalid(methodRejected) }
        guard b.count >= 2 + n else { return .needMore }
        return b[2..<(2 + n)].contains(0) ? .done(true, consumed: 2 + n) : .invalid(methodRejected)
    }

    public static let methodAccepted = Data([5, 0])
    public static let methodRejected = Data([5, 0xFF])

    public struct Request: Equatable, Sendable {
        public var host: String
        public var port: Int
    }

    /// The CONNECT request after the greeting.
    public static func parseRequest(_ data: Data) -> Parse<Request> {
        let b = [UInt8](data.prefix(262))
        guard b.count >= 4 else { return .needMore }
        guard b[0] == 5, b[2] == 0 else { return .invalid(Data()) }
        guard b[1] == 1 else { return .invalid(reply(.commandNotSupported)) }
        var host: String
        var i: Int
        switch b[3] {
        case 1:
            guard b.count >= 10 else { return .needMore }
            host = b[4..<8].map(String.init).joined(separator: ".")
            i = 8
        case 3:
            guard b.count >= 5 else { return .needMore }
            let len = Int(b[4])
            guard len > 0 else { return .invalid(reply(.hostUnreachable)) }
            guard b.count >= 5 + len + 2 else { return .needMore }
            guard let name = String(bytes: b[5..<(5 + len)], encoding: .ascii),
                  name.range(of: #"^[A-Za-z0-9._-]+\z"#, options: .regularExpression) != nil else {
                return .invalid(reply(.hostUnreachable))
            }
            host = name
            i = 5 + len
        case 4:
            guard b.count >= 22 else { return .needMore }
            host = stride(from: 4, to: 20, by: 2).map { String(format: "%x", UInt16(b[$0]) << 8 | UInt16(b[$0 + 1])) }.joined(separator: ":")
            i = 20
        default:
            return .invalid(reply(.addressTypeNotSupported))
        }
        let port = Int(b[i]) << 8 | Int(b[i + 1])
        guard port > 0 else { return .invalid(reply(.hostUnreachable)) }
        return .done(Request(host: host, port: port), consumed: i + 2)
    }

    /// A reply with an unspecified bound address (0.0.0.0:0).
    public static func reply(_ code: Reply) -> Data {
        Data([5, code.rawValue, 0, 1, 0, 0, 0, 0, 0, 0])
    }

    /// The SOCKS reply for a gateway `connect` that failed.
    public static func reply(for error: GatewayError) -> Reply {
        switch error {
        case .refused: return .connectionRefused
        case .unreachable: return .hostUnreachable
        case .rejected: return .notAllowed
        default: return .generalFailure
        }
    }
}
