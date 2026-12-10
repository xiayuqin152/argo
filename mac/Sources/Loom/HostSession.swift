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
    private lazy var domainCleanup = DomainCleanupConsumer(hostID: hostID) { [weak self] js in
        self?.onEvaluate?(js)
    }

    private var tunnel: Tunnel?
    private var connectTask: Task<Void, Never>?
    private var launchTask: Task<Void, Never>?
    private var pendingDeviceToken: (seq: Int, token: String)?
    /// FT63-02: the running pass's overlay text and its once-a-second repaint.
    private var progress = ConnectProgress()
    private var progressTicker: Task<Void, Never>?
    /// FT63-03: the upload running behind a shown page.
    private var background = BackgroundUpgrade()
    private var backgroundTask: Task<Void, Never>?
    /// The title bar strip while an upload runs behind the page.
    var backgroundStatus: String? { background.status }
    var onBackgroundStatus: ((String?) -> Void)?
    /// An external wake/network event arrived while a connect pass was in
    /// flight. Since R2 this is set even when the pass has already created its
    /// Tunnel (hello, token, health, upgrade): the event is forwarded to the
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
    /// Which page-dependent work may run now. A dev machine can connect after
    /// the window's page loaded, so this is driven by its own connection too.
    private var ready = HostReadyDelivery()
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
    /// D64: the next pass pushes the bundled loomd even with the automatic upgrade off.
    private var forceUpgrade = false
    /// The latest gateway hello, for the update confirmation (FT138-01).
    var gatewayHello: GatewayHello? { lastHello }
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
    /// The current mismatch, recomputed from every hello (K-4). The page's
    /// status bar shows `notice`; `currentSkew` drives the downgrade entry.
    private var loomdNotice: LoomdMismatchNotice?
    private var currentSkew: LoomdSkew?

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
    var onNotes: (([String]) -> Void)?
    /// Asked before a pushed loomd strands live terminals, with the body of
    /// the question (which terminals). nil while no window is attached, which
    /// means "do not upgrade".
    var confirmUpgrade: ((String) async -> Bool)?
    /// Asked before replacing a strictly newer loomd on the dev machine
    /// (S-1); nil while no window is attached, which means "do not downgrade".
    var confirmDowngrade: ((LoomdSkew) async -> Bool)?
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
        ready.detach()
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
        onNotes = nil
        onBackgroundStatus = nil
        confirmUpgrade = nil
        confirmDowngrade = nil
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
                let outcome = HostLaunch.outcome(for: snapshot) {
                    let read = DeviceTokenStore.readNonInteractive(snapshot.id)
                    readToken = read.token
                    return read.access
                }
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
        // D64: reconnecting a host that needs an upgrade means "upgrade it".
        if case .needsUpgrade = core.state { forceUpgrade = true }
        connect(manual: true)
        onManualReconnect?()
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
        cancelBackgroundUpgrade()
        onBeginConnect?()
        stopLocalMonitor()
        browserHost?.stop(reason: "connect")
        browserHost = nil
        // Replace any previous transport. On a manual reconnect this is the
        // old live tunnel; on the first connect it is nil.
        stopTunnel()
        lastTunnelError = nil
        ready.beginConnect()
        activeSocksPort = host.socksPort
        connectSeq += 1
        let seq = connectSeq
        progress.begin(now: Self.uptime())
        startProgressTicker()
        showStatus(host.isLocal ? "正在启动本地运行环境…"
                                : "正在连接 \(host.isPaired ? host.gatewayLabel : host.displayName)…",
                   busy: true, retry: false)
        let isLocal = host.isLocal
        connectTask = Task { @MainActor [weak self] in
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
            var hello = try await tunnel.waitHello()
            // The 15 s of the control attempt that said hello also cover the token
            // and the health check (multihost design §4).
            var deadline = tunnel.attemptDeadline
            try checkOpen(seq)
            // The tunnel's onHello also recomputes this; doing it here closes
            // the small window before that MainActor task runs.
            refreshLoomdSkew(hello)

            let bundle = RemoteBundle.main
            let plan = UpgradePlan(hello: hello, manifest: bundle?.manifest, autoInstall: host.autoInstall || forceUpgrade)
            forceUpgrade = false
            ready.setNotes(plan.notes)
            var afterPage: (file: Manifest.File, url: URL, bundled: LoomdVersion?)?
            if let key = plan.key, let file = plan.file, let bundle, let url = bundle.url(key) {
                switch UpgradeTiming.decide(plan: plan, hasWindow: tabs != nil) {
                case .none:
                    break
                case .deferToWindow:
                    // Nobody opened this host: launch never pushes a binary to a
                    // machine on its own. The first window reconnects and asks.
                    core.deferUpgrade()
                case .beforePage:
                    hello = try await upgrade(tunnel, hello: hello, plan: plan, file: file,
                                              url: url, bundled: bundle.manifest.loomd, seq: seq)
                    // The confirmation, upload and re-exec are outside the attempt.
                    deadline = ConnectAttemptDeadline()
                case .afterPage:
                    afterPage = (file, url, bundle.manifest.loomd)
                }
            }

            // D64: below the minimum protocol nothing of this loomd is used: no
            // token, no route, no page. The host shows only that it needs an
            // upgrade (the upgrade above was declined, deferred or not offered).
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
            bindRemoteDependents(port: ports.0, token: token, health: health, tunnel: tunnel)
            pushConnection()
            // Record the final hello (after any upgrade) before the page loads,
            // so a later same-version hello does not look like new server code.
            lastHello = hello
            onHello?(hello)
            pendingExternalRound = false
            onPage?(ports.0, token)
            // This host's browser channel, cleanup drain and upgrade notes no
            // longer wait for the page: the page may have loaded long ago.
            applyReady(ready.connected(hasToken: core.token != nil,
                                       hasBrowserTabs: tabs != nil,
                                       browserHostLive: browserHost != nil))
            if let afterPage {
                startBackgroundUpgrade(tunnel, hello: hello, plan: plan, file: afterPage.file,
                                       url: afterPage.url, bundled: afterPage.bundled, seq: seq)
            }
        } catch is CancellationError {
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

    /// UD-02: what the running loomd still has open, so the ptyd-protocol
    /// confirmation can name the Agents it leaves behind. nil when it cannot
    /// be read; the confirmation then says so.
    private func liveTerminals(_ tunnel: Tunnel) async -> LiveTerminals? {
        guard let token = try? await tunnel.loomdToken() else { return nil }
        let client = AttentionClient(port: activePort, token: token)
        defer { client.close() }
        return try? await client.liveTerminals()
    }

    /// FT63-03: a plain upgrade runs after the page is shown; the page keeps
    /// the running loomd and the title bar strip shows the upload. The new
    /// hello reloads the page (LoomWindow's onHello).
    private func startBackgroundUpgrade(_ tunnel: Tunnel, hello: GatewayHello, plan: UpgradePlan,
                                        file: Manifest.File, url: URL, bundled: LoomdVersion?, seq: Int) {
        let detail = plan.skew?.upgradeText ?? "\(hello.version ?? "未知版本") → \(bundled?.version ?? "新版本")"
        guard let token = background.start(detail: detail) else { return }
        onBackgroundStatus?(background.status)
        backgroundTask = Task { @MainActor [weak self] in
            _ = try? await self?.upgrade(tunnel, hello: hello, plan: plan, file: file, url: url,
                                         bundled: bundled, seq: seq, background: token)
            guard let self, !self.stopped, self.connectSeq == seq else { return }
            self.background.finish(token)
            self.onBackgroundStatus?(self.background.status)
            // The page is already shown: its notes come now.
            self.applyReady(self.ready.connected(hasToken: self.core.token != nil, hasBrowserTabs: self.tabs != nil, browserHostLive: self.browserHost != nil))
        }
    }

    private func cancelBackgroundUpgrade() {
        guard background.running else { return }
        backgroundTask?.cancel()
        backgroundTask = nil
        background.cancel()
        onBackgroundStatus?(nil)
    }

    private func backgroundProgress(_ token: Int, sent: Int64, size: Int64) {
        background.progress(token, sent: sent, size: size)
        onBackgroundStatus?(background.status)
    }

    private func upgrade(_ tunnel: Tunnel, hello: GatewayHello, plan: UpgradePlan,
                         file: Manifest.File, url: URL, bundled: LoomdVersion?, seq: Int,
                         background token: Int? = nil) async throws -> GatewayHello {
        // Behind a shown page the title bar strip says what happens instead.
        func say(_ text: String) {
            if token == nil { showStatus(text, busy: true, retry: false) }
        }
        let skew = plan.skew
        // S-1/K-3: a strictly newer loomd on the dev machine would lose
        // features and the next Mac would push it back. IN-05: the same build
        // from another commit is usually another Mac's push, and replacing it
        // automatically made two Macs overwrite each other on every connect.
        // Ask before either, but only once per (host, builds[, commits]): a
        // previous decline is persisted across relaunches.
        var confirmed = false
        if let skew, skew.needsConfirmation {
            let decline = DowngradeDecline(skew)
            let store = DowngradeDeclineStore(hostID: hostID)
            if !DowngradeDecision.shouldAsk(remembered: store.decline(), current: decline) {
                try checkOpen(seq)
                return hello
            }
            guard let ask = confirmDowngrade else {
                try checkOpen(seq)
                return hello
            }
            let answer = await ask(skew)
            try checkOpen(seq)
            guard answer else {
                store.remember(decline)
                return hello
            }
            store.clear()
            confirmed = true
        }
        guard plan.allowsPush(confirmed: confirmed) else { return hello }
        // D68: a gateway with upgrade-preflight lists the terminals the new
        // ptyd would strand and wants their code; an older one only knows
        // force, so ask before uploading as before (UD-02: naming the live
        // Agents read from the running loomd).
        let preflight = hello.has("upgrade-preflight")
        if !preflight, plan.ptydConflict,
           !(await (confirmUpgrade?(PtydUpgradeNotice.informativeText(await liveTerminals(tunnel))) ?? false)) {
            ready.appendNote("已按你的选择暂不升级 Argo，继续使用远程上现有的版本。")
            return hello
        }
        try checkOpen(seq)
        let from = hello.version ?? "未知版本", to = bundled?.version ?? "新版本"
        let size = file.size ?? ((try? FileManager.default.attributesOfItem(atPath: url.path)[.size] as? NSNumber)?.int64Value ?? 0)
        let relay = StatusRelay { [weak self] text in self?.showStatus(text, busy: true, retry: false) }
        let throttle = ProgressThrottle()
        // The status names the builds and their commits; two 0.1.0 packages
        // used to read 「0.1.0 → 0.1.0」.
        let detail = skew?.upgradeText ?? "\(from) → \(to)"
        say("正在升级远程上的 Argo（\(detail)）…")
        var confirmTerminals: String?
        do {
            while true {
                do {
                    _ = try await tunnel.upgrade(file: url, sha256: file.sha256, size: size,
                                                 force: plan.ptydConflict && !preflight,
                                                 allowDowngrade: confirmed && skew?.isDowngrade == true,
                                                 replaceCommit: confirmed && skew?.isSameBuildConflict == true ? skew?.runningCommit : nil,
                                                 confirmTerminals: confirmTerminals) { sent in
                        guard throttle.due() else { return }
                        if let token {
                            Task { @MainActor [weak self] in self?.backgroundProgress(token, sent: sent, size: size) }
                        } else {
                            relay.post("正在上传 Argo（\(Self.mb(sent)) / \(Self.mb(size)) MB）")
                        }
                    }
                    break
                } catch GatewayError.strandsTerminals(_, let terminals, let code) where code != confirmTerminals {
                    try checkOpen(seq)
                    guard await (confirmUpgrade?(PtydUpgradeNotice.informativeText(stranded: terminals)) ?? false) else {
                        try checkOpen(seq)
                        ready.appendNote("已按你的选择暂不升级 Argo，远程上的终端和现有 Argo 照常使用。")
                        return hello
                    }
                    try checkOpen(seq)
                    confirmTerminals = code
                    say("正在升级远程上的 Argo（\(detail)）…")
                }
            }
        } catch let error as GatewayError where error.isFatal {
            throw error
        } catch is CancellationError {
            throw CancellationError()
        } catch {
            try checkOpen(seq)
            // The gateway's own words (e.g. 「拒绝降级：…」) are the useful
            // part; keep them verbatim instead of a generic wrapper.
            ready.appendNote(LoomdUpgradeFailure.note(error, running: from))
            return hello
        }
        try checkOpen(seq)
        if let token {
            background.uploaded(token)
            onBackgroundStatus?(background.status)
        }
        say("正在等待远程上的 Argo 重启…")
        let deadline = Date().addingTimeInterval(30)
        var latest = hello
        while Date() < deadline {
            do {
                latest = try await tunnel.waitHello(timeout: max(1, deadline.timeIntervalSinceNow))
            } catch GatewayError.timeout where token != nil {
                try checkOpen(seq)
                refreshLoomdSkew(latest)
                ready.appendNote("已上传 Argo \(to)，但等待远程重启超时（30 秒），请检查连接状态。")
                return latest
            }
            try checkOpen(seq)
            if latest.version == bundled?.version && latest.commit == bundled?.commit
                && (latest.build ?? 0) == (bundled?.buildNumber ?? 0) {
                refreshLoomdSkew(latest)
                return latest
            }
            try await Task.sleep(nanoseconds: 500_000_000)
        }
        refreshLoomdSkew(latest)
        ready.appendNote("已上传 Argo \(to)，但远程上运行的仍是 \(latest.version ?? "未知版本")。")
        return latest
    }

    /// K-4: recompute from every hello, not only during `runRemote`. Another
    /// Mac pushing a newer loomd or a supervisor rollback changes the notice
    /// while the session stays connected.
    private func refreshLoomdSkew(_ hello: GatewayHello) {
        let bundle = RemoteBundle.main
        loomdNotice = LoomdSkew.notice(hello: hello, manifest: bundle?.manifest, autoInstall: host.autoInstall)
        guard let bundled = bundle?.manifest.loomd else { currentSkew = nil; return }
        currentSkew = LoomdSkew(hello: hello, bundled: bundled)
    }

    /// The page's 「降级…」/「替换…」 entry: forget the remembered decline and
    /// run one user-initiated connection cycle, which asks the question again.
    func allowDowngradeNow() {
        guard let skew = currentSkew, skew.needsConfirmation else { return }
        DowngradeDeclineStore(hostID: hostID).clear()
        manualReconnect()
    }

    private nonisolated static func mb(_ bytes: Int64) -> String {
        String(format: "%.1f", Double(bytes) / 1_048_576)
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
                // The desktop route was marked offline when the control stream
                // dropped. A fresh hello is the reconnect boundary: declare the
                // host again with the token that belongs to the daemon. When
                // the daemon binary changed (e.g. after background upgrade),
                // re-probe /api/health before declaring online so capabilities
                // and dependents reflect the new build without a double route.
                if let token = self.core.token {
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
                        let refreshed = await Health.wait(port: port, token: token, timeout: 10)
                        guard !self.stopped, tunnel === self.tunnel,
                              self.tunnelEventSeq == eventSeq, self.core.token == token else { return }
                        if let health = refreshed {
                            self.healthHello = hello
                            self.core.transportOnline(port: port, token: token,
                                                      capabilities: health.capabilities ?? [])
                            self.bindRemoteDependents(port: port, token: token, health: health, tunnel: tunnel)
                        } else {
                            self.core.transportOnline(port: port, token: token,
                                                      capabilities: self.core.capabilities)
                        }
                    } else {
                        self.core.transportOnline(port: self.localPort, token: token,
                                                  capabilities: self.core.capabilities)
                    }
                    self.domainCleanup.drain(port: self.localPort, token: token)
                }
                self.core.markLinkUp()
                self.refreshLoomdSkew(hello)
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
        AttentionCenter.shared.link(hostID, live: false)
        MacCapCenter.shared.link(hostID, live: false)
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
        // Keep the mismatch visible (or clear it) on every page load and after
        // an upgrade attempt; the page's status bar renders it.
        onEvaluate?(NativeBridge.loomdMismatch(loomdNotice, hostID: hostID))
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

    func drainDomainCleanup() {
        guard let token = core.token else { return }
        domainCleanup.drain(port: localPort, token: token)
    }

    /// Runs the page-dependent work the delivery rules allow now. A connection
    /// that finishes before the page does keeps its notes; `pageDidLoad`
    /// delivers them. If no window is attached, notes are put back rather than
    /// dropped: the next window shows them.
    private func applyReady(_ actions: HostReadyDelivery.Actions) {
        if actions.startBrowserHost { startBrowserHost() }
        if actions.drainDomainCleanup { drainDomainCleanup() }
        guard !actions.notes.isEmpty else { return }
        if let onNotes {
            onNotes(actions.notes)
        } else {
            for note in actions.notes { ready.appendNote(note) }
        }
    }

    /// The window's page finished loading: it learns the link state it missed,
    /// upgrade notes that waited surface, the cleanup is drained, and a host
    /// that connected before the page did starts its browser channel.
    func pageDidLoad() {
        pushConnection()
        applyReady(ready.pageDidLoad(hasToken: core.token != nil,
                                     hasBrowserTabs: tabs != nil,
                                     browserHostLive: browserHost != nil))
        if background.running { onBackgroundStatus?(background.status) }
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
        connectSeq += 1
        connectTask?.cancel()
        endProgress()
        cancelBackgroundUpgrade()
        connectTask = nil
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
        connectSeq += 1
        connectTask?.cancel()
        endProgress()
        cancelBackgroundUpgrade()
        connectTask = nil
        stopLocalMonitor()
        stopTunnel(forTermination: forTermination, timeout: timeout)
        domainCleanup.stop()
        core.shutdown()
    }

    /// Explicit user disconnect (e.g. Local Ports「断开该远程」): stop the
    /// session, mark its desktop router registration offline, and publish the
    /// link change to AttentionCenter, MacCapCenter, and the page.
    func disconnectByUser() {
        stopped = true
        disconnect()
        domainCleanup.stop()
        core.disconnectedByUser()
        pushConnection()
    }

    /// The saved host was removed: send `unregister` before dropping it.
    func remove() {
        stopped = true
        launchTask?.cancel(); launchTask = nil
        pendingDeviceToken = nil
        pendingEgressReconnect = false
        connectSeq += 1
        connectTask?.cancel()
        endProgress()
        cancelBackgroundUpgrade()
        connectTask = nil
        stopLocalMonitor()
        stopTunnel()
        domainCleanup.stop()
        core.removed()
    }

}
