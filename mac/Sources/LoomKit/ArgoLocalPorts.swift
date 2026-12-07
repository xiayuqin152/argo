import Foundation

/// The loopback ports Argo itself listens on in this Mac, and for which host
/// (BG85-01): each connected host's page tunnel and SOCKS egress, its port
/// forwards and to-mac listeners, and the local runtime's loomd. A from-mac
/// channel of one host must never land on one of them: host A would get host
/// B's network (B's SOCKS dials anything from B), or a loop into itself.
/// The one-switch policy opens channels without a card, so this is checked
/// where channels open and again for every connection.
///
/// Two tables (BG107-01): `saved` is every saved host's page tunnel and
/// SOCKS port, the authority on those (set from the host list, never by a
/// channel); `owners` holds what is listening now (forwards, to-mac
/// listeners, the local runtime, and the tunnels again). A claim never takes
/// a port another host holds in either table, and a release only drops the
/// caller's own entry, so no channel can free another host's port.
///
/// Thread-safe: tunnels claim and release from their own queues.
public final class ArgoLocalPorts: @unchecked Sendable {
    public struct Owner: Equatable, Sendable {
        public let host: UUID
        public let hostName: String
        public let service: String
        public let channel: String?
        public let remotePort: Int?

        public init(host: UUID, hostName: String, service: String, channel: String? = nil, remotePort: Int? = nil) {
            self.host = host
            self.hostName = hostName
            self.service = service
            self.channel = channel
            self.remotePort = remotePort
        }
    }

    public static let shared = ArgoLocalPorts()

    private let lock = NSLock()
    private var owners: [Int: Owner] = [:]
    private var saved: [Int: Owner] = [:]

    public init() {}

    /// Records that `owner` listens on port. It fails, changing nothing, when
    /// another host holds the port (listening or saved).
    @discardableResult
    public func claim(_ port: Int, _ owner: Owner) -> Bool {
        guard (1...65535).contains(port) else { return false }
        lock.lock(); defer { lock.unlock() }
        for held in [owners[port], saved[port]] {
            if let held, held.host != owner.host { return false }
        }
        owners[port] = owner
        return true
    }

    /// Replaces the saved hosts' tunnel ports (the host list changed).
    public func setSavedHosts(_ hosts: [LoomHost]) {
        var next: [Int: Owner] = [:]
        for host in hosts {
            if host.localPort > 0 { next[host.localPort] = Owner(host: host.id, hostName: host.name, service: "页面隧道") }
            if host.socksPort > 0 { next[host.socksPort] = Owner(host: host.id, hostName: host.name, service: "SOCKS 出网") }
        }
        lock.lock(); defer { lock.unlock() }
        saved = next
    }

    /// Releases port if host still owns it (another host may have taken it since).
    public func release(_ port: Int, host: UUID) {
        lock.lock(); defer { lock.unlock() }
        if owners[port]?.host == host { owners[port] = nil }
    }

    public func releaseAll(host: UUID) {
        lock.lock(); defer { lock.unlock() }
        owners = owners.filter { $0.value.host != host }
    }

    /// Who holds port: a saved host's tunnel first, then what listens now.
    public func owner(of port: Int) -> Owner? {
        lock.lock(); defer { lock.unlock() }
        return saved[port] ?? owners[port]
    }

    /// All ports currently claimed or saved by any host.
    public func reservedPorts() -> Set<Int> {
        lock.lock(); defer { lock.unlock() }
        return Set(owners.keys).union(saved.keys)
    }

    /// Only live listeners, excluding merely reserved/saved ports.
    public func listening(host: UUID) -> [(port: Int, owner: Owner)] {
        lock.lock(); defer { lock.unlock() }
        return owners.filter { $0.value.host == host }.map { (port: $0.key, owner: $0.value) }.sorted { $0.port < $1.port }
    }

    /// The refusal for a channel of `channelHost` that would reach `target`,
    /// or nil. Every loopback spelling reaches the same port, so only the port
    /// counts; a unix socket target is never an Argo port.
    public func refusal(target: ChannelTarget, channelHost: UUID) -> MacCapError? {
        guard target.unixPath == nil, let owner = owner(of: target.port) else { return nil }
        let whose = owner.host == channelHost ? "本主机" : "主机"
        return MacCapError(.denied, "通道目标是\(whose) \(owner.hostName) 的隧道（Argo 在本地 127.0.0.1:\(target.port) 上的\(owner.service)），已拒绝")
    }
}
