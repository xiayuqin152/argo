import Foundation

/// One remote connection attempt's budget (multihost design §4, U049): the control
/// stream's connect and hello, the loomd token and the health check share 15 s, each
/// step keeping its own shorter limit, so the layers' limits do not add up. A loomd
/// upgrade (confirmation, upload, re-exec) is outside it: the attempt after it starts
/// a new budget. Running out is one retryable timeout.
public struct ConnectAttemptDeadline: Equatable, Sendable {
    public static let total: TimeInterval = 15
    /// `MonotonicClock` seconds; sleep counts, like the U049 gate.
    public let startedAt: TimeInterval

    public init(startedAt: TimeInterval = MonotonicClock.now()) {
        self.startedAt = startedAt
    }

    public func remaining(now: TimeInterval = MonotonicClock.now()) -> TimeInterval {
        max(0, startedAt + Self.total - now)
    }

    /// A step's limit: its own, cut to what the attempt has left.
    public func limit(_ step: TimeInterval, now: TimeInterval = MonotonicClock.now()) -> TimeInterval {
        min(step, remaining(now: now))
    }

    /// The limit for the step named `what`, or the attempt's timeout when nothing is
    /// left to start it with.
    public func checked(_ step: TimeInterval, at what: String,
                        now: TimeInterval = MonotonicClock.now()) throws -> TimeInterval {
        let left = limit(step, now: now)
        guard left > 0 else {
            throw GatewayError.timeout("连接远程 \(Int(Self.total)) 秒内没有完成（停在\(what)）")
        }
        return left
    }
}
