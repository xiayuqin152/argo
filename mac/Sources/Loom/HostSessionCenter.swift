import Combine
import Foundation
import LoomKit

/// Application-level `HostSessions[UUID]`. The single window shows the page of
/// the local session and lists every other session's state; it may come and go,
/// while this table owns every live host connection and the one native
/// registration channel to the local desktop router.
@MainActor
final class HostSessionCenter {
    static let shared = HostSessionCenter()

    private var sessions: [UUID: HostSession] = [:]
    private var started = false
    private var launched = false
    private var batchingPublish = false
    /// Why the router refused each host's last registration. Cleared when the
    /// host goes offline, is removed, or registers successfully.
    private var rejections: [UUID: String] = [:]
    private var registrationStopped: String?
    private var hostObservation: AnyCancellable?
    private var externalRecovery: ExternalRecoveryMonitor?
    /// MAC-03: App Nap coalesces the tunnel heartbeat and the AttentionHost
    /// ping of a hidden window, and the reconnect backoff/health wait of a
    /// host that is retrying (BG1-16). While any remote host is live or
    /// reconnecting (`holdsConnectionActivity`) the app
    /// holds a user-initiated activity that still allows idle system sleep
    /// (no `idleSystemSleepDisabled`), so a closed lid sleeps as before.
    private let napActivity = ConnectionActivity<NSObjectProtocol>(
        begin: {
            NSLog("Argo 连接活动: 开始（有远程连接，App Nap 豁免；不阻止系统睡眠）")
            return ProcessInfo.processInfo.beginActivity(
                options: .userInitiatedAllowingIdleSystemSleep, reason: "Argo 保持远程连接")
        },
        end: { token in
            NSLog("Argo 连接活动: 结束（没有活的远程连接）")
            ProcessInfo.processInfo.endActivity(token)
        })

    private lazy var registration = DesktopRegistrationCoordinator { port, token in
        WebSocketRegistrationTransport(port: port, token: token)
    }

    var onChange: (() -> Void)?
    /// The window's own subscription: the host list it shows changed.
    var onHostsChanged: (() -> Void)?
    /// A session was created for a saved host that had none (a host added while
    /// running); the window binds it so its browser and callbacks work.
    var onSession: ((HostSession) -> Void)?

    private init() {}

    /// Called once at launch, before the window exists: every saved host gets a
    /// session. Nothing connects yet, so the window can bind each session's
    /// callbacks first.
    func start() {
        guard !started else { return }
        started = true
        registration.onStopped = { [weak self] message in
            self?.registrationStopped = message
            self?.publish()
        }
        registration.onReply = { [weak self] hostID, ok, message in
            guard let self, let hostID else { return }
            if ok {
                self.rejections[hostID] = nil
            } else {
                self.rejections[hostID] = message ?? "未知原因"
            }
            self.publish()
        }
        // Wake and network recovery must reach the registration channel and
        // every host even when its tunnel was torn down after the third
        // failure; a Tunnel's own observer dies with it. A wake while the
        // network is down is held by `ExternalEventPolicy` until the path
        // comes back, so the allowed round is not spent before there is a
        // network at all.
        let monitor = ExternalRecoveryMonitor(queue: .main, onRecovered: { [weak self] in
            Task { @MainActor in self?.externalRecoveryEvent() }
        }, onPathChanged: { [weak self] in
            Task { @MainActor in self?.pathChangedEvent() }
        })
        monitor.start()
        externalRecovery = monitor
        batchingPublish = true
        for host in HostStore.shared.hosts { _ = session(for: host) }
        hostObservation = HostStore.shared.$hosts.dropFirst().sink { [weak self] hosts in
            guard let self else { return }
            for host in hosts {
                if let existing = self.sessions[host.id] {
                    existing.updateHost(host)
                } else if self.started {
                    // A host paired while running connects in the background like
                    // the others, once the window has bound it.
                    let created = self.session(for: host)
                    self.onSession?(created)
                    if self.launched { created.launchInBackground() }
                }
            }
            self.publish()
        }
        batchingPublish = false
        publish()
    }

    /// Every saved host connects in the background, all at once and each under its
    /// own U049 budget. A host that would have to ask the user first (not paired,
    /// locked keychain) only shows its status and offers a click; nothing pops up.
    func launch() {
        guard started, !launched else { return }
        launched = true
        for host in HostStore.shared.hosts { sessions[host.id]?.launchInBackground() }
    }

    func applyPerformanceMode(_ mode: PerformanceMode) {
        for session in sessions.values { session.applyPerformanceMode(mode) }
    }

    /// Wake or the network came back: every stream and the transport get a new
    /// round (each under its own 30 s gate).
    private func externalRecoveryEvent() {
        registration.externalRecoveryEvent()
        for session in sessions.values { session.externalRecoveryEvent() }
    }

    /// The path stayed satisfied (Wi-Fi or VPN switch): probe the control
    /// streams, never start a round.
    private func pathChangedEvent() {
        for session in sessions.values { session.pathChanged() }
    }

    /// The saved hosts in the user's order, each with the state the page lists.
    func hostRows() -> [NativeHostRow] {
        let stopped = registration.isExhausted ? (registrationStopped ?? "宿主登记连接已停止") : nil
        return HostStore.shared.hosts.compactMap { host in
            sessions[host.id]?.hostRow(routeFault: rejections[host.id] ?? stopped)
        }
    }

    /// The sessions of the saved hosts, in saved order.
    var orderedSessions: [HostSession] {
        HostStore.shared.hosts.compactMap { sessions[$0.id] }
    }

    func existingSession(_ id: UUID) -> HostSession? { sessions[id] }

    /// What the running tunnel of a host did with its recent stream opens.
    func tunnelOpenReport(for id: UUID) -> (summary: String?, failed: Int)? { sessions[id]?.tunnelOpenReport }

    func session(for host: LoomHost) -> HostSession {
        if let existing = sessions[host.id] {
            existing.updateHost(host)
            return existing
        }
        let session = HostSession(host: host)
        session.core.onRegistration = { [weak self] event in
            switch event {
            case .offline(let id), .unregister(let id):
                self?.rejections[id] = nil
            case .online: break
            }
            self?.registration.handle(event)
        }
        session.core.onChange = { [weak self, weak session] in
            session?.onChange?()
            self?.publish()
        }
        session.onManualReconnect = { [weak self] in
            self?.registration.manualReconnect()
        }
        session.onLinkRecovered = { [weak self] in
            self?.registration.externalRecoveryEvent()
        }
        sessions[host.id] = session
        publish()
        return session
    }

    var all: [HostSession] { Array(sessions.values) }
    var remoteSessions: [HostSession] { sessions.values.filter { !$0.isLocal } }

    /// The menu-bar state of one host, or nil while it has no session.
    func status(for id: UUID) -> MenuBarHostStatus? {
        guard let session = sessions[id] else { return nil }
        let stopped = registration.isExhausted ? (registrationStopped ?? "宿主登记连接已停止") : nil
        return session.core.routedMenuStatus(registrationStopped: stopped, rejection: rejections[id])
    }

    /// A saved host was removed from the app: revoke its route and stop its
    /// transport. Remote data and processes are untouched.
    func remove(_ id: UUID) {
        guard let session = sessions.removeValue(forKey: id) else { return }
        session.remove()
        publish()
    }

    /// App termination. Closing the registration WebSocket already revokes
    /// every route server-side; no per-host unregister is required.
    func shutdown(forTermination: Bool = false, totalBudget: TimeInterval = 0.5) {
        hostObservation?.cancel()
        hostObservation = nil
        externalRecovery?.stop()
        externalRecovery = nil
        let deadline = MonotonicClock.now() + max(0.05, totalBudget)
        for session in sessions.values {
            if forTermination {
                let remaining = max(0, min(0.25, deadline - MonotonicClock.now()))
                session.shutdown(forTermination: true, timeout: remaining)
            } else {
                session.shutdown()
            }
        }
        registration.stop()
        sessions.removeAll()
        publish()
    }

    private func publish() {
        guard !batchingPublish else { return }
        napActivity.update(live: remoteSessions.contains { $0.state.holdsConnectionActivity })
        Overview.shared.sync(sessions: all)
        onChange?()
        onHostsChanged?()
    }
}
