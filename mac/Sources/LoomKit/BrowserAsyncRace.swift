import Foundation

/// One-shot race box for ObjC / callback APIs that do not observe Swift Task
/// cancellation (such as WKWebView's completion-handler methods).
/// Resumes the continuation at most once — on callback completion, Task
/// cancellation, or monotonic timeout — and drops the continuation immediately
/// so a wedged IPC callback never hangs a Swift Task or pins its async frame.
public final class BrowserOneShotContinuation<T>: @unchecked Sendable {
    private let lock = NSLock()
    private var continuation: CheckedContinuation<T, Error>?
    private var pendingResult: Result<T, Error>?
    private var finished = false
    private var timeoutTask: Task<Void, Never>?

    public init() {}

    /// Binds the continuation; returns `true` when still active and the caller
    /// should start the underlying callback operation, or `false` when already
    /// resolved (e.g. cancelled before binding).
    public func bind(_ continuation: CheckedContinuation<T, Error>) -> Bool {
        lock.lock()
        if let result = pendingResult {
            pendingResult = nil
            finished = true
            let timer = timeoutTask
            timeoutTask = nil
            lock.unlock()
            timer?.cancel()
            continuation.resume(with: result)
            return false
        }
        if finished {
            lock.unlock()
            return false
        }
        self.continuation = continuation
        lock.unlock()
        return true
    }

    public func setTimeoutTask(_ task: Task<Void, Never>) {
        lock.lock()
        if finished {
            lock.unlock()
            task.cancel()
            return
        }
        timeoutTask = task
        lock.unlock()
    }

    public func finish(_ result: Result<T, Error>) {
        lock.lock()
        guard !finished else {
            lock.unlock()
            return
        }
        finished = true
        let cont = continuation
        continuation = nil
        let timer = timeoutTask
        timeoutTask = nil
        if cont == nil {
            pendingResult = result
        }
        lock.unlock()
        timer?.cancel()
        cont?.resume(with: result)
    }
}

public enum BrowserAsyncRace {
    /// Races a callback-based `@MainActor` operation against `Task` cancellation
    /// and a monotonic `timeout` (in seconds).
    @MainActor
    public static func run<T>(
        timeout: TimeInterval,
        timeoutError: @escaping @Sendable () -> Error,
        start: @MainActor (BrowserOneShotContinuation<T>) -> Void
    ) async throws -> T {
        try Task.checkCancellation()
        guard timeout.isFinite, timeout > 0 else { throw timeoutError() }
        let box = BrowserOneShotContinuation<T>()
        let clampedSeconds = min(timeout, Double(UInt64.max / 2) / 1_000_000_000)
        let timeoutNanos = UInt64(max(1_000_000, clampedSeconds * 1_000_000_000))
        return try await withTaskCancellationHandler {
            try await withCheckedThrowingContinuation { cont in
                guard box.bind(cont) else { return }
                let timer = Task.detached(priority: .utility) { [box] in
                    do {
                        try await Task.sleep(nanoseconds: timeoutNanos)
                    } catch {
                        return
                    }
                    box.finish(.failure(timeoutError()))
                }
                box.setTimeoutTask(timer)
                start(box)
            }
        } onCancel: {
            box.finish(.failure(CancellationError()))
        }
    }

    /// Unwraps `Result<Any, Error>` values returned by WebKit's Swift callback
    /// overlay where JS `undefined` may arrive boxed as `Optional<Any>.none` or `Void`.
    public static func unwrapJSResult(_ value: Any) -> Any? {
        if value is Void { return nil }
        let mirror = Mirror(reflecting: value)
        if mirror.displayStyle == .optional {
            return mirror.children.first?.value
        }
        return value
    }
}
