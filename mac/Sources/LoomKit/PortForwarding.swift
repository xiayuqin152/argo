import Foundation

/// Bookkeeping for on-demand loopback forwards to a dev machine. The Tunnel
/// owns the real listeners and connect streams; this type owns only the
/// allocation/reuse/idle policy, so it can be unit-tested on Linux where the
/// Network framework is unavailable.
///
/// A forward is keyed by the remote port. The same remote port always maps to
/// the same local port until it is removed. A forward with no open local
/// connections becomes eligible for reclamation after `idleTimeout`; a forward
/// with a live connection is never reclaimed.
///
/// All access is serialized by the Tunnel's queue. This type does not add its
/// own lock.
public struct ForwardedPort: Equatable, Sendable {
    public let remotePort: Int
    public let localPort: Int
    public var active: Int
    public var lastUsed: Date

    public init(remotePort: Int, localPort: Int, active: Int, lastUsed: Date) {
        self.remotePort = remotePort
        self.localPort = localPort
        self.active = active
        self.lastUsed = lastUsed
    }
}

public final class PortForwardTable: @unchecked Sendable {
    /// How long an unused forward stays open (`.high`: 12 hours; `.eco`: 5 minutes).
    public static let idleTimeout: TimeInterval = PerformanceMode.default.portForwardIdleTimeout
    public static func idleTimeout(for mode: PerformanceMode) -> TimeInterval { mode.portForwardIdleTimeout }

    private struct Entry {
        let localPort: Int
        var active: Int
        var lastUsed: Date
    }

    private var byRemote: [Int: Entry] = [:]
    private let allocate: (Set<Int>) -> Int?
    private let now: () -> Date
    public var idleTimeout: TimeInterval

    /// `allocate` receives every local port already in use by this table and
    /// must return a free loopback port, or nil when none can be bound.
    public init(idleTimeout: TimeInterval = PortForwardTable.idleTimeout,
                now: @escaping () -> Date = Date.init,
                allocate: @escaping (Set<Int>) -> Int?) {
        self.idleTimeout = idleTimeout
        self.now = now
        self.allocate = allocate
    }

    public var isEmpty: Bool { byRemote.isEmpty }

    /// All forwards, ordered by remote port.
    public var entries: [ForwardedPort] {
        byRemote.keys.sorted().compactMap { remote in
            guard let e = byRemote[remote] else { return nil }
            return ForwardedPort(remotePort: remote, localPort: e.localPort, active: e.active, lastUsed: e.lastUsed)
        }
    }

    /// The existing local port for a remote port, if a forward is open.
    public func localPort(for remotePort: Int) -> Int? {
        byRemote[remotePort]?.localPort
    }

    /// Reserves a local port for a remote port. An existing forward is reused
    /// unchanged. Returns nil when no local port can be allocated.
    @discardableResult
    public func reserve(_ remotePort: Int) -> Int? {
        guard remotePort > 0, remotePort <= 65535 else { return nil }
        if let existing = byRemote[remotePort] { return existing.localPort }
        let taken = Set(byRemote.values.map(\.localPort))
        guard let local = allocate(taken), local > 0, local <= 65535, !taken.contains(local) else { return nil }
        byRemote[remotePort] = Entry(localPort: local, active: 0, lastUsed: now())
        return local
    }

    /// A local connection was accepted.
    public func opened(_ remotePort: Int) {
        guard var e = byRemote[remotePort] else { return }
        e.active += 1
        e.lastUsed = now()
        byRemote[remotePort] = e
    }

    /// A local connection ended (including a failed connect attempt).
    public func closed(_ remotePort: Int) {
        guard var e = byRemote[remotePort] else { return }
        if e.active > 0 { e.active -= 1 }
        e.lastUsed = now()
        byRemote[remotePort] = e
    }

    /// Removes one forward and returns its local port.
    @discardableResult
    public func remove(_ remotePort: Int) -> Int? {
        byRemote.removeValue(forKey: remotePort)?.localPort
    }

    /// Removes every forward.
    public func removeAll() {
        byRemote.removeAll()
    }

    /// Removes and returns the idle forwards that should have their listeners
    /// closed. A forward with an open connection is kept.
    @discardableResult
    public func reap() -> [ForwardedPort] {
        let cutoff = now().addingTimeInterval(-idleTimeout)
        var out: [ForwardedPort] = []
        for remote in byRemote.keys.sorted() {
            guard let e = byRemote[remote], e.active == 0, e.lastUsed <= cutoff else { continue }
            byRemote.removeValue(forKey: remote)
            out.append(ForwardedPort(remotePort: remote, localPort: e.localPort, active: 0, lastUsed: e.lastUsed))
        }
        return out
    }
}
