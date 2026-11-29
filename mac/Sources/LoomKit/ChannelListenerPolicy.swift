import Foundation

/// Listener choices shared by Network.framework and the portable regression
/// tests. A retry never enables address reuse or changes the chosen port.
public struct ChannelListenerPlan: Sendable {
    public let spec: MacCapChannelSpec

    public init(_ spec: MacCapChannelSpec) throws {
        try spec.validate()
        guard spec.kind == .toMac else { throw MacCapError.usage("只有 to-mac 通道有 Mac 监听") }
        self.spec = spec
    }

    public var requestedPort: Int { spec.listenPort == -1 ? 0 : spec.listenPort }
    public var address: String { requestedPort == 0 ? "Mac 自动分配端口" : "Mac 127.0.0.1:\(requestedPort)" }
    public var targetHost: String {
        if spec.target.isEmpty { return "127.0.0.1" }
        // validate() has checked this host:port before any listener is created.
        return URL(string: "tcp://" + spec.target)!.host!.trimmingCharacters(in: CharacterSet(charactersIn: "[]"))
    }
    public func resolved(boundPort: Int) throws -> MacCapChannelSpec {
        guard (1...65535).contains(boundPort), requestedPort == 0 || requestedPort == boundPort,
              requestedPort != 0 || boundPort >= 1024 else { throw MacCapError(.failed, "Mac 返回的监听端口无效") }
        return spec.localPort == nil ? spec : spec.resolvingLocalPort(boundPort)
    }
}

/// Only a port this very channel recently closed can receive EADDRINUSE
/// retries. A busy foreign port fails on the first attempt, still exclusively.
public struct ChannelListenerRetry: Sendable {
    public static let window: TimeInterval = 35
    public static let interval: TimeInterval = 1
    private struct Closed: Sendable { let name: String; let at: TimeInterval }
    private var closed: [Int: Closed] = [:]
    public init() {}

    public mutating func didClose(name: String, port: Int, now: TimeInterval) {
        closed = closed.filter { now - $0.value.at <= Self.window }
        closed[port] = Closed(name: name, at: now)
    }
    public mutating func didBind(port: Int) { closed[port] = nil }
    public func delay(name: String, port: Int, addressInUse: Bool, now: TimeInterval) -> TimeInterval? {
        guard addressInUse, let last = closed[port], last.name == name,
              now >= last.at, now - last.at + Self.interval <= Self.window else { return nil }
        return Self.interval
    }
    public static func restoreDelay(error: MacCapError, elapsed: TimeInterval) -> TimeInterval? {
        guard elapsed >= 0, elapsed + interval <= window else { return nil }
        switch error.code {
        case .failed, .timeout, .unavailable: return interval
        default: return nil
        }
    }
}

extension MacCapChannelSpec {
    /// Labels are daemon-owned presentation, outside the exact forwarding
    /// intent the Mac has authorized. Changing them cannot revoke that intent.
    public static func == (lhs: Self, rhs: Self) -> Bool {
        lhs.name == rhs.name && lhs.kind == rhs.kind && lhs.target == rhs.target && lhs.port == rhs.port &&
            lhs.serial == rhs.serial && lhs.tcp == rhs.tcp && lhs.localPort == rhs.localPort
    }

    public func completedAuditTarget(_ result: [String: Any]) throws -> String {
        guard kind == .toMac else { return auditTarget }
        guard let raw = result["localPort"], let port = MacCapJSON.int(raw), (1...65535).contains(port),
              listenPort == -1 || listenPort == port else { throw MacCapError(.failed, "Mac 未返回实际监听端口，无法记录审计") }
        return resolvingLocalPort(port).auditTarget
    }
}
