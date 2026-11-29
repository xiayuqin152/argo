import AppKit
import LoomKit

/// D66 修订: the app-wide, persisted 「允许 Agent 使用 Argo 浏览器」 decision and
/// its suspension while the Mac sleeps or the session is switched away. Each
/// host's browser connection listens and reconciles its own grant
/// (`BrowserGrantPlan`), so every host — including one added later — follows
/// one switch.
@MainActor
final class BrowserAgentAccess {
    static let shared = BrowserAgentAccess()

    private let store = BrowserAgentAccessStore()
    /// "sleep" or "lock" while suspended; the revoke reason sent to loomd.
    private(set) var suspension: String?
    private var listeners: [ObjectIdentifier: () -> Void] = [:]
    private var observers: [NSObjectProtocol] = []

    var allowed: Bool { store.allowed }
    var suspended: Bool { suspension != nil }

    private init() {
        let center = NSWorkspace.shared.notificationCenter
        let suspend: [(Notification.Name, String)] = [
            (NSWorkspace.willSleepNotification, "sleep"), (NSWorkspace.screensDidSleepNotification, "sleep"),
            (NSWorkspace.sessionDidResignActiveNotification, "lock"),
        ]
        for (name, reason) in suspend {
            observers.append(center.addObserver(forName: name, object: nil, queue: .main) { [weak self] _ in
                MainActor.assumeIsolated { self?.setSuspension(reason) }
            })
        }
        for name in [NSWorkspace.didWakeNotification, NSWorkspace.screensDidWakeNotification,
                     NSWorkspace.sessionDidBecomeActiveNotification] {
            observers.append(center.addObserver(forName: name, object: nil, queue: .main) { [weak self] _ in
                MainActor.assumeIsolated { self?.setSuspension(nil) }
            })
        }
    }

    /// The user's answer (the grant card, the toolbar's 允许/停止 Agent).
    func setAllowed(_ on: Bool) {
        guard store.allowed != on else { notify(); return }
        store.allowed = on
        notify()
    }

    func listen(_ owner: AnyObject, _ fn: @escaping () -> Void) { listeners[ObjectIdentifier(owner)] = fn }
    func stopListening(_ owner: AnyObject) { listeners[ObjectIdentifier(owner)] = nil }

    private func setSuspension(_ reason: String?) {
        guard suspension != reason else { return }
        suspension = reason
        notify()
    }

    private func notify() {
        for fn in Array(listeners.values) { fn() }
    }
}
