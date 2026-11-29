import Foundation

/// MAC-03: holds one process activity while at least one dev-machine link is
/// live or being re-established, so App Nap does not coalesce the tunnel
/// heartbeat, the AttentionHost ping, or the reconnect backoff and health
/// checks while the window is hidden. The activity is
/// `.userInitiatedAllowingIdleSystemSleep` in the app (see HostSessionCenter):
/// it opts out of App Nap but never keeps the Mac awake; a closed lid still
/// sleeps. Released once no host is live or reconnecting, and on quit.
///
/// The begin/end calls are injected so the hold/release rule is testable
/// without AppKit.
public final class ConnectionActivity<Token> {
    private let begin: () -> Token
    private let end: (Token) -> Void
    private var token: Token?

    public init(begin: @escaping () -> Token, end: @escaping (Token) -> Void) {
        self.begin = begin
        self.end = end
    }

    public var isHeld: Bool { token != nil }

    /// Returns true when this call began or ended the activity.
    @discardableResult
    public func update(live: Bool) -> Bool {
        if live, token == nil {
            token = begin()
            return true
        }
        if !live, let held = token {
            token = nil
            end(held)
            return true
        }
        return false
    }
}

/// MAC-03 measurement: the real spacing of the tunnel's heartbeat ticks. Each
/// gap is measured twice: on a clock that keeps counting while the Mac sleeps
/// and on one that stops (`awake`). A long gap on both clocks means the timer
/// itself fired late while the Mac was awake (App Nap / timer coalescing); a
/// long gap only on the first one is system sleep.
public struct HeartbeatCadence: Sendable {
    public enum Report: Equatable, Sendable {
        /// One tick came later than `lateAfter`.
        case late(gap: TimeInterval, awakeGap: TimeInterval)
        /// Every `summaryEvery` ticks: the largest gaps seen since the last summary.
        case summary(beats: Int, maxGap: TimeInterval, maxAwakeGap: TimeInterval, late: Int)
    }

    /// A 15 s heartbeat whose tick is more than 5 s late (backlog MAC-03: 「超过 20 s 的间隔」).
    public static let lateAfter: TimeInterval = 20
    /// 40 × 15 s: one summary line about every 10 minutes per live tunnel.
    public static let summaryEvery = 40

    private var last: (wall: TimeInterval, awake: TimeInterval)?
    private var beats = 0
    private var maxGap: TimeInterval = 0
    private var maxAwakeGap: TimeInterval = 0
    private var late = 0

    public init() {}

    /// Records one tick and returns what to log for it. The first tick after
    /// `init` only sets the origin (the control stream just came up).
    public mutating func beat(wall: TimeInterval, awake: TimeInterval) -> [Report] {
        defer { last = (wall, awake) }
        guard let last else { return [] }
        let gap = max(0, wall - last.wall), awakeGap = max(0, awake - last.awake)
        beats += 1
        maxGap = max(maxGap, gap)
        maxAwakeGap = max(maxAwakeGap, awakeGap)
        var out: [Report] = []
        if gap > Self.lateAfter {
            late += 1
            out.append(.late(gap: gap, awakeGap: awakeGap))
        }
        if beats >= Self.summaryEvery {
            out.append(.summary(beats: beats, maxGap: maxGap, maxAwakeGap: maxAwakeGap, late: late))
            beats = 0; maxGap = 0; maxAwakeGap = 0; late = 0
        }
        return out
    }

    /// The log line for one report; `label` names the host's cycle.
    /// Whether the App Nap activity was held at the time is logged by
    /// HostSessionCenter when it begins or ends.
    public static func line(_ report: Report, label: String) -> String {
        func s(_ t: TimeInterval) -> String { String(format: "%.1fs", t) }
        switch report {
        case .late(let gap, let awake):
            let cause = awake > lateAfter ? "醒着时定时器被推迟" : "期间系统睡眠"
            return "Argo 心跳[\(label)]: 间隔 \(s(gap))（醒着 \(s(awake))，\(cause)）"
        case .summary(let beats, let maxGap, let maxAwake, let late):
            return "Argo 心跳[\(label)]: 最近 \(beats) 次 最大间隔 \(s(maxGap))（醒着 \(s(maxAwake))），超过 \(Int(lateAfter))s 的 \(late) 次"
        }
    }
}

extension HostSessionState {
    /// Whether this host needs timely timers (BG1-16): a live link has its
    /// heartbeat, a connect pass or automatic retry has its 1 s/2 s backoff,
    /// stream opens and 20 s health wait. A stopped, failed or idle host waits
    /// for an event (wake, network, a click) and needs none.
    public var holdsConnectionActivity: Bool {
        switch self {
        case .online, .connecting, .reconnecting: return true
        case .idle, .reconnectStopped, .failed, .needsPairing, .needsUpgrade, .deferred, .stopped: return false
        }
    }
}
