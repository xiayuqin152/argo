import Foundation

/// Which runtime a saved host points at. The local runtime is an app-owned
/// loomd on this Mac; a remote host reaches its own loomd through a tunnel.
public enum HostSessionKind: String, Codable, Sendable {
    case local
    case remote
}

/// U049: one host may fail an automatic recovery three times (including the
/// first attempt) before it stops until an explicit manual reconnect.
public enum HostSessionLimits {
    public static let maxTransportFailures = 3
}

/// The connection state of one host. This is platform-neutral so the same
/// budget and state rules are testable on Linux; the AppKit shell owns the
/// concrete Tunnel, BrowserHost and capability connections.
public enum HostSessionState: Equatable, Sendable {
    case idle
    /// A connection task is running. `attempt` is 1-based and `max` is the
    /// U049 budget of this host, not a window-level counter.
    case connecting(attempt: Int, max: Int)
    case online
    /// The link dropped and an automatic retry is scheduled or running.
    case reconnecting(attempt: Int, max: Int)
    /// The automatic budget is exhausted. Only a manual reconnect resets it.
    case reconnectStopped(attempt: Int, max: Int)
    /// A known failure that a retry may recover from.
    case failed(reason: String)
    /// Certificate changed or the device credential was refused.
    case needsPairing(reason: String)
    /// The host's page protocol needs an update on the host before reconnecting.
    case needsUpgrade(reason: String)
    /// Launch did not try this host because that would have asked the user
    /// something (a locked keychain). It costs no failure of the U049 budget.
    case deferred(reason: String)
    /// The host was removed from the app, or the app is quitting.
    case stopped
}

/// What a window must do when it attaches to an existing session. Reopening a
/// window is never a budget reset: only a manual reconnect or a stable link is.
public enum HostSessionAttach: Equatable, Sendable {
    /// Nothing is running (first attach, a one-off failure, or a pairing
    /// error the user may since have fixed): start a connection pass, which
    /// keeps the U049 budget as it is.
    case connect
    /// The session is online: load the page with its live credential.
    case loadPage
    /// A connection pass or automatic recovery is already running.
    case follow
    /// The U049 budget is exhausted: show why and wait for a manual reconnect.
    case unavailable
}

/// One host's desired registration at the local desktop router. The bearer is
/// the host's HTTP token and never leaves the native registration connection;
/// it is intentionally absent from the public host directory.
public struct DesktopHostRegistration: Equatable, Sendable {
    public let hostID: UUID
    public let kind: HostSessionKind
    public let name: String
    /// Literal `127.0.0.1:port`; the server rejects URLs and other addresses.
    public let endpoint: String
    public let bearer: String
    public let capabilities: [String]

    public init(hostID: UUID, kind: HostSessionKind, name: String,
                endpoint: String, bearer: String, capabilities: [String]) {
        self.hostID = hostID
        self.kind = kind
        self.name = name
        self.endpoint = endpoint
        self.bearer = bearer
        self.capabilities = capabilities
    }
}

/// Events a session reports to the app-level registration owner. The owner
/// serializes them through `DesktopRegistrar`; a session never opens the
/// registration WebSocket itself.
public enum DesktopRegistrationEvent: Equatable, Sendable {
    case online(DesktopHostRegistration)
    case offline(UUID)
    case unregister(UUID)
}

public enum DesktopRegistrationCommand: Equatable, Sendable {
    case register(DesktopHostRegistration)
    case offline(UUID)
    case unregister(UUID)

    public var hostID: UUID {
        switch self {
        case .register(let r): return r.hostID
        case .offline(let id), .unregister(let id): return id
        }
    }
}

/// Writes the exact native registration messages. `requestID` is optional in
/// the Go contract; the app assigns one per message so replies can be matched.
public enum DesktopRegistrationWire {
    public static func message(_ command: DesktopRegistrationCommand,
                               requestID: String? = nil) -> Data {
        var object: [String: Any] = ["hostID": command.hostID.uuidString.lowercased()]
        if let requestID { object["requestID"] = requestID }
        switch command {
        case .register(let r):
            object["op"] = "register"
            object["name"] = r.name
            object["kind"] = r.kind.rawValue
            object["endpoint"] = r.endpoint
            object["bearer"] = r.bearer
            object["capabilities"] = r.capabilities
        case .offline:
            object["op"] = "offline"
        case .unregister:
            object["op"] = "unregister"
        }
        return (try? JSONSerialization.data(withJSONObject: object, options: [.sortedKeys]))
            ?? Data("{}".utf8)
    }
}

/// Owns the ordered desired registrations and turns session events into the
/// commands the native WebSocket sends. The local host must be declared first;
/// a remote that becomes online earlier is remembered and registered as soon
/// as the local declaration exists. Reopening the registration connection
/// replays the local declaration and every online remote, because the server
/// deliberately forgets all routes when that connection drops.
@MainActor
public final class DesktopRegistrar {
    private var local: DesktopHostRegistration?
    private var remotes: [UUID: DesktopHostRegistration] = [:]
    private var remoteOrder: [UUID] = []
    /// Hosts the server currently knows on this connection, including ones
    /// that are offline. `offline` keeps the directory entry, so removing such
    /// a host must still send `unregister`.
    private var known: Set<UUID> = []
    private var sequence = 0

    public init() {}

    public var localRegistration: DesktopHostRegistration? { local }
    public var remoteRegistrations: [DesktopHostRegistration] {
        remoteOrder.compactMap { remotes[$0] }
    }

    /// Applies one session event. The returned commands are in wire order.
    public func apply(_ event: DesktopRegistrationEvent) -> [DesktopRegistrationCommand] {
        switch event {
        case .online(let registration):
            known.insert(registration.hostID)
            if registration.kind == .local {
                local = registration
                // A remote seen before the local declaration can now be sent.
                var out: [DesktopRegistrationCommand] = [.register(registration)]
                for id in remoteOrder {
                    if let remote = remotes[id] { out.append(.register(remote)) }
                }
                return out
            }
            if remotes[registration.hostID] == nil { remoteOrder.append(registration.hostID) }
            remotes[registration.hostID] = registration
            guard local != nil else { return [] }
            return [.register(registration)]
        case .offline(let id):
            if local?.hostID == id {
                local = nil
                return [.offline(id)]
            }
            let wasKnown = known.contains(id)
            remotes.removeValue(forKey: id)
            remoteOrder.removeAll { $0 == id }
            return wasKnown ? [.offline(id)] : []
        case .unregister(let id):
            if local?.hostID == id {
                local = nil
                known.remove(id)
                return [.unregister(id)]
            }
            let wasKnown = known.remove(id) != nil
            remotes.removeValue(forKey: id)
            remoteOrder.removeAll { $0 == id }
            return wasKnown ? [.unregister(id)] : []
        }
    }

    /// The native registration connection opened. The server has no routes
    /// yet, so replay the local declaration first and then every online remote
    /// in the order the user connected them.
    public func connectionOpened() -> [DesktopRegistrationCommand] {
        // A fresh connection starts with no routes on the server.
        known = []
        guard let local else { return [] }
        known.insert(local.hostID)
        var out: [DesktopRegistrationCommand] = [.register(local)]
        for id in remoteOrder {
            guard let remote = remotes[id] else { continue }
            known.insert(id)
            out.append(.register(remote))
        }
        return out
    }

    /// Used by the app to drop a saved host that no longer exists. Unlike an
    /// offline event, this removes the entry from the desired set.
    public func forget(_ id: UUID) -> [DesktopRegistrationCommand] {
        apply(.unregister(id))
    }

    public func nextRequestID() -> String {
        sequence += 1
        return "r\(sequence)"
    }
}

/// Lifecycle and U049 budgets for one host. The class is deliberately free of
/// AppKit and Network so its rules run on Linux; the app wrapper passes the
/// same `transportBudget` into every replacement Tunnel, which is what keeps
/// the budget across window rebuilds, page reloads and port changes.
@MainActor
public final class HostSessionCore {
    public let hostID: UUID
    public let kind: HostSessionKind
    /// Serial queue shared with the concrete Tunnel's recovery cycle.
    public let transportQueue: DispatchQueue
    public let transportBudget: ReconnectCycle
    /// UD-08: the last drop of this host's control stream, owed to the next hello.
    public let transportDrops = DisconnectTracker()
    public let browserRecovery: BrowserReconnectPolicy
    public let macRecovery: HostStreamRecovery
    public let attentionRecovery: HostStreamRecovery

    public private(set) var name: String
    public private(set) var state: HostSessionState = .idle
    /// Whether the current `.failed` state is a network/timeout failure that a
    /// recovered network may fix; see `canStartExternalRound`.
    public private(set) var failedRetryable = false
    public private(set) var link: LinkState = .unknown
    /// For the local runtime this is the app-owned loomd's port, which no
    /// host's from-mac channel may reach (BG85-01); a remote host's page port
    /// is claimed by its Tunnel.
    public private(set) var localPort: Int? {
        didSet {
            guard kind == .local, oldValue != localPort else { return }
            if let old = oldValue { ArgoLocalPorts.shared.release(old, host: hostID) }
            if let port = localPort { ArgoLocalPorts.shared.claim(port, .init(host: hostID, hostName: name, service: "本地运行时 Argo")) }
        }
    }
    public private(set) var token: String?
    public private(set) var rtt: Int?
    public private(set) var capabilities: [String] = []
    public private(set) var localWatch = LocalRuntimeWatchState()
    /// The registration this host currently wants, or nil while offline.
    public private(set) var registration: DesktopHostRegistration?

    /// Called on every observable change. The app wrapper updates its window
    /// and the menu bar; tests inspect state directly.
    public var onChange: (() -> Void)?
    /// Called when this host's desired registration changes. The app-level
    /// registration owner funnels it through `DesktopRegistrar`.
    public var onRegistration: ((DesktopRegistrationEvent) -> Void)?

    public init(hostID: UUID, kind: HostSessionKind, name: String,
                cycleScheduler: ((TimeInterval, DispatchWorkItem) -> Void)? = nil) {
        self.hostID = hostID
        self.kind = kind
        self.name = name
        let queue = DispatchQueue(label: "loom.host-session.\(hostID.uuidString.lowercased())", qos: .userInitiated)
        let hostTag = String(hostID.uuidString.prefix(8)).lowercased()
        self.transportQueue = queue
        self.transportBudget = ReconnectCycle(maxFailures: HostSessionLimits.maxTransportFailures,
                                              queue: queue,
                                              label: "transport-\(hostTag)",
                                              after: cycleScheduler)
        self.browserRecovery = BrowserReconnectPolicy()
        self.macRecovery = HostStreamRecovery(label: "maccap-\(hostTag)")
        self.attentionRecovery = HostStreamRecovery(label: "attention-\(hostTag)")
        // A blocked wake/network event matures on the transport queue; the app
        // starts the round on the main actor.
        transportBudget.onOwedExternalRound = { [weak self] in
            Task { @MainActor in self?.onOwedExternalRound?() }
        }
    }

    /// The app starts a transport round for an event that was refused by the
    /// 30 s gate and has now matured.
    public var onOwedExternalRound: (() -> Void)?

    /// Label used by the transport cycle's recovery log lines; the host tag
    /// keeps multiple hosts distinguishable without leaking a credential.
    public var transportCycleLabel: String { transportBudget.label }

    /// Whether an edit or re-pair changed how this remote host connects and
    /// therefore requires tearing down any live transport or in-flight connect
    /// pass. Name, update-provider, saved ports and browser-egress-only edits
    /// do not require a transport reconnect here.
    public nonisolated static func requiresReconnectForConfigChange(
        previous: LoomHost,
        current: LoomHost,
        credentialsRotated: Bool = false
    ) -> Bool {
        guard !previous.isLocal, !current.isLocal else { return false }
        if credentialsRotated { return true }
        return previous.transport != current.transport
            || previous.address != current.address
            || previous.gatewayPort != current.gatewayPort
            || previous.fingerprint != current.fingerprint
            || previous.deviceID != current.deviceID
    }

    public func updateName(_ name: String) {
        guard self.name != name else { return }
        self.name = name
        if let registration, registration.name != name {
            let updated = DesktopHostRegistration(
                hostID: registration.hostID, kind: registration.kind, name: name,
                endpoint: registration.endpoint, bearer: registration.bearer,
                capabilities: registration.capabilities)
            self.registration = updated
            if state == .online { onRegistration?(.online(updated)) }
        }
        onChange?()
    }

    /// The Tunnel advances this cycle on `transportQueue`; the main actor reads
    /// and resets it through the same queue so the two never race.
    private var budget: (failures: Int, max: Int, exhausted: Bool) {
        transportQueue.sync {
            (transportBudget.failureCount, transportBudget.maxFailures, transportBudget.isExhausted)
        }
    }

    /// True while the U049 budget cannot open another automatic attempt.
    public var isExhausted: Bool { budget.exhausted }

    public func attachAction() -> HostSessionAttach {
        switch state {
        case .idle, .stopped, .failed, .needsPairing, .needsUpgrade, .deferred: return .connect
        case .online: return .loadPage
        case .connecting, .reconnecting: return .follow
        case .reconnectStopped: return .unavailable
        }
    }

    // The local watch has the same 3/3 rule as a remote transport, but its
    // generation is owned here so a window rebuild cannot restart it.
    public var localWatchGeneration: Int { localWatch.generation }
    public var localWatchFailures: Int { localWatch.failures }
    public var localWatchExhausted: Bool { localWatch.exhausted }

    @discardableResult
    public func beginLocalWatch() -> Int { localWatch.begin() }

    public func stopLocalWatch() { localWatch.stop() }

    public func isCurrentLocalWatch(_ generation: Int) -> Bool {
        localWatch.isCurrent(generation)
    }

    /// The local runtime's last start failed (`runLocal` is the only place a local
    /// session reads `.failed`; the router's failure keeps the state online), so
    /// Argo runs no loomd for this host.
    public var notRunning: Bool {
        guard kind == .local, case .failed = state else { return false }
        return true
    }

    /// The menu-bar projection of the host's real state.
    public var menuStatus: MenuBarHostStatus {
        switch state {
        case .online: return .connected
        case .connecting: return .connecting
        case .reconnecting(let attempt, let max): return .reconnecting(attempt: attempt, max: max)
        case .reconnectStopped(let attempt, let max):
            return .reconnectStopped(attempt: attempt, max: max)
        case .needsPairing: return .needsPairing
        case .deferred: return .deferred
        case .failed(let reason), .needsUpgrade(let reason): return .failed(reason: reason)
        case .idle, .stopped: return .offline
        }
    }

    /// The menu-bar state once the desktop router is considered. An online host
    /// the router cannot reach reads as failed: a healthy dot for a host the
    /// desktop cannot route would hide the fault. `registrationStopped` is the
    /// reason the registration connection gave up (local host only, since every
    /// remote is routed through it); `rejection` is the router's refusal of
    /// this host's last registration.
    public func routedMenuStatus(registrationStopped: String?, rejection: String?) -> MenuBarHostStatus {
        if state == .online {
            if kind == .local, let registrationStopped { return .failed(reason: registrationStopped) }
            if let rejection { return .failed(reason: "登记到本地路由失败：\(rejection)") }
        }
        return menuStatus
    }

    /// Application launch, before any window exists. Returns true when the
    /// connection pass should start now; the other outcomes record why none does
    /// and never ask the user anything.
    public func launch(_ outcome: HostLaunchOutcome) -> Bool {
        switch outcome {
        case .connect:
            return true
        case .needsPairing(let reason):
            connectFailed(reason: reason, pairingRequired: true)
            return false
        case .deferred(let reason):
            state = .deferred(reason: reason)
            onChange?()
            return false
        }
    }

    /// Starts a connection pass. Manual reconnect resets every budget; a wake
    /// or network round resets only the transport budget first and then calls
    /// this with `manual: false`. Reopening a window or reloading the page
    /// also uses `manual: false` and therefore keeps an exhausted cycle.
    @discardableResult
    public func beginConnect(manual: Bool) -> Bool {
        if manual {
            resetBudgets()
        } else if isExhausted {
            return false
        }
        link = .unknown
        token = nil
        failedRetryable = false
        let budget = self.budget
        state = .connecting(attempt: Swift.max(1, budget.failures + 1), max: budget.max)
        onChange?()
        return true
    }

    /// The only reset paths: an explicit user reconnect, or (inside Tunnel)
    /// a link that stayed healthy for 30 seconds.
    public func resetBudgets() {
        transportQueue.sync { transportBudget.resetForManualReconnect() }
        browserRecovery.manualRetry()
        macRecovery.manualRetry()
        attentionRecovery.manualRetry()
        localWatch.manualRetry()
    }

    /// Wake or network recovery: the transport may start a new round at most
    /// once per 30 s. Returns true when this event started one. A refused event
    /// is remembered by the cycle and matures instead of being lost.
    @discardableResult
    public func restartTransportAfterExternalEvent(
        now: TimeInterval = MonotonicClock.now()
    ) -> Bool {
        transportQueue.sync { transportBudget.restartAfterExternalEvent(now: now) }
    }

    /// Wake, network recovery (`linkRecovered == false`) or a new control hello
    /// (`true`): the notification and Mac capability streams may each start a
    /// new round under their own 30 s gate. A hello also resets a stream that
    /// is between consumers, because the tunnel is up and the next dependent
    /// is about to be bound (D53).
    public func restartStreamsAfterExternalEvent(
        now: TimeInterval = MonotonicClock.now(),
        linkRecovered: Bool = false
    ) {
        macRecovery.restartAfterExternalEvent(now: now, linkRecovered: linkRecovered)
        attentionRecovery.restartAfterExternalEvent(now: now, linkRecovered: linkRecovered)
    }

    public func transportStarting(attempt: Int, max: Int) {
        link = .unknown
        let attempt = Swift.max(1, attempt), max = Swift.max(1, max)
        // Attempt 1 is the first connection; later attempts are the automatic
        // recovery the menu describes as 「连接中断 · 自动重连中」.
        state = attempt > 1 ? .reconnecting(attempt: attempt, max: max)
                            : .connecting(attempt: attempt, max: max)
        onChange?()
    }

    /// The tunnel's control stream said hello and a fresh HTTP token is known.
    /// A new port or token replaces the old registration but never resets the
    /// U049 budget.
    public func transportOnline(port: Int, token: String, capabilities: [String]) {
        localPort = port
        self.token = token
        self.capabilities = capabilities
        link = .live
        state = .online
        let registration = DesktopHostRegistration(
            hostID: hostID, kind: kind, name: name,
            endpoint: "127.0.0.1:\(port)", bearer: token, capabilities: capabilities)
        self.registration = registration
        onRegistration?(.online(registration))
        onChange?()
    }

    /// Local runtime readiness. The local desktop endpoint is the same port
    /// the app-owned loomd serves; the server verifies it against its own
    /// listening address and token.
    public func localOnline(port: Int, token: String, capabilities: [String]) {
        localPort = port
        self.token = token
        self.capabilities = capabilities
        link = .live
        state = .online
        let registration = DesktopHostRegistration(
            hostID: hostID, kind: .local, name: name,
            endpoint: "127.0.0.1:\(port)", bearer: token, capabilities: capabilities)
        self.registration = registration
        onRegistration?(.online(registration))
        onChange?()
    }

    /// A transport drop before the budget is exhausted: the host stays saved
    /// and the router keeps an offline entry until the next register.
    public func transportExited(message: String, attempt: Int, max: Int) {
        // The HTTP token belongs to the daemon, not to one gateway control
        // stream; an automatic reconnect keeps it so the host can be declared
        // again as soon as the new hello arrives. Exhaustion/halt clears it.
        link = .unknown
        state = .reconnecting(attempt: Swift.max(1, attempt), max: Swift.max(1, max))
        markOffline()
    }

    public func transportExhausted(message: String, attempt: Int, max: Int) {
        localPort = nil
        token = nil
        link = .unknown
        state = .reconnectStopped(attempt: Swift.max(1, attempt), max: Swift.max(1, max))
        markOffline()
    }

    /// Certificate change or refused credential: only repairing the pairing
    /// can recover. A non-fatal halt is a retryable failure only when the
    /// caller says so (network/timeout); local-port and credential problems
    /// need the user.
    public func transportHalted(reason: String, pairingRequired: Bool, retryable: Bool = false) {
        localPort = nil
        token = nil
        link = .unknown
        failedRetryable = !pairingRequired && retryable
        state = pairingRequired ? .needsPairing(reason: reason) : .failed(reason: reason)
        markOffline()
    }

    /// D64: the host answered, but its loomd is too old to be used. Like a
    /// pairing problem it needs the user, so it costs no automatic attempt.
    public func needsUpgrade(reason: String) {
        localPort = nil
        token = nil
        link = .unknown
        failedRetryable = false
        state = .needsUpgrade(reason: reason)
        markOffline()
    }

    public func connectFailed(reason: String, pairingRequired: Bool, retryable: Bool = false) {
        localPort = nil
        token = nil
        link = .unknown
        failedRetryable = false
        if pairingRequired {
            state = .needsPairing(reason: reason)
        } else if budget.exhausted {
            // The tunnel used its three automatic attempts; the menu must say
            // so and only a manual reconnect may start another cycle.
            state = .reconnectStopped(attempt: budget.failures, max: budget.max)
        } else {
            failedRetryable = retryable
            state = .failed(reason: reason)
        }
        markOffline()
    }

    /// True when an external wake/network event may start a new transport
    /// round: the budget ran out, or the last pass failed in a way a recovered
    /// network can fix. `.failed` from pairing, credentials, a local port or a
    /// local runtime problem needs the user and is excluded.
    public var canStartExternalRound: Bool {
        switch state {
        case .reconnectStopped: return true
        case .failed: return failedRetryable
        default: return false
        }
    }

    public enum ExternalRoundAction: Equatable, Sendable {
        /// A live tunnel owns its own control stream and probe/attempt arm.
        case forwardToTunnel
        /// The tunnel is gone and no pass is in flight: start a new round.
        case startRound
        case none
    }

    public struct ExternalRoundDecision: Equatable, Sendable {
        /// Keep the event for the failure of the connect pass now in flight.
        public let recordPending: Bool
        public let action: ExternalRoundAction
    }

    /// What an external wake/network event should do for the transport.
    ///
    /// A connect pass can be in flight while the tunnel already exists (hello,
    /// token, health). R2: the event is forwarded to the tunnel *and*
    /// remembered, because that pass may tear the tunnel down and fail; the
    /// failure then claims the event. With no tunnel, an in-flight pass only
    /// remembers it; with neither, a retryable state starts at once.
    public func externalRoundDecision(hasTunnel: Bool, connectInFlight: Bool) -> ExternalRoundDecision {
        if hasTunnel {
            return ExternalRoundDecision(recordPending: connectInFlight, action: .forwardToTunnel)
        }
        if connectInFlight {
            return ExternalRoundDecision(recordPending: true, action: .none)
        }
        return ExternalRoundDecision(recordPending: false,
                                     action: canStartExternalRound ? .startRound : .none)
    }

    /// The connect pass failed while an external event was waiting. True when
    /// the event must be claimed and a new round started.
    public func claimsPendingRound(_ pending: Bool) -> Bool {
        pending && canStartExternalRound
    }

    /// A local runtime probe failed. The local watch counts the same 3/3
    /// budget as before; it belongs to this session, not to a window.
    public func localProbeFailed(_ message: String) -> LocalRuntimeWatchState.Event? {
        localPort = nil
        token = nil
        link = .unknown
        markOffline()
        let event = localWatch.failure(generation: localWatch.generation)
        switch event {
        case .failure(let count):
            state = .reconnecting(attempt: count, max: localWatch.maxFailures)
        case .exhausted:
            state = .reconnectStopped(attempt: localWatch.failures, max: localWatch.maxFailures)
        case .live, .none:
            break
        }
        onChange?()
        return event
    }

    public func localProbeSucceeded() {
        let hadFailures = localWatch.failures > 0
        let wasOnline = state == .online
        let wasLive = link == .live
        _ = localWatch.success(generation: localWatch.generation)
        if state != .online { state = .online }
        link = .live
        if !wasOnline || !wasLive || hadFailures {
            onChange?()
        }
    }

    public func updateRTT(_ ms: Int) {
        rtt = ms
    }

    public func markLinkDown() {
        link = .unknown
        onChange?()
    }

    public func markLinkUp() {
        link = .live
        onChange?()
    }

    /// The host was removed from the saved list: drop any live route.
    public func removed() {
        localPort = nil
        token = nil
        link = .unknown
        state = .stopped
        registration = nil
        onRegistration?(.unregister(hostID))
        onChange?()
    }

    /// App termination. The registration connection closing already revokes
    /// every route server-side; no unregister message is required.
    public func shutdown() {
        localPort = nil
        token = nil
        link = .unknown
        state = .stopped
        registration = nil
        onChange?()
    }

    /// Explicit user disconnect while the app stays open: clear local listener
    /// state and tell the desktop router this remote host is offline.
    public func disconnectedByUser() {
        localPort = nil
        token = nil
        link = .unknown
        state = .stopped
        markOffline()
    }

    private func markOffline() {
        registration = nil
        onRegistration?(.offline(hostID))
        onChange?()
    }
}
