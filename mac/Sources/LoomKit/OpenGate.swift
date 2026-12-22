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
/// Not thread-safe: every call runs on the owner's serial queue.
public final class OpenGate {
    public static let defaultMaxWaiting = 256

    private struct Job {
        let start: (@escaping () -> Void) -> Void
        let cancelled: () -> Void
        let auxiliary: Bool
    }

    /// O(1) amortized FIFO queue backed by a head-indexed array. Cleared slots
    /// are nilled immediately so popped job closures release captured objects
    /// before periodic compaction runs (when `head >= 64`).
    private struct Queue {
        static let compactThreshold = 64
        private var storage: [Job?] = []
        private var head = 0

        var count: Int { storage.count - head }
        var isEmpty: Bool { head >= storage.count }
        var backingCount: Int { storage.count }
        var headIndex: Int { head }

        mutating func append(_ job: Job) {
            storage.append(job)
        }

        mutating func popFirst() -> Job? {
            guard head < storage.count else { return nil }
            let job = storage[head]
            storage[head] = nil
            head += 1
            if head == storage.count {
                storage.removeAll(keepingCapacity: false)
                head = 0
            } else if head >= Self.compactThreshold && head * 2 >= storage.count {
                storage.removeFirst(head)
                head = 0
            }
            return job
        }

        mutating func drainAll() -> [Job] {
            guard head < storage.count else {
                storage.removeAll(keepingCapacity: false)
                head = 0
                return []
            }
            let remaining = storage[head...].compactMap { $0 }
            storage.removeAll(keepingCapacity: false)
            head = 0
            return remaining
        }
    }

    private let limit: Int
    private let auxiliaryLimit: Int
    private let maxWaiting: Int?
    private var running = 0
    private var runningAuxiliary = 0
    private var page = Queue()
    private var auxiliary = Queue()
    /// Bumped by `cancelAll`, so a release from before it cannot free a slot
    /// that no longer exists.
    private var epoch = 0

    /// `auxiliaryLimit` caps how many `.auxiliary` streams run at once; nil
    /// means the same limit as everything else (no page reserve).
    /// `maxWaiting` caps how many jobs may wait per queue class (`.page` and
    /// `.auxiliary` independently); defaults to `256` and `nil` disables the cap.
    public init(limit: Int, auxiliaryLimit: Int? = nil, maxWaiting: Int? = OpenGate.defaultMaxWaiting) {
        self.limit = max(1, limit)
        self.auxiliaryLimit = max(1, min(auxiliaryLimit ?? limit, limit))
        self.maxWaiting = maxWaiting.map { max(0, $0) }
    }

    public var runningCount: Int { running }
    public var runningAuxiliaryCount: Int { runningAuxiliary }
    public var waitingCount: Int { page.count + auxiliary.count }
    var pageHeadIndex: Int { page.headIndex }
    var pageBackingCount: Int { page.backingCount }

    /// Runs `start` now, or when a slot frees up. `start` receives the
    /// function that gives its slot back; it must call it exactly once when
    /// its open has finished, whatever the outcome (calling it twice is harmless).
    /// `cancelled` runs instead if the gate is cancelled while the job waits or
    /// if the queue class has reached `maxWaiting`.
    /// Page jobs are served before auxiliary ones, FIFO within each class.
    public func submit(priority: OpenGatePriority = .page,
                       start: @escaping (_ release: @escaping () -> Void) -> Void,
                       cancelled: @escaping () -> Void) {
        let job = Job(start: start, cancelled: cancelled, auxiliary: priority == .auxiliary)
        switch priority {
        case .page:
            if running < limit && page.isEmpty {
                run(job)
                return
            }
            if let maxWaiting, page.count >= maxWaiting {
                cancelled()
                return
            }
            page.append(job)
        case .auxiliary:
            if running < limit && runningAuxiliary < auxiliaryLimit && page.isEmpty && auxiliary.isEmpty {
                run(job)
                return
            }
            if let maxWaiting, auxiliary.count >= maxWaiting {
                cancelled()
                return
            }
            auxiliary.append(job)
        }
        drain()
    }

    /// Drops every waiting job (calling its `cancelled`) and forgets the
    /// running ones: the tunnel is stopping.
    public func cancelAll() {
        epoch += 1
        running = 0
        runningAuxiliary = 0
        let jobs = page.drainAll() + auxiliary.drainAll()
        for job in jobs { job.cancelled() }
    }

    private func drain() {
        while running < limit {
            if let job = page.popFirst() {
                run(job)
            } else if runningAuxiliary < auxiliaryLimit, let job = auxiliary.popFirst() {
                run(job)
            } else {
                return
            }
        }
    }

    private func run(_ job: Job) {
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
