import Foundation
#if canImport(Darwin)
import Darwin
#else
import Glibc
@_silgen_name("syscall")
private func linuxPidfdOpen(_ number: Int, _ pid: Int32, _ flags: UInt32) -> Int
#endif

/// Optional restrictions edited on the Mac. In allowlist mode a name resolves
/// only inside this list; allow-all mode also accepts installed tools by name.
public struct MacCapToolRule: Codable, Equatable, Sendable {
    public var path: String
    public var prefix: [String]
    /// The arguments must be exactly `prefix` (SEC-L3). A prefix rule lets the
    /// caller append anything, which for an interpreter is arbitrary code.
    /// Rules saved before this field existed decode as prefix rules.
    public var exact: Bool
    public init(path: String, prefix: [String] = [], exact: Bool = false) { self.path = path; self.prefix = prefix; self.exact = exact }

    public init(from decoder: Decoder) throws {
        let c = try decoder.container(keyedBy: CodingKeys.self)
        path = try c.decode(String.self, forKey: .path)
        prefix = try c.decodeIfPresent([String].self, forKey: .prefix) ?? []
        exact = try c.decodeIfPresent(Bool.self, forKey: .exact) ?? false
    }

    /// Programs whose arguments can be code: a prefix rule for them lets the
    /// caller run anything on the Mac.
    static let interpreters: Set<String> = ["sh", "bash", "zsh", "dash", "ksh", "csh", "tcsh", "fish", "env", "xargs",
        "python", "python2", "python3", "ruby", "perl", "php", "node", "deno", "bun", "lua", "tclsh", "osascript",
        "swift", "java", "awk", "gawk", "sed", "find", "open", "launchctl", "sudo", "git", "make"]

    /// What the rule really allows, for the settings page; nil for an exact rule.
    public var risk: String? {
        if exact { return nil }
        let name = ((path as NSString).lastPathComponent).lowercased()
        let interpreter = Self.interpreters.contains(name) || Self.interpreters.contains(name.trimmingCharacters(in: .decimalDigits.union(CharacterSet(charactersIn: "."))))
        let what = prefix.isEmpty ? "任意参数" : "以这些参数开头、后面任意追加的参数"
        return interpreter ? "允许\(what)：\(name) 能执行代码，等于允许 Agent 在 Mac 上运行任意程序" : "允许\(what)"
    }

    public static func resolve(_ tool: String, args: [String], rules: [Self], allowAll: Bool = false,
                               searchPath: String = ProcessInfo.processInfo.environment["PATH"] ?? "") throws -> String {
        guard !tool.isEmpty, !tool.contains("\0"), args.count <= 256,
              args.allSatisfy({ !$0.contains("\0") }), args.reduce(0, { $0 + $1.utf8.count }) <= 65536 else {
            throw MacCapError.usage("工具参数无效或超过 64 KiB")
        }
        if allowAll {
            let candidates: [String]
            if tool.hasPrefix("/") {
                candidates = [tool]
            } else {
                guard !tool.contains("/") else { throw MacCapError.usage("请使用 Mac 工具名称或绝对路径") }
                let directories = searchPath.split(separator: ":").map(String.init)
                    + ["/opt/homebrew/bin", "/opt/homebrew/sbin", "/usr/local/bin", "/usr/local/sbin", "/usr/bin", "/bin", "/usr/sbin", "/sbin"]
                candidates = directories.filter { $0.hasPrefix("/") && !$0.contains("\0") }
                    .map { ($0 as NSString).appendingPathComponent(tool) }
            }
            guard let path = candidates.lazy.map({ URL(fileURLWithPath: $0).resolvingSymlinksInPath().path }).first(where: isExecutable) else {
                throw MacCapError(.notFound, "找不到可执行的 Mac 工具：\(tool)")
            }
            return path
        }
        let matches = rules.filter { rule in
            guard rule.path.hasPrefix("/"), !rule.path.contains("\0") else { return false }
            let canonical = URL(fileURLWithPath: rule.path).resolvingSymlinksInPath().path
            let selected = tool.hasPrefix("/") ? URL(fileURLWithPath: tool).resolvingSymlinksInPath().path == canonical
                : !tool.contains("/") && (canonical as NSString).lastPathComponent == tool
            if rule.exact { return selected && args == rule.prefix }
            return selected && Array(args.prefix(rule.prefix.count)) == rule.prefix && args.count >= rule.prefix.count
        }
        let paths = Set(matches.map { URL(fileURLWithPath: $0.path).resolvingSymlinksInPath().path })
        guard paths.count == 1, let path = paths.first else {
            throw MacCapError(.denied, paths.isEmpty ? "工具或参数不在 Mac 允许列表中，请在 Mac 能力设置中添加" : "工具名对应多个路径，请使用绝对路径")
        }
        guard isExecutable(path) else { throw MacCapError(.notFound, "Mac 工具不可执行：\(path)") }
        return path
    }

    private static func isExecutable(_ path: String) -> Bool {
        var directory: ObjCBool = false
        return FileManager.default.fileExists(atPath: path, isDirectory: &directory) && !directory.boolValue
            && FileManager.default.isExecutableFile(atPath: path)
    }
}

/// Bounded, synchronous output callback: two readers each hold at most 16 KiB.
/// The callback blocks until the consumer acknowledges a chunk. Cancellation
/// kills the spawned process group. Escaped descendants may keep output open;
/// after leader exit the read ends get a short, bounded drain period.
public final class MacCapProcess: @unchecked Sendable {
    private let lock = NSLock()
    private var pid: pid_t = 0
    private var stopped = false
    private var timedOut = false
    private var warning: String?
    public var outputWarning: String? { lock.lock(); defer { lock.unlock() }; return warning }
    private let onStop: @Sendable () -> Void
    public init(onStop: @escaping @Sendable () -> Void = {}) { self.onStop = onStop }

    public var cancelled: Bool { lock.lock(); defer { lock.unlock() }; return stopped }
    public func cancel() { stop(timeout: false) }
    private func stop(timeout: Bool) {
        lock.lock()
        stopped = true
        timedOut = timedOut || timeout
        if pid > 0 { _ = kill(-pid, SIGKILL) }
        lock.unlock()
        onStop()
    }

    public func run(path: String, args: [String], timeout: TimeInterval,
                    output: @escaping @Sendable (String, Data) throws -> Void) async throws -> Int32 {
        guard path.hasPrefix("/"), timeout > 0, timeout <= 3600 else { throw MacCapError.usage("工具路径或超时无效（最多 1 小时）") }
        return try await withTaskCancellationHandler {
            try Task.checkCancellation()
            return try await withCheckedThrowingContinuation { continuation in
                DispatchQueue.global(qos: .userInitiated).async {
                    do {
                        let status = try self.execute(path: path, args: args, timeout: timeout, output: output)
                        continuation.resume(returning: status)
                    } catch {
                        continuation.resume(throwing: error)
                    }
                }
            }
        } onCancel: { self.cancel() }
    }

    private func execute(path: String, args: [String], timeout: TimeInterval,
                         output: @escaping @Sendable (String, Data) throws -> Void) throws -> Int32 {
        var stdout = [Int32](repeating: -1, count: 2)
        var stderr = [Int32](repeating: -1, count: 2)
        guard pipe(&stdout) == 0 else { throw MacCapError(.failed, "无法创建 stdout 管道") }
        defer { stdout.filter { $0 >= 0 }.forEach { _ = close($0) } }
        guard pipe(&stderr) == 0 else { throw MacCapError(.failed, "无法创建 stderr 管道") }
        defer { stderr.filter { $0 >= 0 }.forEach { _ = close($0) } }
        for fd in stdout + stderr { _ = fcntl(fd, F_SETFD, FD_CLOEXEC) }
        // Only the read ends are nonblocking; tools retain ordinary blocking
        // stdout/stderr. Each reader polls so a held pipe can be interrupted
        // without cross-thread close()/fd-reuse races.
        for fd in [stdout[0], stderr[0]] {
            let flags = fcntl(fd, F_GETFL)
            guard flags >= 0, fcntl(fd, F_SETFL, flags | O_NONBLOCK) == 0 else {
                throw MacCapError(.failed, "无法设置工具输出管道")
            }
        }
        var actions: posix_spawn_file_actions_t? = nil
        var attr: posix_spawnattr_t? = nil
        #if os(Linux)
        return try executeLinux(path: path, args: args, timeout: timeout, stdout: &stdout, stderr: &stderr, output: output)
        #else
        guard posix_spawn_file_actions_init(&actions) == 0 else { throw MacCapError(.failed, "无法初始化工具进程") }
        defer { posix_spawn_file_actions_destroy(&actions) }
        guard posix_spawnattr_init(&attr) == 0 else { throw MacCapError(.failed, "无法初始化工具进程属性") }
        defer { posix_spawnattr_destroy(&attr) }
        posix_spawn_file_actions_addopen(&actions, STDIN_FILENO, "/dev/null", O_RDONLY, 0)
        posix_spawn_file_actions_adddup2(&actions, stdout[1], STDOUT_FILENO)
        posix_spawn_file_actions_adddup2(&actions, stderr[1], STDERR_FILENO)
        posix_spawnattr_setflags(&attr, Int16(POSIX_SPAWN_SETPGROUP | POSIX_SPAWN_CLOEXEC_DEFAULT))
        posix_spawnattr_setpgroup(&attr, 0)
        return try spawnAndRead(path: path, args: args, timeout: timeout, stdout: &stdout, stderr: &stderr, output: output) { pid, argv, env in
            posix_spawn(pid, path, &actions, &attr, argv, env)
        }
        #endif
    }

    #if os(Linux)
    private func executeLinux(path: String, args: [String], timeout: TimeInterval, stdout: inout [Int32], stderr: inout [Int32], output: @escaping @Sendable (String, Data) throws -> Void) throws -> Int32 {
        var actions = posix_spawn_file_actions_t()
        var attr = posix_spawnattr_t()
        guard posix_spawn_file_actions_init(&actions) == 0 else { throw MacCapError(.failed, "无法初始化工具进程") }
        defer { posix_spawn_file_actions_destroy(&actions) }
        guard posix_spawnattr_init(&attr) == 0 else { throw MacCapError(.failed, "无法初始化工具进程属性") }
        defer { posix_spawnattr_destroy(&attr) }
        posix_spawn_file_actions_addopen(&actions, STDIN_FILENO, "/dev/null", O_RDONLY, 0)
        posix_spawn_file_actions_adddup2(&actions, stdout[1], STDOUT_FILENO)
        posix_spawn_file_actions_adddup2(&actions, stderr[1], STDERR_FILENO)
        posix_spawnattr_setflags(&attr, Int16(POSIX_SPAWN_SETPGROUP))
        posix_spawnattr_setpgroup(&attr, 0)
        return try spawnAndRead(path: path, args: args, timeout: timeout, stdout: &stdout, stderr: &stderr, output: output) { pid, argv, env in
            posix_spawn(pid, path, &actions, &attr, argv, env)
        }
    }
    #endif

    private func recordOutputWarning() {
        lock.lock()
        warning = "有子进程仍持有输出或输出未排空，已关闭输出管道"
        lock.unlock()
    }

    private func spawnAndRead(path: String, args: [String], timeout: TimeInterval, stdout: inout [Int32], stderr: inout [Int32],
                              output: @escaping @Sendable (String, Data) throws -> Void,
                              spawn: (UnsafeMutablePointer<pid_t>, UnsafeMutablePointer<UnsafeMutablePointer<CChar>?>, UnsafeMutablePointer<UnsafeMutablePointer<CChar>?>) -> Int32) throws -> Int32 {
        let argv = ([path] + args).map { strdup($0) } + [nil]
        // Do not pass host-control credentials or a developer-supplied loader
        // environment to a whitelisted process. Tools receive a small Mac env.
        let source = ProcessInfo.processInfo.environment
        let keys = ["HOME", "PATH", "TMPDIR", "LANG", "LC_ALL", "DEVELOPER_DIR", "ANDROID_HOME", "ANDROID_SDK_ROOT"]
        let entries: [String] = keys.compactMap { key in source[key].map { "\(key)=\($0)" } }
        let env: [UnsafeMutablePointer<CChar>?] = entries.map { strdup($0) } + [nil]
        defer { (argv + env).compactMap { $0 }.forEach { free($0) } }
        var child: pid_t = 0
        lock.lock()
        if stopped { lock.unlock(); throw MacCapError(.aborted, "Mac 工具执行已取消") }
        let rc = argv.withUnsafeBufferPointer { a in env.withUnsafeBufferPointer { e in spawn(&child, UnsafeMutablePointer(mutating: a.baseAddress!), UnsafeMutablePointer(mutating: e.baseAddress!)) } }
        if rc == 0 { pid = child }
        lock.unlock()
        guard rc == 0 else { throw MacCapError(.failed, "无法启动 Mac 工具：\(String(cString: strerror(rc)))") }
        close(stdout[1]); stdout[1] = -1
        close(stderr[1]); stderr[1] = -1
        let timer = DispatchWorkItem { [weak self] in self?.stop(timeout: true) }
        DispatchQueue.global().asyncAfter(deadline: .now() + timeout, execute: timer)
        defer { timer.cancel() }
        let readers = DispatchGroup()
        let failure = RunFailure()
        let drain = RunOutputDrain()
        let postExitPollBudgetNs: UInt64 = 250_000_000
        let postExitLiveByteLimit = 64 * 1024
        for (stream, fd) in [("stdout", stdout[0]), ("stderr", stderr[0])] {
            readers.enter()
            DispatchQueue.global().async {
                defer { readers.leave() }
                var buffer = [UInt8](repeating: 0, count: 16 * 1024)
                let wakeFD = drain.wakeReadFD
                var postExitLiveBytes = 0
                while true {
                    let exitedAt = drain.leaderExitedAt
                    var items: [pollfd] = [pollfd(fd: fd, events: Int16(POLLIN), revents: 0)]
                    let timeoutMs: Int32
                    if let exitedAt {
                        let now = DispatchTime.now().uptimeNanoseconds
                        let elapsed = now > exitedAt ? now - exitedAt : 0
                        let remainingNs = elapsed >= postExitPollBudgetNs ? 0 : (postExitPollBudgetNs - elapsed)
                        timeoutMs = remainingNs == 0 ? 0 : Int32(min(Int64((remainingNs + 999_999) / 1_000_000), Int64(Int32.max)))
                    } else if wakeFD >= 0 {
                        items.append(pollfd(fd: wakeFD, events: Int16(POLLIN), revents: 0))
                        timeoutMs = -1
                    } else {
                        timeoutMs = 50
                    }
                    let ready = items.withUnsafeMutableBufferPointer { buf in
                        poll(buf.baseAddress, nfds_t(buf.count), timeoutMs)
                    }
                    if ready == 0 {
                        if exitedAt != nil {
                            self.recordOutputWarning()
                            break
                        }
                        continue
                    }
                    if ready < 0 {
                        if errno == EINTR { continue }
                        failure.set(MacCapError(.failed, "等待 Mac 工具输出失败")); self.cancel(); break
                    }
                    let revents = items[0].revents
                    if (revents & Int16(POLLNVAL)) != 0 { break }
                    if (revents & Int16(POLLIN | POLLHUP | POLLERR)) == 0 { continue }
                    let hup = (revents & Int16(POLLHUP)) != 0
                    let count = read(fd, &buffer, buffer.count)
                    if count == 0 { break }
                    if count < 0 {
                        if errno == EINTR || errno == EAGAIN {
                            if let exitedAt, !hup {
                                let now = DispatchTime.now().uptimeNanoseconds
                                let elapsed = now > exitedAt ? now - exitedAt : 0
                                if elapsed >= postExitPollBudgetNs {
                                    self.recordOutputWarning()
                                    break
                                }
                            }
                            continue
                        }
                        failure.set(MacCapError(.failed, "读取 Mac 工具输出失败")); self.cancel(); break
                    }
                    do { try output(stream, Data(buffer.prefix(count))) }
                    catch {
                        if !self.cancelled { failure.set(error); self.cancel() }
                        break
                    }
                    if let exitedAt, !hup {
                        postExitLiveBytes += count
                        let now = DispatchTime.now().uptimeNanoseconds
                        let elapsed = now > exitedAt ? now - exitedAt : 0
                        if postExitLiveBytes >= postExitLiveByteLimit || elapsed >= postExitPollBudgetNs {
                            self.recordOutputWarning()
                            break
                        }
                    }
                }
            }
        }
        // Wait for child exit without 100 Hz polling, while still reaping under
        // `lock` so stop() can never signal a reused PID.
        var status: Int32 = 0
        self.waitForChildExit(child, status: &status, failure: failure)
        drain.markLeaderExited()
        readers.wait()
        drain.closePipes()
        lock.lock()
        let aborted = stopped, expired = timedOut
        let suffix = warning.map { "；" + $0 } ?? ""
        lock.unlock()
        if expired { throw MacCapError(.timeout, "Mac 工具执行超时，已结束进程组" + suffix) }
        if let error = failure.error {
            if !suffix.isEmpty {
                let typed = error as? MacCapError
                throw MacCapError(typed?.code ?? .failed, (typed?.message ?? error.localizedDescription) + suffix)
            }
            throw error
        }
        if aborted { throw MacCapError(.aborted, "Mac 工具执行已取消，已结束进程组" + suffix) }
        return (status & 0x7f) == 0 ? (status >> 8) & 0xff : 128 + (status & 0x7f)
    }

    private func waitForChildExit(_ child: pid_t, status: inout Int32, failure: RunFailure) {
        #if canImport(Darwin)
        let exitSem = DispatchSemaphore(value: 0)
        let procSource = DispatchSource.makeProcessSource(identifier: child, eventMask: .exit, queue: DispatchQueue.global(qos: .userInitiated))
        procSource.setEventHandler { exitSem.signal() }
        procSource.resume()
        defer {
            procSource.setEventHandler {}
            procSource.cancel()
        }
        while true {
            lock.lock()
            let waited = waitpid(child, &status, WNOHANG)
            if waited == child { pid = 0; lock.unlock(); return }
            if waited < 0 && errno != EINTR { pid = 0; lock.unlock(); failure.set(MacCapError(.failed, "等待 Mac 工具退出失败")); return }
            lock.unlock()
            _ = exitSem.wait(timeout: .now() + 1.0)
        }
        #else
        // Linux 5.3+ pidfd_open (syscall 434 across all arches) notifies exit via
        // poll() without reaping the child outside `lock`.
        let pidfd = Int32(linuxPidfdOpen(434, child, 0))
        defer { if pidfd >= 0 { _ = close(pidfd) } }
        while true {
            lock.lock()
            let waited = waitpid(child, &status, WNOHANG)
            if waited == child { pid = 0; lock.unlock(); return }
            if waited < 0 && errno != EINTR { pid = 0; lock.unlock(); failure.set(MacCapError(.failed, "等待 Mac 工具退出失败")); return }
            lock.unlock()
            if pidfd >= 0 {
                var pfd = pollfd(fd: pidfd, events: Int16(POLLIN), revents: 0)
                _ = poll(&pfd, 1, 1000)
            } else {
                var empty: pollfd? = nil
                _ = withUnsafeMutablePointer(to: &empty) { _ in poll(nil, 0, 20) }
            }
        }
        #endif
    }
}

private final class RunOutputDrain: @unchecked Sendable {
    private let lock = NSLock()
    private var exitedAtNs: UInt64?
    private var wakePipe: [Int32] = [-1, -1]

    init() {
        var fds: [Int32] = [-1, -1]
        if pipe(&fds) == 0 {
            for fd in fds {
                _ = fcntl(fd, F_SETFD, FD_CLOEXEC)
                let flags = fcntl(fd, F_GETFL)
                if flags >= 0 { _ = fcntl(fd, F_SETFL, flags | O_NONBLOCK) }
            }
            wakePipe = fds
        }
    }

    var wakeReadFD: Int32 { lock.lock(); defer { lock.unlock() }; return wakePipe[0] }
    var leaderExitedAt: UInt64? { lock.lock(); defer { lock.unlock() }; return exitedAtNs }

    func markLeaderExited() {
        lock.lock()
        let first = exitedAtNs == nil
        if first { exitedAtNs = DispatchTime.now().uptimeNanoseconds }
        let wfd = wakePipe[1]
        lock.unlock()
        if first && wfd >= 0 {
            var byte: UInt8 = 1
            _ = withUnsafePointer(to: &byte) { write(wfd, $0, 1) }
        }
    }

    func closePipes() {
        lock.lock()
        let fds = wakePipe
        wakePipe = [-1, -1]
        lock.unlock()
        for fd in fds where fd >= 0 { _ = close(fd) }
    }

    deinit { closePipes() }
}

private final class RunFailure: @unchecked Sendable {
    private let lock = NSLock()
    private var value: Error?
    var error: Error? { lock.lock(); defer { lock.unlock() }; return value }
    func set(_ error: Error) { lock.lock(); if value == nil { value = error }; lock.unlock() }
}

/// One output credit per request. stdout and stderr share this credit so the
/// host never queues unbounded WebSocket output behind another operation.
public final class MacCapRunRelay: @unchecked Sendable {
    private let serial = NSLock()
    private let condition = NSCondition()
    private var next = 0
    private var acknowledged = 0
    private var stopped = false
    public init() {}
    public func acknowledge(_ seq: Int) { condition.lock(); if seq == next { acknowledged = seq }; condition.broadcast(); condition.unlock() }
    public func cancel() { condition.lock(); stopped = true; condition.broadcast(); condition.unlock() }
    public func emit(stream: String, data: Data, send: @Sendable (Int, String, Data) -> Void) throws {
        serial.lock(); defer { serial.unlock() }
        condition.lock()
        guard !stopped else { condition.unlock(); throw MacCapError(.aborted, "输出已取消") }
        next += 1
        let seq = next
        condition.unlock()
        send(seq, stream, data)
        condition.lock(); defer { condition.unlock() }
        let until = Date().addingTimeInterval(30)
        while !stopped, acknowledged != seq {
            if !condition.wait(until: until) { stopped = true; throw MacCapError(.timeout, "工具输出接收超时") }
        }
        guard !stopped else { throw MacCapError(.aborted, "输出已取消") }
    }
}
