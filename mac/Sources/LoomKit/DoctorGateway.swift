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
                checks.append(await burst(endpoint, credential: credential, queue: queue))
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
        let http = try await open(endpoint, header: GatewayHeader(op: .http, credential: credential), queue: queue)
        return try await withCheckedThrowingContinuation { continuation in
            queue.async {
                DoctorResponseReader(http, queue: queue, maxBytes: maxBytes, seconds: seconds, what: what) { continuation.resume(with: $0) }
                    .start(path: path, token: apiToken)
            }
        }
    }

    /// Opens `count` streams at the same moment and reports how many arrived.
    private static func burst(_ endpoint: GatewayEndpoint, credential: GatewayCredential,
                              queue: DispatchQueue, count: Int = 12) async -> DoctorCheck {
        let result: StreamBurstResult = await withCheckedContinuation { continuation in
            queue.async {
                let started = Date()
                var seconds: [TimeInterval] = []
                var errors: [String] = []
                var pending = count
                for _ in 0..<count {
                    StreamOpener.open(endpoint, header: GatewayHeader(op: .token, credential: credential), queue: queue, timeout: 8) { result in
                        switch result {
                        case .success(let opened):
                            opened.connection.cancel()
                            seconds.append(Date().timeIntervalSince(started))
                        case .failure(let error):
                            errors.append(error.localizedDescription)
                        }
                        pending -= 1
                        if pending == 0 {
                            continuation.resume(returning: StreamBurstResult(requested: count, seconds: seconds, errors: errors))
                        }
                    }
                }
            }
        }
        return StreamBurst.check(result)
    }

    private static func open(_ endpoint: GatewayEndpoint, header: GatewayHeader, queue: DispatchQueue) async throws -> OpenedStream {
        try await withCheckedThrowingContinuation { continuation in
            queue.async {
                StreamOpener.open(endpoint, header: header, queue: queue, timeout: 5) {
                    continuation.resume(with: $0.mapError { $0 as Error })
                }
            }
        }
    }
}

private final class DoctorResponseReader {
    private let connection: NWConnection
    private let queue: DispatchQueue
    private let completion: (Result<Data, Error>) -> Void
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

    func start(path: String, token: String) {
        let timer = DispatchWorkItem { [self] in finish(.failure(LoomError.message("\(what) \(seconds) 秒内未返回"))) }
        self.timer = timer
        queue.asyncAfter(deadline: .now() + .seconds(seconds), execute: timer)
        let request = "GET \(path) HTTP/1.1\r\nHost: 127.0.0.1\r\nAuthorization: Bearer \(token)\r\nConnection: close\r\n\r\n"
        connection.send(content: Data(request.utf8), completion: .contentProcessed { [self] error in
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
                finish(.success(data))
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
        connection.cancel()
        completion(result)
    }
}
#endif
