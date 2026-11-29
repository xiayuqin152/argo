#if canImport(Network)
import Foundation
import Network
#if canImport(AppKit)
import AppKit
#endif

/// Wake and network-recovery events for lifetimes that outlast a Tunnel.
///
/// The tunnel watches these itself while it exists, but after the third
/// failure the app tears it down; without an observer at the session/app level
/// a wake could never start the new round. Every listener has its own 30-second
/// gate in `ReconnectCycle`, so receiving the same event here and in a live
/// Tunnel cannot start two rounds.
///
/// `ExternalEventPolicy` decides what each raw notification means: a wake while
/// the network is down is held until the path comes back, and a path that stays
/// satisfied only asks for a probe. A wake gets a short grace period because
/// `NWPathMonitor` may still report the pre-sleep path for a moment after the
/// lid opens; an unsatisfied update in that window defers the wake instead of
/// spending its round on a network that is not there yet.
public final class ExternalRecoveryMonitor: @unchecked Sendable {
    /// How long a wake waits for a path update before assuming the path is
    /// still usable. The owed-event redemption in `ReconnectCycle` is the
    /// fallback when the network comes back later than this.
    private static let wakeGrace: TimeInterval = 2

    private let queue: DispatchQueue
    private let onRecovered: @Sendable () -> Void
    private let onPathChanged: @Sendable () -> Void
    private let monitor = NWPathMonitor()
    private var policy = ExternalEventPolicy()
    private var wakeWork: DispatchWorkItem?
    /// Never log the same path status twice in a row: NWPathMonitor can emit
    /// repeated updates, and the real-machine checklist reads these lines.
    private var lastLoggedSatisfied: Bool?
    #if canImport(AppKit)
    private var wakeObserver: NSObjectProtocol?
    #endif

    /// Callbacks run on `queue` (main by default).
    public init(queue: DispatchQueue = .main,
                onRecovered: @escaping @Sendable () -> Void,
                onPathChanged: @escaping @Sendable () -> Void) {
        self.queue = queue
        self.onRecovered = onRecovered
        self.onPathChanged = onPathChanged
    }

    public func start() {
        monitor.pathUpdateHandler = { [weak self] path in
            self?.pathUpdated(path.status == .satisfied)
        }
        monitor.start(queue: queue)
        #if canImport(AppKit)
        wakeObserver = NSWorkspace.shared.notificationCenter.addObserver(
            forName: NSWorkspace.didWakeNotification, object: nil, queue: nil
        ) { [weak self] _ in
            self?.queue.async { self?.receivedWake() }
        }
        #endif
    }

    private func receivedWake() {
        wakeWork?.cancel()
        wakeWork = nil
        let status = pathText(monitor.currentPath.status)
        NSLog("Argo 恢复: didWake path=%@ t=%.1f", status, MonotonicClock.now())
        // The path monitor may not have refreshed after the lid opened. If it
        // already knows the network is down, hold the wake for the path update;
        // otherwise give it a moment to report.
        if monitor.currentPath.status != .satisfied {
            policy.deferWake()
            NSLog("Argo 恢复: 宽限: path 不可用，延后 t=%.1f", MonotonicClock.now())
            return
        }
        let work = DispatchWorkItem { [weak self] in
            guard let self else { return }
            self.wakeWork = nil
            // Re-check the live path at expiry (H4): a stale satisfied report
            // must not burn the round if the network is actually still down.
            let event = self.policy.wakeGraceExpired(
                pathSatisfied: self.monitor.currentPath.status == .satisfied)
            guard let event else {
                NSLog("Argo 恢复: 宽限到期复查: 仍不可用，延后 t=%.1f", MonotonicClock.now())
                return
            }
            if event == .recovered {
                NSLog("Argo 恢复: 宽限到期复查: 可用，开轮 t=%.1f", MonotonicClock.now())
                self.onRecovered()
            }
        }
        wakeWork = work
        queue.asyncAfter(deadline: .now() + Self.wakeGrace, execute: work)
    }

    private func pathUpdated(_ satisfied: Bool) {
        if lastLoggedSatisfied != satisfied {
            lastLoggedSatisfied = satisfied
            NSLog("Argo 恢复: path=%@ t=%.1f", satisfied ? "satisfied" : "unsatisfied", MonotonicClock.now())
        }
        if wakeWork != nil {
            wakeWork?.cancel()
            wakeWork = nil
            if satisfied {
                _ = policy.path(true)
                NSLog("Argo 恢复: 宽限: satisfied 立即开轮 t=%.1f", MonotonicClock.now())
                onRecovered() // the wake's one round, now that a network is there
            } else {
                policy.deferWake()
                _ = policy.path(false)
                NSLog("Argo 恢复: 宽限: unsatisfied 延后 t=%.1f", MonotonicClock.now())
            }
            return
        }
        switch policy.path(satisfied) {
        case .recovered?:
            NSLog("Argo 恢复: path 恢复，开轮 t=%.1f", MonotonicClock.now())
            onRecovered()
        case .pathChanged?:
            NSLog("Argo 恢复: path 仍可用，探活 t=%.1f", MonotonicClock.now())
            onPathChanged()
        case nil: break
        }
    }

    private func pathText(_ status: NWPath.Status) -> String {
        switch status {
        case .satisfied: return "satisfied"
        case .unsatisfied: return "unsatisfied"
        case .requiresConnection: return "requiresConnection"
        @unknown default: return "unknown"
        }
    }

    public func stop() {
        wakeWork?.cancel()
        wakeWork = nil
        monitor.cancel()
        #if canImport(AppKit)
        if let wakeObserver { NSWorkspace.shared.notificationCenter.removeObserver(wakeObserver) }
        wakeObserver = nil
        #endif
    }

    deinit { stop() }
}
#endif
