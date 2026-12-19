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
    private let compute: () -> Stats
    private var timer: DispatchSourceTimer?
    private var lastDelivered: Stats?
    /// Called on `destination` with the latest value. Replacing the consumer
    /// clears deduplication state so a reattached observer receives the next
    /// snapshot even if it matches the previous consumer's last delivery.
    public var deliver: (@Sendable (Stats) -> Void)? {
        didSet { lastDelivered = nil }
    }

    public init(queue: DispatchQueue, interval: TimeInterval = 2,
                destination: DispatchQueue = .main,
                compute: @escaping () -> Stats) {
        self.queue = queue
        self.interval = interval
        self.destination = destination
        self.compute = compute
    }

    public var isRunning: Bool { timer != nil }

    public func start() {
        guard timer == nil else { return }
        lastDelivered = nil
        let timer = DispatchSource.makeTimerSource(queue: queue)
        let leewayMs = max(1, min(250, Int((interval * 100).rounded())))
        timer.schedule(deadline: .now() + interval, repeating: interval, leeway: .milliseconds(leewayMs))
        timer.setEventHandler { [weak self] in self?.publishIfChanged() }
        timer.resume()
        self.timer = timer
    }

    public func stop() {
        timer?.cancel()
        timer = nil
        lastDelivered = nil
    }

    /// Clears deduplication state so the next periodic tick delivers even if
    /// the live snapshot matches what was sent before a reconnect or reset.
    public func reset() {
        lastDelivered = nil
    }

    private func publishIfChanged() {
        guard let deliver else { return }
        let stats = compute()
        guard stats != lastDelivered else { return }
        lastDelivered = stats
        destination.async { deliver(stats) }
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
    }

    deinit { timer?.cancel() }
}
