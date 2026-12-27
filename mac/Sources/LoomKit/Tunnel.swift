import Dispatch
import Foundation
#if canImport(Network)
import Network
#if canImport(AppKit)
import AppKit
#endif

/// The connection to one dev machine's loomd gateway (api.md v1.14), in
/// place of the old `ssh -N -L/-D` tunnel; the type name and the
/// start/stop/restart/onState surface stay as they were.
///
/// - 127.0.0.1:<localPort>: every accepted TCP connection becomes one `http`
///   stream to loomd (WKWebView and URLSession use it as before). Opening a
///   stream costs three round trips, so a few are kept ready (WarmPool, when
///   the gateway announces `http-warm`), and every local stream — HTTP/WS,
///   SOCKS, port forwards and channels — is opened through one OpenGate.
///   11 gate slots plus the pool's 4 are 15 of the gateway's 16 unauthenticated
///   connections per address; the last one is left for control, token,
///   and pairing. Page HTTP and WebSockets keep 4 of the gate's slots
///   free from SOCKS and forwards.
/// - 127.0.0.1:<socksPort> (when not 0): SOCKS5 CONNECT, each request one
///   `connect` stream, so browser tabs reach the web through the dev machine.
/// - One `control` stream: 15 s heartbeat, hello (version, capabilities),
///   reverse-stream `open` notices. When it drops, it is rebuilt with
///   Backoff (1 s, 2 s; stop after three consecutive failures).
///   After wake or a network change it is probed (3 s) and rebuilt if dead.
/// - Reverse channels: an `open` for a channel registered with setChannel
///   is connected to that local target and joined with an `attach` stream.
///
/// A changed certificate or a refused credential stops everything
/// (`onHalt`): reconnecting cannot fix either, the user has to pair again.
public final class Tunnel: MacCapChannelTransport, @unchecked Sendable {
    public enum State: Sendable {
        /// A control-stream attempt is running (`attempt` is 1-based).
        case starting(attempt: Int, max: Int)
        /// The control stream dropped; a reconnect is scheduled.
        case exited(String, attempt: Int, max: Int)
        /// Three consecutive attempts failed; no automatic reconnect remains.
        case exhausted(String, attempt: Int, max: Int)
    }

    public let host: LoomHost
    public let localPort: Int
    public let socksPort: Int

    // Callbacks run on the main queue. Set them before start().
    public var onState: (@Sendable (State) -> Void)?
    /// The control stream is up and the gateway said hello.
    public var onHello: (@Sendable (GatewayHello) -> Void)?
    /// Heartbeat round trip in milliseconds.
    public var onRTT: (@Sendable (Int) -> Void)?
    /// The tunnel stopped for good (certificate changed, credential refused,
    /// local port unusable).
    public var onHalt: (@Sendable (GatewayError) -> Void)?

    /// Heartbeat period, and how long without any control message counts as dead.
    public static let heartbeat: TimeInterval = 15
    public static let deadAfter: TimeInterval = 35
    /// The probe after wake / network change / window back in front.
    public static let probeTimeout: TimeInterval = 3
    /// Consecutive failed automatic recovery attempts in one cycle.
    public static let maxConnectFailures = 3
    /// Reverse streams the dev machine may have open at once.
    public static let maxReverse = 64
    /// Idle streams kept ready for local connections.
    public static let warmStreams = 8
    /// Maximum wait for an in-flight warm open to hand off to an incoming HTTP
    /// connection before falling back to a gated direct open.
    public static let warmWait: TimeInterval = 1.0
    /// Streams opened at once for local connections. With the pool's
    /// `LocalStreamLimits.warmOpens` background opens this is 15 of the
    /// gateway's 16 per address; the sixteenth stays free for control,
    /// token and pair.
    public static let maxDirectOpens = LocalStreamLimits.directOpens

    private let credential: GatewayCredential
    private let tailcatAddress: String?
    private lazy var tailcat = TailcatForward(queue: queue)
    private let queue: DispatchQueue
    private let dataQueue = DispatchQueue(label: "loom.tunnel.data", qos: .userInitiated)

    // Everything below is only touched on `queue` (except thread-safe `splices`).
    private var endpoint: GatewayEndpoint?
    private var stopped = true
    private var haltError: GatewayError?
    private var listeners: [NWListener] = []
    /// On-demand loopback forwards, keyed by the dev machine's port.
    private var forwardListeners: [Int: NWListener] = [:]
    private var performanceMode: PerformanceMode
    private var forwardSweep: DispatchWorkItem?
    private lazy var forwardTable = PortForwardTable(idleTimeout: performanceMode.portForwardIdleTimeout) { [weak self] taken in
        guard let self else { return nil }
        var avoid = taken.union(ArgoLocalPorts.shared.reservedPorts())
        avoid.insert(self.localPort)
        if self.socksPort > 0 { avoid.insert(self.socksPort) }
        let port = Ports.pick(excluding: Array(avoid))
        return port > 0 ? port : nil
    }
    private let splices = SpliceRegistry()
    private var statsPump: ChannelStatsPump?
    private let openGate: OpenGate
    private var openLog = StreamOpenLog()
    private func warmPoolConfig(for mode: PerformanceMode) -> WarmPool<OpenedStream>.Config {
        var config = WarmPool<OpenedStream>.Config()
        config.target = Self.warmStreams
        config.maxAge = mode.warmPoolMaxAge
        config.sweepEvery = 15
        config.idleTarget = mode.warmPoolIdleTarget
        config.idleAfter = mode.warmPoolIdleAfter
        return config
    }
    /// Idle `http` streams, ready before a local connection asks for one.
    /// Runs only while the control stream is up and the gateway announced `http-warm`.
    private lazy var warmPool: WarmPool<OpenedStream> = {
        let config = warmPoolConfig(for: performanceMode)
        return WarmPool<OpenedStream>(
            config: config,
            open: { [weak self] done in
                guard let self else { done(.failure(GatewayError.network("已断开"))); return }
                self.openStream(.warmHTTP(credential: self.credential), log: .warm) { done($0.mapError { $0 }) }
            },
            close: { $0.connection.cancel() },
            // Nothing is sent on a warm stream before its request, so anything
            // but a ready connection with no stray bytes is a closed one.
            isAlive: { $0.connection.state == .ready && $0.rest.isEmpty },
            after: { [weak self] delay, run in self?.queue.asyncAfter(deadline: .now() + delay, execute: run) })
    }()
    private var control: NWConnection?
    private var controlOpener: StreamOpener?
    private var pendingOpeners: [UUID: StreamOpener] = [:]
    private var connecting = false
    private var generation = 0
    private var controlBuffer = LineBuffer(max: 1 << 20)
    private var upSince: TimeInterval?
    private var lastInbound: TimeInterval = MonotonicClock.now()
    private var heartbeatTimer: DispatchSourceTimer?
    /// MAC-03: the measured spacing of `heartbeatTimer`'s ticks.
    private var cadence = HeartbeatCadence()
    private var helloDeadline: DispatchWorkItem?
    /// The current control attempt's 15 s (connect, hello; the session spends the
    /// rest on the token and the health check).
    private var controlAttempt = ConnectAttemptDeadline()
    private var nextPing: Int64 = 0
    private var pings: [Int64: DispatchTime] = [:]
    private var probeID: Int64?
    private var probeWork: DispatchWorkItem?
    /// An external event that arrived while the control looked alive but was
    /// not proven healthy. A failed probe or attempt claims it (H1/H2).
    private var externalArm = ExternalEventArm()
    /// The U049 cycle belongs to the HostSession; replacement tunnels for the
    /// same host receive the same instance so window rebuilds and port changes
    /// cannot hand out a fresh budget.
    private let reconnectCycle: ReconnectCycle
    /// UD-08: shared with the host's replacement tunnels like the cycle.
    private let drops: DisconnectTracker
    /// The ping sent behind a hello that carried a drop record; its pong
    /// means the gateway read the record.
    private var dropAck: (ping: Int64, at: Int64)?
    private var hello: GatewayHello?
    private let helloWaiters: GatewayHelloWaiters
    private lazy var channelStreams = TunnelChannels(queue: queue, dataQueue: dataQueue, host: host.id, hostName: host.name, open: { [weak self] op, stream, port, stillWanted, done in
        guard let self else { done(.failure(.network("已断开"))); return nil }
        var header = GatewayHeader(op: op, credential: self.credential)
        if let port { header.host = stream ?? "127.0.0.1"; header.port = port }
        else { header.stream = stream }
        return self.openGated(.auxiliary, header, stillWanted: stillWanted) { done($0) }
    }, refuse: { [weak self] stream, reason in self?.send(ControlMessage.refuse(stream: stream, reason: reason)) }, onActivity: { [weak self] in
        self?.statsPump?.resumeIfNeeded()
    })
    private var pathMonitor: NWPathMonitor?
    private var lastPathSatisfied: Bool?
    private var wakeObserver: NSObjectProtocol?

    /// `token` is the device token from the keychain. `recovery` lets the
    /// caller supply the per-host U049 cycle; when omitted the tunnel owns a
    /// private cycle as before (and `queue` may be supplied to match it).
    public init(host: LoomHost, localPort: Int, socksPort: Int = 0, token: String,
                tailcatAddress: String? = nil, queue: DispatchQueue? = nil,
                recovery: ReconnectCycle? = nil, disconnects: DisconnectTracker? = nil,
                performanceMode: PerformanceMode = .default) {
        let controlQueue = queue ?? DispatchQueue(label: "loom.tunnel", qos: .userInitiated)
        self.queue = controlQueue
        self.openGate = OpenGate(limit: Tunnel.maxDirectOpens,
                                 auxiliaryLimit: LocalStreamLimits.auxiliaryRunning,
                                 queue: controlQueue)
        self.reconnectCycle = recovery ?? ReconnectCycle(maxFailures: Tunnel.maxConnectFailures, queue: controlQueue)
        self.helloWaiters = GatewayHelloWaiters(queue: controlQueue)
        self.drops = disconnects ?? DisconnectTracker()
        self.host = host
        self.tailcatAddress = tailcatAddress
        self.localPort = localPort
        self.socksPort = socksPort
        self.credential = GatewayCredential(device: host.deviceID, token: token)
        self.performanceMode = performanceMode
    }

    public func setPerformanceMode(_ mode: PerformanceMode) {
        queue.async { [weak self] in
            guard let self, self.performanceMode != mode else { return }
            self.performanceMode = mode
            self.forwardTable.idleTimeout = mode.portForwardIdleTimeout
            self.warmPool.updateConfig(self.warmPoolConfig(for: mode))
            if !self.stopped { self.reapIdleForwards() }
        }
    }

    deinit {
        if let wakeObserver { Self.removeWakeObserver(wakeObserver) }
    }

    // MARK: Public surface

    public func start() {
        queue.async { self.begin() }
    }

    /// Closes the listeners and every stream. A pending waitHello throws CancellationError.
    public func stop() {
        queue.sync { self.shutDown(nil) }
    }

    /// Bounded shutdown for app termination: schedules `shutDown(nil)` onto
    /// `queue` and waits at most `max(0.01, timeout)` seconds (or returns
    /// immediately when `timeout <= 0`) so the main thread never blocks
    /// indefinitely behind an in-flight `TailcatForward.bundledHelper()`
    /// SHA-256 or socket probe.
    @discardableResult
    public func stopForTermination(timeout: TimeInterval = 0.25) -> Bool {
        TunnelTermination.run(on: queue, timeout: timeout) {
            self.shutDown(nil)
        }
    }

    /// Explicit user reconnect: start a new recovery cycle immediately.
    public func restart() {
        queue.async {
            guard !self.stopped else { return }
            self.reconnectCycle.resetForManualReconnect()
            self.drops.dropped(.manual, detail: "", Self.instant())
            self.dropControl()
            self.connectControl()
        }
    }

    /// Checks the control stream: a ping that must be answered within 3
    /// seconds, else it is rebuilt at once. With no control stream, the
    /// pending reconnect happens now. Used when the window comes back to the
    /// front; wake and network recovery use `externalRecoveryEvent()`, which
    /// may also start a new three-attempt round.
    public func probe() {
        queue.async { self.probeNow(external: false) }
    }

    /// Wake or the network came back. Unlike a foreground probe this may start
    /// a new recovery round after the third failure (at most once every 30 s),
    /// then probes or connects at once.
    public func externalRecoveryEvent() {
        queue.async { self.probeNow(external: true) }
    }

    /// What the recent stream opens did: how many worked, how many failed and
    /// the last reason, and the state of the warm pool. `summary` is nil when
    /// nothing was opened lately.
    public func openReport() -> (summary: String?, failed: Int) {
        queue.sync {
            var parts: [String] = []
            if let log = openLog.summary() { parts.append(log) }
            if warmPool.isRunning {
                let c = warmPool.counters
                parts.append("预热通道：空闲 \(warmPool.idleCount)，命中 \(c.hits)，未命中 \(c.misses)，开通 \(c.opened)，失败 \(c.failed)"
                    + (warmPool.isSuspended ? "（已暂停）" : ""))
            }
            return (parts.isEmpty ? nil : parts.joined(separator: "；"), openLog.report().failed)
        }
    }

    /// `openReport().summary`, for a failure message.
    public func openSummary() -> String? { openReport().summary }

    /// Returns a loopback port on this Mac that forwards every connection to
    /// `127.0.0.1:remotePort` on the dev machine, one `connect` stream per
    /// connection. The same remote port reuses its local port. nil when the
    /// tunnel is stopped, has no connection, or no local port can be bound.
    /// The caller opens the returned address in the system browser.
    public func forward(remotePort: Int) -> Int? {
        guard (1...65535).contains(remotePort) else { return nil }
        return queue.sync { self.forwardLocked(remotePort) }
    }

    public func closeForwardedPort(_ port: Int) {
        queue.sync { closeForward(port) }
    }

    /// Registers (or with nil removes) where a reverse channel lands on this Mac.
    public func setChannel(_ name: String, target: ChannelTarget?) {
        queue.sync { channelStreams.setTarget(name, target) }
    }

    public func openChannel(_ spec: MacCapChannelSpec) async throws -> MacCapChannelSpec {
        let cancelled = Flag()
        let token = UUID()
        return try await withTaskCancellationHandler {
            try await withCheckedThrowingContinuation { (c: CheckedContinuation<MacCapChannelSpec, Error>) in
                queue.async {
                    guard !self.stopped, !cancelled.value else { c.resume(throwing: CancellationError()); return }
                    self.channelStreams.open(spec, token: token) { c.resume(with: $0) }
                }
            }
        } onCancel: {
            cancelled.raise()
            self.queue.async { self.channelStreams.cancelOpening(spec.name, token: token) }
        }
    }

    public func closeChannel(_ name: String) {
        queue.sync { channelStreams.close(name) }
    }

    /// The channel statistics, computed on the tunnel queue every 2 s and
    /// pushed to the main queue, so the UI never waits for a queued transfer.
    /// Set nil to stop.
    public func observeChannelStats(_ observe: (@Sendable ([MacCapChannelStats]) -> Void)?) {
        queue.async {
            guard let observe else {
                self.statsPump?.stop()
                self.statsPump = nil
                return
            }
            let pump = self.statsPump ?? ChannelStatsPump(queue: self.queue, hasActivity: { [weak self] in
                self?.channelStreams.hasActivity ?? false
            }) { [weak self] in
                self?.channelStreams.stats() ?? []
            }
            self.statsPump = pump
            pump.deliver = observe
            pump.reset()
            pump.start()
        }
    }

    /// Computes fresh live channel statistics asynchronously on the tunnel
    /// queue and pushes them to the observer without blocking the caller.
    public func publishChannelStats() {
        queue.async {
            self.statsPump?.publish()
        }
    }

    public func setPairRecordAuthorizer(_ authorize: @escaping @Sendable (String) async throws -> Void) {
        queue.sync { channelStreams.authorizePairRecord = authorize }
    }

    public func closeChannels() {
        queue.sync {
            channelStreams.closeAll()
            statsPump?.reset()
        }
    }

    /// The hello of the live control stream; waits for the next one when the
    /// stream is down. Each attempt is bounded; by default the full three-
    /// failure cycle decides when to stop. Cancellation removes this waiter.
    public func waitHello(timeout: TimeInterval? = nil) async throws -> GatewayHello {
        if let timeout { return try await helloWaiters.wait(timeout: timeout) }
        return try await helloWaiters.wait()
    }

    /// The deadline of the control attempt that said the current hello.
    public var attemptDeadline: ConnectAttemptDeadline { queue.sync { controlAttempt } }

    /// loomd's HTTP token (`token` op), 64 hex digits. `timeout` bounds the stream open.
    public func loomdToken(timeout: TimeInterval = 10) async throws -> String {
        let opened = try await open(GatewayHeader(op: .token, credential: credential), timeout: timeout)
        opened.connection.cancel()
        try Task.checkCancellation()
        guard let token = opened.reply.token, token.range(of: "^[0-9a-f]{64}\\z", options: .regularExpression) != nil else {
            throw GatewayError.protocolError("网关返回的访问口令格式不对（应为 64 位十六进制）")
        }
        return token
    }

    // MARK: Lifecycle

    private func begin() {
        guard stopped, haltError == nil else { return }
        stopped = false
        helloWaiters.begin()
        do {
            endpoint = try GatewayEndpoint(host)
            guard GatewayCredential.validToken(credential.token) else { throw GatewayError.unauthorized("") }
        } catch let error as GatewayError {
            halt(error)
            return
        } catch {
            halt(.protocolError(error.localizedDescription))
            return
        }
        // BG85-01: no other host's from-mac channel may reach these, and
        // claiming before binding prevents two hosts from racing on the same port.
        guard ArgoLocalPorts.shared.claim(localPort, portOwner("页面隧道")) else {
            halt(.localPort("本地端口 127.0.0.1:\(localPort) 已被其他主机占用，请重新连接"))
            return
        }
        if socksPort > 0, !ArgoLocalPorts.shared.claim(socksPort, portOwner("SOCKS 出网")) {
            halt(.localPort("本地 SOCKS 端口 127.0.0.1:\(socksPort) 已被其他主机占用，请重新连接"))
            return
        }
        do {
            listeners.append(try listen(localPort) { [weak self] in self?.serveHTTP($0) })
            if socksPort > 0 { listeners.append(try listen(socksPort) { [weak self] in self?.serveSocks($0) }) }
        } catch let error as GatewayError {
            halt(error)
            return
        } catch {
            halt(.localPort(error.localizedDescription))
            return
        }
        watchNetwork()
        connectControl()
    }

    private func portOwner(_ service: String) -> ArgoLocalPorts.Owner {
        .init(host: host.id, hostName: host.name, service: service)
    }

    private func halt(_ error: GatewayError) {
        guard haltError == nil else { return }
        haltError = error
        shutDown(error)
        let onHalt = self.onHalt
        DispatchQueue.main.async { onHalt?(error) }
    }

    private func shutDown(_ error: GatewayError?) {
        stopped = true
        drops.dropped(.localStop, detail: error?.localizedDescription ?? "", Self.instant())
        reconnectCycle.cancelPendingRetry()
        dropControl()
        openGate.cancelAll()
        channelStreams.closeAll()
        listeners.forEach { $0.cancel() }
        listeners = []
        ArgoLocalPorts.shared.releaseAll(host: host.id)
        splices.closeAll()
        statsPump?.stop()
        statsPump = nil
        pathMonitor?.cancel()
        pathMonitor = nil
        if let wakeObserver { Self.removeWakeObserver(wakeObserver) }
        wakeObserver = nil
        helloWaiters.finish(error ?? CancellationError())
    }

    private func notify(_ state: State) {
        let onState = self.onState
        DispatchQueue.main.async { onState?(state) }
    }

    // MARK: Control stream

    private func connectControl() {
        guard !stopped, !reconnectCycle.isExhausted, control == nil, !connecting, let endpoint else { return }
        reconnectCycle.cancelPendingRetry()
        connecting = true
        generation += 1
        controlAttempt = ConnectAttemptDeadline()
        let g = generation
        notify(.starting(attempt: reconnectCycle.failureCount + 1, max: reconnectCycle.maxFailures))
        if host.transport == .tailcat {
            guard let address = tailcatAddress else {
                connecting = false
                halt(.protocolError("本地凭据存储里没有 Tailcat 凭据，请编辑远程并粘贴 argo tailcat code 的连接码"))
                return
            }
            tailcat.start(address: address, port: host.gatewayPort, completion: { [weak self] result in
                guard let self, g == self.generation, !self.stopped else { return }
                switch result {
                case .success(let r):
                    self.endpoint = GatewayEndpoint(host: "127.0.0.1", port: r.port, fingerprint: endpoint.fingerprint)
                    self.controlAttempt = ConnectAttemptDeadline()
                    self.openControl(self.endpoint!, g)
                case .failure(let error): self.controlDown(.network(error.localizedDescription))
                }
            }, exited: { [weak self] in
                guard let self, g == self.generation, !self.stopped else { return }
                self.controlDown(.network("Tailcat helper 异常退出，请重试"))
            })
        } else { openControl(endpoint, g) }
    }

    private func openControl(_ endpoint: GatewayEndpoint, _ g: Int) {
        controlOpener?.cancel()
        controlOpener = StreamOpener.open(endpoint, header: GatewayHeader(op: .control, credential: credential), queue: queue,
                                          timeout: controlAttempt.limit(10)) { [weak self] result in
            guard let self, g == self.generation, !self.stopped else {
                if case .success(let opened) = result { opened.connection.cancel() }
                return
            }
            self.controlOpener = nil
            self.connecting = false
            switch result {
            case .success(let opened): self.controlUp(opened, g)
            case .failure(let error): self.controlDown(error)
            }
        }
    }

    private func controlUp(_ opened: OpenedStream, _ g: Int) {
        let conn = opened.connection
        control = conn
        upSince = nil
        lastInbound = MonotonicClock.now()
        controlBuffer = LineBuffer(max: 1 << 20)
        controlBuffer.append(opened.rest)
        let helloLimit = controlAttempt.limit(10)
        let helloDeadline = DispatchWorkItem { [weak self] in
            guard let self, g == self.generation, !self.stopped, self.hello == nil else { return }
            self.controlDown(.timeout("网关已连接，但 \(Int(helloLimit.rounded(.up))) 秒内未发送连接信息"))
        }
        self.helloDeadline = helloDeadline
        queue.asyncAfter(deadline: .now() + helloLimit, execute: helloDeadline)
        let version = Bundle.main.object(forInfoDictionaryKey: "CFBundleShortVersionString") as? String ?? "dev"
        let owed = drops.report(Self.instant())
        conn.send(content: ControlMessage.clientHello(version: version, lastDisconnect: owed), completion: .contentProcessed { [weak self] error in
            guard let self, let error, g == self.generation, !self.stopped, self.control != nil else { return }
            self.controlDown(.network(describeEstablished(error)), cause: .networkError)
        })
        if let owed { dropAck = (sendPing(), owed.at) }
        conn.stateUpdateHandler = { [weak self] state in
            guard let self, g == self.generation else { return }
            switch state {
            case .failed(let error): self.controlDown(.network(describeEstablished(error)))
            case .cancelled: self.controlDown(.network("与远程的控制连接已关闭"))
            default: break
            }
        }
        conn.viabilityUpdateHandler = { [weak self] viable in
            guard let self, !viable, g == self.generation, !self.stopped, self.control != nil else { return }
            self.probeNow(external: false)
        }
        let timer = DispatchSource.makeTimerSource(queue: queue)
        timer.schedule(deadline: .now() + Self.heartbeat, repeating: Self.heartbeat, leeway: .seconds(1))
        timer.setEventHandler { [weak self] in self?.beat(g) }
        timer.resume()
        heartbeatTimer = timer
        cadence = HeartbeatCadence()
        _ = cadence.beat(wall: MonotonicClock.now(), awake: Self.awakeNow())
        guard drainControl(g) else { return }
        readControl(conn, g)
    }

    private func readControl(_ conn: NWConnection, _ g: Int) {
        conn.receive(minimumIncompleteLength: 1, maximumLength: 64 * 1024) { [weak self] data, _, isComplete, error in
            guard let self, g == self.generation, self.control != nil else { return }
            if let data, !data.isEmpty {
                self.lastInbound = MonotonicClock.now()
                self.drops.alive(Self.instant())
                self.controlBuffer.append(data)
            }
            guard self.drainControl(g) else { return }
            if isComplete || error != nil {
                self.controlDown(.network(error.map(describeEstablished) ?? "网关关闭了控制连接"),
                                 cause: error == nil ? .serverClosed : .networkError)
            } else {
                self.readControl(conn, g)
            }
        }
    }

    /// Handles every complete line; false when the stream was dropped.
    private func drainControl(_ g: Int) -> Bool {
        while g == generation, control != nil {
            switch controlBuffer.next() {
            case .needMore:
                return true
            case .tooLong:
                controlDown(.protocolError("远程发来的控制消息过长"), cause: .protocolError)
                return false
            case .line(let line):
                if let message = ControlMessage.parse(line) { handle(message) }
            }
        }
        return false
    }

    private func handle(_ message: ControlMessage) {
        switch message {
        case .hello(let h):
            // A hello proves the control healthy; an armed wake/network event
            // must not be claimed by a later, unrelated failure.
            externalArm.healthy()
            if hello == nil {
                upSince = MonotonicClock.now()
                drops.connected(Self.instant())
                // First hello of the new control: close only the streams that
                // existed at the drop, and among those only the ones that have
                // been silent since. A stream opened after the drop belongs to
                // the new path; a stream that moved bytes is still alive.
                splices.closeSuspect()
            }
            hello = h
            helloDeadline?.cancel(); helloDeadline = nil
            helloWaiters.received(h)
            if h.has("http-warm") { warmPool.start() }
            let onHello = self.onHello
            DispatchQueue.main.async { onHello?(h) }
        case .ping(let id):
            send(ControlMessage.pong(id: id))
        case .pong(let id):
            // A pong proves the link works; a later drop is unrelated to the
            // event that armed this control.
            externalArm.healthy()
            if let sent = pings.removeValue(forKey: id) {
                let ms = Int((DispatchTime.now().uptimeNanoseconds - sent.uptimeNanoseconds) / 1_000_000)
                let onRTT = self.onRTT
                DispatchQueue.main.async { onRTT?(ms) }
            }
            if let ack = dropAck, ack.ping == id {
                dropAck = nil
                drops.delivered(ack.at)
            }
            if id == probeID {
                probeID = nil
                probeWork?.cancel()
                probeWork = nil
            }
        case .open(let stream, let channel):
            channelStreams.reverse(stream: stream, channel: channel)
        case .other:
            break
        }
    }

    private func send(_ line: Data) {
        let g = generation
        control?.send(content: line, completion: .contentProcessed { [weak self] error in
            guard let self, let error, g == self.generation, !self.stopped, self.control != nil else { return }
            self.controlDown(.network(describeEstablished(error)), cause: .networkError)
        })
    }

    @discardableResult
    private func sendPing() -> Int64 {
        nextPing += 1
        let now = DispatchTime.now()
        // Unanswered pings older than a minute are forgotten.
        pings = pings.filter { now.uptimeNanoseconds - $0.value.uptimeNanoseconds < 60_000_000_000 }
        pings[nextPing] = now
        send(ControlMessage.ping(id: nextPing))
        return nextPing
    }

    private static func instant() -> DisconnectTracker.Instant {
        .init(wall: MonotonicClock.now(), awake: awakeNow(), unixMs: Int64(Date().timeIntervalSince1970 * 1000))
    }

    /// Seconds on a clock that stops while the Mac sleeps (mach absolute time).
    private static func awakeNow() -> TimeInterval {
        TimeInterval(DispatchTime.now().uptimeNanoseconds) / 1_000_000_000
    }

    private func beat(_ g: Int) {
        guard g == generation, control != nil else { return }
        for report in cadence.beat(wall: MonotonicClock.now(), awake: Self.awakeNow()) {
            NSLog("%@", HeartbeatCadence.line(report, label: reconnectCycle.label))
        }
        if MonotonicClock.now() - lastInbound > Self.deadAfter {
            controlDown(.timeout("心跳超时：\(Int(Self.deadAfter)) 秒没有收到远程的消息"), cause: .heartbeatTimeout)
            return
        }
        sendPing()
    }

    /// Closes the control stream without scheduling anything.
    private func dropControl() {
        // Invalidate pending forward/control callbacks before cancellation.
        generation += 1
        // A manual restart or shutdown supersedes an armed event; a failure
        // path already claimed it before calling this.
        externalArm.clear()
        // Every stream that exists now may have gone through the path that
        // just failed. Streams opened after this point are not suspect: the
        // new control is already using the path they go out on.
        splices.markSuspect()
        closeForwards()
        tailcat.stop()
        if host.transport == .tailcat {
            endpoint = try? GatewayEndpoint(host)
            // The tailcat helper is gone, so its local port cannot carry the
            // old streams any more; they are all dead regardless of traffic.
            splices.closeAll()
        }
        channelStreams.disconnect()
        controlOpener?.cancel()
        controlOpener = nil
        let openers = pendingOpeners
        pendingOpeners = [:]
        for opener in openers.values { opener.cancel() }
        connecting = false
        heartbeatTimer?.cancel()
        heartbeatTimer = nil
        helloDeadline?.cancel(); helloDeadline = nil
        probeWork?.cancel()
        probeWork = nil
        probeID = nil
        pings = [:]
        dropAck = nil
        hello = nil
        helloWaiters.disconnected()
        control?.viabilityUpdateHandler = nil
        control?.cancel()
        control = nil
        // Every idle stream belongs to the generation that just ended. Stop
        // after clearing control so synchronous waiter fallbacks see the
        // torn-down control state on Tailcat hosts.
        warmPool.stop()
    }

    /// `cause` is this side's name for the drop (UD-08); attempts that never
    /// got a hello are not drops and the tracker ignores them.
    private func controlDown(_ error: GatewayError, cause: DisconnectTracker.Cause = .networkError) {
        drops.dropped(cause, detail: error.localizedDescription, Self.instant())
        if error.isFatal {
            halt(error)
            return
        }
        // An external event arrived while the control still looked alive. This
        // failure proves it was needed: claim it before recording the failure,
        // so the user gets a full round (or the cycle owes it to the 30 s
        // gate). H1/H2.
        if externalArm.claim(reconnectCycle) {
            NSLog("Argo 恢复[%@]: armed 认领 t=%.1f", reconnectCycle.label, MonotonicClock.now())
        }
        let wasUp = upSince
        upSince = nil
        dropControl()
        guard !stopped else { return }
        // A link that stayed up for a while starts a new recovery cycle.
        if let wasUp, MonotonicClock.now() - wasUp > 30 { reconnectCycle.resetAfterStableLink() }
        let message = error.localizedDescription
        let failure = reconnectCycle.recordFailure()
        if failure.exhausted {
            let text = "自动重连已停止（\(failure.count)/\(failure.max)）：\(message)。合盖唤醒或网络恢复时会再自动尝试"
            notify(.exhausted(message, attempt: failure.count, max: failure.max))
            helloWaiters.finish(GatewayError.network(text))
            return
        }
        notify(.exited(message, attempt: failure.count, max: failure.max))
        guard let delay = failure.delay else { return }
        reconnectCycle.scheduleRetry(after: delay) { [weak self] in self?.connectControl() }
    }

    /// A round is needed only when there is no control and no attempt is in
    /// flight. A healthy control or a running attempt makes a wake/network
    /// event a probe, and an event that needs nothing must not consume the
    /// 30 s gate.
    private var needsExternalRound: Bool { control == nil && !connecting }

    private func probeNow(external: Bool) {
        guard !stopped else { return }
        if external {
            if needsExternalRound {
                if reconnectCycle.restartAfterExternalEvent() {
                    externalArm.clear()
                    // A wake or a network that came back starts a fresh round.
                    // If the control stream is gone, connect now instead of
                    // waiting for the retry the old round may have scheduled.
                    if control == nil, !connecting {
                        connectControl()
                        return
                    }
                }
            } else {
                // The control looks alive, or an attempt is already in flight.
                // Remember the event: if this probe or attempt fails, the
                // event was needed after all and is claimed in controlDown.
                externalArm.arm()
            }
        }
        guard !reconnectCycle.isExhausted else { return }
        guard control != nil else {
            if !connecting, reconnectCycle.advanceScheduledRetry() {
                // Run the already-scheduled attempt now; do not add one or
                // reset the failure budget.
                connectControl()
            }
            return
        }
        guard probeWork == nil else { return }
        let g = generation
        probeID = sendPing()
        let work = DispatchWorkItem { [weak self] in
            guard let self, g == self.generation, !self.stopped else { return }
            self.probeWork = nil
            // Do not clear upSince here: a probe-discovered death must use the
            // same "stable for 30 s resets the budget" rule as a heartbeat
            // timeout. Clearing it made the counter inherited from before
            // sleep decide the outcome (H1).
            self.controlDown(.timeout("探活 \(Int(Self.probeTimeout)) 秒无响应，正在重建连接"), cause: .probeTimeout)
        }
        probeWork = work
        queue.asyncAfter(deadline: .now() + Self.probeTimeout, execute: work)
    }

    // MARK: Wake and network changes

    private func watchNetwork() {
        let monitor = NWPathMonitor()
        lastPathSatisfied = nil
        monitor.pathUpdateHandler = { [weak self] path in
            guard let self, !self.stopped else { return }
            let satisfied = path.status == .satisfied
            let previous = self.lastPathSatisfied
            if previous != nil { self.drops.pathChanged(Self.instant()) }
            self.lastPathSatisfied = satisfied
            guard satisfied, let previous else { return } // first snapshot is the current path
            // A path that stays satisfied (Wi-Fi or VPN switch) still probes,
            // like A2; only an unsatisfied → satisfied update may start a new
            // round.
            self.probeNow(external: previous == false)
        }
        monitor.start(queue: queue)
        pathMonitor = monitor
        #if canImport(AppKit)
        wakeObserver = NSWorkspace.shared.notificationCenter.addObserver(
            forName: NSWorkspace.didWakeNotification, object: nil, queue: nil
        ) { [weak self] _ in
            self?.queue.async {
                guard let self else { return }
                // The app-level ExternalRecoveryMonitor owns the new-round
                // decision: it knows whether the path is back and defers a
                // wake until it is. The tunnel only probes here (A2's
                // behaviour); the recovered event reaches us through
                // `externalRecoveryEvent()`. Nothing is probed while the path
                // is known to be down.
                if self.lastPathSatisfied == false { return }
                self.probeNow(external: false)
            }
        }
        #endif
    }

    private static func removeWakeObserver(_ observer: NSObjectProtocol) {
        #if canImport(AppKit)
        NSWorkspace.shared.notificationCenter.removeObserver(observer)
        #endif
    }

    // MARK: Streams

    // MARK: On-demand port forwards

    private func forwardLocked(_ remotePort: Int) -> Int? {
        guard !stopped, haltError == nil, endpoint != nil else { return nil }
        if let existing = forwardTable.localPort(for: remotePort) { return existing }
        guard let local = forwardTable.reserve(remotePort) else { return nil }
        guard ArgoLocalPorts.shared.claim(local, .init(host: host.id, hostName: host.name, service: "端口转发（远程 :\(remotePort)）", remotePort: remotePort)) else {
            forwardTable.remove(remotePort)
            return nil
        }
        do {
            forwardListeners[remotePort] = try listenForward(local, remotePort: remotePort)
            scheduleForwardSweep()
            return local
        } catch {
            ArgoLocalPorts.shared.release(local, host: host.id)
            forwardTable.remove(remotePort)
            return nil
        }
    }

    private func listenForward(_ port: Int, remotePort: Int) throws -> NWListener {
        guard let nwPort = NWEndpoint.Port(rawValue: UInt16(clamping: port)), port > 0 else {
            throw GatewayError.localPort("本地端口 \(port) 不合法")
        }
        let params = LoopbackListener.parameters(port: nwPort)
        let listener: NWListener
        do { listener = try NWListener(using: params) } catch {
            throw GatewayError.localPort("无法监听本地端口 127.0.0.1:\(port)：\(error)")
        }
        listener.newConnectionHandler = { [weak self] conn in
            guard let self, Self.isLoopback(conn.endpoint) else { conn.cancel(); return }
            self.acceptForward(conn, remotePort: remotePort)
        }
        // A forward listener is optional: its failure closes this forward but
        // must not tear down the workspace connection.
        listener.stateUpdateHandler = { [weak self] state in
            if case .failed = state { self?.closeForward(remotePort) }
        }
        listener.start(queue: queue)
        return listener
    }

    private func acceptForward(_ local: NWConnection, remotePort: Int) {
        guard !stopped else { local.cancel(); return }
        forwardTable.opened(remotePort)
        local.start(queue: dataQueue)
        var header = GatewayHeader(op: .connect, credential: credential)
        header.host = "127.0.0.1"
        header.port = remotePort
        openGated(.auxiliary, header, stillWanted: { Self.isLive(local) }, watching: local) { [weak self] result in
            guard let self else {
                if case .success(let opened) = result { opened.connection.cancel() }
                local.cancel()
                return
            }
            switch result {
            case .success(let opened):
                self.join(local, opened.connection, toLocal: opened.rest, onClose: { [weak self] in self?.forwardTable.closed(remotePort) })
            case .failure:
                self.forwardTable.closed(remotePort)
                local.cancel()
            }
        }
    }

    private func closeForward(_ remotePort: Int) {
        forwardListeners.removeValue(forKey: remotePort)?.cancel()
        if let local = forwardTable.remove(remotePort) { ArgoLocalPorts.shared.release(local, host: host.id) }
        if forwardTable.isEmpty {
            forwardSweep?.cancel()
            forwardSweep = nil
        }
    }

    private func closeForwards() {
        forwardSweep?.cancel()
        forwardSweep = nil
        for listener in forwardListeners.values { listener.cancel() }
        forwardListeners = [:]
        for forward in forwardTable.entries { ArgoLocalPorts.shared.release(forward.localPort, host: host.id) }
        forwardTable.removeAll()
    }

    private func reapIdleForwards() {
        for forward in forwardTable.reap() {
            forwardListeners.removeValue(forKey: forward.remotePort)?.cancel()
            ArgoLocalPorts.shared.release(forward.localPort, host: host.id)
        }
        if forwardTable.isEmpty {
            forwardSweep?.cancel()
            forwardSweep = nil
        }
    }

    /// Reclaims forwards that have had no connection for the idle timeout.
    /// The sweep exists only while at least one forward is open.
    private func scheduleForwardSweep() {
        guard forwardSweep == nil, !stopped, !forwardTable.isEmpty else { return }
        let work = DispatchWorkItem { [weak self] in
            guard let self else { return }
            self.forwardSweep = nil
            self.reapIdleForwards()
            self.scheduleForwardSweep()
        }
        forwardSweep = work
        queue.asyncAfter(deadline: .now() + 30, execute: work)
    }

    private func open(_ header: GatewayHeader, timeout: TimeInterval = 10) async throws -> OpenedStream {
        final class OpenerBox: @unchecked Sendable {
            private let lock = NSLock()
            private var cancelled = false
            private var opener: StreamOpener?

            var isCancelled: Bool {
                lock.lock()
                defer { lock.unlock() }
                return cancelled
            }

            func set(_ o: StreamOpener?) {
                lock.lock()
                let cancelNow = cancelled
                if !cancelNow { opener = o }
                lock.unlock()
                if cancelNow { o?.cancel() }
            }

            func clear() {
                lock.lock()
                opener = nil
                lock.unlock()
            }

            func cancel() {
                lock.lock()
                cancelled = true
                let o = opener
                opener = nil
                lock.unlock()
                o?.cancel()
            }
        }
        let box = OpenerBox()
        let openID = UUID()
        return try await withTaskCancellationHandler {
            try await withCheckedThrowingContinuation { (c: CheckedContinuation<OpenedStream, Error>) in
                queue.async {
                    if box.isCancelled || Task.isCancelled {
                        c.resume(throwing: CancellationError())
                        return
                    }
                    if let e = self.haltError { c.resume(throwing: e); return }
                    if self.stopped { c.resume(throwing: CancellationError()); return }
                    guard self.host.transport != .tailcat || self.control != nil, let endpoint = self.endpoint else {
                        c.resume(throwing: GatewayError.network("控制连接已断开，请重试"))
                        return
                    }
                    let g = self.generation
                    let opener = StreamOpener.open(endpoint, header: header, queue: self.queue, timeout: timeout) { [weak self] result in
                        box.clear()
                        self?.pendingOpeners.removeValue(forKey: openID)
                        if box.isCancelled {
                            if case .success(let opened) = result { opened.connection.cancel() }
                            c.resume(throwing: CancellationError())
                            return
                        }
                        guard let self else {
                            if case .success(let opened) = result { opened.connection.cancel() }
                            c.resume(throwing: CancellationError())
                            return
                        }
                        if let e = self.haltError {
                            if case .success(let opened) = result { opened.connection.cancel() }
                            c.resume(throwing: e)
                            return
                        }
                        if self.stopped {
                            if case .success(let opened) = result { opened.connection.cancel() }
                            c.resume(throwing: CancellationError())
                            return
                        }
                        guard g == self.generation else {
                            if case .success(let opened) = result { opened.connection.cancel() }
                            c.resume(throwing: GatewayError.network("控制连接已断开，请重试"))
                            return
                        }
                        if case .failure(let e) = result, e.isFatal { self.halt(e) }
                        c.resume(with: result.mapError { $0 as Error })
                    }
                    if let opener {
                        self.pendingOpeners[openID] = opener
                        box.set(opener)
                    }
                }
            }
        } onCancel: {
            box.cancel()
        }
    }

    /// Opens a stream for a local connection; nil result means it failed
    /// (a fatal failure also halts the tunnel).
    private func openStream(_ header: GatewayHeader, log kind: StreamOpenLog.Kind? = nil,
                            _ done: @escaping (Result<OpenedStream, GatewayError>) -> Void) {
        guard !stopped, host.transport != .tailcat || control != nil, let endpoint else {
            done(.failure(.network("已断开")))
            return
        }
        let g = generation
        let started = Date()
        let openID = UUID()
        let opener = StreamOpener.open(endpoint, header: header, queue: dataQueue, callbackQueue: queue) { [weak self] result in
            self?.pendingOpeners.removeValue(forKey: openID)
            guard let self, !self.stopped, g == self.generation else {
                if case .success(let opened) = result { opened.connection.cancel() }
                done(.failure(.network("已断开")))
                return
            }
            if let kind {
                var reason: String?
                if case .failure(let e) = result { reason = e.localizedDescription }
                self.openLog.record(kind, seconds: Date().timeIntervalSince(started), error: reason)
            }
            if case .failure(let e) = result, e.isFatal { self.halt(e) }
            done(result)
        }
        if let opener {
            pendingOpeners[openID] = opener
        }
    }

    private func join(_ local: NWConnection, _ remote: NWConnection, toLocal: Data = Data(), toRemote: Data = Data(),
                      onClose: (() -> Void)? = nil) {
        guard !stopped else {
            local.cancel()
            remote.cancel()
            onClose?()
            return
        }
        let splice = Splice(local, remote, queue: dataQueue)
        splices.add(splice) { [weak splice] in splice?.close() }
        // Traffic after a control drop proves the stream's path still works,
        // in either direction: a download receives and an upload sends.
        // `notedGen` is confined to `dataQueue` (where `transferred` fires), so
        // steady-state transfers do zero cross-queue calls and at most one
        // locked `noteActivity` per outage.
        var notedGen: UInt64 = 0
        splice.transferred = { [weak self, weak splice] _, _ in
            guard let self, let splice else { return }
            let gen = self.splices.activeSuspectGeneration
            guard gen != 0, gen != notedGen else { return }
            notedGen = gen
            self.splices.noteActivity(splice)
        }
        splice.onClose = { [weak self, weak splice] in
            guard let removed = splice else {
                if let self, let onClose { self.queue.async { onClose() } }
                return
            }
            guard let self else { return }
            self.queue.async {
                self.splices.remove(removed)
                onClose?()
            }
        }
        splice.start(toA: toLocal, toB: toRemote)
    }

    private func listen(_ port: Int, _ accept: @escaping (NWConnection) -> Void) throws -> NWListener {
        guard let nwPort = NWEndpoint.Port(rawValue: UInt16(clamping: port)), port > 0 else {
            throw GatewayError.localPort("本地端口 \(port) 不合法")
        }
        // Loopback only, like ssh -L/-D with an explicit 127.0.0.1 bind.
        let params = LoopbackListener.parameters(port: nwPort)
        let listener: NWListener
        do { listener = try NWListener(using: params) } catch {
            throw GatewayError.localPort("无法监听本地端口 127.0.0.1:\(port)：\(error)")
        }
        listener.newConnectionHandler = { conn in
            guard Self.isLoopback(conn.endpoint) else {
                conn.cancel()
                return
            }
            accept(conn)
        }
        listener.stateUpdateHandler = { [weak self] state in
            if case .failed(let error) = state {
                self?.halt(.localPort("本地端口 127.0.0.1:\(port) 无法监听（\(describe(error))），请重新连接"))
            }
        }
        listener.start(queue: queue)
        return listener
    }

    static func isLoopback(_ endpoint: NWEndpoint) -> Bool {
        guard case .hostPort(let host, _) = endpoint else { return false }
        switch host {
        case .ipv4(let a): return a.isLoopback
        case .ipv6(let a): return a.isLoopback || a.asIPv4?.isLoopback == true
        default: return false
        }
    }

    private func serveHTTP(_ local: NWConnection) {
        local.start(queue: dataQueue)
        // A stream that is already open and authenticated, or an in-flight warm
        // open that finishes shortly: avoids paying three round trips when
        // requests arrive right after control hello.
        warmPool.claimOrWait(maxWait: Self.warmWait, stillWanted: { Self.isLive(local) }) { [weak self] warm in
            guard let self, !self.stopped else {
                warm?.connection.cancel()
                local.cancel()
                return
            }
            if let warm {
                guard Self.isLive(local) else {
                    warm.connection.cancel()
                    local.cancel()
                    return
                }
                self.join(local, warm.connection, toLocal: warm.rest)
                return
            }
            guard Self.isLive(local) else {
                local.cancel()
                return
            }
            self.openGated(.page, GatewayHeader(op: .http, credential: self.credential), log: .direct,
                           stillWanted: { Self.isLive(local) }, watching: local) { [weak self] result in
                switch result {
                case .success(let opened):
                    self?.warmPool.directOpened()
                    self?.join(local, opened.connection, toLocal: opened.rest)
                case .failure:
                    local.cancel()
                }
            }
        }
    }

    private func serveSocks(_ local: NWConnection) {
        local.start(queue: dataQueue)
        SocksHandshake(local, queue: dataQueue) { [weak self] request, rest in
            guard let self else { local.cancel(); return }
            self.queue.async {
                guard !self.stopped else { local.cancel(); return }
                var header = GatewayHeader(op: .connect, credential: self.credential)
                header.host = request.host
                header.port = request.port
                self.openGated(.auxiliary, header, stillWanted: { Self.isLive(local) }, watching: local) { [weak self] result in
                    guard let self else {
                        if case .success(let opened) = result { opened.connection.cancel() }
                        local.cancel()
                        return
                    }
                    switch result {
                    case .success(let opened):
                        local.send(content: Socks5.reply(.succeeded), completion: .contentProcessed { [weak self] error in
                            if error != nil {
                                local.cancel()
                                opened.connection.cancel()
                            } else {
                                guard let self else {
                                    local.cancel()
                                    opened.connection.cancel()
                                    return
                                }
                                self.queue.async {
                                    self.join(local, opened.connection, toLocal: opened.rest, toRemote: rest)
                                }
                            }
                        })
                    case .failure(let error):
                        local.send(content: Socks5.reply(Socks5.reply(for: error)), contentContext: .finalMessage, isComplete: true,
                                   completion: .contentProcessed { _ in local.cancel() })
                    }
                }
            }
        }.start()
    }

    /// True while a local connection can still carry a request; a browser or
    /// a SOCKS client may give up while its stream waits for a gate slot.
    private static func isLive(_ local: NWConnection) -> Bool {
        switch local.state {
        case .cancelled, .failed: return false
        default: return true
        }
    }

    /// While a local connection waits for a gate slot, a closed or failed
    /// connection cancels its queued job at once instead of holding waiting
    /// capacity; `Splice` installs its own handler once the stream is joined.
    private static func watchLocalClose(_ local: NWConnection, cancelling ticket: OpenGateTicket) {
        local.stateUpdateHandler = { state in
            switch state {
            case .failed, .cancelled:
                ticket.cancel()
            default:
                break
            }
        }
        if !Self.isLive(local) { ticket.cancel() }
    }

    /// Opens one stream for a local connection through the shared gate. The
    /// slot is held until the gateway has authenticated the stream (its
    /// header reply), so at most `maxDirectOpens` handshakes are in flight.
    @discardableResult
    private func openGated(_ priority: OpenGatePriority, _ header: GatewayHeader,
                           log kind: StreamOpenLog.Kind? = nil,
                           stillWanted: @escaping () -> Bool = { true },
                           watching local: NWConnection? = nil,
                           _ done: @escaping (Result<OpenedStream, GatewayError>) -> Void) -> OpenGateTicket {
        let ticket = openGate.submit(priority: priority, stillWanted: stillWanted, start: { [weak self] release in
            guard let self else { release(); done(.failure(.network("已断开"))); return }
            guard stillWanted() else { release(); done(.failure(.network("已断开"))); return }
            self.openStream(header, log: kind) { result in
                release()
                done(result)
            }
        }, cancelled: { done(.failure(.network("已断开"))) })
        if let local, ticket.isWaiting {
            Self.watchLocalClose(local, cancelling: ticket)
        }
        return ticket
    }


}

/// Reads the SOCKS5 greeting and CONNECT request from a local connection.
final class SocksHandshake: @unchecked Sendable {
    private let conn: NWConnection
    private let queue: DispatchQueue
    private let done: (Socks5.Request, Data) -> Void
    private var buffer = Data()
    private var greeted = false
    private var finished = false
    private var timeoutWork: DispatchWorkItem?

    init(_ conn: NWConnection, queue: DispatchQueue, done: @escaping (Socks5.Request, Data) -> Void) {
        self.conn = conn
        self.queue = queue
        self.done = done
    }

    func start() {
        queue.async { [self] in begin() }
    }

    private func begin() {
        let work = DispatchWorkItem { [weak self] in self?.fail(Data()) }
        timeoutWork = work
        queue.asyncAfter(deadline: .now() + 10, execute: work)
        read()
    }

    private func cancelTimeout() {
        timeoutWork?.cancel()
        timeoutWork = nil
    }

    private func read() {
        conn.receive(minimumIncompleteLength: 1, maximumLength: 1024) { [self] data, _, isComplete, error in
            guard !finished else { return }
            if let data { buffer.append(data) }
            advance()
            if !finished {
                if isComplete || error != nil || buffer.count > 600 { fail(Data()) } else { read() }
            }
        }
    }

    private func advance() {
        if !greeted {
            switch Socks5.parseGreeting(buffer) {
            case .needMore: return
            case .invalid(let answer): fail(answer); return
            case .done(_, let consumed):
                greeted = true
                buffer.removeFirst(consumed)
                conn.send(content: Socks5.methodAccepted, completion: .contentProcessed { _ in })
            }
        }
        switch Socks5.parseRequest(buffer) {
        case .needMore: return
        case .invalid(let answer): fail(answer)
        case .done(let request, let consumed):
            finished = true
            cancelTimeout()
            done(request, Data(buffer.dropFirst(consumed)))
        }
    }

    private func fail(_ answer: Data) {
        guard !finished else { return }
        finished = true
        cancelTimeout()
        if answer.isEmpty {
            conn.cancel()
        } else {
            conn.send(content: answer, contentContext: .finalMessage, isComplete: true, completion: .contentProcessed { [conn] _ in conn.cancel() })
        }
    }
}

#endif

/// Bounded synchronous wait for an async teardown block on a serial queue.
/// Lives outside `#if canImport(Network)` so Linux tests exercise the exact
/// timeout semantics used by `Tunnel.stopForTermination(timeout:)`.
public enum TunnelTermination {
    @discardableResult
    public static func run(on queue: DispatchQueue, timeout: TimeInterval,
                           _ work: @escaping @Sendable () -> Void) -> Bool {
        let sema = DispatchSemaphore(value: 0)
        queue.async {
            work()
            sema.signal()
        }
        let deadline: DispatchTime = timeout <= 0 ? .now() : .now() + max(0.01, timeout)
        return sema.wait(timeout: deadline) == .success
    }
}
