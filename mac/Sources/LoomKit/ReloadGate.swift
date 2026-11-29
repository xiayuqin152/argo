import Foundation

/// N3: when a shown page that needs new server code reloads. The new hello
/// (FT63-03's background upgrade, or another Mac upgrading loomd) used to
/// reload at once: in the middle of a sentence typed into the page, and
/// before any of the changed files were cached, so the reload then fetched
/// them while the user watched. The gate waits until the page has prefetched
/// the changed hashed files (at most `prefetchLimit`) and the user has not
/// typed for `quiet`, and never longer than `limit`: the old page runs
/// against the new server meanwhile, and its lazy imports name old hashes.
///
/// Times are uptime seconds.
public struct ReloadGate: Sendable {
    public static let quiet: TimeInterval = 2
    public static let prefetchLimit: TimeInterval = 10
    public static let limit: TimeInterval = 20

    public enum Decision: Equatable, Sendable {
        /// No reload is waiting.
        case idle
        case reload
        /// Ask again at this time (or when the prefetch finishes).
        case wait(until: TimeInterval)
    }

    private var since: TimeInterval?
    private var prefetched = false

    public init() {}

    /// New server code needs a reload. true: this is the first request, and
    /// the caller starts the prefetch; a later one keeps the first's clock.
    @discardableResult
    public mutating func needed(now: TimeInterval) -> Bool {
        guard since == nil else { return false }
        since = now
        prefetched = false
        return true
    }

    /// The page cached the changed files, or said it could not.
    public mutating func prefetchFinished() { prefetched = true }

    /// A navigation started (this reload or any other).
    public mutating func reset() { self = ReloadGate() }

    /// `lastInput`: the last key typed in the window, nil when none.
    public func decide(now: TimeInterval, lastInput: TimeInterval?) -> Decision {
        guard let since else { return .idle }
        if now - since >= Self.limit { return .reload }
        var until: TimeInterval?
        if !prefetched, now - since < Self.prefetchLimit { until = since + Self.prefetchLimit }
        if let lastInput, now - lastInput < Self.quiet { until = max(until ?? 0, lastInput + Self.quiet) }
        guard let until else { return .reload }
        return .wait(until: min(until, since + Self.limit))
    }
}
