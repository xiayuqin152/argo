import Dispatch
import Foundation
#if canImport(FoundationNetworking)
import FoundationNetworking
#endif
#if canImport(Darwin)
import Darwin
#elseif canImport(Glibc)
import Glibc
#endif

/// v1.26: HTTP endpoints are the app's own gateway listeners. Never accept
/// an arbitrary URL from a page or pasteboard, and never follow redirects.
public struct FileTransferEndpoint: Sendable {
    public let port: Int
    public let token: String

    public init(port: Int, token: String) throws {
        guard (1...65535).contains(port), !token.isEmpty,
              !token.unicodeScalars.contains(where: { CharacterSet.controlCharacters.contains($0) }) else { throw LoomError.message("文件传输连接无效") }
        self.port = port
        self.token = token
    }

    func request(_ path: String, query: [URLQueryItem] = []) -> URLRequest {
        var url = URLComponents()
        url.scheme = "http"
        url.host = "127.0.0.1"
        url.port = port
        url.path = path
        url.queryItems = query.isEmpty ? nil : query
        var request = URLRequest(url: url.url!, cachePolicy: .reloadIgnoringLocalCacheData, timeoutInterval: 60)
        request.setValue("Bearer \(token)", forHTTPHeaderField: "Authorization")
        return request
    }
}

public struct RemoteTransferFile: Codable, Equatable, Sendable {
    public let ws: String
    public let path: String
    public let terminal: String?

    public init(ws: String, path: String, terminal: String? = nil) {
        self.ws = ws
        self.path = path
        self.terminal = terminal
    }

    public var valid: Bool {
        !ws.isEmpty && ws.utf8.count <= 4096 && path.hasPrefix("/") && path.utf8.count <= 4096
            && !path.unicodeScalars.contains { CharacterSet.controlCharacters.contains($0) }
    }
}

/// The numbers the user confirmed for a directory download (FT131-03): the
/// dev machine refuses a zip that grew past them above its ask limits.
public struct RemoteDirectoryLimits: Codable, Equatable, Sendable {
    public let files: Int
    public let bytes: Int64

    public init(files: Int, bytes: Int64) {
        self.files = files
        self.bytes = bytes
    }

    public var valid: Bool { files >= 0 && bytes >= 0 }
}

public struct TransferredFile: Codable, Equatable, Sendable {
    public var path: String
    public var name: String
    public var size: Int64
}

/// Where the dev machine stored an Agent download.
public struct BrowserStoredDownload: Codable, Equatable, Sendable {
    public var seq: Int64
    public var name: String
    public var path: String
    public var size: Int64
}

public struct FileTransferProgress: Sendable {
    public var phase: String
    public var file: Int
    public var count: Int
    public var bytes: Int64
    public var total: Int64
}

/// Downloads stream to disk with a 1 MiB write buffer; local uploads frame
/// multipart copies off the calling thread with a reusable 1 MiB buffer. No
/// file data crosses the JS bridge. The private staging directory is removed on
/// success, failure and cancellation; no Mac capability grant is needed.
public enum FileTransferRelay {
    public static let maxFileBytes: Int64 = 200 * 1024 * 1024
    /// loomd zips at most 2 GiB of files; deflate and headers add a little.
    public static let maxZipBytes: Int64 = (2 << 30) + (64 << 20)
    public static let maxFiles = 20

    private static let copyBufferSize = 1 << 20

    private final class CancelFlag: @unchecked Sendable {
        private let lock = NSLock()
        private var cancelled = false

        func cancel() {
            lock.lock()
            cancelled = true
            lock.unlock()
        }

        var isCancelled: Bool {
            lock.lock()
            defer { lock.unlock() }
            return cancelled
        }
    }

    public static func transfer(_ files: [RemoteTransferFile], from source: FileTransferEndpoint,
                                to target: FileTransferEndpoint,
                                stagingRoot: URL = FileManager.default.temporaryDirectory,
                                progress: @escaping @Sendable (FileTransferProgress) -> Void = { _ in }) async throws -> [TransferredFile] {
        guard !files.isEmpty, files.count <= maxFiles, files.allSatisfy(\.valid) else {
            throw LoomError.message("文件传输参数无效（一次最多 20 个文件）")
        }
        let dir = stagingRoot.appendingPathComponent("loom-transfer-" + UUID().uuidString, isDirectory: true)
        try FileManager.default.createDirectory(at: dir, withIntermediateDirectories: false, attributes: [.posixPermissions: 0o700])
        var results: [TransferredFile] = []
        do {
            for (i, file) in files.enumerated() {
                try Task.checkCancellation()
                let multipart = dir.appendingPathComponent("multipart")
                let boundary = "loom-" + UUID().uuidString
                let envelope = multipartEnvelope(name: URL(fileURLWithPath: file.path).lastPathComponent, boundary: boundary)
                var query = [URLQueryItem(name: "ws", value: file.ws), URLQueryItem(name: "path", value: file.path)]
                if let terminal = file.terminal { query.append(URLQueryItem(name: "terminal", value: terminal)) }
                let download = TransferHTTP()
                _ = try await download.run(source.request("/api/download", query: query),
                                           downloadTo: multipart,
                                           prefix: envelope.header,
                                           suffix: envelope.trailer) { bytes, total in
                    progress(FileTransferProgress(phase: "download", file: i + 1, count: files.count, bytes: bytes, total: total))
                }
                try Task.checkCancellation()
                var upload = target.request("/api/upload", query: [URLQueryItem(name: "transfer", value: "1")])
                upload.httpMethod = "POST"
                upload.setValue("multipart/form-data; boundary=\(boundary)", forHTTPHeaderField: "Content-Type")
                let data = try await TransferHTTP().run(upload, uploadFrom: multipart) { bytes, total in
                    progress(FileTransferProgress(phase: "upload", file: i + 1, count: files.count, bytes: bytes, total: total))
                }
                let uploaded = try JSONDecoder().decode([TransferredFile].self, from: data)
                guard uploaded.count == 1, uploaded[0].path.hasPrefix("/"), uploaded[0].size >= 0,
                      uploaded[0].size <= maxFileBytes,
                      !uploaded[0].path.unicodeScalars.contains(where: { CharacterSet.controlCharacters.contains($0) }) else {
                    throw LoomError.message("目标远程返回的文件路径无效")
                }
                results.append(uploaded[0])
                try FileManager.default.removeItem(at: multipart)
            }
        } catch {
            let transferError = error
            do { try FileManager.default.removeItem(at: dir) }
            catch { throw LoomError.message("\(transferError.localizedDescription)\nMac 临时文件清理失败：\(error.localizedDescription)") }
            throw transferError
        }
        try FileManager.default.removeItem(at: dir)
        return results
    }

    /// One Mac file into the host's upload directory through the managed
    /// /api/upload sink. The multipart copy lives in a private directory under
    /// `stagingRoot` that is removed either way.
    /// - `transfer: true` (default): the transfer limit (200 MiB), for a
    ///   finished browser download handed to an Agent (B-08).
    /// - `transfer: false` with `maxBytes`: the ordinary upload limit, for a
    ///   Mac path pasted into a remote terminal (FT59-07, 50 MiB like a drop).
    public static func uploadLocal(_ file: URL, name: String, to target: FileTransferEndpoint, transfer: Bool = true,
                                   maxBytes: Int64 = maxFileBytes,
                                   stagingRoot: URL = FileManager.default.temporaryDirectory) async throws -> TransferredFile {
        let dir = stagingRoot.appendingPathComponent("loom-upload-" + UUID().uuidString, isDirectory: true)
        try FileManager.default.createDirectory(at: dir, withIntermediateDirectories: false, attributes: [.posixPermissions: 0o700])
        defer { try? FileManager.default.removeItem(at: dir) }
        let multipart = dir.appendingPathComponent("multipart")
        let boundary = "loom-" + UUID().uuidString
        try await makeMultipartAsync(file: file, name: name, boundary: boundary, to: multipart)
        var upload = target.request("/api/upload", query: transfer ? [URLQueryItem(name: "transfer", value: "1")] : [])
        upload.httpMethod = "POST"
        upload.setValue("multipart/form-data; boundary=\(boundary)", forHTTPHeaderField: "Content-Type")
        let data = try await TransferHTTP().run(upload, uploadFrom: multipart) { _, _ in }
        let uploaded = try JSONDecoder().decode([TransferredFile].self, from: data)
        guard uploaded.count == 1, uploaded[0].path.hasPrefix("/"), uploaded[0].size >= 0, uploaded[0].size <= maxBytes,
              !uploaded[0].path.unicodeScalars.contains(where: { CharacterSet.controlCharacters.contains($0) }) else {
            throw LoomError.message("远程返回的文件路径无效")
        }
        return uploaded[0]
    }

    /// One dev-machine file through the managed /api/download path into a Mac
    /// file the caller owns (browser upload staging). Returns its size.
    public static func download(_ file: RemoteTransferFile, from source: FileTransferEndpoint, to destination: URL) async throws -> Int64 {
        guard file.valid else { throw LoomError.message("文件传输参数无效") }
        var query = [URLQueryItem(name: "ws", value: file.ws), URLQueryItem(name: "path", value: file.path)]
        if let terminal = file.terminal { query.append(URLQueryItem(name: "terminal", value: terminal)) }
        _ = try await TransferHTTP().run(source.request("/api/download", query: query), downloadTo: destination) { _, _ in }
        let size = (try FileManager.default.attributesOfItem(atPath: destination.path)[.size] as? NSNumber)?.int64Value ?? 0
        return size
    }

    /// A dev-machine directory as one zip (FT131-03) into a Mac file the
    /// caller owns. Returns how many entries loomd skipped. A stream that
    /// ends before the zip's end record is an incomplete download.
    public static func downloadDirectory(_ file: RemoteTransferFile, limits: RemoteDirectoryLimits, from source: FileTransferEndpoint,
                                         to destination: URL) async throws -> Int {
        guard file.valid, limits.valid else { throw LoomError.message("文件传输参数无效") }
        var query = [URLQueryItem(name: "ws", value: file.ws), URLQueryItem(name: "path", value: file.path),
                     URLQueryItem(name: "files", value: String(limits.files)), URLQueryItem(name: "bytes", value: String(limits.bytes))]
        if let terminal = file.terminal { query.append(URLQueryItem(name: "terminal", value: terminal)) }
        let http = TransferHTTP(maxBytes: maxZipBytes)
        _ = try await http.run(source.request("/api/download/dir", query: query), downloadTo: destination) { _, _ in }
        guard zipComplete(destination) else { throw LoomError.message("下载未完成：压缩包不完整") }
        return Int(http.header("X-Loom-Skipped") ?? "") ?? 0
    }

    /// A zip ends with its end-of-central-directory record (no comment):
    /// the last 22 bytes start with PK\u{5}\u{6}.
    static func zipComplete(_ url: URL) -> Bool {
        guard let handle = try? FileHandle(forReadingFrom: url) else { return false }
        defer { try? handle.close() }
        guard let end = try? handle.seekToEnd(), end >= 22 else { return false }
        try? handle.seek(toOffset: end - 22)
        guard let tail = try? handle.read(upToCount: 22), tail.count == 22 else { return false }
        return tail.prefix(4) == Data([0x50, 0x4B, 0x05, 0x06]) && tail[tail.startIndex + 20] == 0 && tail[tail.startIndex + 21] == 0
    }

    /// An Agent download (api.md v1.42): the finished Mac file streamed as
    /// the body of POST /api/browser/downloads into the dev machine's private
    /// download directory of that workspace and tab. The server checks the
    /// connection epoch and the grant; the reply names the stored file.
    public static func uploadAgentDownload(_ file: URL, name: String, ws: String, tab: String, id: String, epoch: String,
                                           to target: FileTransferEndpoint) async throws -> BrowserStoredDownload {
        var request = target.request("/api/browser/downloads", query: [
            URLQueryItem(name: "ws", value: ws), URLQueryItem(name: "tab", value: tab), URLQueryItem(name: "id", value: id),
            URLQueryItem(name: "epoch", value: epoch), URLQueryItem(name: "name", value: name),
        ])
        request.httpMethod = "POST"
        request.setValue("application/octet-stream", forHTTPHeaderField: "Content-Type")
        let data = try await TransferHTTP().run(request, uploadFrom: file) { _, _ in }
        let stored = try JSONDecoder().decode(BrowserStoredDownload.self, from: data)
        guard stored.path.hasPrefix("/"), stored.size >= 0, stored.size <= BrowserAgentDownload.maxFileBytes,
              !stored.path.unicodeScalars.contains(where: { CharacterSet.controlCharacters.contains($0) }) else {
            throw LoomError.message("远程返回的下载路径无效")
        }
        return stored
    }

    static func multipartEnvelope(name: String, boundary: String) -> (header: Data, trailer: Data) {
        // Match upload's filename semantics; in particular no CR/LF can
        // escape a part header and no path component can name another file.
        let clean = name.unicodeScalars.filter { !CharacterSet.controlCharacters.contains($0) }
        let filename = String(String.UnicodeScalarView(clean))
            .replacingOccurrences(of: "\\", with: "_")
            .replacingOccurrences(of: "\"", with: "\\\"")
        let header = Data("--\(boundary)\r\nContent-Disposition: form-data; name=\"file\"; filename=\"\(filename.isEmpty ? "file" : filename)\"\r\nContent-Type: application/octet-stream\r\n\r\n".utf8)
        let trailer = Data("\r\n--\(boundary)--\r\n".utf8)
        return (header, trailer)
    }

    private static func posixRead(_ fd: Int32, _ buf: UnsafeMutableRawPointer, _ count: Int) -> Int {
        #if canImport(Darwin)
        return Darwin.read(fd, buf, count)
        #elseif canImport(Glibc)
        return Glibc.read(fd, buf, count)
        #else
        return -1
        #endif
    }

    private static func posixWrite(_ fd: Int32, _ buf: UnsafeRawPointer, _ count: Int) -> Int {
        #if canImport(Darwin)
        return Darwin.write(fd, buf, count)
        #elseif canImport(Glibc)
        return Glibc.write(fd, buf, count)
        #else
        return -1
        #endif
    }

    private static func writeAll(_ fd: Int32, _ ptr: UnsafeRawPointer, _ count: Int) throws {
        var offset = 0
        while offset < count {
            let n = posixWrite(fd, ptr.advanced(by: offset), count - offset)
            if n < 0 {
                if errno == EINTR { continue }
                throw NSError(domain: NSPOSIXErrorDomain, code: Int(errno))
            }
            if n == 0 {
                throw NSError(domain: NSPOSIXErrorDomain, code: Int(EIO))
            }
            offset += n
        }
    }

    private static func writeAll(_ fd: Int32, _ data: Data) throws {
        try data.withUnsafeBytes { raw in
            guard let base = raw.baseAddress, !raw.isEmpty else { return }
            try writeAll(fd, base, raw.count)
        }
    }

    static func makeMultipartAsync(file: URL, name: String, boundary: String, to output: URL) async throws {
        try Task.checkCancellation()
        let flag = CancelFlag()
        try await withTaskCancellationHandler(operation: {
            if Task.isCancelled { flag.cancel(); throw CancellationError() }
            try await withCheckedThrowingContinuation { (continuation: CheckedContinuation<Void, Error>) in
                DispatchQueue.global(qos: .userInitiated).async {
                    do {
                        try makeMultipart(file: file, name: name, boundary: boundary, to: output) {
                            flag.isCancelled
                        }
                        continuation.resume()
                    } catch {
                        continuation.resume(throwing: error)
                    }
                }
            }
        }, onCancel: {
            flag.cancel()
        })
    }

    static func makeMultipart(file: URL, name: String, boundary: String, to output: URL,
                              isCancelled: () -> Bool = { Task.isCancelled }) throws {
        let envelope = multipartEnvelope(name: name, boundary: boundary)
        guard FileManager.default.createFile(atPath: output.path, contents: nil, attributes: [.posixPermissions: 0o600]) else {
            throw LoomError.message("无法创建文件传输临时文件")
        }
        let sink = try FileHandle(forWritingTo: output)
        var sinkClosed = false
        defer { if !sinkClosed { try? sink.close() } }
        let input = try FileHandle(forReadingFrom: file)
        defer { try? input.close() }
        let outFD = sink.fileDescriptor
        let inFD = input.fileDescriptor
        try writeAll(outFD, envelope.header)
        let buffer = UnsafeMutableRawBufferPointer.allocate(byteCount: copyBufferSize, alignment: MemoryLayout<UInt8>.alignment)
        defer { buffer.deallocate() }
        guard let base = buffer.baseAddress else { throw LoomError.message("无法分配文件传输缓冲区") }
        while true {
            if isCancelled() { throw CancellationError() }
            let n = posixRead(inFD, base, copyBufferSize)
            if n < 0 {
                if errno == EINTR { continue }
                throw NSError(domain: NSPOSIXErrorDomain, code: Int(errno))
            }
            if n == 0 { break }
            try writeAll(outFD, base, n)
        }
        if isCancelled() { throw CancellationError() }
        try writeAll(outFD, envelope.trailer)
        sinkClosed = true
        try sink.close()
    }
}

/// One request, one serial delegate queue. Both the advertised length and
/// actual download bytes are bounded. Upload replies are capped at 1 MiB.
private final class TransferHTTP: NSObject, URLSessionDataDelegate, @unchecked Sendable {
    private static let writeBufferLimit = 1 << 20

    private let lock = NSLock()
    private var task: URLSessionTask?
    private var cancelled = false
    private var continuation: CheckedContinuation<Data, Error>?
    private var session: URLSession?
    private var destination: URL?
    private var prefix = Data()
    private var suffix = Data()
    private var writeBuffer = Data()
    private var response: HTTPURLResponse?
    private var output: FileHandle?
    private var downloadedBytes: Int64 = 0
    private var responseBody = Data()
    private var failure: Error?
    private var progress: @Sendable (Int64, Int64) -> Void = { _, _ in }
    private let maxBytes: Int64

    init(maxBytes: Int64 = FileTransferRelay.maxFileBytes) {
        self.maxBytes = maxBytes
        super.init()
    }

    /// A response header, once run has returned.
    func header(_ name: String) -> String? { response?.value(forHTTPHeaderField: name) }

    func run(_ request: URLRequest, downloadTo: URL? = nil, prefix: Data = Data(), suffix: Data = Data(),
             uploadFrom: URL? = nil,
             progress: @escaping @Sendable (Int64, Int64) -> Void) async throws -> Data {
        try await withTaskCancellationHandler(operation: {
            try await withCheckedThrowingContinuation { continuation in
                self.continuation = continuation
                self.destination = downloadTo
                self.prefix = prefix
                self.suffix = suffix
                self.progress = progress
                let config = URLSessionConfiguration.ephemeral
                config.connectionProxyDictionary = [:]
                config.httpCookieStorage = nil
                config.urlCache = nil
                config.timeoutIntervalForResource = 30 * 60
                let queue = OperationQueue()
                queue.maxConcurrentOperationCount = 1
                let session = URLSession(configuration: config, delegate: self, delegateQueue: queue)
                self.session = session
                let task: URLSessionTask
                if let uploadFrom { task = session.uploadTask(with: request, fromFile: uploadFrom) }
                else { task = session.dataTask(with: request) }
                lock.lock()
                self.task = task
                let stop = cancelled
                lock.unlock()
                if stop { task.cancel() }
                task.resume()
            }
        }, onCancel: { self.cancel() })
    }

    private func cancel() {
        lock.lock()
        cancelled = true
        let task = self.task
        lock.unlock()
        task?.cancel()
    }

    private func flushWriteBuffer() throws {
        guard let output, !writeBuffer.isEmpty else { return }
        try output.write(contentsOf: writeBuffer)
        writeBuffer.removeAll(keepingCapacity: true)
    }

    func urlSession(_ session: URLSession, task: URLSessionTask, willPerformHTTPRedirection response: HTTPURLResponse,
                    newRequest request: URLRequest, completionHandler: @escaping (URLRequest?) -> Void) {
        completionHandler(nil)
    }

    func urlSession(_ session: URLSession, dataTask: URLSessionDataTask, didReceive response: URLResponse,
                    completionHandler: @escaping (URLSession.ResponseDisposition) -> Void) {
        do {
            guard let response = response as? HTTPURLResponse else { throw LoomError.message("文件传输响应无效") }
            self.response = response
            if let destination {
                guard response.expectedContentLength <= maxBytes else { throw LoomError.message(Self.tooLarge(maxBytes)) }
                if response.statusCode == 200 {
                    guard FileManager.default.createFile(atPath: destination.path, contents: nil, attributes: [.posixPermissions: 0o600]) else {
                        throw LoomError.message("无法创建文件传输临时文件")
                    }
                    output = try FileHandle(forWritingTo: destination)
                    let targetCap: Int
                    if response.expectedContentLength >= 0 {
                        let total = min(Int64(Self.writeBufferLimit),
                                        response.expectedContentLength + Int64(prefix.count) + Int64(suffix.count))
                        targetCap = Int(max(0, total))
                    } else {
                        targetCap = Self.writeBufferLimit
                    }
                    writeBuffer.removeAll(keepingCapacity: false)
                    if targetCap > 0 { writeBuffer.reserveCapacity(targetCap) }
                    if !prefix.isEmpty {
                        writeBuffer.append(prefix)
                        if writeBuffer.count >= Self.writeBufferLimit {
                            try flushWriteBuffer()
                        }
                    }
                }
            }
            completionHandler(.allow)
        } catch {
            failure = error
            completionHandler(.cancel)
        }
    }

    func urlSession(_ session: URLSession, task: URLSessionTask, didSendBodyData bytesSent: Int64,
                    totalBytesSent: Int64, totalBytesExpectedToSend: Int64) {
        progress(totalBytesSent, totalBytesExpectedToSend)
    }

    func urlSession(_ session: URLSession, dataTask: URLSessionDataTask, didReceive data: Data) {
        guard failure == nil else { return }
        if output != nil {
            do {
                guard downloadedBytes + Int64(data.count) <= maxBytes else { throw LoomError.message(Self.tooLarge(maxBytes)) }
                if !writeBuffer.isEmpty, writeBuffer.count + data.count > Self.writeBufferLimit {
                    try flushWriteBuffer()
                }
                if data.count >= Self.writeBufferLimit {
                    try output?.write(contentsOf: data)
                } else {
                    writeBuffer.append(data)
                    if writeBuffer.count >= Self.writeBufferLimit {
                        try flushWriteBuffer()
                    }
                }
                downloadedBytes += Int64(data.count)
                progress(downloadedBytes, response?.expectedContentLength ?? -1)
            } catch {
                failure = error
                dataTask.cancel()
            }
            return
        }
        let limit = destination == nil ? 1 << 20 : 64 * 1024
        guard responseBody.count + data.count <= limit else {
            if destination == nil { failure = LoomError.message("上传响应过大") }
            else {
                responseBody.append(data.prefix(limit - responseBody.count))
                failure = Self.httpError(response?.statusCode ?? 0, data: responseBody)
            }
            dataTask.cancel()
            return
        }
        responseBody.append(data)
    }

    func urlSession(_ session: URLSession, task: URLSessionTask, didCompleteWithError error: Error?) {
        defer { session.finishTasksAndInvalidate(); self.session = nil }
        if failure == nil, let error { failure = error }
        if failure == nil, let response {
            if response.statusCode != 200 { failure = Self.httpError(response.statusCode, data: responseBody) }
            else if destination != nil, response.expectedContentLength >= 0, downloadedBytes != response.expectedContentLength {
                failure = LoomError.message("下载未完成，文件长度不符")
            }
        }
        if failure == nil, output != nil {
            do {
                if !suffix.isEmpty {
                    if !writeBuffer.isEmpty, writeBuffer.count + suffix.count > Self.writeBufferLimit {
                        try flushWriteBuffer()
                    }
                    if suffix.count >= Self.writeBufferLimit {
                        try output?.write(contentsOf: suffix)
                    } else {
                        writeBuffer.append(suffix)
                    }
                }
                try flushWriteBuffer()
            } catch {
                failure = error
            }
        }
        writeBuffer.removeAll(keepingCapacity: false)
        do { try output?.close() }
        catch { if failure == nil { failure = error } }
        output = nil
        if let failure { continuation?.resume(throwing: failure) }
        else { continuation?.resume(returning: responseBody) }
        continuation = nil
    }

    private static func tooLarge(_ max: Int64) -> String {
        max == FileTransferRelay.maxFileBytes ? "源文件超过 200 MiB" : "压缩包超过 \(max >> 20) MiB"
    }

    private static func httpError(_ status: Int, data: Data) -> Error {
        LoomError.message(LoomError.responseMessage(data, fallback: "文件传输失败：HTTP \(status)"))
    }
}

/// The source keeps this offer in native memory. A pasteboard carries only
/// its nonce and host ID, never a token or a user-supplied download URL.
public struct FileDragOffer: Sendable {
    public let id: UUID
    public let host: UUID
    public let files: [RemoteTransferFile]
    public let created: Date

    public init(id: UUID, host: UUID, files: [RemoteTransferFile], created: Date = Date()) throws {
        guard !files.isEmpty, files.count <= FileTransferRelay.maxFiles, files.allSatisfy(\.valid) else {
            throw LoomError.message("拖拽文件参数无效")
        }
        self.id = id
        self.host = host
        self.files = files
        self.created = created
    }

    public func valid(at now: Date = Date()) -> Bool { now.timeIntervalSince(created) >= 0 && now.timeIntervalSince(created) < 120 }
}

public enum FileTransferScripts {
    /// Main and VS Code frames share an origin. Other origins and browser
    /// tabs receive no access; the native message handler checks it again.
    /// Bubble after VS Code's target listener has filled DataTransfer.
    public static let capture = """
    if (window !== window.top) document.addEventListener('dragstart', function(e) {
      try {
        if (location.origin === window.top.location.origin)
          window.top.loomFileTransfer?.decorateDrag(e);
      } catch (_) {}
    });
    """
}
