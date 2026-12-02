import Foundation

/// Serializes modal sheet prompts in FIFO order with one-shot continuation
/// resolution, task cancellation, per-tag cancellation (e.g. host unbind), and
/// full teardown (window close / disconnect).
///
/// Only one prompt is presented at a time so additional prompts stay in our own
/// queue instead of AppKit's opaque sheet queue (where `sheet.sheetParent` is
/// nil and `endSheet` silently skips queued sheets).
@MainActor
public final class SheetPromptQueue<Response> {
    public struct Handle: @unchecked Sendable {
        fileprivate let complete: @MainActor (Response) -> Void

        @MainActor
        public func finish(_ response: Response) {
            complete(response)
        }
    }

    @MainActor
    private final class Entry {
        let id: UInt64
        let tag: UUID?
        let cancelledResponse: Response
        let present: @MainActor (Handle) -> Void
        let dismiss: @MainActor () -> Void
        var continuation: CheckedContinuation<Response, Never>?
        var presented = false
        var finished = false

        init(id: UInt64, tag: UUID?, cancelledResponse: Response,
             present: @escaping @MainActor (Handle) -> Void,
             dismiss: @escaping @MainActor () -> Void) {
            self.id = id
            self.tag = tag
            self.cancelledResponse = cancelledResponse
            self.present = present
            self.dismiss = dismiss
        }

        func resumeOnce(with response: Response) {
            guard !finished else { return }
            finished = true
            let cont = continuation
            continuation = nil
            cont?.resume(returning: response)
        }
    }

    private var nextID: UInt64 = 0
    private var active: Entry?
    private var queued: [Entry] = []
    private var closed = false

    public init() {}

    /// Enqueues a prompt and suspends until `present`'s handle finishes, the
    /// calling task is cancelled, `abort(tag:)` matches, or `abortAll()` runs.
    public func run(
        tag: UUID? = nil,
        cancelledResponse: Response,
        present: @escaping @MainActor (Handle) -> Void,
        dismiss: @escaping @MainActor () -> Void
    ) async -> Response {
        guard !closed, !Task.isCancelled else { return cancelledResponse }
        nextID &+= 1
        let id = nextID
        let entry = Entry(id: id, tag: tag, cancelledResponse: cancelledResponse,
                          present: present, dismiss: dismiss)
        return await withTaskCancellationHandler {
            await withCheckedContinuation { (continuation: CheckedContinuation<Response, Never>) in
                if self.closed || Task.isCancelled {
                    entry.finished = true
                    continuation.resume(returning: cancelledResponse)
                    return
                }
                entry.continuation = continuation
                self.queued.append(entry)
                self.pump()
            }
        } onCancel: {
            Task { @MainActor [weak self] in
                self?.cancel(id: id)
            }
        }
    }

    /// Aborts any active or queued prompts matching `tag` (e.g. a detached host).
    public func abort(tag: UUID) {
        let matchingQueued = queued.filter { $0.tag == tag }
        queued.removeAll { $0.tag == tag }
        for entry in matchingQueued {
            entry.resumeOnce(with: entry.cancelledResponse)
        }
        if let active, active.tag == tag {
            abortActive(active)
        }
        pump()
    }

    /// Aborts the active prompt and every queued prompt. When `closing` is true,
    /// future `run(...)` calls return `cancelledResponse` immediately.
    public func abortAll(closing: Bool = false) {
        if closing { closed = true }
        let pending = queued
        queued.removeAll()
        for entry in pending {
            entry.resumeOnce(with: entry.cancelledResponse)
        }
        if let active {
            abortActive(active)
        }
    }

    private func cancel(id: UInt64) {
        if let idx = queued.firstIndex(where: { $0.id == id }) {
            let entry = queued.remove(at: idx)
            entry.resumeOnce(with: entry.cancelledResponse)
            return
        }
        if let active, active.id == id {
            abortActive(active)
            pump()
        }
    }

    private func abortActive(_ entry: Entry) {
        guard active === entry else { return }
        active = nil
        entry.resumeOnce(with: entry.cancelledResponse)
        if entry.presented {
            entry.dismiss()
        }
    }

    private func complete(id: UInt64, response: Response) {
        if let active, active.id == id {
            self.active = nil
            active.resumeOnce(with: response)
            pump()
            return
        }
        if let idx = queued.firstIndex(where: { $0.id == id }) {
            let entry = queued.remove(at: idx)
            entry.resumeOnce(with: response)
        }
    }

    private func pump() {
        while !closed && active == nil && !queued.isEmpty {
            let next = queued.removeFirst()
            guard !next.finished else { continue }
            active = next
            next.presented = true
            let handle = Handle { [weak self] response in
                self?.complete(id: next.id, response: response)
            }
            next.present(handle)
        }
    }
}
