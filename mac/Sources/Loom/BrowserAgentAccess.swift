import AppKit
import LoomKit

extension Notification.Name {
    /// Settings › 浏览器 「锁屏或熄屏时仍允许 Agent 使用浏览器」 changed; every window tells its page.
    static let loomBrowserLockAccessChanged = Notification.Name("loom.browser.lockAccess.changed")
}

/// D66 修订: the app-wide, persisted 「允许 Agent 使用 Argo 浏览器」 decision and
/// its suspension while the Mac sleeps (or, when `allowWhenLocked` is off,
/// while the screen is locked/off or the session is switched away). Each
/// host's browser connection listens and reconciles its own grant
/// (`BrowserGrantPlan`), so every host — including one added later — follows
/// one switch.
@MainActor
final class BrowserAgentAccess {
    static let shared = BrowserAgentAccess()

    private static let screenIsLocked = Notification.Name("com.apple.screenIsLocked")
    private static let screenIsUnlocked = Notification.Name("com.apple.screenIsUnlocked")

    private let store = BrowserAgentAccessStore()
    private var state = BrowserSuspensionState()
    /// "sleep" or "lock" while suspended; the revoke reason sent to loomd.
    private(set) var suspension: String?
    private var listeners: [ObjectIdentifier: () -> Void] = [:]
    private var observers: [NSObjectProtocol] = []
    private var distributedObservers: [NSObjectProtocol] = []

    var allowed: Bool { store.allowed }
    var allowWhenLocked: Bool { store.allowWhenLocked }
    var suspended: Bool { suspension != nil }

    private init() {
        let center = NSWorkspace.shared.notificationCenter
        observers.append(center.addObserver(forName: NSWorkspace.willSleepNotification, object: nil, queue: .main) { [weak self] _ in
            MainActor.assumeIsolated { self?.updateState { $0.systemSleeping = true } }
        })
        observers.append(center.addObserver(forName: NSWorkspace.didWakeNotification, object: nil, queue: .main) { [weak self] _ in
            MainActor.assumeIsolated { self?.updateState { $0.systemSleeping = false; $0.screenAsleep = false } }
        })
        observers.append(center.addObserver(forName: NSWorkspace.screensDidSleepNotification, object: nil, queue: .main) { [weak self] _ in
            MainActor.assumeIsolated { self?.updateState { $0.screenAsleep = true } }
        })
        observers.append(center.addObserver(forName: NSWorkspace.screensDidWakeNotification, object: nil, queue: .main) { [weak self] _ in
            MainActor.assumeIsolated { self?.updateState { $0.screenAsleep = false } }
        })
        observers.append(center.addObserver(forName: NSWorkspace.sessionDidResignActiveNotification, object: nil, queue: .main) { [weak self] _ in
            MainActor.assumeIsolated { self?.updateState { $0.sessionInactive = true } }
        })
        observers.append(center.addObserver(forName: NSWorkspace.sessionDidBecomeActiveNotification, object: nil, queue: .main) { [weak self] _ in
            MainActor.assumeIsolated { self?.updateState { $0.sessionInactive = false } }
        })
        let distributed = DistributedNotificationCenter.default()
        distributedObservers.append(distributed.addObserver(forName: Self.screenIsLocked, object: nil, queue: .main) { [weak self] _ in
            MainActor.assumeIsolated { self?.updateState { $0.screenLocked = true } }
        })
        distributedObservers.append(distributed.addObserver(forName: Self.screenIsUnlocked, object: nil, queue: .main) { [weak self] _ in
            MainActor.assumeIsolated { self?.updateState { $0.screenLocked = false } }
        })
    }

    /// The user's answer (the grant card, the toolbar's 允许/停止 Agent).
    func setAllowed(_ on: Bool) {
        guard store.allowed != on else { notify(); return }
        store.allowed = on
        notify()
    }

    /// Settings › 浏览器 「锁屏或熄屏时仍允许 Agent 使用浏览器」.
    func setAllowWhenLocked(_ on: Bool) {
        let changed = store.allowWhenLocked != on
        if changed { store.allowWhenLocked = on }
        refreshSuspension()
        if changed { NotificationCenter.default.post(name: .loomBrowserLockAccessChanged, object: nil) }
    }

    func listen(_ owner: AnyObject, _ fn: @escaping () -> Void) { listeners[ObjectIdentifier(owner)] = fn }
    func stopListening(_ owner: AnyObject) { listeners[ObjectIdentifier(owner)] = nil }

    private func updateState(_ mutate: (inout BrowserSuspensionState) -> Void) {
        mutate(&state)
        refreshSuspension()
    }

    private func refreshSuspension() {
        let next = state.reason(allowWhenLocked: store.allowWhenLocked)
        guard suspension != next else { return }
        suspension = next
        notify()
    }

    private func notify() {
        for fn in Array(listeners.values) { fn() }
    }
}
