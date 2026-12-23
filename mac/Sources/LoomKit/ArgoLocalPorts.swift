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

    public struct Reservation: Equatable, Sendable {
        public let port: Int
        public let token: UUID

        public init(port: Int, token: UUID) {
            self.port = port
            self.token = token
        }
    }

    private struct PendingEntry {
        let owner: Owner
        let token: UUID
    }

    public static let shared = ArgoLocalPorts()

    private let lock = NSLock()
    private var owners: [Int: Owner] = [:]
    private var saved: [Int: Owner] = [:]
    private var pending: [Int: PendingEntry] = [:]

    public init() {}

    /// Atomically picks and reserves a free local loopback port for `owner`
    /// while connection startup is in flight. Probes sockets outside the lock
    /// and retries on concurrent reservation contention.
    public func reserve(preferred: Int = 0, owner: Owner, excluding: Set<Int> = []) -> Reservation? {
        var tried = excluding
        for _ in 0..<64 {
            lock.lock()
            let blocked = blockedPortsLocked(for: owner.host, excluding: tried)
            lock.unlock()

            let candidate: Int
            if (1...65535).contains(preferred), !blocked.contains(preferred), Ports.isFree(preferred) {
                candidate = preferred
            } else {
                var avoid = blocked
                if preferred > 0 { avoid.insert(preferred) }
                candidate = Ports.pick(excluding: Array(avoid))
            }
            guard (1...65535).contains(candidate) else { return nil }

            lock.lock()
            if canReserveLocked(candidate, for: owner.host, excluding: excluding) {
                let token = UUID()
                pending[candidate] = PendingEntry(owner: owner, token: token)
                lock.unlock()
                return Reservation(port: candidate, token: token)
            }
            lock.unlock()
            tried.insert(candidate)
        }
        return nil
    }

    /// Atomically reserves a specific local loopback port for `owner` without
    /// probing socket availability (used when upgrading or restarting an
    /// existing local daemon that may still be bound before `stop()`).
    public func reserveExact(_ port: Int, owner: Owner, excluding: Set<Int> = []) -> Reservation? {
        guard (1...65535).contains(port) else { return nil }
        lock.lock(); defer { lock.unlock() }
        guard canReserveLocked(port, for: owner.host, excluding: excluding) else { return nil }
        let token = UUID()
        pending[port] = PendingEntry(owner: owner, token: token)
        return Reservation(port: port, token: token)
    }

    /// Releases an in-flight reservation if it still matches `token`.
    public func releaseReservation(_ port: Int, token: UUID) {
        lock.lock(); defer { lock.unlock() }
        if pending[port]?.token == token { pending[port] = nil }
    }

    /// Records that `owner` listens on port. It fails, changing nothing, when
    /// another host holds the port (listening, saved, or pending).
    @discardableResult
    public func claim(_ port: Int, _ owner: Owner) -> Bool {
        guard (1...65535).contains(port) else { return false }
        lock.lock(); defer { lock.unlock() }
        for held in [owners[port], saved[port], pending[port]?.owner] {
            if let held, held.host != owner.host { return false }
        }
        owners[port] = owner
        if pending[port]?.owner.host == owner.host { pending[port] = nil }
        return true
    }

    /// Deduplicates legacy cross-host (and same-host) saved port collisions,
    /// keeping the local host first and then earlier hosts in order, and
    /// zeroing colliding saved ports on later hosts.
    @discardableResult
    public static func deduplicateSavedPorts(_ hosts: inout [LoomHost]) -> Bool {
        var seen: Set<Int> = []
        var changed = false
        let order = hosts.indices.filter { hosts[$0].isLocal } + hosts.indices.filter { !hosts[$0].isLocal }
        for i in order {
            if hosts[i].localPort > 0 {
                if seen.contains(hosts[i].localPort) {
                    hosts[i].localPort = 0
                    changed = true
                } else {
                    seen.insert(hosts[i].localPort)
                }
            }
            if hosts[i].socksPort > 0 {
                if seen.contains(hosts[i].socksPort) {
                    hosts[i].socksPort = 0
                    changed = true
                } else {
                    seen.insert(hosts[i].socksPort)
                }
            }
        }
        return changed
    }

    /// Reconciles `hosts` so a verified live local daemon on `port` owns that
    /// saved port, clearing stale conflicting saved ports on any other host not
    /// actively listening on `port`.
    @discardableResult
    public func reconcileLocalSavedPort(_ port: Int, for id: UUID, in hosts: inout [LoomHost]) -> Bool {
        guard (1...65535).contains(port),
              let index = hosts.firstIndex(where: { $0.id == id }),
              hosts[index].isLocal else { return false }
        var updated = hosts
        for i in updated.indices where updated[i].id != id {
            guard updated[i].localPort == port || updated[i].socksPort == port else { continue }
            if listening(host: updated[i].id).contains(where: { $0.port == port }) {
                return false
            }
            if updated[i].localPort == port { updated[i].localPort = 0 }
            if updated[i].socksPort == port { updated[i].socksPort = 0 }
        }
        updated[index].localPort = port
        updated[index].socksPort = 0
        hosts = updated
        return true
    }

    /// Replaces the saved hosts' tunnel ports (the host list changed).
    public func setSavedHosts(_ hosts: [LoomHost]) {
        var next: [Int: Owner] = [:]
        let order = hosts.filter(\.isLocal) + hosts.filter { !$0.isLocal }
        for host in order {
            if host.localPort > 0, next[host.localPort] == nil {
                next[host.localPort] = Owner(host: host.id, hostName: host.name, service: host.isLocal ? "本地运行时 Argo" : "页面隧道")
            }
            if host.socksPort > 0, next[host.socksPort] == nil {
                next[host.socksPort] = Owner(host: host.id, hostName: host.name, service: "SOCKS 出网")
            }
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
        pending = pending.filter { $0.value.owner.host != host }
    }

    /// Who holds port: a saved host's tunnel first, then what listens now, then
    /// an in-flight startup reservation.
    public func owner(of port: Int) -> Owner? {
        lock.lock(); defer { lock.unlock() }
        return saved[port] ?? owners[port] ?? pending[port]?.owner
    }

    /// All ports currently claimed, saved, or reserved in flight by any host.
    public func reservedPorts() -> Set<Int> {
        lock.lock(); defer { lock.unlock() }
        return Set(owners.keys).union(saved.keys).union(pending.keys)
    }

    private func blockedPortsLocked(for host: UUID, excluding: Set<Int>) -> Set<Int> {
        var out = excluding
        for (port, owner) in owners where owner.host != host { out.insert(port) }
        for (port, owner) in saved where owner.host != host { out.insert(port) }
        for port in pending.keys { out.insert(port) }
        return out
    }

    private func canReserveLocked(_ port: Int, for host: UUID, excluding: Set<Int>) -> Bool {
        guard !excluding.contains(port), pending[port] == nil else { return false }
        if let held = owners[port], held.host != host { return false }
        if let held = saved[port], held.host != host { return false }
        return true
    }

    /// Only live listeners, excluding merely reserved/saved ports.
    public func listening(host: UUID) -> [(port: Int, owner: Owner)] {
        lock.lock(); defer { lock.unlock() }
        return owners.filter { $0.value.host == host }.map { (port: $0.key, owner: $0.value) }.sorted { $0.port < $1.port }
    }

    /// The refusal for a channel of `channelHost` that would reach `target`,
    /// or nil. Every loopback spelling reaches the same port, so only the port
    /// counts; a unix socket target is never an Argo port.
    ///
    /// When `forToMacChannel` is provided, a live listener owned by the exact
    /// same `(channelHost, channel)` (with no saved tunnel entry and no
    /// in-flight reservation on the port) is exempt so idempotent to-mac
    /// re-open/restore does not refuse its own active port.
    public func refusal(target: ChannelTarget, channelHost: UUID, forToMacChannel channel: String? = nil) -> MacCapError? {
        guard target.unixPath == nil else { return nil }
        let owner: Owner?
        lock.lock()
        if let savedOwner = saved[target.port] {
            owner = savedOwner
        } else if let liveOwner = owners[target.port] {
            if let channel, liveOwner.host == channelHost, liveOwner.channel == channel {
                owner = pending[target.port]?.owner
            } else {
                owner = liveOwner
            }
        } else {
            owner = pending[target.port]?.owner
        }
        lock.unlock()
        guard let owner else { return nil }
        let whose = owner.host == channelHost ? "本主机" : "主机"
        return MacCapError(.denied, "通道目标是\(whose) \(owner.hostName) 的隧道（Argo 在本地 127.0.0.1:\(target.port) 上的\(owner.service)），已拒绝")
    }
}
