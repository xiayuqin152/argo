import Dispatch
import Foundation

/// A monotonic clock that keeps counting while the Mac is asleep.
///
/// `ProcessInfo.systemUptime` stops during sleep, so a round that ran just
/// before the lid closed would still look "recent" after a wake hours later.
/// `ContinuousClock` keeps its own timeline across sleep, which is what the
/// 30-second gap between wake/network rounds needs.
public enum MonotonicClock {
    private static let origin = ContinuousClock().now

    public static func now() -> TimeInterval {
        let duration = origin.duration(to: ContinuousClock().now)
        return TimeInterval(duration.components.seconds)
            + TimeInterval(duration.components.attoseconds) / 1_000_000_000_000_000_000
    }
}

/// One automatic-recovery cycle: three consecutive failures including the
/// first attempt, then stop. A stable link or an explicit user reconnect
/// starts a new cycle. Wake and network-recovery events also start a new
/// cycle, but at most one every 30 seconds and at most one per event; a
/// window coming back to the front is only a probe and never resets the budget.
///
/// An event that arrives while the 30-second gate is closed is not lost: it is
/// remembered and the owner is asked once when the gate opens. This is what
/// makes "wake, network comes back two seconds later" work — the wake's round
/// may already have run out while there was no network at all.
///
/// The object owns the single pending retry timer and the owed-event timer.
/// `advanceScheduledRetry` and `cancelPendingRetry` invalidate the old work
/// item before it can run, so a stale callback cannot reconnect after
/// stop/restart/manual recovery.
public final class ReconnectCycle: @unchecked Sendable {
    public struct Failure: Equatable, Sendable {
        public let count: Int
        public let max: Int
        public let exhausted: Bool
        public let delay: TimeInterval?
    }

    /// Minimum gap between two rounds started by wake/network events.
    public static let externalRoundInterval: TimeInterval = 30

    public let maxFailures: Int
    /// Short recovery-log tag: transport/attention/maccap/registration with a
    /// per-host suffix. Never contains a token or credential.
    public let label: String
    private let queue: DispatchQueue
    private let after: (TimeInterval, DispatchWorkItem) -> Void
    private var failures = 0
    private var exhausted = false
    private var timer: DispatchWorkItem?
    private var generation = 0
    private var lastExternalRound: TimeInterval?
    private var owedExternalRound = false
    private var owedWork: DispatchWorkItem?
    /// Called once when a blocked wake/network event matures. The owner starts
    /// the round through `restartAfterExternalEvent`, so an event that is no
    /// longer needed does not consume the gate.
    public var onOwedExternalRound: (() -> Void)?

    /// `after` schedules the owed-event wake-up; tests inject a fake clock.
    public init(maxFailures: Int = 3, queue: DispatchQueue,
                label: String = "cycle",
                after: ((TimeInterval, DispatchWorkItem) -> Void)? = nil) {
        self.maxFailures = max(1, maxFailures)
        self.label = label
        self.queue = queue
        self.after = after ?? { delay, run in
            queue.asyncAfter(deadline: .now() + max(0, delay), execute: run)
        }
    }

    public var failureCount: Int { failures }
    public var isExhausted: Bool { exhausted }
    public var hasPendingRetry: Bool { timer != nil }
    /// A blocked event is waiting for the 30 s gate to open.
    public var hasOwedExternalRound: Bool { owedExternalRound }

    /// Count one failed connection attempt. The third failure is terminal for
    /// this cycle; later calls stay exhausted without scheduling anything.
    public func recordFailure() -> Failure {
        if exhausted {
            return Failure(count: failures, max: maxFailures, exhausted: true, delay: nil)
        }
        failures += 1
        if failures >= maxFailures {
            exhausted = true
            cancelPendingRetry()
            return Failure(count: failures, max: maxFailures, exhausted: true, delay: nil)
        }
        return Failure(count: failures, max: maxFailures, exhausted: false,
                       delay: Backoff.delay(attempt: failures - 1))
    }

    /// A successful link that stayed up long enough starts a new cycle.
    public func resetAfterStableLink() {
        cancelPendingRetry()
        cancelOwedExternalRound()
        failures = 0
        exhausted = false
    }

    /// Only an explicit user reconnect may reset an exhausted cycle.
    public func resetForManualReconnect() {
        cancelPendingRetry()
        cancelOwedExternalRound()
        failures = 0
        exhausted = false
    }

    /// A wake or a network that came back is a new piece of evidence: start a
    /// new round, cancelling any pending retry. At most one round per
    /// `externalRoundInterval`, so two events in quick succession — or a wake
    /// while the network is still down — cannot pump attempts without bound.
    /// A refused event is remembered and redeemed once when the gate opens.
    /// Returns true when this event started a round.
    @discardableResult
    public func restartAfterExternalEvent(
        now: TimeInterval = MonotonicClock.now(),
        interval: TimeInterval = ReconnectCycle.externalRoundInterval
    ) -> Bool {
        if let last = lastExternalRound, now - last < interval {
            oweExternalRound(now: now, last: last, interval: interval)
            return false
        }
        lastExternalRound = now
        cancelOwedExternalRound()
        cancelPendingRetry()
        failures = 0
        exhausted = false
        return true
    }

    private func oweExternalRound(now: TimeInterval, last: TimeInterval, interval: TimeInterval) {
        owedExternalRound = true
        // Keep the earliest deadline: every event in this window shares it.
        guard owedWork == nil else { return }
        let delay = max(0, last + interval - now)
        NSLog("Argo 恢复[%@]: 门限拒绝，登记 owed delay=%.1f t=%.1f", label, delay, now)
        let work = DispatchWorkItem { [weak self] in
            guard let self, self.owedExternalRound else { return }
            self.owedExternalRound = false
            self.owedWork = nil
            NSLog("Argo 恢复[%@]: owed 兑现 t=%.1f", self.label, MonotonicClock.now())
            self.onOwedExternalRound?()
        }
        owedWork = work
        after(delay, work)
    }

    private func cancelOwedExternalRound() {
        owedExternalRound = false
        owedWork?.cancel()
        owedWork = nil
    }

    public func scheduleRetry(after delay: TimeInterval, _ action: @escaping () -> Void) {
        cancelPendingRetry()
        guard !exhausted else { return }
        let g = generation
        let work = DispatchWorkItem { [weak self] in
            guard let self, !self.exhausted, g == self.generation else { return }
            self.timer = nil
            action()
        }
        timer = work
        queue.asyncAfter(deadline: .now() + max(0, delay), execute: work)
    }

    /// Advance a scheduled retry now (probe/wake/network change). Returns false
    /// when there is no pending retry or the cycle is exhausted. The old timer
    /// is invalidated so it cannot open a second connection.
    @discardableResult
    public func advanceScheduledRetry() -> Bool {
        guard !exhausted, timer != nil else { return false }
        cancelPendingRetry()
        return true
    }

    public func cancelPendingRetry() {
        generation += 1
        timer?.cancel()
        timer = nil
    }
}
