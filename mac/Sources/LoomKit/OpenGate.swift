import Foundation

/// What a local stream is for. The page's own HTTP requests and WebSockets
/// come first: they are what the user is waiting for, while a browser tab's
/// SOCKS CONNECT, a port forward and a Mac channel can wait one slot.
public enum OpenGatePriority: Sendable {
    /// Page HTTP and page WebSockets.
    case page
    /// SOCKS CONNECT, port forwards and Mac channels.
    case auxiliary
}

/// Local streams and the gateway's per-address limit.
///
/// The gateway closes connections above 16 per address that have not
/// authenticated yet, during the TLS handshake and without a word. Every
/// local stream goes through one `OpenGate`; the warm pool keeps its own four
/// background opens beside it. The ledger for those 16 places:
///
/// - 11 streams the gate may open at once,
/// - 4 background opens in the warm pool,
/// - 1 spare for the control stream, `loomdToken()` and `pair`,
///   which do not go through the gate.
///
/// Within the gate's 11, page streams keep 4 places free from auxiliary
/// streams: SOCKS CONNECT and forwards hold a slot until the gateway finishes
/// dialing (up to 10 s), so without the reserve a page request would wait
/// behind 12 slow CONNECTs while the gateway itself has room.
public enum LocalStreamLimits {
    /// Streams the gate opens at once.
    public static let directOpens = 11
    /// Background opens the warm pool runs beside the gate.
    public static let warmOpens = 4
    /// The gateway's limit for one address before authentication.
    public static let unauthenticatedPerAddress = 16
    /// Gate slots page HTTP/WS keep free from SOCKS, forwards and channels.
    public static let pageReserve = 4
    /// Auxiliary streams allowed to run at once.
    public static let auxiliaryRunning = max(1, directOpens - pageReserve)
}

/// Bounds how many streams the Mac opens at once for local connections.
///
/// Without a gate a page that opens thirty connections at once loses most of
/// them to the gateway's per-address limit and never learns why. Past the
/// limit, a local connection waits its turn here instead; page streams jump
/// ahead of SOCKS, forwards and channels, and auxiliary streams may never
/// occupy the page reserve.
///
/// A waiting job can be removed at once through its `OpenGateTicket` (or
/// because its `stillWanted` predicate turned false): stale connections never
/// keep holding waiting capacity or take a slot from a live one.
///
/// Not thread-safe: every call runs on the owner's serial queue, except
/// `OpenGateTicket.cancel()`, which is thread-safe and hops onto `queue` when
/// the gate was given one.
public final class OpenGate {
    public static let defaultMaxWaiting = 256

    private struct Job {
        let id: UInt64
        let start: (@escaping () -> Void) -> Void
        let cancelled: () -> Void
        let stillWanted: () -> Bool
        let ticket: OpenGateTicket
        let auxiliary: Bool
    }

    /// O(1) amortized FIFO queue backed by a head-indexed array. Cleared slots
    /// are nilled immediately so popped job closures release captured objects
    /// before periodic compaction runs (when `head >= 64`). Cancelled entries
    /// are nilled in place and skipped by `popFirst`.
    private struct Queue {
        static let compactThreshold = 64
        private var storage: [Job?] = []
        private var head = 0
        private var live = 0

        var count: Int { live }
        var isEmpty: Bool { live == 0 }
        var backingCount: Int { storage.count }
        var headIndex: Int { head }

        mutating func append(_ job: Job) {
            storage.append(job)
            live += 1
        }

        mutating func popFirst() -> Job? {
            while head < storage.count {
                let job = storage[head]
                storage[head] = nil
                head += 1
                guard let job else { continue }
                live -= 1
                if live == 0 {
                    storage.removeAll(keepingCapacity: false)
                    head = 0
                } else if head >= Self.compactThreshold && head * 2 >= storage.count {
                    storage.removeFirst(head)
                    head = 0
                }
                return job
            }
            storage.removeAll(keepingCapacity: false)
            head = 0
            return nil
        }

        private mutating func compactAfterRemoval() {
            if live == 0 {
                storage.removeAll(keepingCapacity: false)
                head = 0
                return
            }
            while head < storage.count && storage[head] == nil {
                head += 1
            }
            let span = storage.count - head
            if head >= Self.compactThreshold && head * 2 >= storage.count {
                storage.removeFirst(head)
                head = 0
            } else if span >= Self.compactThreshold && live * 2 <= span {
                storage = storage[head...].compactMap { $0 }
                head = 0
            }
        }

        mutating func remove(id: UInt64) -> Job? {
            guard live > 0 else { return nil }
            for index in head..<storage.count {
                guard let job = storage[index], job.id == id else { continue }
                storage[index] = nil
                live -= 1
                compactAfterRemoval()
                return job
            }
            return nil
        }

        /// Drops every waiting job whose `stillWanted` is false or whose ticket
        /// was already cancelled, and returns the removed jobs.
        mutating func removeUnwanted() -> [Job] {
            guard live > 0 else { return [] }
            var indices: [Int] = []
            for index in head..<storage.count {
                if let job = storage[index], (!job.stillWanted() || job.ticket.isCancelled) {
                    indices.append(index)
                }
            }
            guard !indices.isEmpty else { return [] }
            var removed: [Job] = []
            removed.reserveCapacity(indices.count)
            for index in indices {
                guard let job = storage[index] else { continue }
                storage[index] = nil
                live -= 1
                removed.append(job)
            }
            compactAfterRemoval()
            return removed
        }

        mutating func drainAll() -> [Job] {
            guard live > 0 else {
                storage.removeAll(keepingCapacity: false)
                head = 0
                return []
            }
            let remaining = storage[head...].compactMap { $0 }
            storage.removeAll(keepingCapacity: false)
            head = 0
            live = 0
            return remaining
        }
    }

    private let limit: Int
    private let auxiliaryLimit: Int
    private let maxWaiting: Int?
    private let cancelQueue: DispatchQueue?
    private var running = 0
    private var runningAuxiliary = 0
    private var page = Queue()
    private var auxiliary = Queue()
    /// Never reset: a late `cancel()` must not match a different job.
    private var nextID: UInt64 = 0
    /// Bumped by `cancelAll`, so a release from before it cannot free a slot
    /// that no longer exists.
    private var epoch = 0

    /// `auxiliaryLimit` caps how many `.auxiliary` streams run at once; nil
    /// means the same limit as everything else (no page reserve).
    /// `maxWaiting` caps how many jobs may wait per queue class (`.page` and
    /// `.auxiliary` independently); defaults to `256` and `nil` disables the cap.
    /// `queue` is the owner's serial queue; when given, `OpenGateTicket.cancel()`
    /// may be called from any thread and hops onto it.
    public init(limit: Int, auxiliaryLimit: Int? = nil, maxWaiting: Int? = OpenGate.defaultMaxWaiting,
                queue: DispatchQueue? = nil) {
        self.limit = max(1, limit)
        self.auxiliaryLimit = max(1, min(auxiliaryLimit ?? limit, limit))
        self.maxWaiting = maxWaiting.map { max(0, $0) }
        self.cancelQueue = queue
    }

    public var runningCount: Int { running }
    public var runningAuxiliaryCount: Int { runningAuxiliary }
    public var waitingCount: Int { page.count + auxiliary.count }
    var pageHeadIndex: Int { page.headIndex }
    var pageBackingCount: Int { page.backingCount }

    /// Runs `start` now, or when a slot frees up. `start` receives the
    /// function that gives its slot back; it must call it exactly once when
    /// its open has finished, whatever the outcome (calling it twice is harmless).
    /// `cancelled` runs instead if the gate is cancelled while the job waits,
    /// if its ticket is cancelled, if `stillWanted()` turned false, or if the
    /// queue class has reached `maxWaiting`.
    /// Page jobs are served before auxiliary ones, FIFO within each class.
    /// The returned ticket removes a waiting job immediately via `cancel()`.
    @discardableResult
    public func submit(priority: OpenGatePriority = .page,
                       stillWanted: @escaping () -> Bool = { true },
                       start: @escaping (_ release: @escaping () -> Void) -> Void,
                       cancelled: @escaping () -> Void) -> OpenGateTicket {
        nextID &+= 1
        let ticket = OpenGateTicket()
        let job = Job(id: nextID, start: start, cancelled: cancelled, stillWanted: stillWanted,
                      ticket: ticket, auxiliary: priority == .auxiliary)
        switch priority {
        case .page:
            if running < limit && page.isEmpty {
                run(job)
                return ticket
            }
            if let maxWaiting {
                if page.count >= maxWaiting {
                    let removed = page.removeUnwanted()
                    for old in removed {
                        old.ticket.disarm()
                        old.cancelled()
                    }
                }
                if page.count >= maxWaiting {
                    cancelled()
                    return ticket
                }
            }
            enqueue(job, auxiliary: false)
        case .auxiliary:
            if running < limit && runningAuxiliary < auxiliaryLimit && page.isEmpty && auxiliary.isEmpty {
                run(job)
                return ticket
            }
            if let maxWaiting {
                if auxiliary.count >= maxWaiting {
                    let removed = auxiliary.removeUnwanted()
                    for old in removed {
                        old.ticket.disarm()
                        old.cancelled()
                    }
                }
                if auxiliary.count >= maxWaiting {
                    cancelled()
                    return ticket
                }
            }
            enqueue(job, auxiliary: true)
        }
        drain()
        return ticket
    }

    /// Drops every waiting job (calling its `cancelled`) and forgets the
    /// running ones: the tunnel is stopping.
    public func cancelAll() {
        epoch += 1
        running = 0
        runningAuxiliary = 0
        let jobs = page.drainAll() + auxiliary.drainAll()
        for job in jobs {
            job.ticket.disarm()
            job.cancelled()
        }
    }

    private func enqueue(_ job: Job, auxiliary: Bool) {
        let target = OpenGateCancelTarget(gate: self, queue: cancelQueue, id: job.id, auxiliary: auxiliary)
        guard job.ticket.install({ target.cancel() }) else {
            job.cancelled()
            return
        }
        if auxiliary {
            self.auxiliary.append(job)
        } else {
            page.append(job)
        }
    }

    /// Removes `id` if it is still waiting; a job that already started or was
    /// dropped is left untouched, so `cancelled` runs at most once.
    fileprivate func cancelWaiting(id: UInt64, auxiliary: Bool) {
        let job: Job?
        if auxiliary {
            job = self.auxiliary.remove(id: id)
        } else {
            job = page.remove(id: id)
        }
        guard let job else { return }
        job.ticket.disarm()
        job.cancelled()
    }

    private func drain() {
        while running < limit {
            if let job = page.popFirst() {
                if !job.ticket.isCancelled && job.stillWanted() {
                    run(job)
                } else {
                    job.ticket.disarm()
                    job.cancelled()
                }
            } else if runningAuxiliary < auxiliaryLimit, let job = auxiliary.popFirst() {
                if !job.ticket.isCancelled && job.stillWanted() {
                    run(job)
                } else {
                    job.ticket.disarm()
                    job.cancelled()
                }
            } else {
                return
            }
        }
    }

    private func run(_ job: Job) {
        job.ticket.disarm()
        running += 1
        if job.auxiliary { runningAuxiliary += 1 }
        let run = epoch
        var released = false
        job.start { [self] in
            guard !released else { return }
            released = true
            if run == epoch {
                running -= 1
                if job.auxiliary { runningAuxiliary -= 1 }
            }
            drain()
        }
    }
}

/// Thread-safe cancellation handle for one job submitted to `OpenGate`.
///
/// `cancel()` may be called any number of times. When the gate was created
/// with a `queue`, it is safe from any thread and hops onto that queue; without
/// one it must run on the gate's owner queue. It only affects a job that is
/// still waiting: once the job has started, been cancelled, or the gate was
/// stopped, it is a no-op.
public final class OpenGateTicket: @unchecked Sendable {
    private let lock = NSLock()
    private var cancelAction: (() -> Void)?
    private var cancelled = false
    private var waiting = false

    fileprivate init() {}

    /// True while the job sits in the gate's waiting queue; false as soon as
    /// it starts (including a synchronous immediate run), is cancelled, or the
    /// gate is stopped. Thread-safe.
    public var isWaiting: Bool {
        lock.lock()
        defer { lock.unlock() }
        return waiting
    }

    fileprivate var isCancelled: Bool {
        lock.lock()
        defer { lock.unlock() }
        return cancelled
    }

    /// Arms the ticket. Returns false when `cancel()` already ran.
    fileprivate func install(_ action: @escaping () -> Void) -> Bool {
        lock.lock()
        defer { lock.unlock() }
        guard !cancelled else { return false }
        cancelAction = action
        waiting = true
        return true
    }

    /// Disarms the ticket once the job starts or leaves the waiting queue.
    fileprivate func disarm() {
        lock.lock()
        cancelAction = nil
        waiting = false
        lock.unlock()
    }

    public func cancel() {
        lock.lock()
        guard !cancelled else {
            lock.unlock()
            return
        }
        cancelled = true
        waiting = false
        let action = cancelAction
        cancelAction = nil
        lock.unlock()
        action?()
    }
}

/// Routes a ticket's cancellation back to the gate, on its owner queue when
/// the gate has one. `@unchecked Sendable` because `OpenGateTicket.cancel()`
/// can be called from any thread.
private final class OpenGateCancelTarget: @unchecked Sendable {
    private weak var gate: OpenGate?
    private let queue: DispatchQueue?
    private let id: UInt64
    private let auxiliary: Bool

    init(gate: OpenGate, queue: DispatchQueue?, id: UInt64, auxiliary: Bool) {
        self.gate = gate
        self.queue = queue
        self.id = id
        self.auxiliary = auxiliary
    }

    func cancel() {
        if let queue {
            queue.async { [self] in
                gate?.cancelWaiting(id: id, auxiliary: auxiliary)
            }
        } else {
            gate?.cancelWaiting(id: id, auxiliary: auxiliary)
        }
    }
}
