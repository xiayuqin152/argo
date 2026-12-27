import Dispatch
import Foundation

/// Computes channel statistics on the owner's serial queue and hands them to a
/// consumer queue on a fixed interval.
///
/// `Tunnel` used to answer `channelStats()` with a `queue.sync`: called from the
/// main thread while a large transfer was queued, the UI waited for the data
/// queue to drain. This pump keeps the computation on that queue and gives the
/// main thread a value it only has to read.
///
/// Not thread-safe: `start`, `stop` and `publish` run on `queue`.
public final class ChannelStatsPump: @unchecked Sendable {
    public typealias Stats = [MacCapChannelStats]

    private let queue: DispatchQueue
    private let interval: TimeInterval
    private let destination: DispatchQueue
    private let hasActivity: (() -> Bool)?
    private let compute: () -> Stats
    private var timer: DispatchSourceTimer?
    private var started = false
    private var lastDelivered: Stats?
    /// Called on `destination` with the latest value. Replacing the consumer
    /// clears deduplication state so a reattached observer receives the next
    /// snapshot even if it matches the previous consumer's last delivery.
    public var deliver: (@Sendable (Stats) -> Void)? {
        didSet {
            lastDelivered = nil
            if deliver != nil, started, timer == nil {
                armTimer()
            }
        }
    }

    public init(queue: DispatchQueue, interval: TimeInterval = 2,
                destination: DispatchQueue = .main,
                hasActivity: (() -> Bool)? = nil,
                compute: @escaping () -> Stats) {
        self.queue = queue
        self.interval = interval
        self.destination = destination
        self.hasActivity = hasActivity
        self.compute = compute
    }

    public var isRunning: Bool { timer != nil }

    public func start() {
        started = true
        guard timer == nil else { return }
        lastDelivered = nil
        armTimer()
    }

    public func stop() {
        started = false
        pauseTimer()
        lastDelivered = nil
    }

    /// Resumes periodic polling when the pump has been started and its timer
    /// was paused while idle. Safe to call repeatedly on `queue`.
    public func resumeIfNeeded() {
        guard started, timer == nil else { return }
        armTimer()
    }

    /// Clears deduplication state so the next periodic tick delivers even if
    /// the live snapshot matches what was sent before a reconnect or reset.
    public func reset() {
        lastDelivered = nil
        if started, timer == nil {
            armTimer()
        }
    }

    private func armTimer() {
        guard timer == nil else { return }
        let timer = DispatchSource.makeTimerSource(queue: queue)
        let leewayMs = max(1, min(250, Int((interval * 100).rounded())))
        timer.schedule(deadline: .now() + interval, repeating: interval, leeway: .milliseconds(leewayMs))
        timer.setEventHandler { [weak self] in self?.publishIfChanged() }
        timer.resume()
        self.timer = timer
    }

    private func pauseTimer() {
        timer?.cancel()
        timer = nil
    }

    private func pauseIfIdle(_ stats: Stats) {
        guard let hasActivity else { return }
        if stats.isEmpty && !hasActivity() {
            pauseTimer()
        }
    }

    private func publishIfChanged() {
        guard let deliver else {
            if let hasActivity, !hasActivity() { pauseTimer() }
            return
        }
        let stats = compute()
        if stats != lastDelivered {
            lastDelivered = stats
            destination.async { deliver(stats) }
        }
        pauseIfIdle(stats)
    }

    /// Computes now on the caller's queue and delivers asynchronously, so the
    /// computation and the consumer never share a queue.
    public func publish() {
        guard let deliver else {
            lastDelivered = nil
            return
        }
        let stats = compute()
        lastDelivered = stats
        destination.async { deliver(stats) }
        if let hasActivity {
            if stats.isEmpty && !hasActivity() {
                pauseTimer()
            } else if started && timer == nil {
                armTimer()
            }
        }
    }

    deinit { timer?.cancel() }
}
