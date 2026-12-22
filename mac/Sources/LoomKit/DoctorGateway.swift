#if canImport(Network)
import Foundation
import Network

public struct DoctorGatewayResult: Sendable {
    public var checks: [DoctorCheck]
    public var report: DoctorReport?

    public init(checks: [DoctorCheck], report: DoctorReport?) {
        self.checks = checks
        self.report = report
    }
}

public enum DoctorGateway {
    /// Independent, read-only connections from this Mac to the real gateway
    /// address (or an ephemeral Tailcat forwarder for `.tailcat` hosts). No
    /// control stream, pairing or local port is started.
    public static func inspect(host: LoomHost, token: String, tailcatAddress: String? = nil) async -> DoctorGatewayResult {
        let queue = DispatchQueue(label: "loom.doctor.gateway")
        var checks: [DoctorCheck] = []
        do {
            let base = try GatewayEndpoint(host)
            let credential = GatewayCredential(device: host.deviceID, token: token)
            let report = try await TailcatForward.withEndpoint(host: host, tailcatAddress: tailcatAddress, queue: queue) { dialHost, dialPort in
                let endpoint = GatewayEndpoint(host: dialHost, port: dialPort, fingerprint: base.fingerprint)
                let started = Date()
                let opened = try await open(endpoint, header: GatewayHeader(op: .token, credential: credential), queue: queue)
                opened.connection.cancel()
                checks = [
                    DoctorCheck(id: "mac.gateway", label: "Mac → 网关", status: .ok,
                                detail: "\(host.gatewayLabel) · TLS 1.3 · \(Int(Date().timeIntervalSince(started) * 1000)) ms"),
                    DoctorCheck(id: "mac.fingerprint", label: "证书指纹校验", status: .ok,
                                detail: "已匹配配对时的 SHA-256 (base64url) \(host.fingerprint)"),
                ]
                guard let apiToken = opened.reply.token, apiToken.range(of: "^[0-9a-f]{64}\\z", options: .regularExpression) != nil else {
                    throw LoomError.message("网关返回的 HTTP 访问口令格式不对")
                }
                try Task.checkCancellation()
                // What a page that opens a dozen connections at once gets: the
                // gateway drops the surplus of 16 unauthenticated ones silently.
                checks.append(try await burst(endpoint, credential: credential, queue: queue))
                try Task.checkCancellation()
                let response = try await get(endpoint, credential: credential, apiToken: apiToken, path: "/api/doctor",
                                             maxBytes: DoctorHTTP.maxBytes, seconds: 25, what: "远程体检", queue: queue)
                return try DoctorHTTP.decode(response)
            }
            return DoctorGatewayResult(checks: checks, report: report)
        } catch {
            if checks.isEmpty {
                checks = DoctorGatewayFailure.checks(gatewayLabel: host.gatewayLabel, fingerprint: host.fingerprint, error: error)
            }
            checks.append(DoctorCheck(id: "mac.remoteReport", label: "远程体检报告", status: .error, detail: error.localizedDescription))
            return DoctorGatewayResult(checks: checks, report: nil)
        }
    }

    /// One authenticated GET over the gateway's `http` stream, independent of
    /// the window's tunnel (导出诊断包 must work when the tunnel is what broke).
    /// Returns the raw HTTP response.
    public static func fetch(host: LoomHost, token: String, path: String, maxBytes: Int, seconds: Int, what: String, tailcatAddress: String? = nil) async throws -> Data {
        let queue = DispatchQueue(label: "loom.doctor.fetch")
        let base = try GatewayEndpoint(host)
        let credential = GatewayCredential(device: host.deviceID, token: token)
        return try await TailcatForward.withEndpoint(host: host, tailcatAddress: tailcatAddress, queue: queue) { dialHost, dialPort in
            let endpoint = GatewayEndpoint(host: dialHost, port: dialPort, fingerprint: base.fingerprint)
            let opened = try await open(endpoint, header: GatewayHeader(op: .token, credential: credential), queue: queue)
            opened.connection.cancel()
            guard let apiToken = opened.reply.token, apiToken.range(of: "^[0-9a-f]{64}\\z", options: .regularExpression) != nil else {
                throw LoomError.message("网关返回的 HTTP 访问口令格式不对")
            }
            try Task.checkCancellation()
            return try await get(endpoint, credential: credential, apiToken: apiToken, path: path, maxBytes: maxBytes, seconds: seconds, what: what, queue: queue)
        }
    }

    private static func get(_ endpoint: GatewayEndpoint, credential: GatewayCredential, apiToken: String, path: String,
                            maxBytes: Int, seconds: Int, what: String, queue: DispatchQueue) async throws -> Data {
        final class ReaderBox: @unchecked Sendable {
            private let lock = NSLock()
            private var cancelled = false
            private var reader: DoctorResponseReader?
            var isCancelled: Bool { lock.lock(); defer { lock.unlock() }; return cancelled }
            func install(_ r: DoctorResponseReader) -> Bool {
                lock.lock()
                let cancelNow = cancelled
                if !cancelNow { reader = r }
                lock.unlock()
                return !cancelNow
            }
            func clear() {
                lock.lock()
                reader = nil
                lock.unlock()
            }
            func cancel() {
                lock.lock()
                cancelled = true
                let r = reader
                reader = nil
                lock.unlock()
                r?.cancel()
            }
        }
        let http = try await open(endpoint, header: GatewayHeader(op: .http, credential: credential), queue: queue)
        let box = ReaderBox()
        return try await withTaskCancellationHandler {
            try await withCheckedThrowingContinuation { continuation in
                queue.async {
                    if box.isCancelled {
                        http.connection.cancel()
                        continuation.resume(throwing: CancellationError())
                        return
                    }
                    let reader = DoctorResponseReader(http, queue: queue, maxBytes: maxBytes, seconds: seconds, what: what) { result in
                        box.clear()
                        if box.isCancelled {
                            continuation.resume(throwing: CancellationError())
                            return
                        }
                        continuation.resume(with: result)
                    }
                    guard box.install(reader) else {
                        http.connection.cancel()
                        continuation.resume(throwing: CancellationError())
                        return
                    }
                    reader.start(path: path, token: apiToken)
                }
            }
        } onCancel: {
            box.cancel()
        }
    }

    /// Opens `count` streams at the same moment and reports how many arrived.
    private static func burst(_ endpoint: GatewayEndpoint, credential: GatewayCredential,
                              queue: DispatchQueue, count: Int = 12) async throws -> DoctorCheck {
        final class BurstBox: @unchecked Sendable {
            private let lock = NSLock()
            private var cancelled = false
            private var openers: [StreamOpener] = []
            var isCancelled: Bool { lock.lock(); defer { lock.unlock() }; return cancelled }
            func set(_ list: [StreamOpener]) {
                lock.lock()
                let cancelNow = cancelled
                if !cancelNow { openers = list }
                lock.unlock()
                if cancelNow { for o in list { o.cancel() } }
            }
            func clear() {
                lock.lock()
                openers = []
                lock.unlock()
            }
            func cancel() {
                lock.lock()
                cancelled = true
                let list = openers
                openers = []
                lock.unlock()
                for o in list { o.cancel() }
            }
        }
        guard count > 0 else {
            return StreamBurst.check(StreamBurstResult(requested: count, seconds: [], errors: []))
        }
        let box = BurstBox()
        let result: StreamBurstResult = try await withTaskCancellationHandler {
            try await withCheckedThrowingContinuation { continuation in
                queue.async {
                    if box.isCancelled {
                        continuation.resume(throwing: CancellationError())
                        return
                    }
                    let started = Date()
                    var seconds: [TimeInterval] = []
                    var errors: [String] = []
                    var pending = count
                    var openers: [StreamOpener] = []
                    openers.reserveCapacity(count)
                    for _ in 0..<count {
                        if let opener = StreamOpener.open(endpoint, header: GatewayHeader(op: .token, credential: credential), queue: queue, timeout: 8, completion: { result in
                            switch result {
                            case .success(let opened):
                                opened.connection.cancel()
                                seconds.append(Date().timeIntervalSince(started))
                            case .failure(let error):
                                errors.append(error.localizedDescription)
                            }
                            pending -= 1
                            if pending == 0 {
                                box.clear()
                                if box.isCancelled {
                                    continuation.resume(throwing: CancellationError())
                                } else {
                                    continuation.resume(returning: StreamBurstResult(requested: count, seconds: seconds, errors: errors))
                                }
                            }
                        }) {
                            openers.append(opener)
                        }
                    }
                    box.set(openers)
                }
            }
        } onCancel: {
            box.cancel()
        }
        return StreamBurst.check(result)
    }

    private static func open(_ endpoint: GatewayEndpoint, header: GatewayHeader, queue: DispatchQueue) async throws -> OpenedStream {
        final class OpenerBox: @unchecked Sendable {
            private let lock = NSLock()
            private var cancelled = false
            private var opener: StreamOpener?
            var isCancelled: Bool { lock.lock(); defer { lock.unlock() }; return cancelled }
            func set(_ o: StreamOpener?) {
                lock.lock()
                let cancelNow = cancelled
                if !cancelNow { opener = o }
                lock.unlock()
                if cancelNow { o?.cancel() }
            }
            func clear() {
                lock.lock()
                opener = nil
                lock.unlock()
            }
            func cancel() {
                lock.lock()
                cancelled = true
                let o = opener
                opener = nil
                lock.unlock()
                o?.cancel()
            }
        }
        let box = OpenerBox()
        return try await withTaskCancellationHandler {
            try await withCheckedThrowingContinuation { continuation in
                queue.async {
                    if box.isCancelled {
                        continuation.resume(throwing: CancellationError())
                        return
                    }
                    let opener = StreamOpener.open(endpoint, header: header, queue: queue, timeout: 5) { result in
                        box.clear()
                        if box.isCancelled {
                            if case .success(let opened) = result { opened.connection.cancel() }
                            continuation.resume(throwing: CancellationError())
                            return
                        }
                        continuation.resume(with: result.mapError { $0 as Error })
                    }
                    box.set(opener)
                }
            }
        } onCancel: {
            box.cancel()
        }
    }
}

private final class DoctorResponseReader {
    private let connection: NWConnection
    private let queue: DispatchQueue
    private var completion: ((Result<Data, Error>) -> Void)?
    private let maxBytes: Int
    private let seconds: Int
    private let what: String
    private var data: Data
    private var timer: DispatchWorkItem?
    private var done = false

    init(_ stream: OpenedStream, queue: DispatchQueue, maxBytes: Int, seconds: Int, what: String,
         completion: @escaping (Result<Data, Error>) -> Void) {
        connection = stream.connection
        data = stream.rest
        self.queue = queue
        self.maxBytes = maxBytes
        self.seconds = seconds
        self.what = what
        self.completion = completion
    }

    func cancel() {
        queue.async { [self] in
            finish(.failure(CancellationError()))
        }
    }

    func start(path: String, token: String) {
        guard !done else { return }
        let timer = DispatchWorkItem { [weak self] in
            guard let self else { return }
            self.finish(.failure(LoomError.message("\(self.what) \(self.seconds) 秒内未返回")))
        }
        self.timer = timer
        queue.asyncAfter(deadline: .now() + .seconds(seconds), execute: timer)
        let request = "GET \(path) HTTP/1.1\r\nHost: 127.0.0.1\r\nAuthorization: Bearer \(token)\r\nConnection: close\r\n\r\n"
        connection.send(content: Data(request.utf8), completion: .contentProcessed { [self] error in
            guard !done else { return }
            if let error { finish(.failure(error)) } else { receive() }
        })
    }

    private func receive() {
        connection.receive(minimumIncompleteLength: 1, maximumLength: 64 << 10) { [self] chunk, _, complete, error in
            guard !done else { return }
            if let chunk { data.append(chunk) }
            if data.count > maxBytes {
                finish(.failure(LoomError.message("\(what)响应超过 \(maxBytes >> 20) MiB")))
            } else if let error {
                finish(.failure(error))
            } else if complete {
                let payload = data
                data = Data()
                finish(.success(payload))
            } else {
                receive()
            }
        }
    }

    private func finish(_ result: Result<Data, Error>) {
        guard !done else { return }
        done = true
        timer?.cancel()
        timer = nil
        data = Data()
        connection.cancel()
        let completion = self.completion
        self.completion = nil
        completion?(result)
    }
}
#endif
