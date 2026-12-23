import AppKit
import Foundation
import LoomKit

/// One host's live connection, owned by the application rather than a window.
/// The single window shows every host's session and may come and go; the tunnel,
/// U049 budgets, registration state, attention/MacCap/file-transfer wiring and
/// local-runtime monitor stay alive across window rebuilds. Closing the window
/// only detaches its WebKit page and browser tabs.
@MainActor
final class HostSession {
    let hostID: UUID
    let core: HostSessionCore
    private(set) var host: LoomHost

    /// The window's browser tabs; nil while detached.
    private weak var tabs: BrowserTabsController?
    private var browserHost: BrowserHostConnection?
    private var domainCleanup: DomainCleanupConsumer?

    private var tunnel: Tunnel?
    private var connectTask: Task<Void, Never>?
    private var supersededConnectTask: Task<Void, Never>?
    private var launchTask: Task<Void, Never>?
    private var didReconnectInLastUpdate = false
    private var pendingDeviceToken: (seq: Int, token: String)?
    /// FT63-02: the running pass's overlay text and its once-a-second repaint.
    private var progress = ConnectProgress()
    private var progressTicker: Task<Void, Never>?
    /// An external wake/network event arrived while a connect pass was in
    /// flight. Since R2 this is set even when the pass has already created its
    /// Tunnel (hello, token, health): the event is forwarded to the
    /// Tunnel and kept here, so if the pass tears the Tunnel down and fails,
    /// the failure claims it. A successful pass or a new pass clears it.
    private var pendingExternalRound = false
    /// A live `browserViaDevMachine` toggle asked for `.reconnect` while a
    /// connect pass was already in flight; run `manualReconnect()` as soon as
    /// that pass finishes so the toggle is never dropped.
    private var pendingEgressReconnect = false
    private var connectSeq = 0
    private var stopped = false
    private var lastTunnelError: String?
    private var localPathWarning: String?
    private var localLifeNotice: String?
    private var localMonitorTask: Task<Void, Never>?
    private var localProbeGeneration: Int?
    private var localConnection = LocalRuntimeConnectionTracker()
    /// The newest gateway hello. A window that attaches later seeds its page
    /// recovery with it, so the first reconnect of a same-version host does not
    /// look like new server code and reload the page.
    private var lastHello: GatewayHello?
    /// The gateway hello whose `/api/health` capabilities and dependents are
    /// currently bound; a subsequent hello from a newer/different loomd triggers
    /// a fresh `/api/health` probe before declaring the route online.
    private var healthHello: GatewayHello?
    private var tunnelEventSeq = 0
    /// The newest progress text, replayed to a window that attaches while a
    /// connection pass is still running.
    private var lastStatus: (text: String, busy: Bool, retry: Bool)?
    private var activePort: Int
    private var activeSocksPort: Int
    /// What the browser tabs are actually configured with, not the saved
    /// switch: `true` when navigation goes through the dev machine (a positive
    /// SOCKS port, or a required port that is unavailable so navigation is
    /// paused), `false` when the tabs use this Mac's network directly. The page
    /// opens a dev machine's loopback only when this is true (R1/N1).
    private var appliedViaDevMachine = false
    private var nativeAttention = false
    /// The window re-renders status/overlay from these. Only the page host's
    /// session (the local one) drives the overlay, the page load and the banner;
    /// every other session reports through the host list the page shows.
    var onChange: (() -> Void)?
    var onStatus: ((String, Bool, Bool) -> Void)?
    /// The window resets its page-recovery state before a fresh connect.
    var onBeginConnect: (() -> Void)?
    /// A verified endpoint/token is ready for the page.
    var onPage: ((Int, String) -> Void)?
    var onHello: ((GatewayHello) -> Void)?
    /// The local runtime was re-verified with a new port or token; the window
    /// decides whether its page must navigate again.
    var onLocalEndpoint: ((LocalRuntimeEndpoint) -> Void)?
    /// Progress while the tunnel recovers by itself. The window shows it only
    /// when it has no page yet.
    var onTransportNotice: ((String) -> Void)?
    /// The transport stopped (budget exhausted or a halt); the page's attention
    /// navigation waits for the next connect.
    var onTransportStopped: (() -> Void)?
    var onEvaluate: ((String) -> Void)?
    var onRTT: ((Int) -> Void)?
    var onBanner: ((String?) -> Void)?
    var onBrowserFailure: (() -> Void)?
    /// Asked before changing the local runtime would strand live terminals.
    /// With no window attached, the running local runtime is kept.
    var confirmUpgrade: ((String) async -> Bool)?
    /// A manual reconnect also restarts the app-level registration channel.
    var onManualReconnect: (() -> Void)?
    /// The control stream said hello again; the app-level registration channel
    /// may also start a new round (at most once every 30 s).
    var onLinkRecovered: (() -> Void)?

    init(host: LoomHost) {
        self.hostID = host.id
        self.host = host
        self.core = HostSessionCore(
            hostID: host.id,
            kind: host.isLocal ? .local : .remote,
            name: host.displayName)
        self.activePort = host.localPort
        self.activeSocksPort = host.socksPort
        core.onOwedExternalRound = { [weak self] in self?.transportRoundDue() }
    }

    // MARK: Public projection

    var displayName: String { core.name }
    var kind: HostSessionKind { core.kind }
    var state: HostSessionState { core.state }
    var menuStatus: MenuBarHostStatus { core.menuStatus }
    var link: LinkState { core.link }
    var token: String? { core.token }
    var localPort: Int { core.localPort ?? activePort }
    var socksPort: Int { activeSocksPort }
    var isLocal: Bool { host.isLocal }
    var isOnline: Bool { core.state == .online }
    /// A connection pass is running. A second reconnect click is ignored until
    /// it ends, so repeated clicks are one connection task.
    var isConnecting: Bool { connectTask != nil || launchTask != nil }
    var hasActiveConnection: Bool { tunnel != nil || connectTask != nil || launchTask != nil }
    var lastRTT: Int? { core.rtt }
    var capabilities: [String] { core.capabilities }
    /// The host exposes native attention/reply streams; the page's badge
    /// counts must not be added to the same totals.
    var supportsNativeAttention: Bool { nativeAttention }

    /// The machine monitor (U165) reads any online host, the local runtime
    /// included, through its own verified port and token.
    var metricsRequest: (port: Int, token: String)? {
        guard core.state == .online, let port = core.localPort, let token = core.token else { return nil }
        return (port, token)
    }

    /// Remote host resource sampling needs the live tunnel port and token.
    var resourceRequest: (port: Int, token: String)? {
        guard kind == .remote, core.state == .online,
              let port = core.localPort, let token = core.token else { return nil }
        return (port, token)
    }

    func updateHost(_ host: LoomHost) {
        let previous = self.host
        self.host = host
        tabs?.observeBodies = BrowserObserveBodyRule(projectHosts: [host.address])
        core.updateName(host.displayName)
        didReconnectInLastUpdate = false
        if HostSessionCore.requiresReconnectForConfigChange(previous: previous, current: host),
           hasActiveConnection {
            didReconnectInLastUpdate = true
            reconnectForConfigChange()
            return
        }
        switch BrowserEgress.liveUpdateAction(previous: previous, current: host,
                                              hasTunnel: tunnel != nil,
                                              tunnelSocksPort: tunnel?.socksPort ?? 0,
                                              reserved: activeSocksPort) {
        case .none:
            break
        case .apply(let socksPort, let report):
            pendingEgressReconnect = false
            tabs?.configureNetwork(socksPort: socksPort, report: report)
            recordAppliedEgress(socksPort)
        case .reconnect:
            if connectTask != nil {
                pendingEgressReconnect = true
            } else {
                pendingEgressReconnect = false
                manualReconnect()
            }
        }
    }

    var attempts: (attempt: Int, max: Int, exhausted: Bool) {
        switch core.state {
        case .connecting(let attempt, let max):
            return (attempt, max, false)
        case .reconnecting(let attempt, let max):
            return (attempt, max, false)
        case .reconnectStopped(let attempt, let max):
            return (attempt, max, true)
        case .idle, .online, .failed, .needsPairing, .needsUpgrade, .deferred, .stopped:
            return (0, HostSessionLimits.maxTransportFailures, false)
        }
    }

    var statusMessage: String? {
        switch core.state {
        case .failed(let reason), .needsPairing(let reason), .needsUpgrade(let reason), .deferred(let reason): return reason
        case .reconnecting, .reconnectStopped: return lastTunnelError
        default: return nil
        }
    }

    /// What the host's row says while a pass runs: the newest progress text
    /// (reading the token, upgrading loomd), otherwise the same as `statusMessage`.
    private var rowDetail: String? {
        if case .connecting = core.state, let status = lastStatus, status.busy { return status.text }
        return statusMessage
    }

    /// The row the page lists for this host. `routeFault` is why the desktop
    /// router cannot reach it, if it cannot.
    func hostRow(routeFault: String?) -> NativeHostRow {
        NativeHostProjection.row(id: hostID, name: displayName, kind: kind, address: host.isLocal ? "" : host.gatewayLabel,
                                 state: core.state, detail: rowDetail, routeFault: routeFault,
                                 // A dev machine's loopback is only offered to the
                                 // Argo browser when its egress is really through
                                 // that machine; the local host is this Mac itself.
                                 browserViaDevMachine: host.isLocal ? false : appliedViaDevMachine)
    }

    /// What a page that loads later needs to know of this host's link.
    var linkSnapshot: NativeLinkSnapshot {
        let attempts = self.attempts
        return NativeLinkSnapshot(hostID: hostID, state: core.link,
                                  attempt: attempts.attempt > 0 ? attempts.attempt : nil,
                                  max: attempts.max, exhausted: attempts.exhausted,
                                  message: statusMessage, rtt: core.rtt)
    }

    // MARK: Attach / detach

    /// The window shows this host. Browser-host work is the only part tied to its page.
    func attach(tabs: BrowserTabsController) {
        self.tabs = tabs
        // Every saved host is attached when the window opens, also one that has
        // never connected and so has no reserved SOCKS port yet; that is not an
        // error to show. The connection pass configures the port before any page.
        let reserved = tunnel != nil ? tunnel!.socksPort : activeSocksPort
        let egress = BrowserEgress.socksPort(for: host, reserved: reserved)
        tabs.configureNetwork(socksPort: egress, report: false)
        recordAppliedEgress(egress)
        // FT119-02: failed responses from this dev machine keep their body head.
        tabs.observeBodies = BrowserObserveBodyRule(projectHosts: [host.address])
        if core.state == .online { startBrowserHost() }
        onChange?()
    }

    /// Records what the browser tabs were just configured with: `0` is this
    /// Mac's own network, a positive reserved SOCKS port is the dev machine, and
    /// `nil` (a required port is unavailable) pauses navigation inside the shell
    /// instead of falling back to this Mac. A change is pushed to the page so a
    /// dev machine's Argo port entry matches the real egress (R1).
    private func recordAppliedEgress(_ socksPort: Int?) {
        let applied = socksPort != 0
        guard applied != appliedViaDevMachine else { return }
        appliedViaDevMachine = applied
        // The host list is pushed by the core's change hook (HostSessionCenter
        // publishes the rows); `onChange` alone only updates the window title.
        core.onChange?()
    }

    /// The window closed. The transport, registration, attention, MacCap and
    /// file transfer remain; only the WebKit page and its browser host stop.
    func detach() {
        browserHost?.stop(reason: "detach")
        browserHost = nil
        tabs = nil
        onStatus = nil
        onPage = nil
        onHello = nil
        onLocalEndpoint = nil
        onTransportNotice = nil
        onTransportStopped = nil
        onEvaluate = nil
        onRTT = nil
        onBanner = nil
        onBrowserFailure = nil
        confirmUpgrade = nil
        onBeginConnect = nil
        onChange = nil
    }

    // MARK: Connection

    /// Application launch, before any window: connect in the background without
    /// asking the user anything. A host that would need the user (not paired,
    /// locked keychain) only records why it is waiting.
    func launchInBackground() {
        guard !stopped, core.state == .idle, launchTask == nil else { return }
        if host.isLocal {
            let outcome = HostLaunch.outcome(for: host) { .missing }
            if core.launch(outcome) { connect(manual: false) }
            return
        }
        let snapshot = host
        launchTask = Task { @MainActor [weak self] in
            let result = await Task.detached(priority: .userInitiated) { () -> (outcome: HostLaunchOutcome, token: String?) in
                var readToken: String?
                let outcome = HostLaunch.outcome(for: snapshot, token: {
                    let read = DeviceTokenStore.readNonInteractive(snapshot.id)
                    readToken = read.token
                    return read.access
                }, tailcat: snapshot.transport == .tailcat ? {
                    TailcatCredentialStore.readNonInteractive(snapshot.id).access
                } : nil)
                return (outcome, readToken)
            }.value
            guard let self else { return }
            self.launchTask = nil
            guard !Task.isCancelled, !self.stopped, self.core.state == .idle else { return }
            if self.host != snapshot {
                self.launchInBackground()
                return
            }
            if self.core.launch(result.outcome) {
                self.connect(manual: false)
                if let token = result.token {
                    self.pendingDeviceToken = (self.connectSeq, token)
                }
            }
        }
    }

    /// The page host's window attached, or the user clicked a deferred host's
    /// connect action. The core decides; none of the answers resets the U049
    /// budget, and an exhausted host waits for a manual reconnect.
    func startIfNeeded() {
        guard !stopped else { return }
        switch core.attachAction() {
        case .connect:
            connect(manual: false)
        case .loadPage:
            // A reopened window attaches to a live session and only needs its
            // page loaded with the existing credential.
            if let lastHello { onHello?(lastHello) }
            if let token = core.token { onPage?(localPort, token) }
            onChange?()
        case .unavailable:
            onStatus?(statusMessage ?? "该主机当前不可用，点「重新连接」继续。", false, true)
            onChange?()
        case .follow:
            // The pass started before this window existed: show where it is.
            if connectTask != nil, let status = lastStatus {
                onStatus?(status.text, status.busy, status.retry)
            } else {
                let attempts = self.attempts
                onStatus?("与远程的连接断开（\(attempts.attempt)/\(attempts.max)），自动重连中…\n\(lastTunnelError ?? "")",
                          true, false)
            }
            onChange?()
        }
    }

    func manualReconnect() {
        stopped = false
        guard connectTask == nil else { return }
        connect(manual: true)
        onManualReconnect?()
    }

    /// Replaces any live tunnel or in-flight connect pass after a transport,
    /// endpoint, certificate, device-id, or credential change so the session
    /// never stays pinned to stale transport settings or credentials.
    func reconnectForConfigChange() {
        stopped = false
        launchTask?.cancel(); launchTask = nil
        pendingDeviceToken = nil
        pendingEgressReconnect = false
        if let activeTask = connectTask {
            connectSeq += 1
            activeTask.cancel()
            endProgress()
            connectTask = nil
            stopTunnel()
            supersededConnectTask = activeTask
        }
        connect(manual: true)
        onManualReconnect?()
    }

    /// Called after saving rotated credentials (such as a fresh Tailcat PSK)
    /// when `HostStore.$hosts` may not have seen any changed `LoomHost` field.
    func reconnectForCredentialsChange() {
        if didReconnectInLastUpdate {
            didReconnectInLastUpdate = false
            return
        }
        guard hasActiveConnection else { return }
        reconnectForConfigChange()
    }

    /// Called after re-pairing an existing host: avoids double-reconnecting if
    /// `updateHost` already restarted the active session, and otherwise starts
    /// a fresh connect pass unconditionally.
    func reconnectAfterRepair() {
        if didReconnectInLastUpdate {
            didReconnectInLastUpdate = false
            return
        }
        reconnectForConfigChange()
    }

    private func connect(manual: Bool) {
        guard !stopped, connectTask == nil else { return }
        guard core.beginConnect(manual: manual) else {
            onStatus?("自动重连已停止（\(attempts.attempt)/\(attempts.max)）。点「重新连接」继续；合盖唤醒或网络恢复时会再自动尝试。", false, true)
            return
        }
        launchTask?.cancel(); launchTask = nil
        pendingDeviceToken = nil
        pendingExternalRound = false
        pendingEgressReconnect = false
        onBeginConnect?()
        stopLocalMonitor()
        browserHost?.stop(reason: "connect")
        browserHost = nil
        // Replace any previous transport. On a manual reconnect this is the
        // old live tunnel; on the first connect it is nil.
        stopTunnel()
        lastTunnelError = nil
        activeSocksPort = host.socksPort
        connectSeq += 1
        let seq = connectSeq
        progress.begin(now: Self.uptime())
        startProgressTicker()
        showStatus(host.isLocal ? "正在启动本地运行环境…"
                                : "正在连接 \(host.isPaired ? host.gatewayLabel : host.displayName)…",
                   busy: true, retry: false)
        let previousTask = supersededConnectTask
        supersededConnectTask = nil
        let isLocal = host.isLocal
        connectTask = Task { @MainActor [weak self] in
            if let previousTask {
                await previousTask.value
                guard let self, !self.stopped, self.connectSeq == seq, !Task.isCancelled else { return }
            }
            if isLocal {
                await self?.runLocal(seq: seq)
            } else {
                await self?.runRemote(seq: seq)
            }
            guard let self, self.connectSeq == seq else { return }
            self.connectTask = nil
            self.endProgress()
            if self.pendingEgressReconnect {
                self.pendingEgressReconnect = false
                if !self.stopped && !Task.isCancelled {
                    if !self.host.isLocal, self.host.browserViaDevMachine,
                       let tunnel = self.tunnel, tunnel.socksPort == 0 {
                        self.manualReconnect()
                    } else if !self.host.isLocal, self.tunnel == nil {
                        let egress = BrowserEgress.socksPort(for: self.host, reserved: self.activeSocksPort)
                        self.tabs?.configureNetwork(socksPort: egress, report: false)
                        self.recordAppliedEgress(egress)
                    }
                }
            }
        }
    }

    private nonisolated static func uptime() -> TimeInterval {
        Double(DispatchTime.now().uptimeNanoseconds) / 1_000_000_000
    }

    /// 「已等待 N 秒」 moves once a second; the repaint only runs during a pass.
    private func startProgressTicker() {
        progressTicker?.cancel()
        progressTicker = Task { @MainActor [weak self] in
            while !Task.isCancelled {
                try? await Task.sleep(nanoseconds: 1_000_000_000)
                guard let self, self.progress.active else { return }
                self.renderProgress()
            }
        }
    }

    private func endProgress() {
        progress.end()
        progressTicker?.cancel()
        progressTicker = nil
    }

    private func renderProgress() {
        guard progress.active else { return }
        let text = progress.text(now: Self.uptime())
        guard lastStatus?.text != text || lastStatus?.busy != true else { return }
        lastStatus = (text, true, false)
        onStatus?(text, true, false)
    }

    private func checkOpen(_ seq: Int) throws {
        try Task.checkCancellation()
        if stopped || seq != connectSeq { throw CancellationError() }
    }

    private func runRemote(seq: Int) async {
        do {
            do { try host.validate() } catch {
                core.connectFailed(reason: error.localizedDescription, pairingRequired: true)
                onStatus?(error.localizedDescription, false, true)
                return
            }
            let prefetched = pendingDeviceToken
            pendingDeviceToken = nil
            let hostID = host.id
            let resolvedToken: String?
            if let prefetched, prefetched.seq == seq {
                resolvedToken = prefetched.token
            } else {
                resolvedToken = try await Task.detached(priority: .userInitiated) {
                    try DeviceTokenStore.read(hostID)
                }.value
            }
            try checkOpen(seq)
            guard let deviceToken = resolvedToken else {
                core.connectFailed(reason: HostLaunch.missingTokenReason, pairingRequired: true)
                onStatus?(HostLaunch.missingTokenReason, false, true)
                return
            }

            let tailcatAddress: String?
            if host.transport == .tailcat {
                tailcatAddress = try await Task.detached(priority: .userInitiated) {
                    try TailcatCredentialStore.read(hostID)
                }.value
                try checkOpen(seq)
            } else {
                tailcatAddress = nil
            }

            let taken = Set(HostStore.shared.ports(except: hostID))
            let saved = HostStore.shared.host(hostID) ?? host
            let hostName = saved.name
            let localExclude = saved.socksPort > 0 && saved.socksPort != saved.localPort
                ? taken.union([saved.socksPort]) : taken
            let (localRes, socksRes) = try await Task.detached(priority: .userInitiated) { () throws -> (ArgoLocalPorts.Reservation, ArgoLocalPorts.Reservation) in
                guard let local = ArgoLocalPorts.shared.reserve(
                    preferred: saved.localPort,
                    owner: .init(host: hostID, hostName: hostName, service: "页面隧道"),
                    excluding: localExclude
                ) else {
                    throw GatewayError.localPort("没有可用的本地回环端口")
                }
                guard let socks = ArgoLocalPorts.shared.reserve(
                    preferred: saved.socksPort,
                    owner: .init(host: hostID, hostName: hostName, service: "SOCKS 出网"),
                    excluding: taken.union([local.port])
                ) else {
                    ArgoLocalPorts.shared.releaseReservation(local.port, token: local.token)
                    throw GatewayError.localPort("没有可用的本地回环端口")
                }
                return (local, socks)
            }.value
            defer {
                ArgoLocalPorts.shared.releaseReservation(localRes.port, token: localRes.token)
                ArgoLocalPorts.shared.releaseReservation(socksRes.port, token: socksRes.token)
            }
            try checkOpen(seq)
            let ports = (localRes.port, socksRes.port)
            activePort = ports.0
            activeSocksPort = ports.1
            HostStore.shared.setPorts(local: ports.0, socks: ports.1, for: hostID)
            let egress = BrowserEgress.socksPort(for: host, reserved: ports.1)
            tabs?.configureNetwork(socksPort: egress)
            recordAppliedEgress(egress)

            let tunnel = startTunnel(host, deviceToken: deviceToken, tailcatAddress: tailcatAddress, port: ports.0)
            let hello = try await tunnel.waitHello()
            // The 15 s of the control attempt that said hello also cover the token
            // and the health check (multihost design §4).
            let deadline = tunnel.attemptDeadline
            try checkOpen(seq)
            if let refusal = LoomdAPI.refusal(hello: hello, hostName: displayName) {
                stopTunnel()
                core.needsUpgrade(reason: refusal)
                pushConnection()
                onStatus?(refusal, false, true)
                return
            }

            showStatus("正在读取访问口令…", busy: true, retry: false)
            let token = try await tunnel.loomdToken(timeout: try deadline.checked(10, at: "读取访问口令"))
            try checkOpen(seq)
            showStatus("正在打开 Argo…", busy: true, retry: false)
            let opening = "正在打开 Argo…"
            let healthLimit = try deadline.checked(20, at: "健康检查")
            let waited = await Health.waitDetailed(port: ports.0, token: token, timeout: healthLimit, onAttempt: { [weak self] k in
                Task { @MainActor in
                    self?.progress.healthAttempt(k, during: opening)
                    self?.renderProgress()
                }
            })
            guard let health = waited.info else { throw healthFailure(host, waited, limit: healthLimit) }
            try checkOpen(seq)
            healthHello = hello
            core.transportOnline(port: ports.0, token: token,
                                 capabilities: health.capabilities ?? [])
            if core.macRecovery.isExhausted || core.attentionRecovery.isExhausted { core.restartStreamsAfterExternalEvent(linkRecovered: true) }
            onLinkRecovered?()
            bindRemoteDependents(port: ports.0, token: token, health: health, tunnel: tunnel)
            pushConnection()
            // Record the hello before the page loads,
            // so a later same-version hello does not look like new server code.
            lastHello = hello
            onHello?(hello)
            pendingExternalRound = false
            onPage?(ports.0, token)
            activateHostServices()
        } catch is CancellationError {
            guard !stopped, connectSeq == seq, !Task.isCancelled else { return }
            let error = GatewayError.network("连接已中断，请重试")
            stopTunnel()
            core.connectFailed(reason: error.localizedDescription, pairingRequired: false,
                               retryable: RecoveryFailure.isRetryable(error))
            pushConnection()
            onStatus?(error.localizedDescription, false, true)
            claimPendingExternalRound()
        } catch {
            guard !stopped, connectSeq == seq else { return }
            stopTunnel()
            if let gateway = error as? GatewayError, gateway.isFatal {
                core.transportHalted(reason: error.localizedDescription, pairingRequired: true)
            } else {
                core.connectFailed(reason: error.localizedDescription, pairingRequired: false,
                                   retryable: RecoveryFailure.isRetryable(error))
            }
            pushConnection()
            onStatus?(error.localizedDescription, false, true)
            claimPendingExternalRound()
        }
    }

    private func runLocal(seq: Int) async {
        do {
            guard Arch.current != nil else {
                throw LocalRuntimeError.manifest("无法确定当前 Mac 架构")
            }
            let preferred = HostStore.shared.host(host.id)?.localPort
            var pathWarned = false
            let confirmLocal: (@Sendable (String) async -> Bool)? = confirmUpgrade.map { cb in
                { body in await MainActor.run { cb }(body) }
            }
            let endpoint = try await LocalRuntimeCenter.shared.start(
                hostID: host.id, preferredPort: preferred,
                confirmUpgrade: confirmLocal,
                progress: { [weak self] text in self?.showStatus(text, busy: true, retry: false) },
                pathWarning: { [weak self] text in
                    pathWarned = true
                    self?.localPathWarning = text
                    self?.refreshBanner()
                })
            if !pathWarned {
                localPathWarning = nil
                refreshBanner()
            }
            try checkOpen(seq)
            activePort = endpoint.port
            activeSocksPort = 0
            if !HostStore.shared.setPorts(local: endpoint.port, socks: 0, for: host.id) {
                HostStore.shared.reconcileLocalPort(endpoint.port, for: host.id)
            }
            tabs?.configureNetwork(socksPort: 0)
            recordAppliedEgress(0)
            _ = localConnection.verified(endpoint)
            core.localOnline(port: endpoint.port, token: endpoint.token,
                             capabilities: endpoint.health.capabilities ?? [])
            ensureLocalPortClaimed(endpoint.port)
            bindLocalDependents(endpoint)
            pushConnection()
            onLocalEndpoint?(endpoint)
            onPage?(endpoint.port, endpoint.token)
            beginLocalMonitor()
        } catch is CancellationError {
        } catch {
            guard !stopped, connectSeq == seq else { return }
            stopTunnel()
            core.connectFailed(reason: error.localizedDescription, pairingRequired: false,
                               retryable: false) // local runtime problems need the user
            pushConnection()
            onStatus?(error.localizedDescription, false, true)
        }
    }

    private func ensureLocalPortClaimed(_ port: Int) {
        if !ArgoLocalPorts.shared.listening(host: host.id).contains(where: { $0.port == port }) {
            ArgoLocalPorts.shared.claim(port, .init(host: host.id, hostName: core.name, service: "本地运行时 Argo"))
        }
    }

    private func healthFailure(_ host: LoomHost, _ waited: Health.Wait, limit: TimeInterval) -> Error {
        var text = "已连上远程网关，但 \(Int(limit.rounded(.up))) 秒内没有打开 Argo（\(host.gatewayLabel)）。"
        if let reason = waited.lastFailure { text += "\n健康检查共 \(waited.attempts) 次，最近一次：\(reason)" }
        if let lastTunnelError, !lastTunnelError.isEmpty { text += "\n最近的连接错误：\(lastTunnelError)" }
        // A stream that fails to open only closes its local connection, so the
        // reason would otherwise be lost: say what the opens did meanwhile.
        if let summary = tunnel?.openSummary() { text += "\n通道打开情况：\(summary)" }
        // A timeout, not a local/manifest problem: a wake or network recovery
        // may retry it (U049), so classify it as a gateway timeout.
        return GatewayError.timeout(text)
    }

    private func startTunnel(_ host: LoomHost, deviceToken: String, tailcatAddress: String?,
                             port: Int) -> Tunnel {
        let tunnel = Tunnel(host: host, localPort: port,
                            socksPort: BrowserEgress.socksPort(for: host, reserved: activeSocksPort) ?? 0,
                            token: deviceToken, tailcatAddress: tailcatAddress,
                            queue: core.transportQueue, recovery: core.transportBudget,
                            disconnects: core.transportDrops,
                            performanceMode: PerformanceModeCenter.shared.mode)
        tunnel.onState = { [weak self, weak tunnel] state in
            Task { @MainActor in
                // Ignore a tunnel that was replaced or stopped meanwhile.
                guard let self, let tunnel, tunnel === self.tunnel, !self.stopped else { return }
                self.tunnelEventSeq += 1
                switch state {
                case .starting(let attempt, let max):
                    self.core.transportStarting(attempt: attempt, max: max)
                    self.pushConnection()
                    if self.connectTask == nil {
                        self.onTransportNotice?("正在重新连接远程（\(attempt)/\(max)）…")
                    } else {
                        // FT63-02: a first connect waits for this tunnel's hello.
                        self.progress.tunnelStarting(attempt: attempt, max: max)
                        self.renderProgress()
                    }
                case .exited(let message, let attempt, let max):
                    self.lastTunnelError = message
                    self.core.transportExited(message: message, attempt: attempt, max: max)
                    self.browserHost?.stop(reason: "disconnect")
                    self.browserHost = nil
                    self.pushConnection()
                    if self.connectTask == nil {
                        self.onTransportNotice?("与远程的连接断开（\(attempt)/\(max)），自动重连中…\n\(message)")
                    } else {
                        self.progress.tunnelExited(message: message, attempt: attempt, max: max)
                        self.renderProgress()
                    }
                case .exhausted(let message, let attempt, let max):
                    // Stop every dependent automatically: the page sockets wait
                    // for a user reconnect instead of burning their own budget.
                    // PTYs and agents on the dev machine are untouched.
                    self.lastTunnelError = message
                    self.core.transportExhausted(message: message, attempt: attempt, max: max)
                    self.pushConnection()
                    self.disconnect()
                    self.showStatus("自动重连已停止（\(attempt)/\(max)）。\n\(message)\n终端和 Agent 仍在远程上运行，点「重新连接」继续；合盖唤醒或网络恢复时会再自动尝试。",
                                    busy: false, retry: true)
                }
            }
        }
        tunnel.onHello = { [weak self, weak tunnel] hello in
            Task { @MainActor in
                guard let self, let tunnel, tunnel === self.tunnel, !self.stopped else { return }
                self.tunnelEventSeq += 1
                let eventSeq = self.tunnelEventSeq
                self.lastHello = hello
                self.progress.linkUp()
                // Initial/manual connect passes have core.token == nil until runRemote
                // completes LoomdAPI checks, token fetch, and /api/health; only a
                // reconnect hello for an already-established session runs here.
                guard let token = self.core.token else { return }
                // The desktop route was marked offline when the control stream
                // dropped. A fresh hello is the reconnect boundary: declare the
                // host again with the token that belongs to the daemon. When
                // the daemon binary changed (e.g. after a remote update),
                // refresh the token and re-probe /api/health before declaring
                // online so capabilities and dependents reflect the new build.
                var activeToken = token
                let daemonChanged = self.healthHello.map { prev in
                    prev.version != hello.version || prev.commit != hello.commit
                        || (prev.build ?? 0) != (hello.build ?? 0)
                } ?? false
                if daemonChanged {
                    if let refusal = LoomdAPI.refusal(hello: hello, hostName: self.displayName) {
                        self.stopTunnel()
                        self.core.needsUpgrade(reason: refusal)
                        self.pushConnection()
                        self.onStatus?(refusal, false, true)
                        return
                    }
                    let port = self.localPort
                    let fetchedToken = (try? await tunnel.loomdToken(timeout: 10)) ?? ""
                    guard !self.stopped, tunnel === self.tunnel,
                          self.tunnelEventSeq == eventSeq, self.core.token == token else { return }
                    let refreshed = fetchedToken.isEmpty ? nil : await Health.wait(port: port, token: fetchedToken, timeout: 10)
                    guard !self.stopped, tunnel === self.tunnel,
                          self.tunnelEventSeq == eventSeq, self.core.token == token else { return }
                    guard let health = refreshed else {
                        self.stopTunnel()
                        let reason = "远程守护进程重启后健康检查未通过，请稍后重连"
                        self.core.connectFailed(reason: reason, pairingRequired: false, retryable: true)
                        self.pushConnection()
                        self.onStatus?(reason, false, true)
                        return
                    }
                    activeToken = fetchedToken
                    if activeToken != token {
                        self.browserHost?.stop(reason: "token")
                        self.browserHost = nil
                    }
                    self.healthHello = hello
                    self.core.transportOnline(port: port, token: activeToken,
                                              capabilities: health.capabilities ?? [])
                    self.bindRemoteDependents(port: port, token: activeToken, health: health, tunnel: tunnel)
                } else {
                    self.core.transportOnline(port: self.localPort, token: activeToken,
                                              capabilities: self.core.capabilities)
                }
                self.domainCleanupConsumer().drain(port: self.localPort, token: activeToken)
                self.core.markLinkUp()
                self.pushConnection()
                // A new control generation is the recovery boundary: a stream
                // that used up its own three attempts gets a new round even if
                // no wake event arrived. This is D53: the tunnel is back, so
                // the lower-level channels follow it rather than being an
                // independent "automatic reconnect". Each recovery keeps its
                // 30 s gate.
                self.core.restartStreamsAfterExternalEvent(linkRecovered: true)
                self.onLinkRecovered?()
                self.startBrowserHost()
                self.onHello?(hello)
            }
        }
        tunnel.onRTT = { [weak self, weak tunnel] ms in
            Task { @MainActor in
                guard let self, let tunnel, tunnel === self.tunnel, !self.stopped else { return }
                self.core.updateRTT(ms)
                if let onRTT = self.onRTT {
                    onRTT(ms)
                } else {
                    self.onEvaluate?(NativeBridge.rtt(ms, hostID: self.hostID))
                }
            }
        }
        tunnel.onHalt = { [weak self, weak tunnel] error in
            Task { @MainActor in
                guard let self, let tunnel, tunnel === self.tunnel, !self.stopped else { return }
                self.tunnelEventSeq += 1
                // Certificate changed or credential refused: nothing more goes
                // through this tunnel, and the page must not look connected.
                self.lastTunnelError = error.localizedDescription
                self.core.transportHalted(reason: error.localizedDescription,
                                          pairingRequired: error.isFatal)
                self.pushConnection()
                self.disconnect()
                self.showStatus(error.localizedDescription, busy: false, retry: true)
            }
        }
        self.tunnel = tunnel
        tunnel.start()
        return tunnel
    }

    private func showStatus(_ text: String, busy: Bool, retry: Bool) {
        if busy, progress.active {
            progress.step(text, now: Self.uptime())
            renderProgress()
            return
        }
        // A failure or stop ends the pass's progress text.
        if !busy { endProgress() }
        lastStatus = (text, busy, retry)
        onStatus?(text, busy, retry)
    }

    // MARK: Dependents

    private func bindRemoteDependents(port: Int, token: String, health: Health.Info, tunnel: Tunnel) {
        FileTransferCenter.shared.connect(hostID, port: port, token: token,
                                          supported: health.has("files.transfer"))
        MacCapCenter.shared.connect(host: host, port: port, token: token,
                                    tunnel: tunnel, recovery: core.macRecovery)
        nativeAttention = health.has("agents.attention") && health.has("agents.replies")
        AttentionCenter.shared.connect(host: host, port: port, token: token,
                                       supported: nativeAttention, recovery: core.attentionRecovery)
    }

    private func bindLocalDependents(_ endpoint: LocalRuntimeEndpoint) {
        if let identity = localConnection.identity {
            core.browserRecovery.bindVerifiedLocalRuntime(identity)
        }
        FileTransferCenter.shared.connect(hostID, port: endpoint.port, token: endpoint.token,
                                          supported: endpoint.health.has("files.transfer"))
        MacCapCenter.shared.connect(host: host, port: endpoint.port, token: endpoint.token,
                                    transport: LocalGatewayChannels(), recovery: core.macRecovery)
        nativeAttention = endpoint.health.has("agents.attention") && endpoint.health.has("agents.replies")
        AttentionCenter.shared.connect(host: host, port: endpoint.port, token: endpoint.token,
                                       supported: nativeAttention, recovery: core.attentionRecovery)
    }

    private func unbindLocalDependents(forTermination: Bool = false) {
        browserHost?.stop(reason: "disconnect")
        browserHost = nil
        FileTransferCenter.shared.disconnect(hostID)
        AttentionCenter.shared.disconnect(hostID)
        MacCapCenter.shared.disconnect(hostID, forTermination: forTermination)
    }

    private func unbindDependents(forTermination: Bool = false) {
        browserHost?.stop(reason: "disconnect")
        browserHost = nil
        FileTransferCenter.shared.disconnect(hostID)
        AttentionCenter.shared.disconnect(hostID)
        MacCapCenter.shared.disconnect(hostID, forTermination: forTermination)
    }

    // MARK: Local monitor

    private func beginLocalMonitor() {
        guard host.isLocal else { return }
        localMonitorTask?.cancel()
        let generation = core.beginLocalWatch()
        localLifeNotice = nil
        refreshBanner()
        localMonitorTask = Task { @MainActor [weak self] in
            while !Task.isCancelled {
                try? await Task.sleep(nanoseconds: 15_000_000_000)
                guard let self, !self.stopped, self.host.isLocal,
                      self.core.isCurrentLocalWatch(generation),
                      !self.core.localWatchExhausted else { return }
                await self.probeLocal(generation: generation)
            }
        }
    }

    private func stopLocalMonitor() {
        localMonitorTask?.cancel()
        localMonitorTask = nil
        localProbeGeneration = nil
        core.stopLocalWatch()
        localLifeNotice = nil
        refreshBanner()
    }

    private func probeLocal(generation: Int) async {
        guard !stopped, host.isLocal, core.isCurrentLocalWatch(generation),
              !core.localWatchExhausted, localProbeGeneration == nil else { return }
        localProbeGeneration = generation
        defer { if localProbeGeneration == generation { localProbeGeneration = nil } }
        do {
            let endpoint = try await LocalRuntimeCenter.shared.probe()
            guard !Task.isCancelled, !stopped, core.isCurrentLocalWatch(generation) else { return }
            let wasOnline = core.state == .online
            let wasLive = core.link == .live
            let hadNotice = localLifeNotice != nil
            let changed = localConnection.verified(endpoint)
            var reregistered = false
            if changed {
                // A replacement/restart is a new local connection boundary:
                // revoke the old browser epoch and drop all immutable endpoint
                // holders before binding the verified endpoint once.
                unbindLocalDependents()
                activePort = endpoint.port
                activeSocksPort = 0
                if !HostStore.shared.setPorts(local: endpoint.port, socks: 0, for: host.id) {
                    HostStore.shared.reconcileLocalPort(endpoint.port, for: host.id)
                }
                tabs?.configureNetwork(socksPort: 0)
                recordAppliedEgress(0)
                core.localOnline(port: endpoint.port, token: endpoint.token,
                                 capabilities: endpoint.health.capabilities ?? [])
                ensureLocalPortClaimed(endpoint.port)
                core.restartStreamsAfterExternalEvent(linkRecovered: true)
                bindLocalDependents(endpoint)
                onLocalEndpoint?(endpoint)
            } else if core.registration == nil {
                // A transient failure took the local declaration offline and the
                // same incarnation answered again: declare it once more, since
                // no remote can register before the local host is declared.
                if !HostStore.shared.setPorts(local: endpoint.port, socks: 0, for: host.id) {
                    HostStore.shared.reconcileLocalPort(endpoint.port, for: host.id)
                }
                core.localOnline(port: endpoint.port, token: endpoint.token,
                                 capabilities: endpoint.health.capabilities ?? [])
                ensureLocalPortClaimed(endpoint.port)
                reregistered = true
            } else if !ArgoLocalPorts.shared.listening(host: host.id).contains(where: { $0.port == endpoint.port }) {
                if !HostStore.shared.setPorts(local: endpoint.port, socks: 0, for: host.id) {
                    HostStore.shared.reconcileLocalPort(endpoint.port, for: host.id)
                }
                ensureLocalPortClaimed(endpoint.port)
            }
            core.localProbeSucceeded()
            localLifeNotice = nil
            if changed || reregistered || hadNotice || !wasOnline || !wasLive {
                refreshBanner()
                if changed && wasLive {
                    // A local daemon restart between two 15 s probes keeps
                    // core.link == .live throughout; pulse unknown -> live so
                    // exhausted local LiveSockets on a kept page reconnect and
                    // emit transport-reconnect without reloading the document.
                    onEvaluate?(NativeBridge.connection(.unknown, hostID: hostID))
                }
                pushConnection()
            }
            if browserHost == nil { startBrowserHost() }
        } catch {
            guard !Task.isCancelled, !stopped, core.isCurrentLocalWatch(generation) else { return }
            localConnection.invalidate()
            unbindLocalDependents()
            core.markLinkDown()
            let event = core.localProbeFailed(error.localizedDescription)
            switch event {
            case .failure(let count):
                localLifeNotice = "本地运行环境探测失败（\(count)/3）：\(error.localizedDescription)\nAgent 浏览器授权已撤销；恢复后需重新授权。正在继续探测。"
                refreshBanner()
            case .exhausted:
                localMonitorTask?.cancel()
                localMonitorTask = nil
                localLifeNotice = "本地运行环境连续 3 次不可用，自动探测已停止。\(error.localizedDescription)\n终端/PTY 仍由本地守护进程保留；点重试恢复查看。"
                refreshBanner()
                showStatus("本地运行环境不可用。\(error.localizedDescription)", busy: false, retry: true)
            case .live, .none:
                break
            }
            pushConnection()
        }
    }

    private func refreshBanner() {
        let parts = [localPathWarning, localLifeNotice].compactMap { $0 }
        onBanner?(parts.isEmpty ? nil : parts.joined(separator: "\n"))
    }

    // MARK: Link / UI bridge

    private func pushConnection() {
        let live = core.link == .live
        AttentionCenter.shared.link(hostID, live: live)
        MacCapCenter.shared.link(hostID, live: live)
        let attempts = self.attempts
        let message = statusMessage
        onEvaluate?(NativeBridge.connection(
            core.link,
            hostID: hostID,
            attempt: attempts.attempt > 0 ? attempts.attempt : nil,
            max: attempts.max,
            exhausted: attempts.exhausted,
            message: message))
        onChange?()
    }

    // MARK: Browser

    private func startBrowserHost() {
        guard !stopped, browserHost == nil, let token = core.token, let tabs else { return }
        let connection = BrowserHostConnection(port: localPort, token: token, tabs: tabs,
                                               recovery: core.browserRecovery)
        browserHost = connection
        connection.onExhausted = { [weak self, weak connection] in
            guard let self, let connection, self.browserHost === connection else { return }
            self.onBrowserFailure?()
        }
        connection.start()
    }

    func retryBrowserHost() {
        browserHost?.retry()
    }

    private func domainCleanupConsumer() -> DomainCleanupConsumer {
        if let domainCleanup { return domainCleanup }
        let consumer = DomainCleanupConsumer(hostID: hostID) { [weak self] js in
            self?.onEvaluate?(js)
        }
        domainCleanup = consumer
        return consumer
    }

    func drainDomainCleanup() {
        guard !stopped, let token = core.token else { return }
        domainCleanupConsumer().drain(port: localPort, token: token)
    }

    // The page and its hosts can become ready in either order. Both operations
    // already check the session token and whether they have work to do.
    private func activateHostServices() {
        startBrowserHost()
        drainDomainCleanup()
    }

    func pageDidLoad() {
        pushConnection()
        activateHostServices()
    }

    // MARK: Ports / resources

    /// Opens one of this host's ports in the system browser. `path` keeps a
    /// terminal link's path/query and `secure` its https scheme (X3); a local
    /// host opens it directly, a dev machine through an on-demand tunnel. The
    /// page cannot turn this into a request for another host: only a path is
    /// accepted, never a scheme or authority.
    func openWorkspacePort(_ port: Int, path requestedPath: String? = nil, secure: Bool = false) {
        guard let path = BrowserEgress.checkedForwardPath(requestedPath ?? "/") else {
            onEvaluate?("window.dispatchEvent(new CustomEvent('loom:native',{detail:{type:'portsError',message:'无效的端口路径，没有打开系统浏览器'}}))")
            return
        }
        if host.isLocal {
            if let url = BrowserEgress.forwardedURL(port: port, path: path, secure: secure, host: "localhost") {
                NSWorkspace.shared.open(url)
            }
            return
        }
        guard let tunnel, let local = tunnel.forward(remotePort: port),
              let url = BrowserEgress.forwardedURL(port: local, path: path, secure: secure) else {
            onEvaluate?("window.dispatchEvent(new CustomEvent('loom:native',{detail:{type:'portsError',message:'无法建立到远程端口 \(port) 的转发，请检查连接后重试'}}))")
            return
        }
        NSWorkspace.shared.open(url)
    }

    func probe() {
        if host.isLocal {
            let generation = core.localWatchGeneration
            guard localMonitorTask != nil, !core.localWatchExhausted else { return }
            Task { await probeLocal(generation: generation) }
        } else {
            tunnel?.probe()
        }
    }

    /// A wake or a network that came back (from the app-level monitor). A live
    /// tunnel handles its own control stream; an in-flight connect pass keeps
    /// the event for its failure path; with neither, the session starts the
    /// new transport round itself. The notification, Mac capability and
    /// registration streams recover independently of the tunnel here.
    func externalRecoveryEvent() {
        guard !stopped else { return }
        core.restartStreamsAfterExternalEvent()
        guard !host.isLocal else { return }
        forwardExternalRound()
    }

    /// A path update while it stayed satisfied (Wi-Fi or VPN switch): probe
    /// the control stream, never start a new round. A2 behaved the same way.
    func pathChanged() {
        guard !host.isLocal else { return }
        tunnel?.probe()
    }

    /// An external event refused by the 30 s gate has matured. The decision is
    /// the same as a fresh event: a live tunnel handles it, an in-flight pass
    /// keeps it, otherwise a retryable state starts a round.
    private func transportRoundDue() {
        guard !stopped else { return }
        guard !host.isLocal else { return }
        forwardExternalRound()
    }

    /// Applies `HostSessionCore.externalRoundDecision`. R2: while a connect
    /// pass is in flight the event is remembered even when a tunnel already
    /// exists, because that pass may tear the tunnel down and fail.
    private func forwardExternalRound() {
        let decision = core.externalRoundDecision(hasTunnel: tunnel != nil,
                                                  connectInFlight: connectTask != nil)
        if decision.recordPending { pendingExternalRound = true }
        switch decision.action {
        case .forwardToTunnel: tunnel?.externalRecoveryEvent()
        case .startRound: startExternalTransportRound()
        case .none: break
        }
    }

    /// Starts the new round for an external event, if the state allows it. A
    /// `.failed` pass is only retryable when it was a network/timeout failure.
    private func startExternalTransportRound() {
        guard !stopped, !host.isLocal, connectTask == nil, core.canStartExternalRound else { return }
        guard core.restartTransportAfterExternalEvent() else { return }
        connect(manual: false)
    }

    /// An in-flight pass failed while an external event was waiting. The event
    /// is now proven needed: end this pass first (connect bumps connectSeq, so
    /// the old task's cleanup cannot clear the new one), then start the round.
    private func claimPendingExternalRound() {
        guard !stopped, !host.isLocal, core.claimsPendingRound(pendingExternalRound) else {
            pendingExternalRound = false
            return
        }
        pendingExternalRound = false
        NSLog("Argo 恢复[%@]: 在途 attempt 失败后兑现 t=%.1f",
              core.transportCycleLabel, MonotonicClock.now())
        connectTask = nil
        if core.restartTransportAfterExternalEvent() { connect(manual: false) }
    }

    // MARK: Lifecycle

    /// Ends this pass and its transport after exhaustion or a halt. A late
    /// connect task must not touch a newer tunnel, so the generation moves on.
    private func disconnect() {
        stopLocalMonitor()
        launchTask?.cancel(); launchTask = nil
        pendingDeviceToken = nil
        pendingEgressReconnect = false
        didReconnectInLastUpdate = false
        connectSeq += 1
        connectTask?.cancel()
        endProgress()
        connectTask = nil
        supersededConnectTask = nil
        stopTunnel()
        onTransportStopped?()
    }

    /// The tunnel's recent stream opens, for the Doctor; nil without a tunnel.
    var tunnelOpenReport: (summary: String?, failed: Int)? { tunnel?.openReport() }

    func closeForwardedPort(_ port: Int) { tunnel?.closeForwardedPort(port) }

    func applyPerformanceMode(_ mode: PerformanceMode) {
        tunnel?.setPerformanceMode(mode)
    }

    func stopTunnel(forTermination: Bool = false, timeout: TimeInterval = 0.25) {
        tunnelEventSeq += 1
        healthHello = nil
        if host.isLocal {
            unbindLocalDependents(forTermination: forTermination)
            _ = localConnection.invalidate()
        } else {
            unbindDependents(forTermination: forTermination)
        }
        if forTermination {
            tunnel?.stopForTermination(timeout: timeout)
        } else {
            tunnel?.stop()
        }
        tunnel = nil
    }

    /// Application quit: end the transport but leave the host saved. The
    /// registration WebSocket closing already revokes every server-side route.
    func shutdown(forTermination: Bool = false, timeout: TimeInterval = 0.25) {
        stopped = true
        launchTask?.cancel(); launchTask = nil
        pendingDeviceToken = nil
        pendingEgressReconnect = false
        didReconnectInLastUpdate = false
        connectSeq += 1
        connectTask?.cancel()
        endProgress()
        connectTask = nil
        supersededConnectTask = nil
        stopLocalMonitor()
        stopTunnel(forTermination: forTermination, timeout: timeout)
        domainCleanup?.shutdown()
        core.shutdown()
    }

    /// Explicit user disconnect (e.g. Local Ports「断开该远程」): stop the
    /// session, mark its desktop router registration offline, and publish the
    /// link change to AttentionCenter, MacCapCenter, and the page.
    func disconnectByUser() {
        stopped = true
        disconnect()
        domainCleanup?.stop()
        core.disconnectedByUser()
        pushConnection()
    }

    /// The saved host was removed: send `unregister` before dropping it.
    func remove() {
        stopped = true
        launchTask?.cancel(); launchTask = nil
        pendingDeviceToken = nil
        pendingEgressReconnect = false
        didReconnectInLastUpdate = false
        connectSeq += 1
        connectTask?.cancel()
        endProgress()
        connectTask = nil
        supersededConnectTask = nil
        stopLocalMonitor()
        stopTunnel()
        domainCleanup?.shutdown()
        core.removed()
    }

}
