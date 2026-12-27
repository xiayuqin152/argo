import Foundation
#if canImport(FoundationNetworking)
import FoundationNetworking
#endif

/// The native registration WebSocket for `loomd serve --local`, on the
/// platform's `URLSessionWebSocketTask`.
///
/// The local guard requires both `Authorization: Bearer <本地 HTTP token>` and
/// the exact `Origin: http://127.0.0.1:<本地端口>`; cookies and `?t=` are
/// rejected by the server, so none is sent. The channel is loopback-only and
/// carries the host HTTP tokens, never the paired device credentials.
@MainActor
public final class WebSocketRegistrationTransport: DesktopRegistrationTransport {
    public var onOpen: (() -> Void)?
    public var onClose: ((String?) -> Void)?
    public var onMessage: ((String) -> Void)?

    private let request: URLRequest
    private var session: URLSession?
    private var task: URLSessionWebSocketTask?
    private var pending: [String] = []
    private var sending = false
    private var finished = false

    var pendingCount: Int { pending.count }
    var activeSessionConfiguration: URLSessionConfiguration? { session?.configuration }

    /// The handshake the local guard accepts. Separate from the socket so the
    /// exact headers are asserted without a daemon.
    public nonisolated static func handshakeRequest(port: Int, token: String) -> URLRequest {
        var request = URLRequest(url: URL(string: "ws://127.0.0.1:\(port)/api/hosts/register")!)
        request.setValue("Bearer \(token)", forHTTPHeaderField: "Authorization")
        request.setValue("http://127.0.0.1:\(port)", forHTTPHeaderField: "Origin")
        return request
    }

    public convenience init(port: Int, token: String) {
        self.init(request: Self.handshakeRequest(port: port, token: token))
    }

    /// Tests use this to send a handshake the guard must refuse.
    init(request: URLRequest) {
        self.request = request
    }

    public func start() {
        guard task == nil, !finished else { return }
        let delegate = Delegate()
        delegate.onOpen = { [weak self] in
            Task { @MainActor in
                guard let self, !self.finished else { return }
                self.onOpen?()
            }
        }
        delegate.onFinish = { [weak self] message in
            Task { @MainActor in self?.finish(message) }
        }
        // Ephemeral: no cookie jar or cache. An empty proxy table keeps the
        // loopback token off any system proxy.
        let configuration = URLSessionConfiguration.ephemeral
        configuration.connectionProxyDictionary = [:]
        configuration.urlCache = nil
        configuration.httpCookieStorage = nil
        configuration.httpShouldSetCookies = false
        configuration.requestCachePolicy = .reloadIgnoringLocalCacheData
        let session = URLSession(configuration: configuration, delegate: delegate, delegateQueue: nil)
        let task = session.webSocketTask(with: request)
        self.session = session
        self.task = task
        task.resume()
        receive(task)
    }

    /// Messages go out one at a time in call order: the server requires the
    /// local declaration before any remote registration.
    public func send(_ text: String) {
        guard !finished else { return }
        pending.append(text)
        drain()
    }

    private func drain() {
        guard !sending, !finished, let task, !pending.isEmpty else { return }
        sending = true
        let text = pending.removeFirst()
        Task { @MainActor [weak self] in
            do {
                try await task.send(.string(text))
            } catch {
                self?.finish(error.localizedDescription)
                return
            }
            self?.sending = false
            self?.drain()
        }
    }

    public func stop() {
        guard !finished else { return }
        finished = true
        pending.removeAll(keepingCapacity: false)
        sending = false
        task?.cancel(with: .goingAway, reason: nil)
        session?.invalidateAndCancel()
        task = nil
        session = nil
    }

    private func receive(_ task: URLSessionWebSocketTask) {
        Task { @MainActor [weak self] in
            while true {
                let message: URLSessionWebSocketTask.Message
                do {
                    message = try await task.receive()
                } catch {
                    self?.finish(error.localizedDescription)
                    return
                }
                guard let self, !self.finished, task === self.task else { return }
                guard case .string(let text) = message else {
                    self.finish("登记通道收到了非文本消息")
                    return
                }
                self.onMessage?(text)
            }
        }
    }

    /// The channel ended: report it once, whichever callback noticed first.
    private func finish(_ message: String) {
        guard !finished else { return }
        finished = true
        pending.removeAll(keepingCapacity: false)
        sending = false
        task?.cancel(with: .goingAway, reason: nil)
        session?.invalidateAndCancel()
        task = nil
        session = nil
        onClose?(message)
    }
}

private final class Delegate: NSObject, URLSessionWebSocketDelegate, @unchecked Sendable {
    var onOpen: (@Sendable () -> Void)?
    var onFinish: (@Sendable (String) -> Void)?

    func urlSession(_ session: URLSession, webSocketTask: URLSessionWebSocketTask,
                    didOpenWithProtocol protocol: String?) {
        onOpen?()
    }

    func urlSession(_ session: URLSession, webSocketTask: URLSessionWebSocketTask,
                    didCloseWith closeCode: URLSessionWebSocketTask.CloseCode, reason: Data?) {
        onFinish?("登记通道已关闭（\(closeCode.rawValue)）")
    }

    func urlSession(_ session: URLSession, task: URLSessionTask, didCompleteWithError error: Error?) {
        // A refused handshake completes the task with the HTTP status.
        let status = (task.response as? HTTPURLResponse)?.statusCode
        if let status, status != 101 {
            onFinish?("本地登记入口拒绝了连接（HTTP \(status)）")
        } else {
            onFinish?(error?.localizedDescription ?? "登记通道已断开")
        }
    }
}
