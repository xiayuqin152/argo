import Foundation

/// Idle, already-authenticated gateway streams kept ready for local connections
/// (api.md v1.14, op `http` with `"warm":true`, capability `http-warm`).
///
/// Opening a stream costs a TCP handshake, a TLS handshake and the header
/// exchange: three round trips before the first byte of a request can leave
/// the Mac. A page that opens a dozen WebSockets, and a browser that makes a
/// new connection per request, pay that for every one of them; on a 250 ms
/// path a reconnect takes twenty seconds. The pool pays it ahead of time, in
/// the background, so a local connection starts its request at once.
///
/// - The pool starts when the control stream says hello and the gateway
///   announced `http-warm`, and is flushed when the control stream goes away:
///   every idle stream belongs to a generation that is over.
/// - At most `parallel` background opens run at once, which keeps the pool
///   (with the Tunnel's own cap on direct opens) under the gateway's limit of
///   16 connections per address that have not authenticated yet.
/// - An idle stream older than `maxAge` is replaced, far below the gateway's
///   own limit for an unused warm stream.
/// - `maxFailures` background opens in a row stop the pool until a stream
///   opened the ordinary way works (`directOpened`) or the control stream
///   comes back (`start`): when the path is bad, the pool must not add to it.
/// - A miss is not an error: the caller opens its own stream, as it did
///   before the pool existed.
///
/// Not thread-safe: every call, and every completion handed to `open`, runs
/// on the owner's serial queue.
public final class WarmPool<Stream> {
    public struct Config: Equatable, Sendable {
        /// Idle streams to keep ready.
        public var target = 8
        /// Concurrent background opens. Together with the gate's
        /// `LocalStreamLimits.directOpens` this stays within the gateway's
        /// per-address limit for unauthenticated connections.
        public var parallel = LocalStreamLimits.warmOpens
        /// Seconds an idle stream may wait before it is replaced (safely under
        /// the gateway's 180 s DefaultWarmIdle).
        public var maxAge: TimeInterval = PerformanceMode.default.warmPoolMaxAge
        /// Seconds before the first retry of a failed open; doubled per
        /// consecutive failure, up to eight times.
        public var retryDelay: TimeInterval = 1
        /// Consecutive failed opens that suspend the pool.
        public var maxFailures = 3
        /// Seconds between checks for idle streams that grew old or died.
        public var sweepEvery: TimeInterval = 5
        /// Optional lower idle stream target after `idleAfter` seconds with no
        /// claim activity, reducing idle TLS churn while keeping fast first-byte
        /// latency. `nil` always maintains `target`.
        public var idleTarget: Int? = nil
        public var idleAfter: TimeInterval = PerformanceMode.default.warmPoolIdleAfter

        public init() {}
    }

    public struct Counters: Equatable, Sendable {
        /// Local connections that got an idle stream.
        public var hits = 0
        /// Local connections that found none and opened their own.
        public var misses = 0
        /// Idle streams dropped: too old, dead, or flushed with their generation.
        public var discarded = 0
        public var opened = 0
        public var failed = 0
    }

    public typealias Completion = (Result<Stream, Error>) -> Void

    private final class Waiter {
        let stillWanted: () -> Bool
        let deliver: (Stream?) -> Void
        var resolved = false

        init(stillWanted: @escaping () -> Bool, deliver: @escaping (Stream?) -> Void) {
            self.stillWanted = stillWanted
            self.deliver = deliver
        }
    }

    private var config: Config
    private let open: (@escaping Completion) -> Void
    private let close: (Stream) -> Void
    private let isAlive: (Stream) -> Bool
    private let now: () -> Date
    private let after: (TimeInterval, @escaping () -> Void) -> Void

    private var idle: [(stream: Stream, born: Date)] = []
    private var waiters: [Waiter] = []
    private var opening = 0
    private var failures = 0
    private var running = false
    private var suspended = false
    private var sweepArmed = false
    private var lastClaimAt: Date?
    /// Bumped by every start and stop: completions and timers of an earlier
    /// run find a different number and do nothing.
    private var epoch = 0

    public private(set) var counters = Counters()
    public private(set) var lastError: Error?

    /// - Parameters:
    ///   - open: starts one background open and calls back once, on the owner's queue.
    ///   - close: releases a stream the pool is done with.
    ///   - isAlive: whether an idle stream can still carry a request.
    ///   - now / after: the clock and a delayed call on the owner's queue.
    public init(config: Config = Config(),
                open: @escaping (@escaping Completion) -> Void,
                close: @escaping (Stream) -> Void,
                isAlive: @escaping (Stream) -> Bool,
                now: @escaping () -> Date = Date.init,
                after: @escaping (TimeInterval, @escaping () -> Void) -> Void) {
        self.config = config
        self.open = open
        self.close = close
        self.isAlive = isAlive
        self.now = now
        self.after = after
    }

    public var idleCount: Int { idle.count }
    public var isRunning: Bool { running }
    public var isSuspended: Bool { suspended }

    /// Updates runtime pool tuning (e.g. switching PerformanceMode) without
    /// discarding healthy in-flight streams that still fit the new budget.
    public func updateConfig(_ next: Config) {
        config = next
        guard running else { return }
        sweep()
        let want = currentTarget
        while idle.count > want {
            let entry = idle.removeFirst()
            counters.discarded += 1
            close(entry.stream)
        }
        refill()
        armSweepIfNeeded()
    }

    /// The control stream said hello and the gateway announced `http-warm`.
    public func start() {
        guard !running else { return }
        running = true
        suspended = false
        sweepArmed = false
        failures = 0
        lastClaimAt = now()
        epoch += 1
        refill()
        armSweepIfNeeded()
    }

    /// The control stream is gone (or the tunnel stopped): close every idle
    /// stream; opens still in flight are closed when they finish.
    public func stop() {
        guard running else { return }
        running = false
        sweepArmed = false
        epoch += 1
        opening = 0
        let flushed = idle
        idle = []
        counters.discarded += flushed.count
        for entry in flushed { close(entry.stream) }
        failAllWaiters(countMiss: false)
    }

    private func popLiveIdle() -> Stream? {
        while let entry = idle.popLast() {
            if expired(entry.born) || !isAlive(entry.stream) {
                counters.discarded += 1
                close(entry.stream)
                continue
            }
            return entry.stream
        }
        return nil
    }

    /// (Not called `take`: on an optional pool that would be Optional.take().)
    /// The freshest idle stream that can still be used, or nil: the caller
    /// then opens its own.
    public func takeIdle() -> Stream? {
        guard running else { return nil }
        lastClaimAt = now()
        let taken = popLiveIdle()
        if taken == nil { counters.misses += 1 } else { counters.hits += 1 }
        refill()
        return taken
    }

    /// Hands out a live idle stream synchronously when available, or waits up
    /// to `maxWait` for an in-flight background open to complete. Excess burst
    /// callers beyond currently in-flight opens fall back immediately with 0 ms
    /// delay.
    public func claimOrWait(maxWait: TimeInterval,
                            stillWanted: @escaping () -> Bool = { true },
                            deliver: @escaping (Stream?) -> Void) {
        guard running else {
            deliver(nil)
            return
        }
        lastClaimAt = now()
        if let stream = popLiveIdle() {
            counters.hits += 1
            refill()
            deliver(stream)
            return
        }
        guard maxWait > 0, !suspended, waiters.count < opening else {
            counters.misses += 1
            refill()
            deliver(nil)
            return
        }
        let waiter = Waiter(stillWanted: stillWanted, deliver: deliver)
        waiters.append(waiter)
        let run = epoch
        after(maxWait) { [self, weak waiter] in
            guard let waiter, !waiter.resolved, run == epoch, running else { return }
            waiter.resolved = true
            if let index = waiters.firstIndex(where: { $0 === waiter }) {
                waiters.remove(at: index)
            }
            counters.misses += 1
            waiter.deliver(nil)
        }
        refill()
    }

    /// A stream opened the ordinary way worked: the path is fine, so a
    /// suspended pool may try again.
    public func directOpened() {
        guard running, suspended else { return }
        suspended = false
        failures = 0
        refill()
    }

    private func expired(_ born: Date) -> Bool { now().timeIntervalSince(born) > config.maxAge }

    private var currentTarget: Int {
        guard let idleTarget = config.idleTarget,
              let lastClaimAt,
              now().timeIntervalSince(lastClaimAt) >= config.idleAfter else {
            return config.target
        }
        return max(0, min(config.target, idleTarget))
    }

    private func refill() {
        let want = currentTarget
        while running, !suspended, idle.count + opening < want, opening < config.parallel {
            opening += 1
            let run = epoch
            open { [self] result in opened(result, run: run) }
        }
    }

    private func failExcessWaiters() {
        var dropped: [Waiter] = []
        while waiters.count > opening {
            let waiter = waiters.removeLast()
            guard !waiter.resolved else { continue }
            waiter.resolved = true
            counters.misses += 1
            dropped.append(waiter)
        }
        for waiter in dropped { waiter.deliver(nil) }
    }

    private func failAllWaiters(countMiss: Bool) {
        let pending = waiters
        waiters = []
        for waiter in pending where !waiter.resolved {
            waiter.resolved = true
            if countMiss { counters.misses += 1 }
            waiter.deliver(nil)
        }
    }

    private func opened(_ result: Result<Stream, Error>, run: Int) {
        guard run == epoch, running else {
            if case .success(let stream) = result { close(stream) }
            return
        }
        opening -= 1
        switch result {
        case .success(let stream):
            failures = 0
            counters.opened += 1
            if !waiters.isEmpty {
                guard isAlive(stream) else {
                    counters.discarded += 1
                    close(stream)
                    failExcessWaiters()
                    refill()
                    return
                }
                var skipped: [Waiter] = []
                var target: Waiter?
                while !waiters.isEmpty {
                    let waiter = waiters.removeFirst()
                    guard !waiter.resolved else { continue }
                    waiter.resolved = true
                    if waiter.stillWanted() {
                        target = waiter
                        break
                    }
                    skipped.append(waiter)
                }
                if let target {
                    counters.hits += 1
                    refill()
                    for waiter in skipped { waiter.deliver(nil) }
                    target.deliver(stream)
                    return
                }
                idle.append((stream, now()))
                armSweepIfNeeded()
                refill()
                for waiter in skipped { waiter.deliver(nil) }
                return
            }
            idle.append((stream, now()))
            armSweepIfNeeded()
            refill()
        case .failure(let error):
            failures += 1
            counters.failed += 1
            lastError = error
            if failures >= config.maxFailures {
                suspended = true
                failAllWaiters(countMiss: true)
                return
            }
            failExcessWaiters()
            let delay = config.retryDelay * Double(1 << min(failures - 1, 3))
            after(delay) { [self] in
                if run == epoch, running { refill() }
            }
        }
    }

    private func armSweepIfNeeded() {
        guard running, !sweepArmed, !idle.isEmpty else { return }
        sweepArmed = true
        let run = epoch
        after(config.sweepEvery) { [self] in
            guard run == epoch, running else { return }
            sweepArmed = false
            sweep()
            armSweepIfNeeded()
        }
    }

    private func sweep() {
        var kept: [(stream: Stream, born: Date)] = []
        for entry in idle {
            if expired(entry.born) || !isAlive(entry.stream) {
                counters.discarded += 1
                close(entry.stream)
            } else {
                kept.append(entry)
            }
        }
        idle = kept
        refill()
    }
}
