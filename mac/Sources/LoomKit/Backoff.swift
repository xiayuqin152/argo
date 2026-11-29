import Foundation

/// Reconnect delays (api.md v1.10, kept by v1.14): 1, 2, 5, 5, 10, 10, 10, 30
/// seconds, capped at 30. The user-facing host/WebSocket recovery cycle stops
/// after three failures, so only its first two delays are normally used.
public struct Backoff: Sendable, Equatable {
    public static let steps: [TimeInterval] = [1, 2, 5, 5, 10, 10, 10, 30]
    public private(set) var attempt = 0

    public init() {}

    public mutating func next() -> TimeInterval {
        defer { attempt += 1 }
        return attempt < Self.steps.count ? Self.steps[attempt] : 30
    }

    public mutating func reset() { attempt = 0 }

    /// The delay before reconnect number `attempt` (0-based), for callers
    /// that keep their own counter (the browser host WebSocket).
    public static func delay(attempt: Int) -> TimeInterval { steps[min(max(attempt, 0), steps.count - 1)] }
}
