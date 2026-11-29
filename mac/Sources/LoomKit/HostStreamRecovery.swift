import Dispatch
import Foundation

/// Recovery for the native notification and Mac capability streams. A
/// received frame/pong proves liveness, but a flapping connection must not
/// regain three attempts on every first frame. Only validated traffic spanning
/// 30 seconds resets the budget. Pausing (link down, host removed) does not.
///
/// A wake, a network that came back, or a new control hello from this host
/// starts a new round even after the third failure — otherwise the stream
/// would stay stopped with no way for the user to restart it short of
/// restarting Argo. Those events obey the same 30-second gate as the tunnel's
/// `ReconnectCycle`; `onExternalRestart` tells the stream to reconnect now.
/// A blocked event is redeemed once when the gate opens.
///
/// `needsRound` lets the consumer say that it is already connected, so a
/// wake/path event does not consume the gate for nothing. A control hello is
/// different (D53): the tunnel is up, so a stream between consumers is reset
/// for the dependent that is about to be bound.
/// All calls run on the supplied serial queue.
public final class HostStreamRecovery {
    private let cycle: ReconnectCycle
    private var validatedSince: TimeInterval?
    /// Runs on the caller's queue when an external event starts a new round.
    /// The consumer reconnects if it is not already connected.
    public var onExternalRestart: (() -> Void)?
    /// Whether a wake/path event needs this stream to do anything. Consumers
    /// return false while connected; the default keeps the pure unit tests
    /// simple.
    public var needsRound: () -> Bool = { true }

    public init(queue: DispatchQueue = .main, label: String = "stream") {
        cycle = ReconnectCycle(queue: queue, label: label)
        cycle.onOwedExternalRound = { [weak self] in
            _ = self?.restartAfterExternalEvent()
        }
    }

    public var isExhausted: Bool { cycle.isExhausted }

    public func validated(now: TimeInterval = ProcessInfo.processInfo.systemUptime) {
        guard !cycle.isExhausted else { return }
        if let since = validatedSince, now - since >= 30 {
            cycle.resetAfterStableLink()
            validatedSince = now
        } else if validatedSince == nil {
            validatedSince = now
        }
    }

    /// Wake, network recovery or a new control hello. Returns true when this
    /// event started a new round; the consumer is asked to reconnect.
    @discardableResult
    public func restartAfterExternalEvent(
        now: TimeInterval = MonotonicClock.now(),
        linkRecovered: Bool = false
    ) -> Bool {
        // A hello resets even when no consumer is bound: the next dependent is
        // about to start with this shared recovery. A wake/path event with a
        // connected consumer must not consume the gate.
        guard linkRecovered || needsRound() else { return false }
        guard cycle.restartAfterExternalEvent(now: now) else { return false }
        validatedSince = nil
        onExternalRestart?()
        return true
    }

    public func failed() -> ReconnectCycle.Failure {
        pause()
        return cycle.recordFailure()
    }

    public func pause() {
        validatedSince = nil
        cycle.cancelPendingRetry()
    }

    public func manualRetry() {
        validatedSince = nil
        cycle.resetForManualReconnect()
    }

    public func scheduleRetry(after delay: TimeInterval, _ action: @escaping () -> Void) {
        cycle.scheduleRetry(after: delay, action)
    }
}
