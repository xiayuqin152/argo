import Dispatch
import Foundation

/// Serializes one page-layout flush per window and bounds how long AppKit
/// waits for it. Normal window close and application quit call `begin` and
/// stay deferred until `ack` (the native layout write for every preceding
/// page save finished) or a short timeout. Additional callers join the active
/// request instead of starting a second page evaluation.
///
/// All calls are expected on one queue (the main actor in LoomWindow); the
/// timeout is scheduled on the same queue. A timeout completes with false,
/// never blocks the process, and leaves the last successfully saved native
/// layout untouched.
public final class LayoutFlushCoordinator {
    public typealias Completion = (Bool) -> Void

    private let timeout: TimeInterval
    private let queue: DispatchQueue
    private var activeID: String?
    private var waiters: [Completion] = []
    private var timeoutWork: DispatchWorkItem?

    public init(timeout: TimeInterval = 1.5, queue: DispatchQueue = .main) {
        self.timeout = max(0.01, timeout)
        self.queue = queue
    }

    /// Starts a flush if none is active. Returns the request id to hand to the
    /// page, or nil when this caller joined the request already in flight.
    @discardableResult
    public func begin(id: String = UUID().uuidString, completion: @escaping Completion) -> String? {
        waiters.append(completion)
        if activeID != nil { return nil }
        activeID = id
        let work = DispatchWorkItem { [weak self] in self?.finish(id: id, ok: false) }
        timeoutWork = work
        queue.asyncAfter(deadline: .now() + timeout, execute: work)
        return id
    }

    /// The page's ordered `layoutFlush` barrier arrived. Returns false when the
    /// id is stale or the request already timed out.
    @discardableResult
    public func ack(_ id: String, ok: Bool = true) -> Bool {
        guard activeID == id else { return false }
        finish(id: id, ok: ok)
        return true
    }

    public var isActive: Bool { activeID != nil }

    private func finish(id: String, ok: Bool) {
        guard activeID == id else { return }
        activeID = nil
        timeoutWork?.cancel()
        timeoutWork = nil
        let list = waiters
        waiters.removeAll()
        for completion in list { completion(ok) }
    }
}
