import Foundation

/// Transport for the native-only registration WebSocket. The AppKit shell
/// supplies a URLSessionWebSocketTask implementation; tests use an in-memory
/// double, so the ordering and U049 reconnect rules stay testable without a
/// macOS WebKit session.
@MainActor
public protocol DesktopRegistrationTransport: AnyObject {
    var onOpen: (() -> Void)? { get set }
    var onClose: ((String?) -> Void)? { get set }
    var onMessage: ((String) -> Void)? { get set }
    func start()
    func send(_ text: String)
    func stop()
}

/// U049 for the registration connection itself. A connection that stayed up
/// for 30 seconds starts a fresh cycle; otherwise the third failure stops the
/// automatic reconnect until a manual retry. This mirrors Tunnel.
@MainActor
public final class RegistrationRecovery {
    public let budget: ReconnectCycle
    private var connectedAt: Date?
    private let now: () -> Date
    private let clock: () -> TimeInterval
    /// False while the coordinator already has a live or in-flight connection;
    /// a wake/path event then must not consume the 30 s gate.
    public var needsRound: () -> Bool = { true }
    /// Runs when a blocked event matures and a round is needed.
    public var onExternalRestart: (() -> Void)?

    public init(maxFailures: Int = HostSessionLimits.maxTransportFailures,
                now: @escaping () -> Date = Date.init,
                clock: @escaping () -> TimeInterval = MonotonicClock.now) {
        self.budget = ReconnectCycle(maxFailures: maxFailures, queue: .main, label: "registration")
        self.now = now
        self.clock = clock
        budget.onOwedExternalRound = { [weak self] in
            Task { @MainActor in
                guard let self, self.needsRound() else { return }
                if self.restartAfterExternalEvent() { self.onExternalRestart?() }
            }
        }
    }

    public var isExhausted: Bool { budget.isExhausted }
    public var failureCount: Int { budget.failureCount }

    public func connected() { connectedAt = now() }

    public func failed() -> ReconnectCycle.Failure {
        if let connectedAt, now().timeIntervalSince(connectedAt) > 30 {
            budget.resetAfterStableLink()
        }
        self.connectedAt = nil
        return budget.recordFailure()
    }

    public func manualRetry() {
        connectedAt = nil
        budget.resetForManualReconnect()
    }

    /// Wake, network recovery or a control hello from any host: start a new
    /// round at most once every 30 seconds, using a clock that includes sleep.
    /// Returns true when one started.
    @discardableResult
    public func restartAfterExternalEvent() -> Bool {
        guard needsRound() else { return false }
        guard budget.restartAfterExternalEvent(now: clock()) else { return false }
        connectedAt = nil
        return true
    }
}

/// Owns the desired host registrations and the single native WebSocket.
/// The server forgets every route when that connection drops, so a reopen
/// replays the local declaration and every online remote in connect order.
@MainActor
public final class DesktopRegistrationCoordinator {
    public typealias TransportFactory = @MainActor (Int, String) -> DesktopRegistrationTransport
    /// Used by tests to capture the retry instead of waiting for it.
    public typealias Scheduler = @MainActor (TimeInterval, @escaping @MainActor () -> Void) -> Void

    private let registrar = DesktopRegistrar()
    private let recovery: RegistrationRecovery
    private let factory: TransportFactory
    private let schedule: Scheduler
    private var transport: DesktopRegistrationTransport?
    private var endpoint: (port: Int, token: String)?
    private var opened = false
    private var localDeclared = false
    private var pendingLocalRequestIDs: Set<String> = []
    private var generation = 0
    private var requestCounter = 0

    /// The native connection opened and the full replay was sent.
    public var onOpen: (() -> Void)?
    /// A reply from the server: hostID, ok, message.
    public var onReply: ((UUID?, Bool, String?) -> Void)?
    /// The registration connection exhausted its automatic budget.
    public var onStopped: ((String) -> Void)?

    public init(recovery: RegistrationRecovery? = nil,
                schedule: Scheduler? = nil,
                factory: @escaping TransportFactory) {
        self.recovery = recovery ?? RegistrationRecovery()
        self.factory = factory
        self.schedule = schedule ?? { delay, action in
            Task { @MainActor in
                if delay > 0 { try? await Task.sleep(nanoseconds: UInt64(delay * 1_000_000_000)) }
                action()
            }
        }
        self.recovery.needsRound = { [weak self] in
            guard let self else { return false }
            return self.endpoint != nil && !self.opened && self.transport == nil
        }
        self.recovery.onExternalRestart = { [weak self] in self?.connectIfNeeded() }
    }

    public var isConnected: Bool { opened }
    public var isExhausted: Bool { recovery.isExhausted }

    /// Feeds one session event. Local declaration changes open or move the
    /// registration connection; remote changes are sent on the live one.
    public func handle(_ event: DesktopRegistrationEvent) {
        switch event {
        case .online(let registration) where registration.kind == .local:
            let next = parse(registration)
            let changed = endpoint?.port != next?.port || endpoint?.token != next?.token
            endpoint = next
            let commands = registrar.apply(event)
            if changed || (!opened && (recovery.isExhausted || transport == nil)) {
                recovery.manualRetry()
                restartTransport()
            } else if opened {
                send(commands)
            }
        case .offline(let id) where isLocal(id):
            endpoint = nil
            stopTransport()
            _ = registrar.apply(event)
        case .unregister(let id) where isLocal(id):
            endpoint = nil
            stopTransport()
            _ = registrar.apply(event)
        default:
            let commands = registrar.apply(event)
            if opened { send(commands) }
        }
    }

    /// An explicit reconnect repairs a registration connection that is down or
    /// stopped: it resets the registration budget and replays every host,
    /// without touching any host's own U049 cycle. A healthy open connection is
    /// left alone, because closing it would revoke every host's route and
    /// proxied streams for one host's reconnect.
    public func manualReconnect() {
        guard !opened else { return }
        recovery.manualRetry()
        restartTransport()
    }

    /// A wake, network recovery or a new control hello starts a new round even
    /// if the registration channel had stopped. At most one round every 30
    /// seconds (the budget enforces it). A healthy or already-connecting
    /// connection is left alone and does not consume the gate.
    public func externalRecoveryEvent() {
        guard endpoint != nil, !opened, transport == nil else { return }
        guard recovery.restartAfterExternalEvent() else { return }
        connect()
    }

    private func connectIfNeeded() {
        guard endpoint != nil, !opened, transport == nil else { return }
        connect()
    }

    public func stop() {
        endpoint = nil
        stopTransport()
    }

    private func isLocal(_ id: UUID) -> Bool {
        registrar.localRegistration?.hostID == id
    }

    private func parse(_ registration: DesktopHostRegistration) -> (port: Int, token: String)? {
        // "127.0.0.1:P" is validated by the server; here we only need P.
        guard let port = Int(registration.endpoint.split(separator: ":").last ?? ""),
              (1...65535).contains(port) else { return nil }
        return (port, registration.bearer)
    }

    private func restartTransport() {
        stopTransport()
        guard endpoint != nil, !recovery.isExhausted else { return }
        connect()
    }

    private func connect() {
        guard let endpoint, transport == nil else { return }
        generation += 1
        let g = generation
        localDeclared = false
        pendingLocalRequestIDs.removeAll()
        let transport = factory(endpoint.port, endpoint.token)
        self.transport = transport
        transport.onOpen = { [weak self] in self?.transportOpened(generation: g) }
        transport.onClose = { [weak self] message in
            self?.transportClosed(generation: g, message: message)
        }
        transport.onMessage = { [weak self] text in
            self?.received(generation: g, text: text)
        }
        transport.start()
    }

    private func transportOpened(generation g: Int) {
        guard g == generation, let transport else { return }
        opened = true
        // The server has no routes on a fresh connection: replay local first,
        // then every online remote. Any command queued while connecting is
        // superseded by this snapshot.
        let commands = registrar.connectionOpened()
        guard !commands.isEmpty else { return }
        for command in commands {
            guard g == generation, self.transport === transport else { return }
            sendOne(command, on: transport)
        }
        guard g == generation, self.transport === transport else { return }
        onOpen?()
    }

    private func transportClosed(generation g: Int, message: String?) {
        guard g == generation, let closing = transport else { return }
        opened = false
        localDeclared = false
        pendingLocalRequestIDs.removeAll()
        transport = nil
        closing.stop()
        let failure = recovery.failed()
        if failure.exhausted {
            onStopped?("宿主登记连接已停止（\(failure.count)/\(failure.max)）。远程宿主暂时不可用，点重连继续。")
            return
        }
        let delay = failure.delay ?? 1
        // An external event (wake/hello) may connect meanwhile; a stale timer
        // must not add an attempt beyond the new round's budget.
        let scheduled = generation
        schedule(delay) { [weak self] in
            guard let self, self.generation == scheduled, self.transport == nil else { return }
            self.connect()
        }
    }

    private func stopTransport() {
        generation += 1
        opened = false
        localDeclared = false
        pendingLocalRequestIDs.removeAll()
        let closing = transport
        transport = nil
        closing?.stop()
    }

    private func send(_ commands: [DesktopRegistrationCommand]) {
        guard opened, let transport else { return }
        let g = generation
        for command in commands {
            guard opened, g == generation, self.transport === transport else { return }
            sendOne(command, on: transport)
        }
    }

    private func sendOne(_ command: DesktopRegistrationCommand, on transport: DesktopRegistrationTransport) {
        requestCounter += 1
        let requestID = "r\(requestCounter)"
        if !localDeclared, case .register(let registration) = command, registration.kind == .local {
            pendingLocalRequestIDs.insert(requestID)
        }
        let data = DesktopRegistrationWire.message(command, requestID: requestID)
        transport.send(String(decoding: data, as: UTF8.self))
    }

    private func received(generation g: Int, text: String) {
        guard g == generation, let transport else { return }
        guard let data = text.data(using: .utf8),
              let object = try? JSONSerialization.jsonObject(with: data) as? [String: Any] else { return }
        let ok = object["ok"] as? Bool ?? false
        let message = object["message"] as? String
        let hostID = (object["hostID"] as? String).flatMap(UUID.init(uuidString:))
        let requestID = (object["requestID"] as? String).flatMap { $0.isEmpty ? nil : $0 }
        let type = object["type"] as? String
        let isResult = (type == nil || type == "result")
        onReply?(hostID, ok, message)
        guard isResult, !localDeclared, g == generation, self.transport === transport else { return }
        let matchesLocal: Bool
        if let requestID {
            matchesLocal = pendingLocalRequestIDs.remove(requestID) != nil
        } else {
            matchesLocal = hostID.map(isLocal) ?? false
        }
        guard matchesLocal else { return }
        if ok {
            localDeclared = true
            pendingLocalRequestIDs.removeAll()
            recovery.connected()
        } else {
            transportClosed(generation: g, message: message)
        }
    }
}
