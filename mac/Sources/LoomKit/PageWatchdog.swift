import Foundation

/// Tells a page whose main thread is stuck from one that is merely quiet
/// (freeze_s). The shell pings the page once a second with
/// `evaluateJavaScript("window.loomPing()")`; the completion handler only runs
/// when the page's main thread gets to it, so a ping that stays unanswered is
/// a page that is not running JavaScript.
///
/// Pure state machine: the window feeds it the clock and the answers and does
/// what it returns (send the ping, record, show the prompt, hide it).
public struct PageWatchdog: Sendable {
    /// One ping per second while nothing is pending.
    public static let interval: TimeInterval = 1
    /// An unanswered ping this old is an incident (recorded, not yet shown).
    public static let hangAfter: TimeInterval = 3
    /// An incident this old gets the native 「页面无响应 · 重新载入」 prompt.
    public static let promptAfter: TimeInterval = 10
    /// Two ticks further apart than this mean the whole process stood still
    /// (sleep, App Nap, a stopped debugger), not that the page hung.
    public static let discontinuity: TimeInterval = 5

    public struct Incident: Sendable, Equatable, Codable {
        public var id: String
        /// When the first unanswered ping was sent: the hang began no later.
        public var startedAt: Date
        /// The last time the page answered before it: the hang began no earlier.
        public var lastAliveAt: Date?
        public var endedAt: Date?
        public var recovered: Bool
        public var prompted: Bool
        /// What the page said about itself in its last answer (the editor, the
        /// browser panes, the workspace), as JSON text; nil before the first answer.
        public var pageState: String?
    }

    public enum Action: Sendable, Equatable {
        case ping(id: Int)
        case opened(Incident)
        case prompt(Incident)
        case recovered(Incident)
        /// The incident ended without an answer (the process stood still, or the window reset).
        case abandoned(Incident)
    }

    private struct Pending: Sendable { let id: Int; let sentAt: Date }
    private var pending: Pending?
    private var nextID = 0
    private var lastTick: Date?
    private var lastPingAt: Date?
    private var lastAliveAt: Date?
    private var pageState: String?
    public private(set) var incident: Incident?

    public init() {}

    /// The page answered ping `id` (any answer, including a JavaScript error: the main thread ran).
    public mutating func pong(id: Int, now: Date, state: String?) -> [Action] {
        guard let pending, pending.id == id else { return [] } // answer to a ping that was already given up on
        self.pending = nil
        lastAliveAt = now
        if let state, !state.isEmpty { pageState = state }
        guard var open = incident else { return [] }
        open.endedAt = now
        open.recovered = true
        open.pageState = pageState ?? open.pageState
        incident = nil
        return [.recovered(open)]
    }

    /// Advance the clock. `active` is false while nothing can be judged: the window is hidden or
    /// minimised, no page is loaded, the app is hidden. An inactive tick forgets the pending ping
    /// (a hidden window may be throttled) and ends an open incident unanswered: what happens while
    /// nobody can look is not timed.
    public mutating func tick(now: Date, active: Bool) -> [Action] {
        var actions: [Action] = []
        defer { lastTick = now }
        if let last = lastTick, now.timeIntervalSince(last) > Self.discontinuity {
            actions += reset(now: last)
        }
        guard active else {
            actions += reset(now: now)
            return actions
        }
        guard let waiting = pending else {
            if lastPingAt.map({ now.timeIntervalSince($0) >= Self.interval }) ?? true {
                nextID += 1
                pending = Pending(id: nextID, sentAt: now)
                lastPingAt = now
                actions.append(.ping(id: nextID))
            }
            return actions
        }
        if incident == nil, now.timeIntervalSince(waiting.sentAt) >= Self.hangAfter {
            let open = Incident(id: UUID().uuidString.lowercased(), startedAt: waiting.sentAt, lastAliveAt: lastAliveAt,
                                endedAt: nil, recovered: false, prompted: false, pageState: pageState)
            incident = open
            actions.append(.opened(open))
        }
        if var open = incident, !open.prompted, now.timeIntervalSince(open.startedAt) >= Self.promptAfter {
            open.prompted = true
            incident = open
            actions.append(.prompt(open))
        }
        return actions
    }

    /// The window is going away or the page is being replaced: an open incident ends unanswered.
    public mutating func reset(now: Date) -> [Action] {
        defer { pending = nil; lastPingAt = nil; lastAliveAt = nil; pageState = nil }
        guard var open = incident else { return [] }
        open.endedAt = now
        incident = nil
        return [.abandoned(open)]
    }
}
