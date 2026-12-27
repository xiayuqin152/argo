import Dispatch
import Foundation
#if canImport(CryptoKit)
import CryptoKit
#endif
#if canImport(Darwin)
import Darwin
#else
import Glibc
#endif

/// Owns exactly one bundled, verified child, its stdin and its loopback forward.
/// All methods/callbacks run on the supplied serial queue. No PATH lookup.
public final class TailcatForward: @unchecked Sendable {
    public struct Ready: Decodable, Sendable {
        public let port: Int
        public let path: String?
    }
    private struct Event: Decodable { let port: Int?; let path: String?; let error: String? }
    private struct Config: Encodable { let mode = "forward"; let address: String; let port: Int }
    private struct Entry: Decodable { let sha256: String; let size: Int }
    private let queue: DispatchQueue
    private let executable: URL?
    private var process: Process?
    private var input: Pipe?
    private var output: Pipe?
    private var outputHandle: FileHandle?
    private var outputSource: DispatchSourceRead?
    private var buffer = Data()
    private var ready = false
    private var completion: ((Result<Ready, LoomError>) -> Void)?
    private var exited: (() -> Void)?
    private var timeout: DispatchWorkItem?

    public init(queue: DispatchQueue) { self.queue = queue; executable = nil }
    // Test injection stays internal. Production always checks the app resource.
    init(queue: DispatchQueue, executable: URL) { self.queue = queue; self.executable = executable }

    /// Runs `operation` against either the host's direct gateway address or an
    /// ephemeral loopback Tailcat forwarder torn down on exit, error, or cancellation.
    internal static func withEndpoint<T>(
        host: LoomHost,
        tailcatAddress: String?,
        queue: DispatchQueue,
        executable: URL? = nil,
        operation: (String, Int) async throws -> T
    ) async throws -> T {
        try host.validate()
        guard host.transport == .tailcat else {
            return try await operation(host.address, host.gatewayPort)
        }
        guard let address = tailcatAddress else {
            throw LoomError.message("本地凭据存储里没有 Tailcat 凭据，请编辑远程并粘贴 argo tailcat code 的连接码")
        }
        let forward = executable.map { TailcatForward(queue: queue, executable: $0) } ?? TailcatForward(queue: queue)
        let cancelled = Flag()
        defer { queue.async { forward.stop() } }
        return try await withTaskCancellationHandler {
            let ready: Ready = try await withCheckedThrowingContinuation { continuation in
                queue.async {
                    if cancelled.value {
                        continuation.resume(throwing: CancellationError())
                        return
                    }
                    forward.start(
                        address: address,
                        port: host.gatewayPort,
                        completion: { result in
                            if cancelled.value {
                                continuation.resume(throwing: CancellationError())
                            } else {
                                continuation.resume(with: result.mapError { $0 as Error })
                            }
                        },
                        exited: {}
                    )
                }
            }
            try Task.checkCancellation()
            return try await operation("127.0.0.1", ready.port)
        } onCancel: {
            cancelled.raise()
            queue.async { forward.stop() }
        }
    }

    deinit {
        releasePipes()
        if let p = process, p.isRunning {
            p.terminate()
            queue.asyncAfter(deadline: .now() + 2) {
                if p.isRunning { _ = kill(p.processIdentifier, SIGKILL) }
            }
        }
    }

    public func start(address: String, port: Int,
                      completion: @escaping (Result<Ready, LoomError>) -> Void,
                      exited: @escaping () -> Void) {
        guard process == nil else { completion(.failure(.message("Tailcat helper 尚未退出，请重试"))); return }
        guard TailcatCode.validAddress(address), (1...65535).contains(port) else {
            completion(.failure(.message("Tailcat 凭据无效，请重新获取连接码"))); return
        }
        let executable: URL
        do { executable = try self.executable ?? Self.bundledHelper() } catch {
            completion(.failure(.message(error.localizedDescription))); return
        }
        let p = Process()
        p.executableURL = executable
        p.arguments = []
        let stdin = Pipe(), stdout = Pipe()
        let outHandle = stdout.fileHandleForReading
        p.standardInput = stdin; p.standardOutput = stdout; p.standardError = FileHandle.nullDevice
        // Do not inherit gateway/Agent credentials or process-specific startup
        // knobs. Tailcat needs normal user networking and CA paths only.
        p.environment = ProcessInfo.processInfo.environment.filter {
            !$0.key.hasPrefix("LOOM_") && $0.key != "CLAUDE_CONFIG_DIR" && $0.key != "CODEX_HOME"
        }
        self.process = p; input = stdin; output = stdout; outputHandle = outHandle
        self.completion = completion; self.exited = exited; ready = false; buffer = Data()
        guard Self.setNonBlocking(outHandle) else {
            fail("Tailcat helper 无法启动，请重新安装完整的 Argo")
            return
        }
        p.terminationHandler = { [weak self] child in
            self?.queue.async { [weak self] in self?.terminated(child) }
        }
        do {
            try p.run()
            var data = try JSONEncoder().encode(Config(address: address, port: port)); data.append(10)
            try stdin.fileHandleForWriting.write(contentsOf: data)
        } catch {
            fail("Tailcat helper 无法启动，请重新安装完整的 Argo")
            if !p.isRunning { terminated(p) }
            return
        }
        let source = DispatchSource.makeReadSource(fileDescriptor: outHandle.fileDescriptor, queue: queue)
        source.setEventHandler { [weak self] in
            self?.drainStdout(child: p)
        }
        // Close outHandle exclusively inside libdispatch's cancel handler so the FD
        // is never closed/reused while kqueue/epoll still monitors it.
        source.setCancelHandler {
            try? outHandle.close()
        }
        outputSource = source
        source.resume()
        let work = DispatchWorkItem { [weak self] in self?.fail("Tailcat 连接超时，请检查网络后重试") }
        timeout = work
        queue.asyncAfter(deadline: .now() + 40, execute: work)
    }

    private static func setNonBlocking(_ handle: FileHandle) -> Bool {
        let fd = handle.fileDescriptor
        guard fd >= 0 else { return false }
        let flags = fcntl(fd, F_GETFL)
        guard flags >= 0, fcntl(fd, F_SETFL, flags | O_NONBLOCK) >= 0 else { return false }
        return true
    }

    private func cancelOutputSource() {
        guard let source = outputSource else { return }
        outputSource = nil
        outputHandle = nil
        source.setEventHandler {}
        source.cancel()
    }

    private func drainStdout(child: Process) {
        guard process === child, let handle = outputHandle else { return }
        let fd = handle.fileDescriptor
        guard fd >= 0 else {
            cancelOutputSource()
            return
        }
        var chunk = [UInt8](repeating: 0, count: 4096)
        var discarded = 0
        let maxDiscardPerCallback = 65536
        while process === child, outputHandle === handle {
            let n = read(fd, &chunk, chunk.count)
            if n > 0 {
                if !ready {
                    receive(Data(chunk[0..<n]), child: child)
                } else {
                    discarded += n
                    if discarded >= maxDiscardPerCallback { break }
                }
            } else if n == 0 {
                cancelOutputSource()
                if process === child, !ready {
                    receive(Data(), child: child)
                }
                break
            } else {
                if errno == EINTR { continue }
                if errno == EAGAIN || errno == EWOULDBLOCK { break }
                cancelOutputSource()
                if process === child, !ready {
                    receive(Data(), child: child)
                }
                break
            }
        }
    }

    private func receive(_ data: Data, child: Process) {
        guard process === child, !ready, completion != nil else { return }
        buffer.append(data)
        guard buffer.count <= 65536 else { fail("Tailcat helper 回复无效"); return }
        if let end = buffer.firstIndex(of: 10) {
            guard let event = try? JSONDecoder().decode(Event.self, from: buffer.prefix(upTo: end)) else {
                fail("Tailcat helper 回复无效"); return
            }
            if let code = event.error { fail(Self.helperError(code)); return }
            guard let port = event.port, (1...65535).contains(port), event.path == "relay" || event.path == "direct" else {
                fail("Tailcat helper 回复无效"); return
            }
            let r = Ready(port: port, path: event.path)
            ready = true; buffer = Data(); timeout?.cancel(); timeout = nil
            let callback = completion; completion = nil
            callback?(.success(r))
        } else if data.isEmpty { fail("Tailcat helper 在就绪前退出，请重试") }
    }

    private func fail(_ message: String) {
        let callback = completion
        completion = nil
        stop()
        callback?(.failure(.message(message)))
    }

    private func terminated(_ child: Process) {
        guard process === child else { return }
        drainStdout(child: child)
        guard process === child else { return }
        let callback = completion, onExit = ready ? exited : nil
        releasePipes(); process = nil; completion = nil; exited = nil; ready = false
        callback?(.failure(.message("Tailcat helper 异常退出，请重试")))
        onExit?()
    }

    public func stop() {
        let old = process
        process = nil
        let callback = completion
        completion = nil; exited = nil; ready = false
        releasePipes()
        if let old, old.isRunning {
            old.terminate()
            queue.asyncAfter(deadline: .now() + 2) {
                if old.isRunning { _ = kill(old.processIdentifier, SIGKILL) }
            }
        }
        callback?(.failure(.message("Tailcat 连接已取消")))
    }

    private func releasePipes() {
        timeout?.cancel(); timeout = nil
        if let source = outputSource {
            outputSource = nil
            outputHandle = nil
            source.setEventHandler {}
            source.cancel()
        } else if let handle = outputHandle {
            outputHandle = nil
            try? handle.close()
        }
        try? input?.fileHandleForWriting.close()
        input = nil; output = nil; buffer = Data()
    }

    private static func helperError(_ code: String) -> String {
        switch code {
        case "relay": return "Tailcat 无法连接中继或远程，请检查两端网络与 DERP 访问后重试"
        case "credential": return "Tailcat 凭据无效，请在远程重新获取连接码"
        case "listener": return "Tailcat 无法创建本地监听端口，请重试"
        case "config": return "Tailcat helper 版本不匹配，请重新安装完整的 Argo"
        default: return "Tailcat helper 失败，请检查网络后重试"
        }
    }

    private static func bundledHelper() throws -> URL {
        #if canImport(CryptoKit)
        #if arch(arm64)
        let arch = "arm64"
        #else
        let arch = "amd64"
        #endif
        guard let resources = Bundle.main.resourceURL else { throw LoomError.message("Argo 缺少 Tailcat helper，请重新安装") }
        let root = resources.appendingPathComponent("tailcat")
        let key = "darwin-\(arch)/argo-tailcat"
        let url = root.appendingPathComponent(key)
        let manifestURL = root.appendingPathComponent("manifest.json")
        return try VerifiedHelperCache.shared.verifiedURL(binary: url, manifest: manifestURL) {
            guard let raw = try? Data(contentsOf: manifestURL),
                  let entries = try? JSONDecoder().decode([String: Entry].self, from: raw),
                  let entry = entries[key],
                  let binary = try? Data(contentsOf: url, options: .mappedIfSafe), binary.count == entry.size,
                  SHA256.hash(data: binary).map({ String(format: "%02x", $0) }).joined() == entry.sha256,
                  FileManager.default.isExecutableFile(atPath: url.path) else {
                throw LoomError.message("Argo 的 Tailcat helper 缺失或校验失败，请重新安装完整安装包")
            }
        }
        #else
        throw LoomError.message("此平台没有打包 Tailcat helper")
        #endif
    }
}

#if canImport(CryptoKit)
/// Coalesces and caches SHA-256 verification of the bundled Tailcat helper
/// across concurrent Tailcat tunnel startups. Invalidates automatically if the
/// binary or manifest path, size, mtime, inode, or executable bit changes;
/// verification failures are never cached.
private final class VerifiedHelperCache: @unchecked Sendable {
    static let shared = VerifiedHelperCache()

    private struct Stamp: Equatable {
        let path: String
        let size: UInt64
        let mtime: TimeInterval
        let inode: UInt64

        static func read(_ url: URL) -> Stamp? {
            guard let attrs = try? FileManager.default.attributesOfItem(atPath: url.path),
                  let size = (attrs[.size] as? NSNumber)?.uint64Value,
                  let mtime = (attrs[.modificationDate] as? Date)?.timeIntervalSinceReferenceDate,
                  let inode = (attrs[.systemFileNumber] as? NSNumber)?.uint64Value else {
                return nil
            }
            return Stamp(path: url.path, size: size, mtime: mtime, inode: inode)
        }
    }

    private struct Entry {
        let url: URL
        let binaryStamp: Stamp
        let manifestStamp: Stamp
    }

    private let lock = NSLock()
    private var cached: Entry?

    func verifiedURL(binary url: URL, manifest manifestURL: URL, verify: () throws -> Void) throws -> URL {
        lock.lock()
        defer { lock.unlock() }
        let currentBinary = Stamp.read(url)
        let currentManifest = Stamp.read(manifestURL)
        if let cached,
           cached.url == url,
           let currentBinary, let currentManifest,
           cached.binaryStamp == currentBinary,
           cached.manifestStamp == currentManifest,
           FileManager.default.isExecutableFile(atPath: url.path) {
            return cached.url
        }
        do {
            try verify()
        } catch {
            cached = nil
            throw error
        }
        if let currentBinary, let currentManifest,
           let binaryStamp = Stamp.read(url), let manifestStamp = Stamp.read(manifestURL),
           binaryStamp == currentBinary, manifestStamp == currentManifest,
           FileManager.default.isExecutableFile(atPath: url.path) {
            cached = Entry(url: url, binaryStamp: binaryStamp, manifestStamp: manifestStamp)
        } else {
            cached = nil
        }
        return url
    }
}
#endif
