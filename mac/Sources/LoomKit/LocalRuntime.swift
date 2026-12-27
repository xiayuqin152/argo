import Foundation
#if canImport(Darwin)
import Darwin
import CryptoKit
#elseif canImport(Glibc)
import Glibc
#endif

// MARK: - Paths

/// Private state tree for the app-owned local runtime. Only the child loomd
/// process and its PTYs receive these XDG roots; HOME and the user's CLI
/// configs (CLAUDE_CONFIG_DIR/CODEX_HOME) stay untouched.
public struct LocalRuntimePaths: Sendable, Equatable {
    public let runtime: URL
    public let config: URL
    public let data: URL
    public let state: URL
    public let cache: URL
    public let run: URL
    public let link: URL

    public init(runtimeRoot: URL) {
        runtime = runtimeRoot.standardizedFileURL
        config = runtime.appendingPathComponent("config", isDirectory: true)
        data = runtime.appendingPathComponent("data", isDirectory: true)
        state = runtime.appendingPathComponent("state", isDirectory: true)
        cache = runtime.appendingPathComponent("cache", isDirectory: true)
        run = runtime.appendingPathComponent("run", isDirectory: true)
        link = runtime.appendingPathComponent("bin/argo", isDirectory: false)
    }

    public var bin: URL { runtime.appendingPathComponent("bin", isDirectory: true) }
    public var tokenFile: URL { state.appendingPathComponent("loom/token", isDirectory: false) }

    /// Production base: ~/Library/Application Support/Argo/runtime.
    public static func applicationSupport(fileManager: FileManager = .default) -> LocalRuntimePaths {
        let base = fileManager.urls(for: .applicationSupportDirectory, in: .userDomainMask).first
            ?? URL(fileURLWithPath: NSHomeDirectory()).appendingPathComponent("Library/Application Support")
        return LocalRuntimePaths(runtimeRoot: base.appendingPathComponent("Argo/runtime", isDirectory: true))
    }

    public func ensure(fileManager: FileManager = .default) throws {
        guard runtime.path.hasPrefix("/") else {
            throw LocalRuntimeError.path("本地运行路径必须是绝对路径")
        }
        let home = NSHomeDirectory()
        for forbidden in [home + "/.config", home + "/.local/share", home + "/.local/state"] {
            if runtime.path == forbidden || runtime.path.hasPrefix(forbidden + "/") {
                throw LocalRuntimeError.path("本地运行路径不能使用用户的 CLI 状态目录：\(forbidden)")
            }
        }
        let dirs = [runtime, config, data, state, cache, run, bin]
        for dir in dirs {
            try rejectUnsafe(dir)
            try fileManager.createDirectory(at: dir, withIntermediateDirectories: true,
                                            attributes: [.posixPermissions: 0o700])
            try rejectUnsafe(dir)
            do {
                try fileManager.setAttributes([.posixPermissions: 0o700], ofItemAtPath: dir.path)
            } catch {
                throw LocalRuntimeError.path("无法设置本地运行目录权限：\(dir.path)：\(error.localizedDescription)")
            }
        }
    }

    /// lstat, not fileExists: never chmod through an unexpected symlink.
    private func rejectUnsafe(_ dir: URL) throws {
        var info = stat()
        guard lstat(dir.path, &info) == 0 else { return }
        guard (info.st_mode & S_IFMT) == S_IFDIR else {
            throw LocalRuntimeError.path("本地运行路径不是真实目录：\(dir.path)")
        }
        guard info.st_uid == getuid() else {
            throw LocalRuntimeError.path("本地运行路径属于其他用户：\(dir.path)")
        }
    }

    /// Child-process environment. It never changes HOME, CLAUDE_CONFIG_DIR,
    /// CODEX_HOME, or the user's shell startup files.
    public func environment(base: [String: String]) -> [String: String] {
        var env = base
        env["XDG_CONFIG_HOME"] = config.path
        env["XDG_DATA_HOME"] = data.path
        env["XDG_STATE_HOME"] = state.path
        env["XDG_CACHE_HOME"] = cache.path
        env["XDG_RUNTIME_DIR"] = run.path
        return env
    }
}

// MARK: - Bundle

public protocol LocalRuntimeFileHashing: Sendable {
    func sha256(_ file: URL) async throws -> String
}

/// Resources/local verified against its manifest before any install/start.
public struct LocalRuntimeBundle: Sendable {
    public let root: URL
    public let manifest: Manifest
    public let binary: URL
    public let arch: Arch
    public let isHashVerified: Bool

    public static func key(arch: Arch) -> String { "darwin-\(arch.rawValue)/argo" }

    public static func loadManifest(resources: URL?, arch: Arch,
                                    fileManager: FileManager = .default) throws -> LocalRuntimeBundle {
        guard let resources else { throw LocalRuntimeError.manifest("Argo.app 缺少 Resources 目录") }
        let root = resources.appendingPathComponent("local", isDirectory: true)
        let manifestURL = root.appendingPathComponent("manifest.json", isDirectory: false)
        guard let data = try? Data(contentsOf: manifestURL) else {
            throw LocalRuntimeError.manifest("安装包缺少本地运行组件（local/manifest.json）")
        }
        let manifest: Manifest
        do { manifest = try JSONDecoder().decode(Manifest.self, from: data) }
        catch { throw LocalRuntimeError.manifest("本地运行组件 manifest 无法解析：\(error.localizedDescription)") }
        guard let loomd = manifest.loomd, let version = loomd.version, !version.isEmpty,
              let commit = loomd.commit, !commit.isEmpty,
              let ptyd = loomd.ptyd, ptyd > 0 else {
            throw LocalRuntimeError.manifest("本地 manifest 缺少 argo version/commit/ptyd")
        }
        let key = key(arch: arch)
        guard let declared = manifest.file(key) else {
            throw LocalRuntimeError.manifest("本地 manifest 没有当前架构（darwin-\(arch.rawValue)）的 Argo")
        }
        let binary = root.appendingPathComponent(key, isDirectory: false)
        var isDir: ObjCBool = false
        guard fileManager.fileExists(atPath: binary.path, isDirectory: &isDir), !isDir.boolValue else {
            throw LocalRuntimeError.manifest("安装包缺少本地 Argo：\(key)")
        }
        guard let declaredSize = declared.size else {
            throw LocalRuntimeError.manifest("本地 manifest 缺少 argo size")
        }
        let attrs = try? fileManager.attributesOfItem(atPath: binary.path)
        guard let actual = (attrs?[.size] as? NSNumber)?.int64Value, actual == declaredSize else {
            throw LocalRuntimeError.manifest("本地 Argo 大小不符（\((attrs?[.size] as? NSNumber)?.int64Value ?? -1) != \(declaredSize)）")
        }
        return LocalRuntimeBundle(root: root, manifest: manifest, binary: binary, arch: arch, isHashVerified: false)
    }

    public func verifyHash(using hasher: any LocalRuntimeFileHashing) async throws {
        let key = Self.key(arch: arch)
        guard let declared = manifest.file(key) else {
            throw LocalRuntimeError.manifest("本地 manifest 没有当前架构（darwin-\(arch.rawValue)）的 Argo")
        }
        let hash: String
        do { hash = try await hasher.sha256(binary) }
        catch { throw LocalRuntimeError.manifest("无法校验本地 Argo：\(error.localizedDescription)") }
        guard hash.lowercased() == declared.sha256.lowercased() else {
            throw LocalRuntimeError.manifest("本地 argo SHA-256 与 manifest 不符")
        }
    }

    public static func load(resources: URL?, arch: Arch,
                            hasher: any LocalRuntimeFileHashing,
                            fileManager: FileManager = .default) async throws -> LocalRuntimeBundle {
        let bundle = try loadManifest(resources: resources, arch: arch, fileManager: fileManager)
        try await bundle.verifyHash(using: hasher)
        return LocalRuntimeBundle(root: bundle.root, manifest: bundle.manifest, binary: bundle.binary,
                                  arch: bundle.arch, isHashVerified: true)
    }

    public var version: String? { manifest.loomd?.version }
    public var commit: String? { manifest.loomd?.commit }
    public var ptyd: Int? { manifest.loomd?.ptyd }
    public var buildNumber: Int { manifest.loomd?.buildNumber ?? 0 }
}

// MARK: - Status / commands

public struct LoomdStatus: Decodable, Sendable, Equatable {
    public struct Serve: Decodable, Sendable, Equatable {
        public var running: Bool?
        public var verified: Bool?
        public var pid: Int?
        public var port: Int?
        public var mode: String?
        public var version: String?
        public var commit: String?
        public var build: Int?
        public var start: String?
        public var bound: String?
        public var reason: String?
    }
    public struct Supervisor: Decodable, Sendable, Equatable {
        public var running: Bool?
        public var verified: Bool?
        public var pid: Int?
        public var start: String?
        public var reason: String?
    }
    public struct PTYD: Decodable, Sendable, Equatable {
        public var running: Bool?
        public var verified: Bool?
        public var pid: Int?
    }
    public var schema: Int?
    public var serve: Serve?
    public var supervisor: Supervisor?
    public var ptyd: PTYD?
    public var gateway: String?
    public var tailcat: String?

    public var verifiedLocal: Bool {
        guard schema == 1, let serve, serve.running == true, serve.verified == true,
              serve.mode == "local", let port = serve.port, (1...65535).contains(port),
              let pid = serve.pid, pid > 0,
              let start = serve.start, !start.isEmpty,
              let version = serve.version, !version.isEmpty,
              let commit = serve.commit, !commit.isEmpty else { return false }
        return serve.bound == "127.0.0.1:\(port)"
    }

    private var verifiedSupervisorIdentity: (pid: Int, start: String)? {
        guard let supervisor, supervisor.running == true, supervisor.verified == true,
              let pid = supervisor.pid, pid > 0,
              let start = supervisor.start, !start.isEmpty else { return nil }
        return (pid, start)
    }

    fileprivate func upgradeStopArguments() throws -> [String] {
        guard verifiedLocal, let serve, let port = serve.port, let pid = serve.pid, let start = serve.start else {
            throw LocalRuntimeError.unknownOwner("无法确认待升级的本地 Argo 身份，拒绝停止。")
        }
        var args = ["stop", "--if-local", String(port), String(pid), start]
        if let owner = verifiedSupervisorIdentity {
            args += [String(owner.pid), owner.start]
        } else if supervisor?.running != false {
            throw LocalRuntimeError.unknownOwner("无法确认本地看护进程身份，拒绝停止。")
        }
        return args
    }

    /// Called with a verified listener. Matching the requested port alone
    /// does not establish that the original supervisor brought it back.
    fileprivate func recoveredFrom(_ previous: LoomdStatus) -> Bool {
        guard let gone = previous.serve, gone.reason == "process_gone", gone.mode == "local",
              gone.port == serve?.port, let original = previous.verifiedSupervisorIdentity,
              let current = verifiedSupervisorIdentity else { return false }
        return current == original
    }
}

public struct LocalRuntimeCommandResult: Sendable, Equatable {
    public var exitCode: Int32
    public var stdout: String
    public var stderr: String
    public init(exitCode: Int32, stdout: String, stderr: String) {
        self.exitCode = exitCode; self.stdout = stdout; self.stderr = stderr
    }
}

public protocol LocalRuntimeCommandRunning: Sendable {
    func run(executable: URL, arguments: [String], environment: [String: String],
             timeout: TimeInterval) async throws -> LocalRuntimeCommandResult
}

public struct LocalRuntimeEndpoint: Sendable, Equatable {
    public var port: Int
    public var token: String
    public var status: LoomdStatus
    public var health: Health.Info
    public var version: String?
    public var commit: String?
    public init(port: Int, token: String, status: LoomdStatus, health: Health.Info,
                version: String?, commit: String?) {
        self.port = port; self.token = token; self.status = status; self.health = health
        self.version = version; self.commit = commit
    }
}

/// Identity of one verified local serve incarnation. Token rotation is part of
/// identity because dependent clients hold that credential; pid/start changes
/// also mean a new server epoch even when the port is unchanged.
public struct LocalRuntimeConnectionIdentity: Equatable, Sendable {
    public let pid: Int
    public let start: String
    public let port: Int
    public let token: String

    public init?(endpoint: LocalRuntimeEndpoint) {
        guard let serve = endpoint.status.serve,
              let pid = serve.pid, pid > 0,
              let start = serve.start, !start.isEmpty else { return nil }
        self.pid = pid
        self.start = start
        self.port = endpoint.port
        self.token = endpoint.token
    }
}

extension LocalRuntimeEndpoint {
    public var connectionIdentity: LocalRuntimeConnectionIdentity? {
        LocalRuntimeConnectionIdentity(endpoint: self)
    }
}

/// OS-verified process incarnation (PID + kernel start timestamp).
/// Matching `(pid, startSec, startUsec)` guarantees the exact OS process is
/// still alive and its PID has not been reused.
public struct LocalRuntimeProcessIncarnation: Equatable, Sendable {
    public let pid: Int32
    public let startSec: UInt64
    public let startUsec: UInt64

    public init(pid: Int32, startSec: UInt64, startUsec: UInt64) {
        self.pid = pid
        self.startSec = startSec
        self.startUsec = startUsec
    }

    public static func current(pid: Int) -> LocalRuntimeProcessIncarnation? {
        #if canImport(Darwin)
        guard pid > 0, pid <= Int(Int32.max) else { return nil }
        var info = proc_bsdinfo()
        let size = Int32(MemoryLayout<proc_bsdinfo>.stride)
        let got = proc_pidinfo(Int32(pid), PROC_PIDTBSDINFO, 0, &info, size)
        guard got == size else { return nil }
        return LocalRuntimeProcessIncarnation(
            pid: Int32(pid),
            startSec: UInt64(info.pbi_start_tvsec),
            startUsec: UInt64(info.pbi_start_tvusec)
        )
        #else
        return nil
        #endif
    }
}

/// Previously verified local daemon endpoint paired with its OS process incarnation
/// so steady-state 15 s monitor probes can verify liveness in-process.
public struct LocalRuntimeVerifiedProbe: Equatable, Sendable {
    public let endpoint: LocalRuntimeEndpoint
    public let incarnation: LocalRuntimeProcessIncarnation

    public init(endpoint: LocalRuntimeEndpoint, incarnation: LocalRuntimeProcessIncarnation) {
        self.endpoint = endpoint
        self.incarnation = incarnation
    }
}

/// Tracks whether a healthy local probe is the same verified serve identity.
/// Only a changed identity or an explicit invalidation may rebind dependent
/// clients; an unchanged 15 s probe leaves file/attention/MacCap/browser
/// connections and grants alone.
public struct LocalRuntimeConnectionTracker: Equatable, Sendable {
    public private(set) var identity: LocalRuntimeConnectionIdentity?

    public init() {}

    /// Returns true when the caller must (re)bind dependent clients.
    public mutating func verified(_ endpoint: LocalRuntimeEndpoint) -> Bool {
        let next = endpoint.connectionIdentity
        let changed = next != identity
        identity = next
        return changed
    }

    /// Called when verified status/health fails. Returns true if a previous
    /// identity existed; dependents must be torn down regardless.
    @discardableResult
    public mutating func invalidate() -> Bool {
        let had = identity != nil
        identity = nil
        return had
    }
}

/// Credential the loaded local web page authenticated with. The page's HTTP
/// and WebSocket auth uses an HttpOnly cookie established by the token-bearing
/// navigation, not the native `self.token`; a transient failure with the same
/// credential can recover without touching the page, while a new token or port
/// needs one fresh navigation to replace that cookie.
public struct LocalRuntimePageCredential: Equatable, Sendable {
    public let port: Int
    public let token: String

    public init(port: Int, token: String) {
        self.port = port
        self.token = token
    }

    public func requiresReauth(for endpoint: LocalRuntimeEndpoint) -> Bool {
        requiresReauth(port: endpoint.port, token: endpoint.token)
    }

    /// The page cookie belongs to one origin (port) and one token; the remote
    /// tunnel's reconnect checks the same pair (MAC-04).
    public func requiresReauth(port: Int, token: String) -> Bool {
        self.port != port || self.token != token
    }
}

public enum LocalRuntimeError: LocalizedError, Equatable, Sendable {
    case path(String)
    case manifest(String)
    case commandFailed(command: String, status: Int32, stderr: String)
    case timedOut(String)
    case cancelled(String)
    case wrongMode(String)
    case unknownOwner(String)
    case invalidStatus(String)
    case token(String)
    case health(String)

    public var errorDescription: String? {
        switch self {
        case .path(let s), .manifest(let s), .wrongMode(let s),
             .unknownOwner(let s), .invalidStatus(let s), .token(let s), .health(let s):
            return s
        case .timedOut(let command):
            return "本地运行命令超时：\(command)"
        case .cancelled(let command):
            return "本地运行命令已取消：\(command)"
        case .commandFailed(let command, let status, let stderr):
            let detail = stderr.trimmingCharacters(in: .whitespacesAndNewlines)
            return "本地运行命令失败（\(command)，退出码 \(status)）" + (detail.isEmpty ? "" : "：\(String(detail.prefix(4000)))")
        }
    }
}

// MARK: - Local runtime starter

public actor LocalRuntimeStarter {
    public typealias HealthProbe = @Sendable (Int, String) async -> Health.Info?
    public typealias PortChooser = @Sendable (_ preferred: Int?) -> Int
    public typealias PortReserver = @Sendable (_ port: Int) -> Bool

    public enum WarmProbeResult: Sendable, Equatable {
        case ready(LocalRuntimeEndpoint)
        case needsStart(likelyNeedsDaemonStart: Bool)
    }

    private let paths: LocalRuntimePaths
    private let bundle: LocalRuntimeBundle
    private let runner: any LocalRuntimeCommandRunning
    private let healthProbe: HealthProbe
    private let portChooser: PortChooser
    private let portReserver: PortReserver
    private let excludedPorts: [Int]
    private let commandTimeout: TimeInterval
    private let startTimeout: TimeInterval
    private let hasher: (any LocalRuntimeFileHashing)?
    private var hashVerified: Bool

    public init(paths: LocalRuntimePaths, bundle: LocalRuntimeBundle,
                runner: any LocalRuntimeCommandRunning,
                healthProbe: @escaping HealthProbe,
                excludedPorts: [Int] = [],
                portChooser: @escaping PortChooser = { preferred in
                    if let preferred, (1...65535).contains(preferred), Ports.isFree(preferred) { return preferred }
                    return Ports.pick(excluding: preferred.map { [$0] } ?? [])
                },
                portReserver: @escaping PortReserver = { _ in true },
                commandTimeout: TimeInterval = 60,
                startTimeout: TimeInterval = 25,
                hasher: (any LocalRuntimeFileHashing)? = nil) {
        self.paths = paths
        self.bundle = bundle
        self.runner = runner
        self.healthProbe = healthProbe
        self.portChooser = portChooser
        self.portReserver = portReserver
        self.excludedPorts = excludedPorts
        self.commandTimeout = commandTimeout
        self.startTimeout = startTimeout
        self.hasher = hasher
        self.hashVerified = bundle.isHashVerified
    }

    public func start(preferredPort: Int?, baseEnvironment: [String: String],
                      confirmUpgrade: (@Sendable (String) async -> Bool)? = nil,
                      resolveStartEnvironment: (@Sendable () async -> [String: String])? = nil,
                      progress: (@Sendable (String) -> Void)? = nil) async throws -> LocalRuntimeEndpoint {
        try paths.ensure(fileManager: .default)
        let env = paths.environment(base: baseEnvironment)
        progress?("正在检查本地运行组件…")
        let status = try await prepareLink(environment: env, confirmUpgrade: confirmUpgrade, progress: progress)
        let wasRunning = status.verifiedLocal
        if wasRunning {
            if versionMatches(status) {
                return try await Self.endpoint(status, paths: paths, healthProbe: healthProbe)
            }
        } else if let refusal = Self.launchRefusal(status.serve) {
            throw refusal
        }

        let servePort = status.serve?.port.flatMap { (1...65535).contains($0) ? $0 : nil }
        let preferred = servePort ?? preferredPort.flatMap { (1...65535).contains($0) ? $0 : nil }
        let supervised = servePort != nil && status.supervisor?.running == true
        let existingPort = (wasRunning || supervised) ? servePort : nil
        let reserved = existingPort.map(portReserver) ?? false

        // A replacement may already be at the target build. Recheck it once
        // without authorizing another stop or launching over it.
        func stopForUpgrade(_ old: LoomdStatus) async throws -> LocalRuntimeEndpoint? {
            progress?("正在升级本地运行环境…")
            let result = try await run(paths.link, old.upgradeStopArguments(), env, timeout: 30)
            if result.exitCode == 1, result.stdout.trimmingCharacters(in: .whitespacesAndNewlines) == "local_changed" {
                let current = try await readStatus(environment: env)
                guard current.verifiedLocal, current.serve?.port == old.serve?.port, versionMatches(current) else {
                    throw LocalRuntimeError.invalidStatus("本地 Argo 身份已变化，已取消本次升级。请重试。")
                }
                return try await Self.endpoint(current, paths: paths, healthProbe: healthProbe)
            }
            guard result.exitCode == 0 else {
                throw LocalRuntimeError.commandFailed(command: "argo stop", status: result.exitCode, stderr: result.stderr)
            }
            return nil
        }

        var port: Int
        if wasRunning {
            if let current = try await stopForUpgrade(status) { return current }
            port = try choosePort(preferred: preferred, forced: reserved ? existingPort : nil)
        } else {
            // A live supervisor keeps its port until stopped, even on a reservation conflict.
            port = try choosePort(preferred: preferred, forced: existingPort)
        }
        let daemonEnv: [String: String]
        if let resolveStartEnvironment {
            daemonEnv = paths.environment(base: await resolveStartEnvironment())
        } else {
            daemonEnv = env
        }
        func launch(_ port: Int) async throws -> LoomdStatus {
            try await startDaemon(port: port, environment: daemonEnv, progress: progress)
            return try await waitForStatus(port: port, environment: env)
        }

        var running = try await launch(port)
        // --daemon can succeed by waiting for the old supervisor's binary.
        // Give that recovered serve the same single upgrade as a live one.
        if !wasRunning, running.recoveredFrom(status), !versionMatches(running) {
            if let current = try await stopForUpgrade(running) { return current }
            port = try choosePort(preferred: preferred, forced: reserved ? existingPort : nil)
            running = try await launch(port)
        }
        guard versionMatches(running) else {
            let serve = running.serve
            let actual = "\(serve?.version ?? "")（commit \(serve?.commit ?? "")，build \(serve?.build ?? 0)）"
            let target = "\(bundle.version ?? "")（commit \(bundle.commit ?? "")，build \(bundle.buildNumber)）"
            throw LocalRuntimeError.invalidStatus("本地 Argo 在端口 \(port) 运行 \(actual)，目标版本为 \(target)。")
        }
        return try await Self.endpoint(running, paths: paths, healthProbe: healthProbe)
    }

    /// Explicit, unconditional stop. Automatic upgrades always pin the verified snapshot.
    public func stop(environment: [String: String]) async throws {
        let env = paths.environment(base: environment)
        guard FileManager.default.fileExists(atPath: paths.link.path) else { return }
        let result = try await run(paths.link, ["stop"], env, timeout: 30)
        guard result.exitCode == 0 else {
            throw LocalRuntimeError.commandFailed(command: "argo stop", status: result.exitCode, stderr: result.stderr)
        }
    }

    /// Read-only monitor probe: verified local status first, then token/health.
    /// It never installs, starts, stops, or kills anything.
    public func probe(port: Int? = nil, baseEnvironment: [String: String]) async throws -> LocalRuntimeEndpoint {
        try await Self.probe(paths: paths, runner: runner, healthProbe: healthProbe,
                             port: port, baseEnvironment: baseEnvironment)
    }

    public typealias ProcessIncarnationProbe = @Sendable (Int) -> LocalRuntimeProcessIncarnation?

    public static func probe(paths: LocalRuntimePaths, runner: any LocalRuntimeCommandRunning,
                             healthProbe: HealthProbe, port: Int? = nil,
                             baseEnvironment: [String: String]) async throws -> LocalRuntimeEndpoint {
        try paths.ensure(fileManager: .default)
        let env = paths.environment(base: baseEnvironment)
        let status = try await readStatus(paths: paths, runner: runner, environment: env)
        guard status.verifiedLocal, port == nil || status.serve?.port == port else {
            throw LocalRuntimeError.invalidStatus("本地 Argo 状态未通过 role/start/port 验证")
        }
        return try await endpoint(status, paths: paths, healthProbe: healthProbe)
    }

    /// Steady-state monitor probe: when `cached` holds a previously verified
    /// endpoint and OS process incarnation, verifies in-process that:
    /// (a) `incarnationProbe` matches `(pid, startSec, startUsec)`,
    /// (b) `readToken(paths:)` permissions/contents match the cached token, and
    /// (c) `healthProbe(port, token)` confirms `serve.local`.
    /// On any mismatch, failure, missing cache, or non-Darwin platform, falls
    /// back immediately to full `paths.ensure()` + `argo status --json`.
    public static func probeSteadyState(
        cached: LocalRuntimeVerifiedProbe?,
        paths: LocalRuntimePaths,
        runner: any LocalRuntimeCommandRunning,
        healthProbe: HealthProbe,
        port: Int? = nil,
        baseEnvironment: [String: String],
        incarnationProbe: ProcessIncarnationProbe = { LocalRuntimeProcessIncarnation.current(pid: $0) }
    ) async throws -> (endpoint: LocalRuntimeEndpoint, verified: LocalRuntimeVerifiedProbe?) {
        if let cached,
           port == nil || cached.endpoint.port == port,
           let liveIncarnation = incarnationProbe(Int(cached.incarnation.pid)),
           liveIncarnation == cached.incarnation,
           let liveToken = try? readToken(paths: paths),
           liveToken == cached.endpoint.token,
           let health = await healthProbe(cached.endpoint.port, liveToken),
           health.has("serve.local") {
            var ep = cached.endpoint
            ep.health = health
            return (ep, LocalRuntimeVerifiedProbe(endpoint: ep, incarnation: cached.incarnation))
        }
        let fresh = try await probe(
            paths: paths,
            runner: runner,
            healthProbe: healthProbe,
            port: port,
            baseEnvironment: baseEnvironment
        )
        let snapshot: LocalRuntimeVerifiedProbe?
        if let pid = fresh.status.serve?.pid,
           let incarnation = incarnationProbe(pid) {
            snapshot = LocalRuntimeVerifiedProbe(endpoint: fresh, incarnation: incarnation)
        } else {
            snapshot = nil
        }
        return (fresh, snapshot)
    }

    /// Read-only launch prewarm probe: checks whether the already-installed
    /// local daemon is ready for reuse without hashing the bundled binary or
    /// spawning a login shell.
    public static func probeWarm(paths: LocalRuntimePaths, bundle: LocalRuntimeBundle,
                                 runner: any LocalRuntimeCommandRunning,
                                 healthProbe: @escaping HealthProbe,
                                 baseEnvironment: [String: String]) async -> WarmProbeResult {
        do {
            try paths.ensure(fileManager: .default)
        } catch {
            return .needsStart(likelyNeedsDaemonStart: false)
        }
        guard FileManager.default.fileExists(atPath: paths.link.path) else {
            return .needsStart(likelyNeedsDaemonStart: true)
        }
        let env = paths.environment(base: baseEnvironment)
        let installed = await inspectLink(paths: paths, bundle: bundle, runner: runner, environment: env)
        guard !Task.isCancelled, let status = try? installed.status.get() else {
            return .needsStart(likelyNeedsDaemonStart: false)
        }
        if status.verifiedLocal {
            if !Self.versionMatches(status, bundle: bundle) {
                return .needsStart(likelyNeedsDaemonStart: true)
            }
            if !installed.matches {
                return .needsStart(likelyNeedsDaemonStart: false)
            }
            if let ep = try? await Self.endpoint(status, paths: paths, healthProbe: healthProbe) {
                return .ready(ep)
            }
            return .needsStart(likelyNeedsDaemonStart: false)
        }
        return .needsStart(likelyNeedsDaemonStart: launchRefusal(status.serve) == nil)
    }

    // MARK: internals

    /// Shared by startup and prewarm when there is no verified local listener.
    private static func launchRefusal(_ serve: LoomdStatus.Serve?) -> LocalRuntimeError? {
        guard let serve else { return nil }
        if serve.verified == true, serve.mode != "local" {
            return .wrongMode("检测到非本地模式的 Argo（端口 \(serve.port.map(String.init) ?? "未知")）；拒绝把它当作 Argo 本地运行时，也不会发送访问口令。")
        }
        if serve.verified == false {
            if let reason = serve.reason, !reason.isEmpty, reason != "process_gone" {
                return .unknownOwner("本地 Argo 状态无法验证（\(reason)）；拒绝探测口令、结束未知进程或回退到远程。请检查后重试。")
            }
        } else if serve.running == true {
            return .unknownOwner("本地 Argo 状态不完整；拒绝复用未知监听者。")
        }
        return nil
    }

    private func prepareLink(environment: [String: String],
                             confirmUpgrade: (@Sendable (String) async -> Bool)?,
                             progress: (@Sendable (String) -> Void)?) async throws -> LoomdStatus {
        if FileManager.default.fileExists(atPath: paths.link.path) {
            let installed = await Self.inspectLink(paths: paths, bundle: bundle, runner: runner, environment: environment)
            try Task.checkCancellation()
            if installed.matches { return try installed.status.get() }
        }
        try await installLink(environment: environment, confirmUpgrade: confirmUpgrade, progress: progress)
        return try await readStatus(environment: environment)
    }

    private struct InstallPreflightReply: Decodable {
        let ok: Bool?
        let code: String?
        let error: String?
        let terminals: [GatewayReply.StrandedTerminal]?
        let confirm: String?
    }

    private static func linkMatchesBundle(_ version: LoomdVersion, bundle: LocalRuntimeBundle) -> Bool {
        version.version == bundle.version
            && version.commit == bundle.commit
            && version.ptyd == bundle.ptyd
            && version.buildNumber == bundle.buildNumber
    }

    /// Inspect both in parallel. A status error from the current link must
    /// surface on start; after an install we read status from the new link.
    private static func inspectLink(paths: LocalRuntimePaths, bundle: LocalRuntimeBundle,
                                    runner: any LocalRuntimeCommandRunning, environment: [String: String])
        async -> (matches: Bool, status: Result<LoomdStatus, Error>) {
        async let version = try? linkVersion(paths: paths, runner: runner, environment: environment)
        let status: Result<LoomdStatus, Error>
        do {
            status = .success(try await readStatus(paths: paths, runner: runner, environment: environment))
        } catch {
            status = .failure(error)
        }
        let matches = await version.map { linkMatchesBundle($0, bundle: bundle) } ?? false
        return (matches, status)
    }

    private func installLink(environment: [String: String],
                             confirmUpgrade: (@Sendable (String) async -> Bool)?,
                             progress: (@Sendable (String) -> Void)?) async throws {
        if !hashVerified {
            guard let hasher else {
                throw LocalRuntimeError.manifest("无法校验本地 Argo：缺少 SHA-256 校验器")
            }
            progress?("正在校验本地 Argo…")
            try await bundle.verifyHash(using: hasher)
            hashVerified = true
        }
        progress?("正在安装本地 Argo…")
        let maxAttempts = 3
        var confirmTerminals: String?
        var lastResult = LocalRuntimeCommandResult(exitCode: -1, stdout: "", stderr: "安装本地 Argo 未完成")
        var lastErrorText: String?
        for attempt in 0..<maxAttempts {
            var args = ["install", "--link", paths.link.path, "--json"]
            if let code = confirmTerminals {
                args += ["--confirm-terminals", code]
            }
            let result = try await run(bundle.binary, args, environment, timeout: commandTimeout)
            if result.exitCode == 0, FileManager.default.fileExists(atPath: paths.link.path) {
                return
            }
            lastResult = result
            let reply = result.stdout.data(using: .utf8).flatMap {
                try? JSONDecoder().decode(InstallPreflightReply.self, from: $0)
            }
            let replyError = reply?.error.flatMap {
                $0.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty ? nil : $0
            }
            let errorDetail = replyError ?? result.stderr
            lastErrorText = errorDetail
            if attempt + 1 < maxAttempts,
               let reply,
               reply.code == "ptyd_mismatch",
               let code = reply.confirm, !code.isEmpty, code != confirmTerminals {
                guard let confirmUpgrade else {
                    throw LocalRuntimeError.commandFailed(
                        command: "argo install --link",
                        status: result.exitCode,
                        stderr: errorDetail)
                }
                let labels = (reply.terminals ?? []).map(\.label)
                let body = labels.isEmpty
                    ? (replyError ?? "升级本地 Argo 会切换终端守护进程协议，当前运行中的本地终端将无法接回。")
                    : PtydUpgradeNotice.informativeText(stranded: labels)
                guard await confirmUpgrade(body) else {
                    throw LocalRuntimeError.cancelled("已取消本地 Argo 升级，现有本地终端保持不变。")
                }
                confirmTerminals = code
                continue
            }
            throw LocalRuntimeError.commandFailed(command: "argo install --link",
                                                  status: result.exitCode,
                                                  stderr: errorDetail)
        }
        throw LocalRuntimeError.commandFailed(command: "argo install --link",
                                              status: lastResult.exitCode,
                                              stderr: lastErrorText ?? lastResult.stderr)
    }

    private static func linkVersion(paths: LocalRuntimePaths,
                                    runner: any LocalRuntimeCommandRunning,
                                    environment: [String: String]) async throws -> LoomdVersion {
        let result = try await run(paths.link, ["version", "--json"], environment, runner: runner, timeout: 10)
        guard result.exitCode == 0, let data = result.stdout.data(using: .utf8),
              let version = try? JSONDecoder().decode(LoomdVersion.self, from: data) else {
            throw LocalRuntimeError.invalidStatus("无法读取本地 Argo 版本")
        }
        return version
    }

    private func choosePort(preferred: Int?, forced: Int?) throws -> Int {
        var port: Int
        if let forced {
            port = forced
        } else {
            port = portChooser(preferred)
            if excludedPorts.contains(port) {
                port = Ports.pick(excluding: excludedPorts + (preferred.map { [$0] } ?? []))
            }
        }
        guard (1...65535).contains(port) else {
            throw LocalRuntimeError.path("没有可用的本地回环端口")
        }
        return port
    }

    private func startDaemon(port: Int, environment: [String: String],
                             progress: (@Sendable (String) -> Void)?) async throws {
        progress?("正在启动本地运行环境（端口 \(port)）…")
        let result = try await run(paths.link,
                                   ["serve", "--local", "--daemon", "--port", String(port),
                                    "--link", paths.link.path],
                                   environment, timeout: commandTimeout)
        guard result.exitCode == 0 else {
            throw LocalRuntimeError.commandFailed(command: "argo serve --local --daemon",
                                                  status: result.exitCode, stderr: result.stderr)
        }
    }

    private func waitForStatus(port: Int, environment: [String: String]) async throws -> LoomdStatus {
        let deadline = Date().addingTimeInterval(startTimeout)
        let delaysMs: [UInt64] = [25, 50, 100, 150, 250]
        var attempt = 0
        var lastReason: String?
        while Date() < deadline, !Task.isCancelled {
            let status = try await readStatus(environment: environment)
            if status.verifiedLocal, status.serve?.port == port { return status }
            if let serve = status.serve {
                lastReason = serve.reason
                if serve.verified == true, serve.mode != nil, serve.mode != "local" {
                    throw LocalRuntimeError.wrongMode("本地启动后检测到非本地模式；拒绝发送访问口令。")
                }
                if serve.verified == false,
                   let reason = serve.reason,
                   ["identity_mismatch", "unverified", "status_unreadable"].contains(reason) {
                    throw LocalRuntimeError.unknownOwner("本地 Argo 状态身份无法验证（\(reason)）；拒绝探测或结束未知进程。")
                }
                if serve.verified == true, let actual = serve.port, actual != port {
                    throw LocalRuntimeError.unknownOwner("本地 Argo 已在端口 \(actual) 运行（请求 \(port)）；未确认身份前不发送口令。")
                }
            }
            guard Date() < deadline else { break }
            let delayMs = delaysMs[min(attempt, delaysMs.count - 1)]
            attempt += 1
            try await Task.sleep(nanoseconds: delayMs * 1_000_000)
        }
        throw LocalRuntimeError.invalidStatus("本地 Argo 在 \(Int(startTimeout)) 秒内没有通过状态验证"
            + (lastReason.map { "（\($0)）" } ?? ""))
    }

    private func readStatus(environment: [String: String]) async throws -> LoomdStatus {
        try await Self.readStatus(paths: paths, runner: runner, environment: environment)
    }

    private static func readStatus(paths: LocalRuntimePaths,
                                   runner: any LocalRuntimeCommandRunning,
                                   environment: [String: String]) async throws -> LoomdStatus {
        let result = try await run(paths.link, ["status", "--json"], environment, runner: runner, timeout: 10)
        guard result.exitCode == 0 else {
            throw LocalRuntimeError.commandFailed(command: "argo status --json",
                                                  status: result.exitCode, stderr: result.stderr)
        }
        guard let data = result.stdout.data(using: .utf8),
              let status = try? JSONDecoder().decode(LoomdStatus.self, from: data) else {
            throw LocalRuntimeError.invalidStatus("argo status --json 返回了无法解析的状态")
        }
        guard status.schema == 1 else {
            throw LocalRuntimeError.invalidStatus("argo status schema 不是 1")
        }
        return status
    }

    private static func endpoint(_ status: LoomdStatus, paths: LocalRuntimePaths,
                                 healthProbe: HealthProbe) async throws -> LocalRuntimeEndpoint {
        guard status.verifiedLocal, let serve = status.serve, let port = serve.port else {
            throw LocalRuntimeError.invalidStatus("本地 Argo 未通过 role/start/port 验证")
        }
        let token = try readToken(paths: paths)
        guard let health = await healthProbe(port, token),
              health.has("serve.local") else {
            throw LocalRuntimeError.health("本地 Argo 健康检查没有证明 serve.local 能力；拒绝把它当作 Argo 本地运行时。")
        }
        return LocalRuntimeEndpoint(port: port, token: token, status: status, health: health,
                                    version: serve.version, commit: serve.commit)
    }

    private static func readToken(paths: LocalRuntimePaths) throws -> String {
        guard let attrs = try? FileManager.default.attributesOfItem(atPath: paths.tokenFile.path),
              let mode = (attrs[.posixPermissions] as? NSNumber)?.intValue else {
            throw LocalRuntimeError.token("本地访问口令文件不存在或无法读取")
        }
        guard (mode & 0o077) == 0 else {
            throw LocalRuntimeError.token("本地访问口令文件权限不是 0600；拒绝读取。")
        }
        guard attrs[.type] as? FileAttributeType == .typeRegular,
              (attrs[.ownerAccountID] as? NSNumber)?.intValue == Int(getuid()) else {
            throw LocalRuntimeError.token("本地访问口令不是当前用户拥有的普通文件；拒绝读取。")
        }
        guard let data = try? Data(contentsOf: paths.tokenFile), !data.isEmpty, data.count <= 4096,
              let text = String(data: data, encoding: .utf8) else {
            throw LocalRuntimeError.token("本地访问口令文件不存在或无法读取")
        }
        let token = text.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !token.isEmpty, !token.unicodeScalars.contains(where: { CharacterSet.controlCharacters.contains($0) }) else {
            throw LocalRuntimeError.token("本地访问口令格式不合法")
        }
        return token
    }

    private func versionMatches(_ status: LoomdStatus) -> Bool {
        Self.versionMatches(status, bundle: bundle)
    }

    private static func versionMatches(_ status: LoomdStatus, bundle: LocalRuntimeBundle) -> Bool {
        guard let serve = status.serve else { return false }
        return serve.version == bundle.version && serve.commit == bundle.commit
            && (serve.build ?? 0) == bundle.buildNumber
    }

    private func run(_ executable: URL, _ arguments: [String], _ environment: [String: String],
                     timeout: TimeInterval) async throws -> LocalRuntimeCommandResult {
        try await Self.executeCommand(executable, arguments, environment, runner: runner, timeout: timeout)
    }

    private static func run(_ executable: URL, _ arguments: [String], _ environment: [String: String],
                            runner: any LocalRuntimeCommandRunning,
                            timeout: TimeInterval) async throws -> LocalRuntimeCommandResult {
        try await executeCommand(executable, arguments, environment, runner: runner, timeout: timeout)
    }

    private static func executeCommand(_ executable: URL, _ arguments: [String], _ environment: [String: String],
                                       runner: any LocalRuntimeCommandRunning,
                                       timeout: TimeInterval) async throws -> LocalRuntimeCommandResult {
        do {
            return try await runner.run(executable: executable, arguments: arguments,
                                        environment: environment, timeout: timeout)
        } catch let error as LocalRuntimeError {
            throw error
        } catch {
            throw LocalRuntimeError.commandFailed(command: executable.lastPathComponent,
                                                  status: -1, stderr: error.localizedDescription)
        }
    }
}

// MARK: - Login-shell PATH

public struct LocalShellPathResult: Sendable, Equatable {
    public var ok: Bool
    public var path: String?
    public var segments: [String]
    public var reason: String

    public init(ok: Bool, path: String?, segments: [String], reason: String) {
        self.ok = ok; self.path = path; self.segments = segments; self.reason = reason
    }
}

/// Bounded login-shell PATH extraction. The child sees only the user's shell
/// environment; Argo's own process environment and shell startup files are not
/// modified. A timeout terminates only the owned probe process.
public struct LocalShellPathHydrator: Sendable {
    public static let marker = "__ARGO_SHELL_PATH__"
    private static let ansi = try! NSRegularExpression(pattern: "\u{001B}\\[[0-9;?]*[A-Za-z]")

    private let runner: any LocalRuntimeCommandRunning
    private let timeout: TimeInterval

    public init(runner: any LocalRuntimeCommandRunning, timeout: TimeInterval = 20) {
        self.runner = runner
        self.timeout = timeout
    }

    public func hydrate(baseEnvironment: [String: String]) async -> LocalShellPathResult {
        let shell = baseEnvironment["SHELL"].flatMap { $0.isEmpty ? nil : $0 } ?? "/bin/zsh"
        var env = baseEnvironment
        env["ARGO_SHELL_PATH_PROBE"] = "1"
        let command = "printf '%s' '\(Self.marker)'; printf '%s' \"$PATH\"; printf '%s' '\(Self.marker)'"
        let result: LocalRuntimeCommandResult
        do {
            result = try await runner.run(executable: URL(fileURLWithPath: shell),
                                          arguments: ["-ilc", command], environment: env,
                                          timeout: timeout)
        } catch let error as LocalRuntimeError {
            switch error {
            case .timedOut:
                return LocalShellPathResult(ok: false, path: nil, segments: [], reason: "timeout")
            case .cancelled:
                return LocalShellPathResult(ok: false, path: nil, segments: [], reason: "cancelled")
            default:
                return LocalShellPathResult(ok: false, path: nil, segments: [], reason: "spawn_error")
            }
        } catch {
            return LocalShellPathResult(ok: false, path: nil, segments: [], reason: "spawn_error")
        }
        let combined = result.stdout + "\n" + result.stderr
        let cleaned = Self.ansi.stringByReplacingMatches(in: combined,
                                                         range: NSRange(combined.startIndex..., in: combined),
                                                         withTemplate: "")
        guard let first = cleaned.range(of: Self.marker),
              let second = cleaned.range(of: Self.marker, range: first.upperBound..<cleaned.endIndex) else {
            return LocalShellPathResult(ok: false, path: nil, segments: [], reason: "empty_path")
        }
        let raw = cleaned[first.upperBound..<second.lowerBound].trimmingCharacters(in: .whitespacesAndNewlines)
        var seen = Set<String>()
        let segments = raw.split(separator: ":", omittingEmptySubsequences: true)
            .map { $0.trimmingCharacters(in: .whitespaces) }
            .filter { !$0.isEmpty && seen.insert($0).inserted }
        guard !segments.isEmpty else {
            return LocalShellPathResult(ok: false, path: nil, segments: [], reason: "empty_path")
        }
        return LocalShellPathResult(ok: true, path: segments.joined(separator: ":"),
                                    segments: segments, reason: "none")
    }
}

/// Classifies whether a child command run by `DarwinLocalCommandRunner` should
/// be placed in its own process group so timeout/cancellation can signal `-pid`
/// (reaping hung login-shell rc subprocesses) without ever touching daemonized
/// `serve --daemon` launches.
public enum LocalRuntimeProcessGroupPolicy {
    public static func shouldIsolateProcessGroup(executable: URL, arguments: [String]) -> Bool {
        if arguments.contains("--daemon") { return false }
        if arguments.first == "serve" { return false }
        return true
    }
}

#if canImport(Darwin)
// MARK: - Darwin command runner / hasher

/// Runs one owned child process with a hard timeout. Short-lived probes and
/// login-shell PATH hydration run in an isolated process group so timeout or
/// cancellation signals `-pid` (when `getpgid(pid) == pid`) and prevents hung
/// shell rc subprocesses from surviving as orphans; daemonized `serve --daemon`
/// launches are never group-signalled. stdout/stderr are bounded for diagnostics.
public final class DarwinLocalCommandRunner: LocalRuntimeCommandRunning, @unchecked Sendable {
    public init() {}

    public func run(executable: URL, arguments: [String], environment: [String: String],
                    timeout: TimeInterval) async throws -> LocalRuntimeCommandResult {
        let outPipe = Pipe(), errPipe = Pipe()
        let isolateProcessGroup = LocalRuntimeProcessGroupPolicy.shouldIsolateProcessGroup(
            executable: executable, arguments: arguments)
        let state = CommandRunState(outPipe: outPipe, errPipe: errPipe)
        return try await withTaskCancellationHandler {
            try await withCheckedThrowingContinuation { continuation in
                guard state.install(continuation) else { return }
                state.spawn(executable: executable, arguments: arguments, environment: environment,
                            command: executable.lastPathComponent,
                            isolateProcessGroup: isolateProcessGroup, timeout: timeout)
            }
        } onCancel: {
            state.cancel(command: executable.lastPathComponent)
        }
    }
}

/// One owned child lifecycle. All reads, final drain, source cancellation and
/// handle close happen on one serial queue; cancellation, spawn and terminal
/// completion share the state lock. No readability callback can race the final
/// drain and no wait depends on EOF from a descendant-held FD.
private final class CommandRunState: @unchecked Sendable {
    private struct Stream {
        let source: DispatchSourceRead
        let handle: FileHandle
    }

    private let lock = NSLock()
    private let ioQueue = DispatchQueue(label: "argo.local-command.io")
    private var continuation: CheckedContinuation<LocalRuntimeCommandResult, Error>?
    private var pending: Result<LocalRuntimeCommandResult, Error>?
    private var spawnedPID: pid_t?
    private var isolatedProcessGroup = false
    private var procSource: DispatchSourceProcess?
    private var timer: DispatchWorkItem?
    private var finished = false
    private var out = Data(), err = Data()
    private let outPipe: Pipe
    private let errPipe: Pipe
    private var outStream: Stream?
    private var errStream: Stream?

    init(outPipe: Pipe, errPipe: Pipe) {
        self.outPipe = outPipe
        self.errPipe = errPipe
    }

    /// Returns false when cancellation already supplied a result.
    func install(_ continuation: CheckedContinuation<LocalRuntimeCommandResult, Error>) -> Bool {
        lock.lock()
        if let pending {
            self.pending = nil
            lock.unlock()
            resume(continuation, pending)
            return false
        }
        self.continuation = continuation
        lock.unlock()
        return true
    }

    func spawn(executable: URL, arguments: [String], environment: [String: String],
               command: String, isolateProcessGroup: Bool, timeout: TimeInterval) {
        lock.lock()
        guard !finished else { lock.unlock(); return }
        let outHandle = outPipe.fileHandleForReading
        let errHandle = errPipe.fileHandleForReading
        guard setNonBlocking(outHandle), setNonBlocking(errHandle) else {
            try? outHandle.close()
            try? errHandle.close()
            try? outPipe.fileHandleForWriting.close()
            try? errPipe.fileHandleForWriting.close()
            lock.unlock()
            finish(.failure(LocalRuntimeError.commandFailed(
                command: command, status: -1, stderr: "无法设置本地命令非阻塞管道")))
            return
        }
        let outSource = DispatchSource.makeReadSource(fileDescriptor: outHandle.fileDescriptor,
                                                      queue: ioQueue)
        let errSource = DispatchSource.makeReadSource(fileDescriptor: errHandle.fileDescriptor,
                                                      queue: ioQueue)
        // Close FileHandles exclusively inside libdispatch's cancel handler so the
        // FD is never closed/reused while kqueue still monitors it.
        outSource.setCancelHandler { try? outHandle.close() }
        errSource.setCancelHandler { try? errHandle.close() }
        outSource.setEventHandler { [self] in self.readAvailable(isOut: true) }
        errSource.setEventHandler { [self] in self.readAvailable(isOut: false) }
        outStream = Stream(source: outSource, handle: outHandle)
        errStream = Stream(source: errSource, handle: errHandle)
        outSource.resume(); errSource.resume()

        isolatedProcessGroup = isolateProcessGroup
        let spawnError = spawnProcessLocked(executable: executable, arguments: arguments,
                                            environment: environment,
                                            isolateProcessGroup: isolateProcessGroup)
        try? outPipe.fileHandleForWriting.close()
        try? errPipe.fileHandleForWriting.close()
        if let spawnError {
            lock.unlock()
            finish(.failure(LocalRuntimeError.commandFailed(
                command: command, status: -1, stderr: spawnError)))
            return
        }
        let work = DispatchWorkItem { [weak self] in self?.timedOut(command) }
        timer = work
        lock.unlock()
        DispatchQueue.global().asyncAfter(deadline: .now() + max(0.1, timeout), execute: work)
    }

    /// Spawns one owned child via `posix_spawn`. When `isolateProcessGroup` is
    /// true, places the child in its own process group (`POSIX_SPAWN_SETPGROUP`
    /// with `pgroup = 0`) so `getpgid(pid) == pid`; daemonized `serve --daemon`
    /// launches keep the inherited process group and are never group-signalled.
    /// Must be called with `lock` held.
    private func spawnProcessLocked(executable: URL, arguments: [String],
                                    environment: [String: String],
                                    isolateProcessGroup: Bool) -> String? {
        var actions: posix_spawn_file_actions_t?
        guard posix_spawn_file_actions_init(&actions) == 0 else {
            return "posix_spawn_file_actions_init 失败"
        }
        defer { posix_spawn_file_actions_destroy(&actions) }

        var attr: posix_spawnattr_t?
        guard posix_spawnattr_init(&attr) == 0 else {
            return "posix_spawnattr_init 失败"
        }
        defer { posix_spawnattr_destroy(&attr) }

        let outWriteFD = outPipe.fileHandleForWriting.fileDescriptor
        let errWriteFD = errPipe.fileHandleForWriting.fileDescriptor
        posix_spawn_file_actions_addopen(&actions, STDIN_FILENO, "/dev/null", O_RDONLY, 0)
        if outWriteFD == STDOUT_FILENO {
            posix_spawn_file_actions_addinherit_np(&actions, STDOUT_FILENO)
        } else {
            posix_spawn_file_actions_adddup2(&actions, outWriteFD, STDOUT_FILENO)
        }
        if errWriteFD == STDERR_FILENO {
            posix_spawn_file_actions_addinherit_np(&actions, STDERR_FILENO)
        } else {
            posix_spawn_file_actions_adddup2(&actions, errWriteFD, STDERR_FILENO)
        }
        var flags = Int16(POSIX_SPAWN_CLOEXEC_DEFAULT)
        if isolateProcessGroup {
            flags |= Int16(POSIX_SPAWN_SETPGROUP)
            posix_spawnattr_setpgroup(&attr, 0)
        }
        posix_spawnattr_setflags(&attr, flags)

        var cArgs: [UnsafeMutablePointer<CChar>?] = ([executable.path] + arguments).map { strdup($0) }
        cArgs.append(nil)
        defer { for ptr in cArgs { free(ptr) } }

        var cEnv: [UnsafeMutablePointer<CChar>?] = environment.map { strdup("\($0.key)=\($0.value)") }
        cEnv.append(nil)
        defer { for ptr in cEnv { free(ptr) } }

        var pid: pid_t = 0
        let rc = posix_spawn(&pid, executable.path, &actions, &attr, &cArgs, &cEnv)
        guard rc == 0 else {
            return String(cString: strerror(rc))
        }
        spawnedPID = pid
        let source = DispatchSource.makeProcessSource(identifier: pid, eventMask: .exit, queue: ioQueue)
        source.setEventHandler { [weak self] in self?.handleSpawnedExit(fromExitEvent: true) }
        procSource = source
        source.resume()
        ioQueue.async { [weak self] in self?.handleSpawnedExit(fromExitEvent: false) }
        return nil
    }

    private func handleSpawnedExit(fromExitEvent: Bool) {
        var reapedStatus: Int32?
        var sourceToCancel: DispatchSourceProcess?
        var retryReap = false
        lock.lock()
        if !finished, let pid = spawnedPID {
            if fromExitEvent {
                sourceToCancel = procSource
                procSource = nil
            }
            var wstatus: Int32 = 0
            let got = waitpid(pid, &wstatus, WNOHANG)
            if got == pid {
                spawnedPID = nil
                if sourceToCancel == nil {
                    sourceToCancel = procSource
                    procSource = nil
                }
                reapedStatus = Self.decodeWaitStatus(wstatus)
            } else if got < 0 && errno == ECHILD {
                spawnedPID = nil
                if sourceToCancel == nil {
                    sourceToCancel = procSource
                    procSource = nil
                }
                reapedStatus = -1
            } else if fromExitEvent && (got == 0 || (got < 0 && errno == EINTR)) {
                retryReap = true
            }
        }
        lock.unlock()
        sourceToCancel?.cancel()
        if let status = reapedStatus {
            processExited(status: status)
        } else if retryReap {
            ioQueue.asyncAfter(deadline: .now() + .milliseconds(5)) { [weak self] in
                self?.handleSpawnedExit(fromExitEvent: true)
            }
        }
    }

    private static func decodeWaitStatus(_ status: Int32) -> Int32 {
        let low7 = status & 0x7f
        if low7 == 0 {
            return (status >> 8) & 0xff
        }
        return low7
    }

    private func setNonBlocking(_ handle: FileHandle) -> Bool {
        let fd = handle.fileDescriptor
        let flags = fcntl(fd, F_GETFL)
        guard flags >= 0, fcntl(fd, F_SETFL, flags | O_NONBLOCK) >= 0 else { return false }
        return true
    }

    private var isFinished: Bool {
        lock.lock(); defer { lock.unlock() }
        return finished
    }

    /// Runs only on ioQueue. Cancels one stream and lets its cancel handler close
    /// the FileHandle after libdispatch finishes kevent teardown.
    private func cancelStream(isOut: Bool) {
        let stream: Stream?
        if isOut {
            stream = outStream
            outStream = nil
        } else {
            stream = errStream
            errStream = nil
        }
        guard let stream else { return }
        stream.source.setEventHandler {}
        stream.source.cancel()
    }

    private func cancelAllStreams() {
        cancelStream(isOut: true)
        cancelStream(isOut: false)
    }

    /// Runs only on ioQueue. Reads only currently available bytes (never waits
    /// for EOF), checks the terminal transition after every chunk, and caps one
    /// dispatch to the existing 1 MiB diagnostic budget. A descendant
    /// continuously writing an inherited FD cannot monopolize the serial queue.
    private func readAvailable(isOut: Bool) {
        guard let stream = isOut ? outStream : errStream else { return }
        let handle = stream.handle
        let limit = 1 << 20
        var total = 0
        var buffer = [UInt8](repeating: 0, count: 1 << 16)
        while total < limit {
            if isFinished { return }
            let count = read(handle.fileDescriptor, &buffer, buffer.count)
            if count == 0 {
                cancelStream(isOut: isOut)
                break
            }
            if count < 0 {
                if errno == EINTR { continue }
                if errno != EAGAIN && errno != EWOULDBLOCK {
                    cancelStream(isOut: isOut)
                }
                break
            }
            let data = Data(buffer[0..<count])
            if isOut { appendOut(data) } else { appendErr(data) }
            total += count
        }
    }

    private func processExited(status: Int32) {
        guard !isFinished else { return }
        if outStream != nil { readAvailable(isOut: true) }
        if errStream != nil { readAvailable(isOut: false) }
        cancelAllStreams()
        finish(.success(LocalRuntimeCommandResult(
            exitCode: status, stdout: outString, stderr: errString)))
    }

    private func appendOut(_ data: Data) {
        lock.lock()
        if out.count < 1 << 20 { out.append(data.prefix(1 << 20 - out.count)) }
        lock.unlock()
    }
    private func appendErr(_ data: Data) {
        lock.lock()
        if err.count < 1 << 20 { err.append(data.prefix(1 << 20 - err.count)) }
        lock.unlock()
    }
    private var outString: String {
        lock.lock(); defer { lock.unlock() }
        return String(decoding: out, as: UTF8.self)
    }
    private var errString: String {
        lock.lock(); defer { lock.unlock() }
        return String(decoding: err, as: UTF8.self)
    }

    private func timedOut(_ command: String) {
        finish(.failure(LocalRuntimeError.timedOut(command)), terminate: true)
    }

    func cancel(command: String) {
        finish(.failure(LocalRuntimeError.cancelled(command)), terminate: true)
    }

    func finish(_ result: Result<LocalRuntimeCommandResult, Error>, terminate: Bool = false) {
        lock.lock()
        guard !finished else { lock.unlock(); return }
        finished = true
        let continuation = self.continuation
        self.continuation = nil
        timer?.cancel(); timer = nil
        let pid = self.spawnedPID
        self.spawnedPID = nil
        let isolated = self.isolatedProcessGroup
        let procSource = self.procSource
        self.procSource = nil
        if continuation == nil { pending = result }
        lock.unlock()

        procSource?.cancel()
        if terminate, let pid, pid > 1 {
            let groupOwned = isolated && getpgid(pid) == pid && pid != getpgrp()
            let target: pid_t = groupOwned ? -pid : pid
            _ = kill(target, SIGTERM)
            DispatchQueue.global().asyncAfter(deadline: .now() + 0.5) {
                _ = kill(target, SIGKILL)
                var status: Int32 = 0
                while waitpid(pid, &status, 0) < 0 && errno == EINTR {}
            }
        }
        ioQueue.async { [self] in
            cancelAllStreams()
            if let continuation { resume(continuation, result) }
        }
    }

    private func resume(_ continuation: CheckedContinuation<LocalRuntimeCommandResult, Error>,
                        _ result: Result<LocalRuntimeCommandResult, Error>) {
        switch result {
        case .success(let value): continuation.resume(returning: value)
        case .failure(let error): continuation.resume(throwing: error)
        }
    }
}

public struct DarwinLocalFileHasher: LocalRuntimeFileHashing {
    public init() {}
    public func sha256(_ file: URL) async throws -> String {
        let handle = try FileHandle(forReadingFrom: file)
        defer { try? handle.close() }
        var hash = SHA256()
        while true {
            let data = try handle.read(upToCount: 1 << 20) ?? Data()
            if data.isEmpty { break }
            hash.update(data: data)
        }
        return hash.finalize().map { String(format: "%02x", $0) }.joined()
    }
}
#endif

/// Viewer-side local runtime health cycle. The backend supervisor owns daemon
/// restarts; this state only decides when the viewer stops probing and asks the
/// user to retry. Failures are consecutive; any successful verified probe
/// resets the count, and a manual reconnect starts a fresh generation.
public struct LocalRuntimeWatchState: Equatable, Sendable {
    public enum Event: Equatable, Sendable {
        case live
        case failure(count: Int)
        case exhausted
    }

    public let maxFailures: Int
    public private(set) var failures = 0
    public private(set) var exhausted = false
    public private(set) var generation = 0

    public init(maxFailures: Int = 3) {
        self.maxFailures = max(1, maxFailures)
    }

    @discardableResult
    public mutating func begin() -> Int {
        generation += 1
        failures = 0
        exhausted = false
        return generation
    }

    @discardableResult
    public mutating func manualRetry() -> Int {
        begin()
    }

    public mutating func stop() {
        generation += 1
    }

    public mutating func success(generation: Int) -> Event? {
        guard generation == self.generation, !exhausted else { return nil }
        failures = 0
        return .live
    }

    public mutating func failure(generation: Int) -> Event? {
        guard generation == self.generation, !exhausted else { return nil }
        failures += 1
        if failures >= maxFailures {
            exhausted = true
            return .exhausted
        }
        return .failure(count: failures)
    }

    public func isCurrent(_ generation: Int) -> Bool { generation == self.generation }
}
