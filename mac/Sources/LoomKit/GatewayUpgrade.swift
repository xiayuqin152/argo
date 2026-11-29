import Foundation

/// One upgrade transaction on an established transport. The gateway sends no
/// acceptance line: header -> exactly size bytes -> one final result. Reading
/// starts immediately so an early rejection wins over a concurrent write error.
final class GatewayUpgradeTransfer: @unchecked Sendable {
    typealias Send = (Data, @escaping (GatewayError?) -> Void) -> Void
    typealias Receive = (@escaping (Result<Data, GatewayError>) -> Void) -> Void
    private let header: Data
    private let file: FileHandle
    private let size: Int64
    private let queue: DispatchQueue
    private let send: Send
    private let receive: Receive
    private let close: () -> Void
    private let progress: (@Sendable (Int64) -> Void)?
    private var completion: ((Result<GatewayReply, GatewayError>) -> Void)?
    private var timer: DispatchWorkItem?
    private var reply: GatewayReply?
    private var writeError: GatewayError?
    private var sent: Int64 = 0

    static func timeout(size: Int64) -> TimeInterval { max(120, Double(size) / 50_000) }

    init(header: Data, file: FileHandle, size: Int64, queue: DispatchQueue,
         send: @escaping Send, receive: @escaping Receive, close: @escaping () -> Void,
         progress: (@Sendable (Int64) -> Void)? = nil,
         done: @escaping (Result<GatewayReply, GatewayError>) -> Void) {
        self.header = header; self.file = file; self.size = size; self.queue = queue
        self.send = send; self.receive = receive; self.close = close
        self.progress = progress; self.completion = done
    }

    func start() {
        let limit = Self.timeout(size: size)
        let timer = DispatchWorkItem { [weak self] in
            self?.finish(.failure(.timeout("上传或安装 Argo 超时（\(Int(limit)) 秒）")))
        }
        self.timer = timer
        queue.asyncAfter(deadline: .now() + limit, execute: timer)
        receive { [self] result in
            guard completion != nil else { return }
            switch result {
            case .failure(let error): finish(.failure(writeError ?? error))
            case .success(let line):
                do {
                    let reply = try GatewayReply.parse(line)
                    if let error = reply.failure { finish(.failure(error)) }
                    else { self.reply = reply; completeIfUploaded() }
                } catch let error as GatewayError { finish(.failure(error)) }
                catch { finish(.failure(.protocolError(error.localizedDescription))) }
            }
        }
        guard completion != nil else { return }
        send(header) { [self] error in
            guard completion != nil else { return }
            if let error { writeError = error; return } // let the reply reader drain the server's reason
            next()
        }
    }

    private func next() {
        guard completion != nil else { return }
        guard sent < size else { completeIfUploaded(); return }
        let chunk: Data
        do { chunk = try file.read(upToCount: Int(min(256 * 1024, size - sent))) ?? Data() }
        catch { finish(.failure(.protocolError("读取 Argo 失败：\(error.localizedDescription)"))); return }
        guard !chunk.isEmpty else { finish(.failure(.protocolError("Argo 文件比清单记录的短"))); return }
        send(chunk) { [self] error in
            guard completion != nil else { return }
            if let error { writeError = error; return }
            sent += Int64(chunk.count)
            progress?(sent)
            next()
        }
    }

    private func completeIfUploaded() {
        if sent == size, let reply { finish(.success(reply)) }
    }

    func cancel() { finish(.failure(.network("升级已取消"))) }

    private func finish(_ result: Result<GatewayReply, GatewayError>) {
        guard let completion else { return }
        self.completion = nil
        timer?.cancel(); timer = nil
        try? file.close()
        close()
        completion(result)
    }
}

#if canImport(Network)
import Network

extension GatewayUpgradeTransfer {
    convenience init(_ connection: NWConnection, header: Data, file: FileHandle, size: Int64,
                     queue: DispatchQueue, progress: (@Sendable (Int64) -> Void)? = nil,
                     done: @escaping (Result<GatewayReply, GatewayError>) -> Void) {
        self.init(header: header, file: file, size: size, queue: queue, send: { bytes, done in
            connection.send(content: bytes, completion: .contentProcessed { done($0.map { .network(describe($0)) }) })
        }, receive: { done in
            LineReader(connection, closedError: { .network("上传期间网关关闭了连接，没有确认安装结果") }) { result in
                done(result.map { $0.0 })
            }.start()
        }, close: { connection.cancel() }, progress: progress, done: done)
    }
}

/// Queue-confined owner for TLS establishment, upload and task cancellation.
final class GatewayUpgradeRequest: @unchecked Sendable {
    private let header: Data
    private let file: FileHandle
    private let size: Int64
    private let queue: DispatchQueue
    private let progress: (@Sendable (Int64) -> Void)?
    private var connector: GatewayConnector?
    private var transfer: GatewayUpgradeTransfer?
    private var completion: ((Result<GatewayReply, GatewayError>) -> Void)?
    private var cancelled = false

    init(header: Data, file: FileHandle, size: Int64, queue: DispatchQueue, progress: (@Sendable (Int64) -> Void)?) {
        self.header = header; self.file = file; self.size = size; self.queue = queue; self.progress = progress
    }

    func start(_ endpoint: GatewayEndpoint, done: @escaping (Result<GatewayReply, GatewayError>) -> Void) {
        completion = done
        guard !cancelled else { finish(.failure(.network("升级已取消"))); return }
        connector = GatewayConnector.connect(endpoint, queue: queue) { [self] result in
            guard completion != nil else {
                if case .success(let connection) = result { connection.cancel() }
                return
            }
            switch result {
            case .failure(let error): finish(.failure(error))
            case .success(let connection):
                let transfer = GatewayUpgradeTransfer(connection, header: header, file: file, size: size,
                                                      queue: queue, progress: progress) { [self] in finish($0) }
                self.transfer = transfer
                transfer.start()
            }
        }
    }

    func cancel() { cancelled = true; finish(.failure(.network("升级已取消"))) }

    private func finish(_ result: Result<GatewayReply, GatewayError>) {
        guard let completion else { return }
        self.completion = nil
        connector?.cancel(); connector = nil
        transfer?.cancel(); transfer = nil
        try? file.close()
        completion(result)
    }
}
#endif
