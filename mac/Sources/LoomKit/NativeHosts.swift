import Foundation

/// The state of one host as the single window's page shows it (web/js/hosts-model.js
/// reads exactly these strings). The page lists every saved host, so each one needs a
/// state the user can act on, not just "open" or "closed".
public enum NativeHostState: String, Sendable {
    /// A connection pass is running.
    case connecting
    /// Usable: the tunnel is up and the desktop router has its route.
    case online
    /// Not tried yet: connecting would ask the user something (locked keychain).
    case deferred
    /// Dropped, or failed in a way a retry may fix; `attempt/max` say how far the
    /// automatic recovery is.
    case offline
    /// The U049 budget is spent: only a click on reconnect starts another cycle.
    case stopped
    /// Certificate changed or the credential was refused: pairing again is the fix.
    case needsPairing = "needs-pairing"
    /// D64: the loomd is below this Argo's minimum protocol; only an upgrade helps.
    case needsUpgrade = "needs-upgrade"
}

/// One saved host for the page's `loom:native` "hosts" push.
public struct NativeHostRow: Equatable, Sendable {
    public let id: UUID
    public var name: String
    public var kind: HostSessionKind
    public var state: NativeHostState
    /// Why the host is in this state, when the shell knows (empty otherwise).
    public var message: String
    public var attempt: Int
    public var max: Int
    /// What the settings page shows next to the name; empty for the local host.
    public var address: String
    /// Whether this host's browser egress is actually going through the dev
    /// machine (BrowserEgress), not what the saved switch says. The page opens
    /// a dev machine's `localhost` in the Argo browser only when this is true
    /// (N1/R1): with direct egress that URL would reach this Mac's port.
    public var browserViaDevMachine: Bool

    public init(id: UUID, name: String, kind: HostSessionKind, state: NativeHostState,
                message: String = "", attempt: Int = 0, max: Int = HostSessionLimits.maxTransportFailures,
                address: String = "", browserViaDevMachine: Bool = false) {
        self.id = id
        self.name = name
        self.kind = kind
        self.state = state
        self.message = message
        self.attempt = Swift.max(0, attempt)
        self.max = Swift.max(1, max)
        self.address = address
        self.browserViaDevMachine = browserViaDevMachine
    }

    var json: [String: Any] {
        [
            "id": id.uuidString.lowercased(),
            "name": name,
            "kind": kind.rawValue,
            "state": state.rawValue,
            "message": message,
            "attempt": attempt,
            "max": max,
            "address": address,
            "browserViaDevMachine": browserViaDevMachine,
        ]
    }
}

public enum NativeHostProjection {
    /// The row for one session. `routeFault` is why the desktop router cannot reach
    /// an online remote host (the router refused its registration, or the
    /// registration connection gave up): the host is then not usable, and the page
    /// must say so instead of showing a healthy dot.
    public static func row(id: UUID, name: String, kind: HostSessionKind, address: String,
                           state: HostSessionState, detail: String?, routeFault: String?,
                           browserViaDevMachine: Bool = false) -> NativeHostRow {
        func make(_ state: NativeHostState, message: String = "", attempt: Int = 0,
                  max: Int = HostSessionLimits.maxTransportFailures) -> NativeHostRow {
            NativeHostRow(id: id, name: name, kind: kind, state: state, message: message,
                          attempt: attempt, max: max, address: address,
                          browserViaDevMachine: browserViaDevMachine)
        }
        switch state {
        case .online:
            if kind == .remote, let routeFault, !routeFault.isEmpty {
                return make(.offline, message: "登记到本地路由失败：\(routeFault)")
            }
            return make(.online)
        case .idle:
            return make(.connecting)
        case .connecting(let attempt, let max):
            return make(.connecting, message: detail ?? "", attempt: attempt, max: max)
        case .reconnecting(let attempt, let max):
            return make(.offline, message: detail ?? "", attempt: attempt, max: max)
        case .reconnectStopped(let attempt, let max):
            return make(.stopped, message: detail ?? "", attempt: attempt, max: max)
        case .failed(let reason):
            return make(.offline, message: reason)
        case .needsPairing(let reason):
            return make(.needsPairing, message: reason)
        case .needsUpgrade(let reason):
            return make(.needsUpgrade, message: reason)
        case .deferred(let reason):
            return make(.deferred, message: reason)
        case .stopped:
            return make(.offline)
        }
    }
}

/// What the shell remembers of one host's link for a page that loads later
/// (`window.loomNative.links[hostID]`).
public struct NativeLinkSnapshot: Equatable, Sendable {
    public let hostID: UUID
    public var state: LinkState
    public var attempt: Int?
    public var max: Int
    public var exhausted: Bool
    public var message: String?
    public var rtt: Int?

    public init(hostID: UUID, state: LinkState, attempt: Int? = nil,
                max: Int = HostSessionLimits.maxTransportFailures, exhausted: Bool = false,
                message: String? = nil, rtt: Int? = nil) {
        self.hostID = hostID
        self.state = state
        self.attempt = attempt
        self.max = max
        self.exhausted = exhausted
        self.message = message
        self.rtt = rtt
    }

    var json: [String: Any] {
        var out: [String: Any] = ["connection": state.rawValue, "max": Swift.max(1, max), "exhausted": exhausted]
        if let attempt { out["attempt"] = Swift.max(0, attempt) }
        if let message, !message.isEmpty { out["message"] = message }
        if let rtt { out["rtt"] = Swift.max(0, rtt) }
        return out
    }
}

/// Which saved host a page message is about. The page tags every message with the
/// host its current workspace lives on; the shell answers for exactly that host. A
/// message without a tag, or with one the shell does not know, belongs to no host
/// and is dropped: it is never given to the local host instead.
public enum HostRoute {
    public static func target(_ raw: Any?, known: Set<UUID>) -> UUID? {
        guard let text = raw as? String, let id = UUID(uuidString: text), known.contains(id) else { return nil }
        return id
    }
}
