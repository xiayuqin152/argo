import Foundation

/// Stops automatic reloads after `limit` crashes within `window` seconds.
public struct CrashLimiter: Sendable {
    public let limit: Int
    public let window: TimeInterval
    private var times: [Date] = []

    public init(limit: Int = 3, window: TimeInterval = 60) {
        self.limit = limit
        self.window = window
    }

    /// Records a crash; returns whether to reload again.
    public mutating func shouldReload(now: Date = Date()) -> Bool {
        times = times.filter { now.timeIntervalSince($0) < window } + [now]
        return times.count <= limit
    }
}

/// B-11: what a browser tab does after its web process crashed. A tab on
/// screen, or one an Agent is using (its own tab, or a command on it right
/// now — BG51-01), reloads at once and says so; another hidden one waits
/// until it is shown or an Agent command needs it, so memory pressure does
/// not refill every hidden tab at once.
public enum BrowserCrashAction: Equatable, Sendable {
    case reloadNow
    case reloadWhenShown
    case stop

    public static func after(crash allowed: Bool, visible: Bool, agentUsing: Bool = false) -> BrowserCrashAction {
        guard allowed else { return .stop }
        return visible || agentUsing ? .reloadNow : .reloadWhenShown
    }

    public static let notice = "网页进程已崩溃，已重新加载"
}

/// BG51-01: the tabs whose page an Agent has not yet been told was reloaded
/// after a crash. The next Agent command on the tab carries `crashed: true`
/// once, so the Agent knows form input and scroll position may be gone.
public struct BrowserCrashNotes: Sendable {
    private var tabs: Set<String> = []
    public init() {}
    public mutating func note(_ tab: String) { tabs.insert(tab) }
    /// true once per crash.
    public mutating func take(_ tab: String) -> Bool { tabs.remove(tab) != nil }
    public mutating func forget(_ tab: String) { tabs.remove(tab) }
}
