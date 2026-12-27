import Foundation

/// FT65-02: a web tab nobody has seen for 3 hours (when enabled in settings)
/// gives its WebContent process back. The shell keeps the URL, title, scroll
/// position and last frame, releases the view, and on the next show puts the
/// frame up as a placeholder while `webView(for:)` loads the page again.
///
/// Times are uptime seconds (the shell's clock for every browser timer), so a
/// Mac asleep does not count as "not shown".
public enum BrowserSleep {
    public static let idleLimit: Double = PerformanceMode.default.browserSleepIdleLimit
    public static func idleLimit(for mode: PerformanceMode) -> Double { mode.browserSleepIdleLimit }
    /// How often the shell looks for tabs that crossed the limit.
    public static let checkInterval: Double = 60

    /// Why a tab past the limit stays awake. Ordered by how it is checked.
    public enum Hold: String, Equatable, Sendable {
        case disabled   // Settings › 浏览器 「长时间未显示的网页休眠」 is off
        case agent      // the tab's workspace has the Agent grant, an Agent command, takeover, demo or pick
        case download   // a download from this tab is still running
        case dialog     // alert/confirm/prompt or a file chooser is waiting
        case recording  // the user asked to record this tab's errors (FT119-01)
        case unsaved    // the page asked to keep the user on it (beforeunload) or has edited fields
    }

    /// What the shell knows about one tab at a check. `unsaved` comes from the
    /// page probe, which runs only after every other fact allowed sleeping.
    public struct Facts: Equatable, Sendable {
        public var enabled = true
        public var agentGranted = false
        public var agentActing = false
        public var takeover = false
        public var demoOrPick = false
        public var renderHeld = false
        public var downloading = false
        public var dialogOpen = false
        public var recording = false
        public var unsaved = false

        public init(enabled: Bool = true, agentGranted: Bool = false, agentActing: Bool = false, takeover: Bool = false,
                    demoOrPick: Bool = false, renderHeld: Bool = false, downloading: Bool = false,
                    dialogOpen: Bool = false, recording: Bool = false, unsaved: Bool = false) {
            self.enabled = enabled; self.agentGranted = agentGranted; self.agentActing = agentActing
            self.takeover = takeover; self.demoOrPick = demoOrPick; self.renderHeld = renderHeld
            self.downloading = downloading; self.dialogOpen = dialogOpen; self.recording = recording
            self.unsaved = unsaved
        }
    }

    public static func hold(_ f: Facts, underMemoryPressure: Bool = false) -> Hold? {
        if !underMemoryPressure {
            if !f.enabled { return .disabled }
            if f.agentGranted { return .agent }
        }
        if f.agentActing || f.takeover || f.demoOrPick || f.renderHeld { return .agent }
        if f.downloading { return .download }
        if f.dialogOpen { return .dialog }
        if f.recording { return .recording }
        if f.unsaved { return .unsaved }
        return nil
    }

    /// What a sleeping tab keeps. `frame` is the last frame, JPEG-encoded.
    public struct Record: Equatable, Sendable {
        public var url: String
        public var title: String
        public var scrollX: Double
        public var scrollY: Double
        public var frame: Data?

        public init(url: String, title: String, scrollX: Double = 0, scrollY: Double = 0, frame: Data? = nil) {
            self.url = url; self.title = title; self.scrollX = scrollX; self.scrollY = scrollY; self.frame = frame
        }
    }

    /// The scroll position the page probe reports (`{x, y}` in CSS pixels).
    /// Anything malformed is the top of the page.
    public static func scroll(_ raw: Any?) -> (x: Double, y: Double) {
        let o = raw as? [String: Any]
        let clean = { (key: String) -> Double in
            let v = (o?[key] as? NSNumber)?.doubleValue ?? 0
            return v.isFinite ? max(0, min(v, 10_000_000)) : 0
        }
        return (clean("x"), clean("y"))
    }

    /// The page side of a wake: back to where the user left it.
    public static func restoreScript(_ r: Record) -> String {
        "window.scrollTo(\(r.scrollX), \(r.scrollY));"
    }
}

/// Which tabs are hidden since when, which are being put to sleep, and which
/// sleep. Sleeping is two-phase: `begin` hands out a ticket for the capture
/// (probe, snapshot), `commit` re-checks everything that may have changed
/// meanwhile; anything that moved (shown, closed, a new hold) refuses it.
public struct BrowserSleepBook {
    public struct Ticket: Equatable, Sendable {
        public let tab: String
        let seq: Int
    }

    public enum Commit: Equatable, Sendable {
        case slept
        /// The ticket no longer matches: the tab was shown, closed or woken.
        case stale
        /// A hold appeared during the capture; the tab stays awake.
        case held(BrowserSleep.Hold)
    }

    private var hiddenSince: [String: Double] = [:]
    private var pending: [String: Int] = [:]
    private var asleep: [String: BrowserSleep.Record] = [:]
    private var seq = 0

    public init() {}

    /// True while at least one awake tab is hidden and waiting for its idle limit.
    public var hasHidden: Bool { !hiddenSince.isEmpty }

    /// The tab's view is on screen: its clock stops and a capture in flight is void.
    public mutating func shown(_ tab: String) {
        hiddenSince[tab] = nil
        pending[tab] = nil
    }

    /// The tab's view is parked. The clock starts at the first hidden report.
    public mutating func hidden(_ tab: String, now: Double) {
        guard asleep[tab] == nil, hiddenSince[tab] == nil else { return }
        hiddenSince[tab] = now
    }

    /// The tab is gone (closed, catalog dropped it, window closed).
    public mutating func forget(_ tab: String) {
        hiddenSince[tab] = nil
        pending[tab] = nil
        asleep[tab] = nil
    }

    /// Awake tabs hidden for at least `limit` with no capture in flight.
    public func due(now: Double, limit: Double = BrowserSleep.idleLimit) -> [String] {
        hiddenSince.compactMap { tab, since in
            pending[tab] == nil && now - since >= limit ? tab : nil
        }.sorted()
    }

    public mutating func begin(_ tab: String, now: Double, limit: Double = BrowserSleep.idleLimit) -> Ticket? {
        guard due(now: now, limit: limit).contains(tab) else { return nil }
        seq += 1
        pending[tab] = seq
        return Ticket(tab: tab, seq: seq)
    }

    /// The capture finished. `hold` is the re-check against the current facts.
    public mutating func commit(_ ticket: Ticket, hold: BrowserSleep.Hold?, record: BrowserSleep.Record, now: Double) -> Commit {
        guard pending[ticket.tab] == ticket.seq, hiddenSince[ticket.tab] != nil else { return .stale }
        pending[ticket.tab] = nil
        if let hold {
            // An edited page would be probed again every check: it waits a full
            // limit before the next try. Other holds end on their own; the next
            // check after they do may sleep the tab.
            if hold == .unsaved { hiddenSince[ticket.tab] = now }
            return .held(hold)
        }
        hiddenSince[ticket.tab] = nil
        asleep[ticket.tab] = record
        return .slept
    }

    /// The capture failed (snapshot or probe error): nothing is kept and the
    /// next check tries again.
    public mutating func abort(_ ticket: Ticket) {
        if pending[ticket.tab] == ticket.seq { pending[ticket.tab] = nil }
    }

    /// The tab is needed again (shown, or an Agent command): its record, once.
    public mutating func wake(_ tab: String) -> BrowserSleep.Record? {
        asleep.removeValue(forKey: tab)
    }

    public func isAsleep(_ tab: String) -> Bool { asleep[tab] != nil }
    public var sleeping: Set<String> { Set(asleep.keys) }
    public func record(_ tab: String) -> BrowserSleep.Record? { asleep[tab] }
}

extension NativeBridge {
    /// Settings › 浏览器 「长时间未显示的网页休眠」 (`window.loomNative.browserSleep`).
    public static func browserSleep(enabled: Bool) -> String {
        script(#"{"type":"browserSleep","enabled":\#(enabled)}"#)
    }
}

/// Optional memory saving for this Mac. Off by default to retain page state.
public struct BrowserSleepSettings {
    private let defaults: UserDefaults
    private let key: String

    public init(defaults: UserDefaults = .standard, key: String = "loom.browser.sleep") {
        self.defaults = defaults
        self.key = key
    }

    public var enabled: Bool {
        get { defaults.object(forKey: key) as? Bool ?? false }
        nonmutating set { defaults.set(newValue, forKey: key) }
    }

    /// The page's `{type:"browserSleep", enabled}`; nil when malformed.
    public static func requested(_ body: [String: Any]) -> Bool? { body["enabled"] as? Bool }
}
