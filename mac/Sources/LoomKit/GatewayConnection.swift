#if canImport(Network)
import CryptoKit
import Foundation
import Network
import Security

/// Where a gateway is and which certificate it must present.
public struct GatewayEndpoint: Equatable, Sendable {
    public var host: String
    public var port: Int
    /// SHA-256 of the certificate (DER) saved at pairing.
    public var fingerprint: Data

    public init(host: String, port: Int, fingerprint: Data) {
        self.host = host
        self.port = port
        self.fingerprint = fingerprint
    }

    public init(_ host: LoomHost) throws {
        try host.validate()
        guard let print = host.fingerprintData else { throw GatewayError.fingerprintChanged }
        self.init(host: host.address, port: host.gatewayPort, fingerprint: print)
    }

    public init(_ code: PairingCode) {
        self.init(host: code.host, port: code.port, fingerprint: code.fingerprint)
    }

    var nwEndpoint: NWEndpoint {
        .hostPort(host: NWEndpoint.Host(host), port: NWEndpoint.Port(rawValue: UInt16(clamping: port)) ?? 6779)
    }
}

enum GatewayTLS {
    /// TCP options for every gateway stream (control, HTTP, SOCKS, channels,
    /// warm pool).
    static func tcpOptions() -> NWProtocolTCP.Options {
        let tcp = NWProtocolTCP.Options()
        tcp.connectionTimeout = 10
        tcp.noDelay = true
        tcp.enableKeepalive = true
        tcp.keepaliveIdle = 30
        // A stream that died with the network must be noticed in about a
        // minute rather than the Darwin default of roughly ten: three probes
        // ten seconds apart after thirty idle seconds, and a connection with
        // unacknowledged retransmissions is dropped after thirty more.
        tcp.keepaliveInterval = 10
        tcp.keepaliveCount = 3
        tcp.connectionDropTime = 30
        return tcp
    }

    /// TLS 1.3 only, trusting exactly the pinned certificate: the system
    /// trust store plays no part (the certificate is self-signed), the
    /// leaf's SHA-256 must equal the saved fingerprint, and anything else is
    /// refused during the handshake. A mismatch raises `mismatch`.
    static func parameters(fingerprint: Data, mismatch: Flag, queue: DispatchQueue) -> NWParameters {
        let tls = NWProtocolTLS.Options()
        let sec = tls.securityProtocolOptions
        sec_protocol_options_set_min_tls_protocol_version(sec, .TLSv13)
        sec_protocol_options_set_max_tls_protocol_version(sec, .TLSv13)
        sec_protocol_options_set_tls_resumption_enabled(sec, true)
        sec_protocol_options_set_verify_block(sec, { _, trust, complete in
            complete(GatewayTLS.verify(trust, fingerprint: fingerprint, mismatch: mismatch))
        }, queue)
        let params = NWParameters(tls: tls, tcp: tcpOptions())
        // The dev machine is reached directly, like Orca's pairing; a system
        // proxy must not sit between the Mac and the pinned gateway.
        params.preferNoProxies = true
        return params
    }

    static func verify(_ trust: sec_trust_t, fingerprint: Data, mismatch: Flag) -> Bool {
        let secTrust = sec_trust_copy_ref(trust).takeRetainedValue()
        guard let chain = SecTrustCopyCertificateChain(secTrust) as? [SecCertificate], let leaf = chain.first else {
            mismatch.raise()
            return false
        }
        let der = SecCertificateCopyData(leaf) as Data
        let ok = Fingerprint.matches(digest: Data(SHA256.hash(data: der)), expected: fingerprint)
        if !ok { mismatch.raise() }
        return ok
    }
}

/// TCP options for the loopback listeners that accept WKWebView, URLSession
/// and SOCKS connections.
enum LoopbackListener {
    /// Nagle off: a splice writes exactly what it just received, and with
    /// Nagle a small write waits for the previous one's ACK. On loopback that
    /// shows up as 40–100 ms steps in streamed terminal and Agent output
    /// instead of an even flow.
    static func tcpOptions() -> NWProtocolTCP.Options {
        let tcp = NWProtocolTCP.Options()
        tcp.noDelay = true
        return tcp
    }

    static func parameters(port: NWEndpoint.Port) -> NWParameters {
        let params = NWParameters(tls: nil, tcp: tcpOptions())
        params.requiredLocalEndpoint = .hostPort(host: .ipv4(.loopback), port: port)
        params.requiredInterfaceType = .loopback
        params.allowLocalEndpointReuse = true
        params.preferNoProxies = true
        return params
    }
}

/// Text for a connection failure; a close during the handshake carries
/// GatewayHandshake.closedHint.
func describe(_ error: NWError) -> String {
    switch error {
    case .posix(let code):
        switch code {
        case .ECONNREFUSED: return "远程拒绝连接（Argo 没在运行？在远程上执行 \(RemoteHint.command("serve --daemon"))，或 \(RemoteHint.command("autostart enable"))）"
        case .ETIMEDOUT: return PairingReachability.connectTimedOut
        case .EHOSTUNREACH, .ENETUNREACH: return PairingReachability.networkUnreachable
        case .ECONNRESET: return "连接在握手时被重置（\(GatewayHandshake.closedHint)）"
        default: return String(cString: strerror(code.rawValue))
        }
    case .dns(let code): return "无法解析远程地址（DNS 错误 \(code)）"
    case .tls(let status):
        // errSSLClosedGraceful / errSSLClosedAbort: the far end hung up mid-handshake.
        if GatewayHandshake.isClosed(tlsStatus: status) { return "TLS 握手时连接被关闭（\(status)；\(GatewayHandshake.closedHint)）" }
        return "TLS 握手失败（\(status)）"
    default: return "\(error)"
    }
}

/// Text for an error on an already-established gateway stream (post-handshake):
/// avoids falsely attributing post-sleep / NAT-timeout ECONNRESET to handshake IP bans.
func describeEstablished(_ error: NWError) -> String {
    switch error {
    case .posix(let code):
        switch code {
        case .ECONNRESET: return "连接被远程重置（休眠唤醒或网络切换后常见）"
        default: return describe(error)
        }
    case .tls(let status):
        return "TLS 连接中断（\(status)）"
    default: return describe(error)
    }
}

extension NWError {
    /// The gateway (or something in between) hung up during the handshake.
    var closedInHandshake: Bool {
        switch self {
        case .posix(let code): return GatewayHandshake.isClosed(posix: code.rawValue)
        case .tls(let status): return GatewayHandshake.isClosed(tlsStatus: status)
        default: return false
        }
    }
}

/// A stream whose header was accepted.
struct OpenedStream {
    let connection: NWConnection
    let reply: GatewayReply
    /// Bytes that came after the reply line: the start of the raw stream.
    let rest: Data
}

/// Opens one gateway stream: TLS with the pinned certificate, the header
/// line, the reply line.
final class StreamOpener: @unchecked Sendable {
    private let endpoint: GatewayEndpoint
    private let headerLine: Data
    private let queue: DispatchQueue
    private let callbackQueue: DispatchQueue
    private var completion: ((Result<OpenedStream, GatewayError>) -> Void)?
    private let mismatch = Flag()
    private var buffer = LineBuffer(max: GatewayHeader.maxLine)
    private var connection: NWConnection?
    private var finished = false
    private var timer: DispatchWorkItem?

    /// Opens a stream on `queue`; `completion` runs once on `callbackQueue ?? queue`.
    /// On failure the connection is cancelled; on success the caller owns it.
    @discardableResult
    static func open(_ endpoint: GatewayEndpoint, header: GatewayHeader, queue: DispatchQueue,
                     callbackQueue: DispatchQueue? = nil, timeout: TimeInterval = 10,
                     completion: @escaping (Result<OpenedStream, GatewayError>) -> Void) -> StreamOpener? {
        let replyQueue = callbackQueue ?? queue
        let line: Data
        do { line = try header.line() } catch {
            replyQueue.async { completion(.failure(.protocolError("请求头无法编码"))) }
            return nil
        }
        let opener = StreamOpener(endpoint, line, queue, replyQueue, completion)
        queue.async { opener.start(timeout: timeout) }
        return opener
    }

    func cancel() {
        queue.async { [self] in
            finish(.failure(.network("连接已取消")))
        }
    }

    private init(_ endpoint: GatewayEndpoint, _ headerLine: Data, _ queue: DispatchQueue,
                 _ callbackQueue: DispatchQueue,
                 _ completion: @escaping (Result<OpenedStream, GatewayError>) -> Void) {
        self.endpoint = endpoint
        self.headerLine = headerLine
        self.queue = queue
        self.callbackQueue = callbackQueue
        self.completion = completion
    }

    private func start(timeout: TimeInterval) {
        let timer = DispatchWorkItem { [weak self] in
            self?.finish(.failure(.timeout("连接远程网关 \(self?.endpoint.host ?? ""):\(self?.endpoint.port ?? 0) 超时（\(Int(timeout)) 秒）")))
        }
        self.timer = timer
        queue.asyncAfter(deadline: .now() + timeout, execute: timer)
        let conn = NWConnection(to: endpoint.nwEndpoint,
                                using: GatewayTLS.parameters(fingerprint: endpoint.fingerprint, mismatch: mismatch, queue: queue))
        connection = conn
        conn.stateUpdateHandler = { [self] state in
            guard !finished else { return }
            switch state {
            case .ready:
                conn.stateUpdateHandler = nil
                conn.send(content: headerLine, completion: .contentProcessed { [self] error in
                    guard !finished else { return }
                    if let error { finish(.failure(.network(describe(error)))) }
                    else { readReply(conn) }
                })
            case .waiting(let error), .failed(let error):
                if mismatch.value { finish(.failure(.fingerprintChanged)) }
                else if error.closedInHandshake { finish(.failure(.handshakeClosed(describe(error)))) }
                else { finish(.failure(.network(describe(error)))) }
            case .cancelled: finish(.failure(.network("连接已取消")))
            default: break
            }
        }
        conn.start(queue: queue)
    }

    private func readReply(_ conn: NWConnection) {
        conn.receive(minimumIncompleteLength: 1, maximumLength: 16 * 1024) { [self] data, _, ended, error in
            guard !finished else { return }
            if let data { buffer.append(data) }
            switch buffer.next() {
            case .line(let line):
                do {
                    let reply = try GatewayReply.parse(line)
                    if let error = reply.failure {
                        finish(.failure(error))
                    } else {
                        finish(.success(OpenedStream(connection: conn, reply: reply, rest: buffer.takeRest())))
                    }
                } catch let error as GatewayError {
                    finish(.failure(error))
                } catch {
                    finish(.failure(.protocolError(error.localizedDescription)))
                }
            case .tooLong:
                finish(.failure(.protocolError("网关的回复过长")))
            case .needMore:
                if ended || error != nil {
                    finish(.failure(.network("网关关闭了连接（Argo 版本可能不支持这个请求）")))
                } else {
                    readReply(conn)
                }
            }
        }
    }

    private func finish(_ result: Result<OpenedStream, GatewayError>) {
        guard !finished else { return }
        finished = true
        timer?.cancel()
        timer = nil
        connection?.stateUpdateHandler = nil
        if case .failure = result { connection?.cancel() }
        connection = nil
        let completion = self.completion
        self.completion = nil
        if callbackQueue === queue {
            completion?(result)
        } else {
            callbackQueue.async { completion?(result) }
        }
    }
}

/// Copies bytes both ways between two connections on `queue`, with bounded
/// pipelining for unfiltered streams and strict sequential backpressure for
/// filtered streams, forwarding end-of-stream and closing both when either
/// fails or both ends finish.
final class Splice: @unchecked Sendable {
    private static let chunkSize = 256 * 1024
    private static let maxInFlight = 512 * 1024
    static let halfCloseTimeout: TimeInterval = 30

    private final class PipeState {
        var inFlightBytes = 0
        var inFlightSends = 0
        var reading = false
        var eofReceived = false
        var pendingError = false
    }

    let a: NWConnection
    let b: NWConnection
    private let queue: DispatchQueue
    private var open = 2
    private var closed = false
    private var halfCloseWork: DispatchWorkItem?
    private var lastActivity: TimeInterval = MonotonicClock.now()
    private let pipeBtoA = PipeState()
    private let pipeAtoB = PipeState()
    var onClose: (() -> Void)?
    var transferred: ((Bool, Int) -> Void)?
    var filterAtoB: ((Data) throws -> Data)?
    var filterBtoA: ((Data, @escaping (Result<Data, Error>) -> Void) -> Void)?

    init(_ a: NWConnection, _ b: NWConnection, queue: DispatchQueue) {
        self.a = a
        self.b = b
        self.queue = queue
    }

    /// `toA` / `toB` are bytes already read that belong to the other side.
    func start(toA: Data = Data(), toB: Data = Data()) {
        queue.async { [self] in startOnQueue(toA: toA, toB: toB) }
    }

    private func startOnQueue(toA: Data, toB: Data) {
        guard !closed else { return }
        for c in [a, b] {
            switch c.state {
            case .failed, .cancelled:
                closeOnQueue()
                return
            default:
                break
            }
            c.stateUpdateHandler = { [self] state in
                switch state {
                case .failed, .cancelled: closeOnQueue()
                default: break
                }
            }
        }
        if filterAtoB == nil && filterBtoA == nil {
            if !toA.isEmpty { pipelinedSend(toA, from: b, to: a, state: pipeBtoA) }
            if pipeBtoA.inFlightBytes < Self.maxInFlight { pipelinedRead(from: b, to: a, state: pipeBtoA) }
            if !toB.isEmpty { pipelinedSend(toB, from: a, to: b, state: pipeAtoB) }
            if pipeAtoB.inFlightBytes < Self.maxInFlight { pipelinedRead(from: a, to: b, state: pipeAtoB) }
        } else {
            filteredSend(toA, from: b, to: a) { [self] in pump(b, a) }
            filteredSend(toB, from: a, to: b) { [self] in pump(a, b) }
        }
    }

    private func pipelinedRead(from: NWConnection, to: NWConnection, state: PipeState) {
        guard !closed, !state.reading, !state.eofReceived, !state.pendingError else { return }
        guard state.inFlightBytes < Self.maxInFlight else { return }
        state.reading = true
        from.receive(minimumIncompleteLength: 1, maximumLength: Self.chunkSize) { [self] data, _, isComplete, error in
            state.reading = false
            guard !closed else { return }
            if let data, !data.isEmpty {
                lastActivity = MonotonicClock.now()
                pipelinedSend(data, from: from, to: to, state: state)
            }
            if isComplete {
                state.eofReceived = true
                if state.inFlightSends == 0 {
                    finishDirection(to)
                }
                return
            }
            if error != nil {
                state.pendingError = true
                if state.inFlightSends == 0 {
                    closeOnQueue()
                }
                return
            }
            if state.inFlightBytes < Self.maxInFlight {
                pipelinedRead(from: from, to: to, state: state)
            }
        }
    }

    private func pipelinedSend(_ data: Data, from: NWConnection, to: NWConnection, state: PipeState) {
        guard !closed else { return }
        lastActivity = MonotonicClock.now()
        let count = data.count
        state.inFlightBytes += count
        state.inFlightSends += 1
        let toA = (to === a)
        to.send(content: data, completion: .contentProcessed { [self] error in
            state.inFlightBytes -= count
            state.inFlightSends -= 1
            guard !closed else { return }
            if error != nil {
                closeOnQueue()
                return
            }
            lastActivity = MonotonicClock.now()
            transferred?(toA, count)
            if state.inFlightSends == 0 {
                if state.eofReceived {
                    finishDirection(to)
                    return
                }
                if state.pendingError {
                    closeOnQueue()
                    return
                }
            }
            if !state.eofReceived && !state.pendingError && !state.reading && state.inFlightBytes < Self.maxInFlight {
                pipelinedRead(from: from, to: to, state: state)
            }
        })
    }

    private func send(_ data: Data, to: NWConnection, then: @escaping () -> Void) {
        guard !data.isEmpty else { then(); return }
        lastActivity = MonotonicClock.now()
        to.send(content: data, completion: .contentProcessed { [self] error in
            guard !closed else { return }
            if error != nil {
                closeOnQueue()
            } else {
                lastActivity = MonotonicClock.now()
                transferred?(to === a, data.count)
                then()
            }
        })
    }

    private func pump(_ from: NWConnection, _ to: NWConnection) {
        guard !closed else { return }
        from.receive(minimumIncompleteLength: 1, maximumLength: Self.chunkSize) { [self] data, _, isComplete, error in
            guard !closed else { return }
            let next = { [self] in
                if isComplete {
                    finishDirection(to)
                } else if error != nil {
                    closeOnQueue()
                } else {
                    pump(from, to)
                }
            }
            if let data, !data.isEmpty {
                lastActivity = MonotonicClock.now()
                filteredSend(data, from: from, to: to, then: next)
            } else {
                next()
            }
        }
    }

    private func filteredSend(_ data: Data, from: NWConnection, to: NWConnection, then: @escaping () -> Void) {
        if from === b, let filterBtoA, !data.isEmpty {
            filterBtoA(data) { [self] result in
                guard !closed else { return }
                switch result {
                case .success(let safe): send(safe, to: to, then: then)
                case .failure: closeOnQueue()
                }
            }
        } else if from === a, let filterAtoB, !data.isEmpty {
            do { send(try filterAtoB(data), to: to, then: then) } catch { closeOnQueue() }
        } else { send(data, to: to, then: then) }
    }

    private func finishDirection(_ to: NWConnection) {
        guard !closed else { return }
        to.send(content: nil, contentContext: .finalMessage, isComplete: true, completion: .contentProcessed { [self] error in
            guard !closed else { return }
            if error != nil {
                closeOnQueue()
                return
            }
            open -= 1
            if open == 0 { closeOnQueue() }
            else if open == 1 { armHalfCloseTimeout() }
        })
    }

    func close() {
        a.cancel()
        b.cancel()
        queue.async { [self] in closeOnQueue() }
    }

    private func armHalfCloseTimeout(after delay: TimeInterval = Splice.halfCloseTimeout) {
        guard !closed, halfCloseWork == nil else { return }
        let work = DispatchWorkItem { [weak self] in
            guard let self, !self.closed else { return }
            self.halfCloseWork = nil
            let idle = MonotonicClock.now() - self.lastActivity
            if idle >= Self.halfCloseTimeout {
                self.closeOnQueue()
            } else {
                self.armHalfCloseTimeout(after: Self.halfCloseTimeout - idle)
            }
        }
        halfCloseWork = work
        queue.asyncAfter(deadline: .now() + delay, execute: work)
    }

    private func closeOnQueue() {
        guard !closed else { return }
        closed = true
        halfCloseWork?.cancel()
        halfCloseWork = nil
        a.stateUpdateHandler = nil
        b.stateUpdateHandler = nil
        a.cancel()
        b.cancel()
        transferred = nil
        filterAtoB = nil
        filterBtoA = nil
        let onClose = self.onClose
        self.onClose = nil
        onClose?()
    }
}

/// Pairing (api.md v1.14): the one-time secret from the code buys a device
/// credential; the certificate must match the code's fingerprint.
public enum GatewayPairing {
    public static func pair(_ code: PairingCode, name: String, forwardedPort: Int? = nil) async throws -> GatewayCredential {
        final class OpenerBox: @unchecked Sendable {
            private let lock = NSLock()
            private var cancelled = false
            private var opener: StreamOpener?

            var isCancelled: Bool {
                lock.lock()
                defer { lock.unlock() }
                return cancelled
            }

            func set(_ opener: StreamOpener?) {
                lock.lock()
                let cancelNow = cancelled
                if !cancelNow { self.opener = opener }
                lock.unlock()
                if cancelNow { opener?.cancel() }
            }

            func clear() {
                lock.lock()
                opener = nil
                lock.unlock()
            }

            func cancel() {
                lock.lock()
                cancelled = true
                let opener = self.opener
                self.opener = nil
                lock.unlock()
                opener?.cancel()
            }
        }

        let queue = DispatchQueue(label: "loom.gateway.pair")
        let box = OpenerBox()
        let endpoint = forwardedPort.map { GatewayEndpoint(host: "127.0.0.1", port: $0, fingerprint: code.fingerprint) } ?? GatewayEndpoint(code)
        let opened: OpenedStream = try await withTaskCancellationHandler {
            try await withCheckedThrowingContinuation { continuation in
                queue.async {
                    if box.isCancelled || Task.isCancelled {
                        continuation.resume(throwing: CancellationError())
                        return
                    }
                    let opener = StreamOpener.open(endpoint, header: .pair(secret: code.secret, name: name), queue: queue, timeout: 15) { result in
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
        opened.connection.cancel()
        try Task.checkCancellation()
        guard let device = opened.reply.device, GatewayCredential.validDevice(device),
              let token = opened.reply.token, GatewayCredential.validToken(token) else {
            throw GatewayError.protocolError("网关返回的设备凭据格式不对（远程上的 Argo 版本可能不匹配）")
        }
        return GatewayCredential(device: device, token: token)
    }
}
#endif
