import Dispatch
import Foundation

/// Waits for the whole bounded connection cycle, rather than imposing a second
/// deadline that can cut off its retries. Tunnel bounds each attempt and calls
/// finish on exhaustion/halt/stop. Explicit callers (e.g. upgrade) may still
/// set a deadline. State transitions run on the supplied serial queue.
public final class GatewayHelloWaiters: @unchecked Sendable {
    private struct Pending {
        let continuation: CheckedContinuation<GatewayHello, Error>
        let deadline: DispatchWorkItem?
    }
    private let queue: DispatchQueue
    private var result: Result<GatewayHello, Error> = .failure(CancellationError())
    private var pending: [UUID: Pending] = [:]
    private var waiting = false

    public init(queue: DispatchQueue) { self.queue = queue }

    public func begin() { waiting = true }
    public func disconnected() { waiting = true }

    public func received(_ hello: GatewayHello) {
        result = .success(hello)
        waiting = false
        completeAll()
    }

    public func finish(_ error: Error) {
        result = .failure(error)
        waiting = false
        completeAll()
    }

    private func completeAll() {
        let values = pending.values
        pending = [:]
        for value in values {
            value.deadline?.cancel()
            value.continuation.resume(with: result)
        }
    }

    public func wait(timeout: TimeInterval? = nil) async throws -> GatewayHello {
        let id = UUID()
        let cancelled = Flag()
        return try await withTaskCancellationHandler {
            try await withCheckedThrowingContinuation { continuation in
                queue.async {
                    guard !cancelled.value else { continuation.resume(throwing: CancellationError()); return }
                    guard self.waiting else { continuation.resume(with: self.result); return }
                    let deadline = timeout.map { seconds in
                        DispatchWorkItem { [weak self] in
                            self?.complete(id, with: .failure(GatewayError.timeout("等待远程连接信息超时（\(Int(seconds)) 秒），请重试")))
                        }
                    }
                    self.pending[id] = Pending(continuation: continuation, deadline: deadline)
                    if let timeout, let deadline { self.queue.asyncAfter(deadline: .now() + max(0, timeout), execute: deadline) }
                }
            }
        } onCancel: {
            cancelled.raise()
            self.queue.async { self.complete(id, with: .failure(CancellationError())) }
        }
    }

    private func complete(_ id: UUID, with result: Result<GatewayHello, Error>) {
        guard let value = pending.removeValue(forKey: id) else { return }
        value.deadline?.cancel()
        value.continuation.resume(with: result)
    }
}
