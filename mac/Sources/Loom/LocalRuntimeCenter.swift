import Foundation
import LoomKit

/// Gateway-only port channels have no local equivalent; they fail explicitly.
/// Every non-channel Mac capability (clipboard, files, AX, browser copy) keeps
/// using the same local HTTP/WS harness.
struct LocalGatewayChannels: MacCapChannelTransport {
    /// Gateway-only channels do not exist locally, but the host connection
    /// still expects one initial empty snapshot after it opens.
    func observeChannelStats(_ observe: (@Sendable ([MacCapChannelStats]) -> Void)?) {
        if let observe { DispatchQueue.main.async { observe([]) } }
    }
    func setPairRecordAuthorizer(_ authorize: @escaping @Sendable (String) async throws -> Void) {}
    func openChannel(_ spec: MacCapChannelSpec) async throws -> MacCapChannelSpec {
        throw MacCapError(.failed, "本地运行模式不支持网关端口通道转发（\(spec.name)）；其他 Mac 能力不受影响")
    }
    func closeChannel(_ name: String) {}
    func closeChannels() {}
}

private final class LocalPortReservation: @unchecked Sendable {
    private let lock = NSLock()
    private var current: ArgoLocalPorts.Reservation?

    func reserve(preferred: Int, owner: ArgoLocalPorts.Owner, excluding: Set<Int>) -> Int {
        release()
        guard let res = ArgoLocalPorts.shared.reserve(preferred: preferred, owner: owner, excluding: excluding) else {
            return 0
        }
        lock.lock()
        current = res
        lock.unlock()
        return res.port
    }

    func reserveExact(_ port: Int, owner: ArgoLocalPorts.Owner, excluding: Set<Int>) -> Bool {
        release()
        guard let res = ArgoLocalPorts.shared.reserveExact(port, owner: owner, excluding: excluding) else {
            return false
        }
        lock.lock()
        current = res
        lock.unlock()
        return true
    }

    func release() {
        lock.lock()
        let prev = current
        current = nil
        lock.unlock()
        if let prev { ArgoLocalPorts.shared.releaseReservation(prev.port, token: prev.token) }
    }
}

/// App-wide local runtime owner. It can start/reuse the verified local loomd
/// but it NEVER stops the daemon, supervisor or ptyd on window close/app quit.
@MainActor
final class LocalRuntimeCenter {
    static let shared = LocalRuntimeCenter()

    private struct PrewarmOutcome: Sendable {
        let probe: LocalRuntimeStarter.WarmProbeResult
        let hydration: Task<LocalShellPathResult, Never>?
    }

    private let fileManager = FileManager.default
    private let runner = DarwinLocalCommandRunner()
    private let hasher = DarwinLocalFileHasher()
    private var hydration: Task<LocalShellPathResult, Never>?
    private var bundleTask: Task<LocalRuntimeBundle, Error>?
    private var prewarmTask: Task<PrewarmOutcome, Never>?
    private var startTask: Task<LocalRuntimeEndpoint, Error>?
    private var verifiedProbe: LocalRuntimeVerifiedProbe?

    private init() {}

    private var resources: URL? { Bundle.main.resourceURL }

    private var runtimePaths: LocalRuntimePaths {
        LocalRuntimePaths.applicationSupport(fileManager: fileManager)
    }

    private func baseEnvironment() -> [String: String] {
        var env = ProcessInfo.processInfo.environment
        if let path = resources?.appendingPathComponent("device-tools/platform-tools/adb").path {
            env["LOOM_BUNDLED_ADB"] = path
        }
        return env
    }

    private func ensureBundleTask() -> Task<LocalRuntimeBundle, Error>? {
        if let bundleTask { return bundleTask }
        guard let arch = Arch.current else { return nil }
        let resources = self.resources
        let task = Task.detached(priority: .userInitiated) {
            try LocalRuntimeBundle.loadManifest(resources: resources, arch: arch)
        }
        bundleTask = task
        return task
    }

    /// Read-only launch prewarm: loads the local manifest and probes whether
    /// an existing local daemon is ready for reuse, starting login-shell PATH
    /// hydration early only when a daemon start is likely needed.
    func prewarm() {
        guard prewarmTask == nil, startTask == nil else { return }
        guard let bundleTask = ensureBundleTask() else { return }
        let paths = runtimePaths
        let runner = self.runner
        let env = baseEnvironment()
        prewarmTask = Task.detached(priority: .userInitiated) {
            guard let bundle = try? await bundleTask.value else {
                return PrewarmOutcome(probe: .needsStart(likelyNeedsDaemonStart: false), hydration: nil)
            }
            let probe = await LocalRuntimeStarter.probeWarm(
                paths: paths,
                bundle: bundle,
                runner: runner,
                healthProbe: { port, token in
                    await Health.probe(port: port, token: token)?.info
                },
                baseEnvironment: env)
            let hydration: Task<LocalShellPathResult, Never>?
            if case .needsStart(true) = probe {
                hydration = Task.detached(priority: .userInitiated) {
                    await LocalShellPathHydrator(runner: DarwinLocalCommandRunner()).hydrate(baseEnvironment: env)
                }
            } else {
                hydration = nil
            }
            return PrewarmOutcome(probe: probe, hydration: hydration)
        }
    }

    func start(hostID: UUID, preferredPort: Int?,
               confirmUpgrade: (@Sendable (String) async -> Bool)? = nil,
               progress: @escaping @MainActor (String) -> Void,
               pathWarning: @escaping @MainActor (String) -> Void = { _ in }) async throws -> LocalRuntimeEndpoint {
        if let startTask { return try await startTask.value }
        let prewarm = prewarmTask
        prewarmTask = nil
        let task = Task { @MainActor in
            if let prewarm {
                let outcome = await prewarm.value
                if hydration == nil, let prewarmedHydration = outcome.hydration {
                    hydration = prewarmedHydration
                }
                if case .ready(let endpoint) = outcome.probe {
                    if !HostStore.shared.setPorts(local: endpoint.port, socks: 0, for: hostID) {
                        HostStore.shared.reconcileLocalPort(endpoint.port, for: hostID)
                    }
                    return endpoint
                }
            }
            let bundle = try await loadBundle()
            let baseEnv = baseEnvironment()
            let excluded = HostStore.shared.ports(except: hostID)
            let excludedSet = Set(excluded)
            let hostName = HostStore.shared.host(hostID)?.displayName ?? "本地"
            let reservation = LocalPortReservation()
            defer { reservation.release() }
            let starter = LocalRuntimeStarter(
                paths: runtimePaths,
                bundle: bundle,
                runner: runner,
                healthProbe: { port, token in
                    await Health.probe(port: port, token: token)?.info
                },
                excludedPorts: excluded,
                portChooser: { preferred in
                    reservation.reserve(
                        preferred: preferred ?? 0,
                        owner: .init(host: hostID, hostName: hostName, service: "本地运行时 Argo"),
                        excluding: excludedSet
                    )
                },
                portReserver: { port in
                    reservation.reserveExact(
                        port,
                        owner: .init(host: hostID, hostName: hostName, service: "本地运行时 Argo"),
                        excluding: excludedSet
                    )
                },
                hasher: hasher)
            let endpoint = try await starter.start(
                preferredPort: preferredPort,
                baseEnvironment: baseEnv,
                confirmUpgrade: confirmUpgrade,
                resolveStartEnvironment: { [weak self] in
                    guard let self else { return baseEnv }
                    return await self.resolveHydratedEnvironment(progress: progress, pathWarning: pathWarning)
                }
            ) { text in
                Task { @MainActor in progress(text) }
            }
            if !HostStore.shared.setPorts(local: endpoint.port, socks: 0, for: hostID) {
                HostStore.shared.reconcileLocalPort(endpoint.port, for: hostID)
            }
            return endpoint
        }
        startTask = task
        defer { startTask = nil }
        let endpoint = try await task.value
        recordVerified(endpoint)
        return endpoint
    }

    /// Read-only viewer health probe. Uses the in-process steady-state check
    /// when the previously verified OS process incarnation, token, and health
    /// still match; falls back to full `argo status --json` on any change.
    func probe(port: Int? = nil) async throws -> LocalRuntimeEndpoint {
        let cached = verifiedProbe
        do {
            let outcome = try await LocalRuntimeStarter.probeSteadyState(
                cached: cached,
                paths: runtimePaths,
                runner: runner,
                healthProbe: { p, token in await Health.probe(port: p, token: token)?.info },
                port: port,
                baseEnvironment: baseEnvironment())
            verifiedProbe = outcome.verified
            return outcome.endpoint
        } catch {
            verifiedProbe = nil
            throw error
        }
    }

    private func recordVerified(_ endpoint: LocalRuntimeEndpoint) {
        if let pid = endpoint.status.serve?.pid,
           let incarnation = LocalRuntimeProcessIncarnation.current(pid: pid) {
            verifiedProbe = LocalRuntimeVerifiedProbe(endpoint: endpoint, incarnation: incarnation)
        } else {
            verifiedProbe = nil
        }
    }

    private func loadBundle() async throws -> LocalRuntimeBundle {
        guard let task = ensureBundleTask() else {
            throw LocalRuntimeError.manifest("无法确定当前 Mac 架构")
        }
        do { return try await task.value }
        catch {
            bundleTask = nil
            throw error
        }
    }

    private func resolveHydratedEnvironment(
        progress: @escaping @MainActor (String) -> Void,
        pathWarning: @escaping @MainActor (String) -> Void
    ) async -> [String: String] {
        let hydrated = await hydratedEnvironment(progress: progress)
        if let warning = hydrated.warning { pathWarning(warning) }
        return hydrated.environment
    }

    private func hydratedEnvironment(progress: @escaping @MainActor (String) -> Void)
        async -> (environment: [String: String], warning: String?) {
        var env = baseEnvironment()
        let result: LocalShellPathResult
        if let hydration {
            progress("正在读取登录 shell 的环境…")
            result = await hydration.value
        } else {
            progress("正在读取登录 shell 的环境…")
            let base = env
            let task = Task.detached(priority: .userInitiated) {
                await LocalShellPathHydrator(runner: DarwinLocalCommandRunner()).hydrate(baseEnvironment: base)
            }
            hydration = task
            result = await task.value
        }
        if !result.ok { hydration = nil }
        guard result.ok, let path = result.path, !path.isEmpty else {
            return (env, Self.pathWarning(for: result))
        }
        env["PATH"] = path
        return (env, nil)
    }

    private static func pathWarning(for result: LocalShellPathResult) -> String {
        let detail: String
        switch result.reason {
        case "timeout":
            detail = "登录 shell 初始化超过 20 秒，已终止本次 PATH 探测。"
        case "spawn_error":
            detail = "无法启动登录 shell。"
        case "cancelled":
            detail = "登录 shell PATH 探测被取消。"
        case "empty_path":
            detail = "登录 shell 没有返回有效 PATH。"
        default:
            detail = "登录 shell PATH 探测失败。"
        }
        return "无法读取登录 shell 的 PATH：\(detail) 已使用 Argo 启动环境 PATH；Agent/CLI 发现可能不完整。普通终端、编辑器和浏览器仍可使用。"
    }
}
