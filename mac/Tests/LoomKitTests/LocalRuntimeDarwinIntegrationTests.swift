#if os(macOS)
import Darwin
import Foundation
import XCTest
@testable import LoomKit

/// Opt-in Darwin integration entry. Root/Mac CI builds a real product loomd,
/// then runs:
///   ARGO_LOCAL_LOOMD=/path/to/loomd swift test --filter LocalRuntimeDarwinIntegrationTests
/// Every process/state root below is a fresh temporary directory. Nothing here
/// touches the user's Application Support, keychain, running daemon or UID.

final class DarwinLocalCommandRunnerTests: XCTestCase {

    private func readPid(_ url: URL, timeout: TimeInterval = 2) async -> pid_t? {
        let deadline = Date().addingTimeInterval(timeout)
        while Date() < deadline {
            if let text = try? String(contentsOf: url, encoding: .utf8),
               let value = Int32(text.trimmingCharacters(in: .whitespacesAndNewlines)), value > 1 {
                return pid_t(value)
            }
            try? await Task.sleep(nanoseconds: 25_000_000)
        }
        return nil
    }

    private func stopExact(_ pid: pid_t?) async {
        guard let pid else { return }
        if kill(pid, 0) == 0 { kill(pid, SIGKILL) }
        _ = await waitGone(pid, timeout: 2)
    }

    private func waitGone(_ pid: pid_t, timeout: TimeInterval) async -> Bool {
        let deadline = Date().addingTimeInterval(timeout)
        while Date() < deadline {
            if kill(pid, 0) != 0 { return true }
            try? await Task.sleep(nanoseconds: 25_000_000)
        }
        return kill(pid, 0) != 0
    }

    func testQuickAndBurstOutputIsComplete() async throws {
        let quick = try await DarwinLocalCommandRunner().run(
            executable: URL(fileURLWithPath: "/bin/sh"),
            arguments: ["-c", "printf QUICK; printf TAIL"],
            environment: ProcessInfo.processInfo.environment, timeout: 5)
        XCTAssertEqual(quick.stdout, "QUICKTAIL")

        let burst = try await DarwinLocalCommandRunner().run(
            executable: URL(fileURLWithPath: "/bin/sh"),
            arguments: ["-c", "i=1; while [ $i -le 4000 ]; do printf 'L%04d\\n' $i; i=$((i+1)); done"],
            environment: ProcessInfo.processInfo.environment, timeout: 10)
        XCTAssertTrue(burst.stdout.contains("L0001"))
        XCTAssertTrue(burst.stdout.contains("L4000"))
        XCTAssertEqual(burst.stdout.split(separator: "\n").count, 4000)
    }

    func testContinuousInheritedWriterDoesNotStarveExitDrain() async throws {
        let childFile = FileManager.default.temporaryDirectory
            .appendingPathComponent("argo-runner-stream-child-\(UUID().uuidString)")
        let shellFile = FileManager.default.temporaryDirectory
            .appendingPathComponent("argo-runner-stream-shell-\(UUID().uuidString)")
        defer {
            try? FileManager.default.removeItem(at: childFile)
            try? FileManager.default.removeItem(at: shellFile)
        }
        let script = "(while :; do printf STREAM; done) & echo $! > '\(childFile.path)'; echo $$ > '\(shellFile.path)'; exit 0"
        let start = Date()
        let result = try await DarwinLocalCommandRunner().run(
            executable: URL(fileURLWithPath: "/bin/sh"),
            arguments: ["-c", script], environment: ProcessInfo.processInfo.environment,
            timeout: 5)
        XCTAssertEqual(result.exitCode, 0)
        XCTAssertLessThan(Date().timeIntervalSince(start), 3,
                          "continuous descendant output must not delay parent-exit drain")
        await stopExact(await readPid(childFile))
        await stopExact(await readPid(shellFile))
    }

    func testContinuousWriterCannotStarveTimeoutCancel() async throws {
        let childFile = FileManager.default.temporaryDirectory
            .appendingPathComponent("argo-runner-stream-timeout-child-\(UUID().uuidString)")
        let shellFile = FileManager.default.temporaryDirectory
            .appendingPathComponent("argo-runner-stream-timeout-shell-\(UUID().uuidString)")
        defer {
            try? FileManager.default.removeItem(at: childFile)
            try? FileManager.default.removeItem(at: shellFile)
        }
        let script = "(while :; do printf STREAM; done) & echo $! > '\(childFile.path)'; echo $$ > '\(shellFile.path)'; wait"
        let start = Date()
        do {
            _ = try await DarwinLocalCommandRunner().run(
                executable: URL(fileURLWithPath: "/bin/sh"),
                arguments: ["-c", script], environment: ProcessInfo.processInfo.environment,
                timeout: 0.4)
            XCTFail("timeout must throw")
        } catch let error as LocalRuntimeError {
            guard case .timedOut = error else { return XCTFail("unexpected \(error)") }
        }
        XCTAssertLessThan(Date().timeIntervalSince(start), 4,
                          "continuous writer must not starve timeout cleanup")
        await stopExact(await readPid(childFile))
        await stopExact(await readPid(shellFile))
    }

    func testAlreadyCancelledDoesNotHangOrSpawn() async throws {
        let pidFile = FileManager.default.temporaryDirectory
            .appendingPathComponent("argo-runner-cancel-\(UUID().uuidString)")
        defer { try? FileManager.default.removeItem(at: pidFile) }
        let task = Task {
            try await DarwinLocalCommandRunner().run(
                executable: URL(fileURLWithPath: "/bin/sh"),
                arguments: ["-c", "echo $$ > '\(pidFile.path)'; exec sleep 30"],
                environment: ProcessInfo.processInfo.environment, timeout: 30)
        }
        task.cancel()
        do {
            _ = try await task.value
            XCTFail("cancelled task must not return success")
        } catch is CancellationError {
        } catch let error as LocalRuntimeError {
            guard case .cancelled = error else { return XCTFail("unexpected \(error)") }
        }
        let pid = await readPid(pidFile)
        await stopExact(pid)
    }

    func testCancellationDuringStartTerminatesOwnedChild() async throws {
        let pidFile = FileManager.default.temporaryDirectory
            .appendingPathComponent("argo-runner-midcancel-\(UUID().uuidString)")
        defer { try? FileManager.default.removeItem(at: pidFile) }
        let task = Task {
            try await DarwinLocalCommandRunner().run(
                executable: URL(fileURLWithPath: "/bin/sh"),
                arguments: ["-c", "echo $$ > '\(pidFile.path)'; exec sleep 30"],
                environment: ProcessInfo.processInfo.environment, timeout: 30)
        }
        try await Task.sleep(nanoseconds: 80_000_000)
        task.cancel()
        do {
            _ = try await task.value
            XCTFail("cancelled task must not return success")
        } catch is CancellationError {
        } catch let error as LocalRuntimeError {
            guard case .cancelled = error else { return XCTFail("unexpected \(error)") }
        }
        let pid = await readPid(pidFile)
        if let pid {
            let gone = await waitGone(pid, timeout: 2)
            XCTAssertTrue(gone, "owned child survived cancellation")
        }
    }

    func testTERMIgnoringShellIsKilledExactly() async throws {
        let pidFile = FileManager.default.temporaryDirectory
            .appendingPathComponent("argo-runner-term-\(UUID().uuidString)")
        defer { try? FileManager.default.removeItem(at: pidFile) }
        do {
            _ = try await DarwinLocalCommandRunner().run(
                executable: URL(fileURLWithPath: "/bin/sh"),
                arguments: ["-c", "trap '' TERM; echo $$ > '\(pidFile.path)'; while :; do :; done"],
                environment: ProcessInfo.processInfo.environment, timeout: 0.4)
            XCTFail("timeout must throw")
        } catch let error as LocalRuntimeError {
            guard case .timedOut = error else { return XCTFail("unexpected \(error)") }
        }
        let pid = await readPid(pidFile)
        XCTAssertNotNil(pid)
        if let pid {
            let gone = await waitGone(pid, timeout: 2)
            XCTAssertTrue(gone, "owned shell ignored TERM and survived SIGKILL")
        }
    }

    func testDescendantHoldingOutputFDCannotBlockCompletion() async throws {
        let childFile = FileManager.default.temporaryDirectory
            .appendingPathComponent("argo-runner-child-\(UUID().uuidString)")
        let shellFile = FileManager.default.temporaryDirectory
            .appendingPathComponent("argo-runner-shell-\(UUID().uuidString)")
        defer {
            try? FileManager.default.removeItem(at: childFile)
            try? FileManager.default.removeItem(at: shellFile)
        }
        let script = "sleep 30 & echo $! > '\(childFile.path)'; echo $$ > '\(shellFile.path)'; wait"
        let start = Date()
        do {
            _ = try await DarwinLocalCommandRunner().run(
                executable: URL(fileURLWithPath: "/bin/sh"),
                arguments: ["-c", script], environment: ProcessInfo.processInfo.environment,
                timeout: 0.4)
            XCTFail("timeout must throw")
        } catch let error as LocalRuntimeError {
            guard case .timedOut = error else { return XCTFail("unexpected \(error)") }
        }
        XCTAssertLessThan(Date().timeIntervalSince(start), 4,
                          "an inherited output FD must not block the runner")
        let child = await readPid(childFile)
        let shell = await readPid(shellFile)
        await stopExact(child)
        await stopExact(shell)
    }

    func testTimeoutTerminatesTheOwnedProbeAndReturnsTypedTimeout() async throws {
        let pidFile = FileManager.default.temporaryDirectory
            .appendingPathComponent("argo-runner-pid-\(UUID().uuidString)")
        defer { try? FileManager.default.removeItem(at: pidFile) }
        let script = "echo $$ > '\(pidFile.path)'; exec sleep 30"
        do {
            _ = try await DarwinLocalCommandRunner().run(
                executable: URL(fileURLWithPath: "/bin/sh"),
                arguments: ["-c", script], environment: ProcessInfo.processInfo.environment,
                timeout: 0.4)
            XCTFail("timeout must throw")
        } catch let error as LocalRuntimeError {
            guard case .timedOut = error else { return XCTFail("expected timeout, got \(error)") }
        }
        let deadline = Date().addingTimeInterval(2)
        var pid: pid_t = 0
        while Date() < deadline, pid == 0 {
            if let text = try? String(contentsOf: pidFile, encoding: .utf8) {
                pid = pid_t(text.trimmingCharacters(in: .whitespacesAndNewlines)) ?? 0
            }
            if pid == 0 { try await Task.sleep(nanoseconds: 50_000_000) }
        }
        XCTAssertGreaterThan(pid, 1)
        let gone = Date().addingTimeInterval(2)
        while Date() < gone {
            if kill(pid, 0) != 0 { return }
            try await Task.sleep(nanoseconds: 50_000_000)
        }
        XCTFail("owned probe process \(pid) survived timeout")
    }

    func testMissingExecutableSpawnFailureCleansUpSourcesCleanly() async throws {
        let missing = FileManager.default.temporaryDirectory
            .appendingPathComponent("argo-nonexistent-\(UUID().uuidString)")
        for _ in 0..<25 {
            do {
                _ = try await DarwinLocalCommandRunner().run(
                    executable: missing,
                    arguments: [],
                    environment: ProcessInfo.processInfo.environment,
                    timeout: 5)
                XCTFail("missing executable must throw")
            } catch let error as LocalRuntimeError {
                guard case .commandFailed(_, let status, _) = error else {
                    return XCTFail("expected commandFailed, got \(error)")
                }
                XCTAssertEqual(status, -1)
            }
        }
    }

    func testRapidConcurrentExitsCancellationsAndTimeoutsDoNotCorruptReusedFDs() async throws {
        let sentinel = Data("fd-integrity-check-payload\n".utf8)
        let tmpDir = FileManager.default.temporaryDirectory
            .appendingPathComponent("argo-runner-fdstress-\(UUID().uuidString)", isDirectory: true)
        try FileManager.default.createDirectory(at: tmpDir, withIntermediateDirectories: true)
        defer { try? FileManager.default.removeItem(at: tmpDir) }
        let probeFile = tmpDir.appendingPathComponent("probe.txt")
        try sentinel.write(to: probeFile)

        await withTaskGroup(of: Void.self) { group in
            // Interleave rapid pipe/file open-read-close activity to aggressively reuse FDs.
            for _ in 0..<4 {
                group.addTask {
                    for _ in 0..<80 {
                        let p = Pipe()
                        try? p.fileHandleForWriting.write(contentsOf: sentinel)
                        try? p.fileHandleForWriting.close()
                        let readBack = try? p.fileHandleForReading.readToEnd()
                        try? p.fileHandleForReading.close()
                        XCTAssertEqual(readBack, sentinel)
                        if let fh = try? FileHandle(forReadingFrom: probeFile) {
                            let fileBytes = try? fh.readToEnd()
                            try? fh.close()
                            XCTAssertEqual(fileBytes, sentinel)
                        }
                    }
                }
            }
            // Rapid normal exits (stdout + stderr bursts).
            for i in 0..<20 {
                group.addTask {
                    let res = try? await DarwinLocalCommandRunner().run(
                        executable: URL(fileURLWithPath: "/bin/sh"),
                        arguments: ["-c", "printf 'OUT-\(i)'; printf 'ERR-\(i)' >&2"],
                        environment: ProcessInfo.processInfo.environment,
                        timeout: 5)
                    XCTAssertEqual(res?.exitCode, 0)
                    XCTAssertEqual(res?.stdout, "OUT-\(i)")
                    XCTAssertEqual(res?.stderr, "ERR-\(i)")
                }
            }
            // Rapid mid-flight cancellations.
            for _ in 0..<10 {
                group.addTask {
                    let t = Task {
                        try await DarwinLocalCommandRunner().run(
                            executable: URL(fileURLWithPath: "/bin/sh"),
                            arguments: ["-c", "exec sleep 10"],
                            environment: ProcessInfo.processInfo.environment,
                            timeout: 10)
                    }
                    try? await Task.sleep(nanoseconds: 20_000_000)
                    t.cancel()
                    _ = try? await t.value
                }
            }
            // Rapid timeouts.
            for _ in 0..<6 {
                group.addTask {
                    do {
                        _ = try await DarwinLocalCommandRunner().run(
                            executable: URL(fileURLWithPath: "/bin/sh"),
                            arguments: ["-c", "exec sleep 10"],
                            environment: ProcessInfo.processInfo.environment,
                            timeout: 0.15)
                        XCTFail("expected timeout")
                    } catch let error as LocalRuntimeError {
                        if case .timedOut = error {} else { XCTFail("expected timedOut, got \(error)") }
                    } catch {
                        XCTFail("unexpected error \(error)")
                    }
                }
            }
        }
    }
}

final class LocalRuntimeDarwinIntegrationTests: XCTestCase {
    private struct Fixture {
        let root: URL
        let hcDir: URL
        let hcSocket: URL
        let resources: URL
        let project: URL
        let paths: LocalRuntimePaths
        let bundle: LocalRuntimeBundle
        let runner: DarwinLocalCommandRunner
        let starter: LocalRuntimeStarter
        let environment: [String: String]
        let session: URLSession
    }

    private struct APIError: LocalizedError {
        let message: String
        var errorDescription: String? { message }
    }

    private func makeFixture() async throws -> Fixture {
        guard let product = ProcessInfo.processInfo.environment["ARGO_LOCAL_LOOMD"] else {
            throw XCTSkip("ARGO_LOCAL_LOOMD 未提供；物理集成未请求")
        }
        guard FileManager.default.isExecutableFile(atPath: product) else {
            throw APIError(message: "ARGO_LOCAL_LOOMD 已提供但不是可执行文件：\(product)")
        }
        guard let arch = Arch.current else { throw APIError(message: "unknown arch") }
        let root = FileManager.default.temporaryDirectory
            .appendingPathComponent("argo-local-darwin-\(UUID().uuidString)", isDirectory: true)
        let hcDir = URL(fileURLWithPath: "/tmp", isDirectory: true)
            .appendingPathComponent("ahc-\(UUID().uuidString.prefix(8))", isDirectory: true)
        do {
            return try await makeFixtureContents(root: root, hcDir: hcDir, product: product, arch: arch)
        } catch {
            try? FileManager.default.removeItem(at: root)
            try? FileManager.default.removeItem(at: hcDir)
            throw error
        }
    }

    private func makeFixtureContents(root: URL, hcDir: URL, product: String, arch: Arch) async throws -> Fixture {
        let resources = root.appendingPathComponent("resources", isDirectory: true)
        let local = resources.appendingPathComponent("local", isDirectory: true)
        let localArch = local.appendingPathComponent(arch.darwinDir, isDirectory: true)
        let project = root.appendingPathComponent("project", isDirectory: true)
        try FileManager.default.createDirectory(at: hcDir, withIntermediateDirectories: true,
                                                attributes: [.posixPermissions: 0o700])
        try FileManager.default.createDirectory(at: localArch, withIntermediateDirectories: true)
        try FileManager.default.createDirectory(at: project, withIntermediateDirectories: true)
        let hcSocket = hcDir.appendingPathComponent("hc.sock")
        let dest = localArch.appendingPathComponent("argo")
        try FileManager.default.copyItem(at: URL(fileURLWithPath: product), to: dest)
        try FileManager.default.setAttributes([.posixPermissions: 0o755], ofItemAtPath: dest.path)

        let runner = DarwinLocalCommandRunner()
        let versionResult = try await runner.run(executable: dest, arguments: ["version", "--json"],
                                                 environment: ProcessInfo.processInfo.environment,
                                                 timeout: 10)
        guard versionResult.exitCode == 0,
              let version = try? JSONDecoder().decode(LoomdVersion.self, from: Data(versionResult.stdout.utf8)),
              version.ptyd != nil else {
            throw APIError(message: "fresh argo version --json failed: \(versionResult.stderr)")
        }
        let hasher = DarwinLocalFileHasher()
        let hash = try await hasher.sha256(dest)
        let size = (try FileManager.default.attributesOfItem(atPath: dest.path)[.size] as? NSNumber)?.int64Value
        let key = "\(arch.darwinDir)/argo"
        let manifest = Manifest(loomd: version, files: [key: .init(sha256: hash, size: size)])
        try JSONEncoder().encode(manifest).write(to: local.appendingPathComponent("manifest.json"))
        let bundle = try await LocalRuntimeBundle.load(resources: resources, arch: arch, hasher: hasher)
        let paths = LocalRuntimePaths(runtimeRoot: root.appendingPathComponent("runtime", isDirectory: true))
        let starter = LocalRuntimeStarter(
            paths: paths, bundle: bundle, runner: runner,
            healthProbe: { port, token in await Health.probe(port: port, token: token)?.info })
        let config = URLSessionConfiguration.ephemeral
        config.connectionProxyDictionary = [:]
        config.httpCookieStorage = nil
        config.urlCache = nil
        var env = ProcessInfo.processInfo.environment
        env["ARGO_HC_SOCKET"] = hcSocket.path
        env["HC_LAUNCHD_DIRECT"] = "1"
        return Fixture(root: root, hcDir: hcDir, hcSocket: hcSocket,
                       resources: resources, project: project, paths: paths,
                       bundle: bundle, runner: runner, starter: starter,
                       environment: env,
                       session: URLSession(configuration: config))
    }

    private func request(_ fixture: Fixture, _ method: String, _ path: String,
                         port: Int, token: String, body: [String: Any]? = nil) async throws -> Any? {
        let url = URL(string: "http://127.0.0.1:\(port)\(path)")!
        var request = URLRequest(url: url)
        request.httpMethod = method
        request.timeoutInterval = 10
        request.setValue("Bearer \(token)", forHTTPHeaderField: "Authorization")
        request.setValue("http://127.0.0.1:\(port)", forHTTPHeaderField: "Origin")
        if let body {
            request.httpBody = try JSONSerialization.data(withJSONObject: body)
            request.setValue("application/json", forHTTPHeaderField: "Content-Type")
        }
        let (data, response) = try await fixture.session.data(for: request)
        guard let http = response as? HTTPURLResponse else { throw APIError(message: "no HTTP response") }
        guard (200..<300).contains(http.statusCode) else {
            throw APIError(message: "\(method) \(path) -> \(http.statusCode): \(String(decoding: data, as: UTF8.self).prefix(1000))")
        }
        return data.isEmpty ? nil : try JSONSerialization.jsonObject(with: data)
    }

    private func readUntilMarker(_ task: URLSessionWebSocketTask, marker: String,
                                 timeout: TimeInterval = 15) async throws -> String {
        let deadline = Date().addingTimeInterval(timeout)
        var seen = ""
        do {
            while Date() < deadline {
                let remaining = max(0.05, deadline.timeIntervalSinceNow)
                let message = try await receiveOne(task, timeout: remaining)
                switch message {
                case .string(let text): seen += text
                case .data(let data): seen += String(decoding: data, as: UTF8.self)
                @unknown default: break
                }
                if seen.contains(marker) { return seen }
            }
            throw APIError(message: "terminal marker not received; output=\(seen.prefix(500))")
        } catch {
            // Exact owned socket cleanup on every failure path.
            task.cancel(with: .goingAway, reason: nil)
            throw error
        }
    }

    private final class OneShotReceive: @unchecked Sendable {
        private let lock = NSLock()
        private var continuation: CheckedContinuation<URLSessionWebSocketTask.Message, Error>?
        private var pending: Result<URLSessionWebSocketTask.Message, Error>?
        func install(_ continuation: CheckedContinuation<URLSessionWebSocketTask.Message, Error>) {
            lock.lock()
            if let pending {
                self.pending = nil
                lock.unlock()
                resume(continuation, pending)
                return
            }
            self.continuation = continuation
            lock.unlock()
        }
        func finish(_ result: Result<URLSessionWebSocketTask.Message, Error>) {
            lock.lock()
            if let continuation {
                self.continuation = nil
                lock.unlock()
                resume(continuation, result)
                return
            }
            pending = result
            lock.unlock()
        }
        private func resume(_ continuation: CheckedContinuation<URLSessionWebSocketTask.Message, Error>,
                            _ result: Result<URLSessionWebSocketTask.Message, Error>) {
            switch result {
            case .success(let message): continuation.resume(returning: message)
            case .failure(let error): continuation.resume(throwing: error)
            }
        }
    }

    /// A receive with a real bound: on timeout the exact WebSocket task is
    /// canceled, so the pending receive callback cannot hang the test forever.
    private func receiveOne(_ task: URLSessionWebSocketTask,
                            timeout: TimeInterval) async throws -> URLSessionWebSocketTask.Message {
        let once = OneShotReceive()
        let timer = DispatchWorkItem {
            task.cancel(with: .goingAway, reason: nil)
            once.finish(.failure(APIError(message: "terminal receive timed out")))
        }
        return try await withCheckedThrowingContinuation { continuation in
            once.install(continuation)
            task.receive { result in
                timer.cancel()
                once.finish(result)
            }
            DispatchQueue.global().asyncAfter(deadline: .now() + max(0.05, timeout), execute: timer)
        }
    }

    private func terminalSocket(_ fixture: Fixture, id: String, port: Int, token: String) -> URLSessionWebSocketTask {
        let url = URL(string: "ws://127.0.0.1:\(port)/api/terminals/\(id)/io")!
        var request = URLRequest(url: url)
        request.setValue("Bearer \(token)", forHTTPHeaderField: "Authorization")
        request.setValue("http://127.0.0.1:\(port)", forHTTPHeaderField: "Origin")
        let task = fixture.session.webSocketTask(with: request)
        task.resume()
        return task
    }

    private func cleanup(_ fixture: Fixture, port: Int, token: String,
                         workspace: String?, terminal: String?) async {
        if let terminal {
            _ = try? await request(fixture, "DELETE", "/api/terminals/\(terminal)",
                                   port: port, token: token)
        }
        if let workspace {
            _ = try? await request(fixture, "DELETE", "/api/workspaces/\(workspace)",
                                   port: port, token: token)
        }
        try? await fixture.starter.stop(environment: fixture.environment)
        // ptyd is intentionally not stopped by `loomd stop`; this temp fixture
        // owns its socket/process. Only a backend-verified ptyd may be signaled.
        if let status = try? await localStatus(fixture),
           status.ptyd?.running == true, status.ptyd?.verified == true,
           let pid = status.ptyd?.pid, pid > 1 {
            kill(pid_t(pid), SIGTERM)
            if !(await waitGone(pid_t(pid), timeout: 3)) {
                kill(pid_t(pid), SIGKILL)
                _ = await waitGone(pid_t(pid), timeout: 2)
            }
            guard await waitGone(pid_t(pid), timeout: 5) else {
                XCTFail("owned PTYD \(pid) did not exit; leaving private fixture root for inspection")
                return
            }
        }
        stopIsolatedHerdrCoreSocket(fixture.hcSocket.path)
        try? FileManager.default.removeItem(at: fixture.hcDir)
        try? FileManager.default.removeItem(at: fixture.root)
    }

    private func stopIsolatedHerdrCoreSocket(_ socketPath: String) {
        var st = stat()
        guard lstat(socketPath, &st) == 0 else { return }
        let fd = socket(AF_UNIX, SOCK_STREAM, 0)
        guard fd >= 0 else { return }
        defer { close(fd) }
        var addr = sockaddr_un()
        addr.sun_family = sa_family_t(AF_UNIX)
        let bytes = Array(socketPath.utf8)
        let maxLen = MemoryLayout.size(ofValue: addr.sun_path) - 1
        guard bytes.count <= maxLen else { return }
        withUnsafeMutablePointer(to: &addr.sun_path) { ptr in
            ptr.withMemoryRebound(to: UInt8.self, capacity: maxLen + 1) { dst in
                for (i, b) in bytes.enumerated() { dst[i] = b }
                dst[bytes.count] = 0
            }
        }
        let connected = withUnsafePointer(to: &addr) { ptr in
            ptr.withMemoryRebound(to: sockaddr.self, capacity: 1) { sa in
                connect(fd, sa, socklen_t(MemoryLayout<sockaddr_un>.size))
            }
        }
        if connected == 0 {
            let req = "{\"jsonrpc\":\"2.0\",\"id\":1,\"method\":\"server.stop\",\"params\":{}}\n"
            _ = req.withCString { cstr in write(fd, cstr, strlen(cstr)) }
            var buf = [UInt8](repeating: 0, count: 256)
            _ = read(fd, &buf, buf.count)
        }
        let deadline = Date().addingTimeInterval(2)
        while Date() < deadline {
            if lstat(socketPath, &st) != 0 { break }
            usleep(20_000)
        }
    }

    private func localStatus(_ fixture: Fixture) async throws -> LoomdStatus {
        let environment = fixture.paths.environment(base: fixture.environment)
        let result = try await fixture.runner.run(executable: fixture.paths.link,
                                                  arguments: ["status", "--json"],
                                                  environment: environment, timeout: 10)
        guard result.exitCode == 0, let data = result.stdout.data(using: .utf8),
              let status = try? JSONDecoder().decode(LoomdStatus.self, from: data) else {
            throw APIError(message: "status --json failed: \(result.stderr)")
        }
        return status
    }

    private func waitGone(_ pid: pid_t, timeout: TimeInterval) async -> Bool {
        let deadline = Date().addingTimeInterval(timeout)
        while Date() < deadline {
            if kill(pid, 0) != 0 { return true }
            try? await Task.sleep(nanoseconds: 50_000_000)
        }
        return kill(pid, 0) != 0
    }

    private func pidAlive(_ raw: String) -> Bool {
        guard let value = Int32(raw), value > 1 else { return false }
        return kill(pid_t(value), 0) == 0
    }

    func testProductionStartTerminalReattachAndRestart() async throws {
        let fixture = try await makeFixture()
        var port = 0
        var token = ""
        var workspace: String?
        var terminal: String?
        do {
            let endpoint = try await fixture.starter.start(
                preferredPort: Ports.pick(excluding: []),
                baseEnvironment: fixture.environment) { _ in }
            port = endpoint.port
            token = endpoint.token
            XCTAssertTrue(endpoint.health.has("serve.local"))
            let probed = try await fixture.starter.probe(port: port, baseEnvironment: fixture.environment)
            XCTAssertEqual(probed.port, port)
            let firstStatus = try await localStatus(fixture)
            let ptydPID = firstStatus.ptyd?.pid
            XCTAssertEqual(firstStatus.ptyd?.running, true)
            XCTAssertEqual(firstStatus.ptyd?.verified, true)
            XCTAssertNotNil(ptydPID)

            let marker = "ARGO_LOCAL_TERM_MARKER_\(UUID().uuidString)"
            let projectObject = try await request(fixture, "POST", "/api/projects", port: port, token: token,
                                                  body: ["name": "Local Integration", "path": fixture.project.path])
            guard let project = projectObject as? [String: Any],
                  let ws = project["workspace"] as? [String: Any],
                  let wsID = ws["id"] as? String else {
                throw APIError(message: "project response missing workspace")
            }
            workspace = wsID
            let terminalObject = try await request(fixture, "POST", "/api/terminals", port: port, token: token, body: [
                "ws": wsID, "cwd": fixture.project.path, "cols": 80, "rows": 24,
                "command": ["/bin/sh", "-c",
                            "echo $$ > \"$PWD/argo-local-pid\"; echo \(marker); exec sleep 120"],
            ])
            guard let t = terminalObject as? [String: Any], let id = t["id"] as? String else {
                throw APIError(message: "terminal response missing id")
            }
            terminal = id

            let first = terminalSocket(fixture, id: id, port: port, token: token)
            _ = try await readUntilMarker(first, marker: marker)
            first.cancel(with: .normalClosure, reason: nil)
            let pid1 = try String(contentsOf: fixture.project.appendingPathComponent("argo-local-pid"), encoding: .utf8)
                .trimmingCharacters(in: .whitespacesAndNewlines)
            XCTAssertFalse(pid1.isEmpty)
            XCTAssertTrue(pidAlive(pid1), "terminal PID must be a live process")

            // Viewer disconnect: the daemon and PTY remain; the same id/pid is
            // listed and a fresh attach replays the marker.
            let list1 = try await request(fixture, "GET", "/api/terminals?ws=\(wsID)", port: port, token: token)
            guard let rows = list1 as? [[String: Any]],
                  let row = rows.first(where: { $0["id"] as? String == id }) else {
                throw APIError(message: "terminal \(id) vanished after viewer disconnect")
            }
            XCTAssertEqual(row["alive"] as? Bool, true)
            let second = terminalSocket(fixture, id: id, port: port, token: token)
            _ = try await readUntilMarker(second, marker: marker)
            second.cancel(with: .normalClosure, reason: nil)
            let pid2 = try String(contentsOf: fixture.project.appendingPathComponent("argo-local-pid"), encoding: .utf8)
                .trimmingCharacters(in: .whitespacesAndNewlines)
            XCTAssertEqual(pid2, pid1, "reattach must keep the exact PTY process")

            // Supported local serve restart: ptyd survives, terminal id/pid and
            // replay remain available.
            try await fixture.starter.stop(environment: fixture.environment)
            do {
                _ = try await fixture.starter.probe(port: port, baseEnvironment: fixture.environment)
                XCTFail("probe must reject a stopped local runtime")
            } catch {}
            let restarted = try await fixture.starter.start(preferredPort: port,
                                                             baseEnvironment: fixture.environment) { _ in }
            port = restarted.port
            token = restarted.token
            let restartedStatus = try await localStatus(fixture)
            XCTAssertEqual(restartedStatus.ptyd?.running, true)
            XCTAssertEqual(restartedStatus.ptyd?.verified, true)
            XCTAssertEqual(restartedStatus.ptyd?.pid, ptydPID,
                           "local serve restart must retain the same verified PTYD")
            let list2 = try await request(fixture, "GET", "/api/terminals?ws=\(wsID)", port: port, token: token)
            guard let rows2 = list2 as? [[String: Any]],
                  let row2 = rows2.first(where: { $0["id"] as? String == id }),
                  row2["alive"] as? Bool == true else {
                throw APIError(message: "terminal did not survive local serve restart")
            }
            let third = terminalSocket(fixture, id: id, port: port, token: token)
            _ = try await readUntilMarker(third, marker: marker)
            third.cancel(with: .normalClosure, reason: nil)
            let pid3 = try String(contentsOf: fixture.project.appendingPathComponent("argo-local-pid"), encoding: .utf8)
                .trimmingCharacters(in: .whitespacesAndNewlines)
            XCTAssertEqual(pid3, pid1, "restart must retain the same PTY process")
            XCTAssertTrue(pidAlive(pid3), "retained terminal PID must still be live")
        } catch {
            await cleanup(fixture, port: port, token: token, workspace: workspace, terminal: terminal)
            throw error
        }
        await cleanup(fixture, port: port, token: token, workspace: workspace, terminal: terminal)
    }


}
#endif
