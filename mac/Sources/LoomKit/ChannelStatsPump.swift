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
    /// Called on `destination` with the latest value.
    public var deliver: (@Sendable (Stats) -> Void)?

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
        let timer = DispatchSource.makeTimerSource(queue: queue)
        timer.schedule(deadline: .now() + interval, repeating: interval)
        timer.setEventHandler { [weak self] in self?.publish() }
        timer.resume()
        self.timer = timer
    }

    public func stop() {
        timer?.cancel()
        timer = nil
    }

    /// Computes now on the caller's queue and delivers asynchronously, so the
    /// computation and the consumer never share a queue.
    public func publish() {
        guard let deliver else { return }
        let stats = compute()
        destination.async { deliver(stats) }
    }

    deinit { timer?.cancel() }
}
