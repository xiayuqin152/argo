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

/// App-wide local runtime owner. It can start/reuse the verified local loomd
/// but it NEVER stops the daemon, supervisor or ptyd on window close/app quit.
@MainActor
final class LocalRuntimeCenter {
    static let shared = LocalRuntimeCenter()

    private let fileManager = FileManager.default
    private let runner = DarwinLocalCommandRunner()
    private let hasher = DarwinLocalFileHasher()
    private var hydration: Task<LocalShellPathResult, Never>?
    private var bundleTask: Task<LocalRuntimeBundle, Error>?
    private var startTask: Task<LocalRuntimeEndpoint, Error>?

    private init() {}

    private var resources: URL? { Bundle.main.resourceURL }

    private var runtimePaths: LocalRuntimePaths {
        LocalRuntimePaths.applicationSupport(fileManager: fileManager)
    }

    func start(hostID: UUID, preferredPort: Int?,
               confirmUpgrade: (@Sendable (String) async -> Bool)? = nil,
               progress: @escaping @MainActor (String) -> Void,
               pathWarning: @escaping @MainActor (String) -> Void = { _ in }) async throws -> LocalRuntimeEndpoint {
        if let startTask { return try await startTask.value }
        let task = Task { @MainActor in
            let bundle = try await loadBundle()
            let hydrated = await hydratedEnvironment(progress: progress)
            if let warning = hydrated.warning { pathWarning(warning) }
            let environment = hydrated.environment
            let excluded = HostStore.shared.ports(except: hostID)
            let starter = LocalRuntimeStarter(
                paths: runtimePaths,
                bundle: bundle,
                runner: runner,
                healthProbe: { port, token in
                    await Health.probe(port: port, token: token)?.info
                },
                excludedPorts: excluded)
            return try await starter.start(preferredPort: preferredPort, baseEnvironment: environment,
                                           confirmUpgrade: confirmUpgrade) { text in
                Task { @MainActor in progress(text) }
            }
        }
        startTask = task
        defer { startTask = nil }
        return try await task.value
    }

    /// Read-only viewer health probe. Backend status is verified before any
    /// token/HTTP use; it never starts or stops the daemon.
    func probe(port: Int? = nil) async throws -> LocalRuntimeEndpoint {
        let bundle = try await loadBundle()
        let hydrated = await hydratedEnvironment(progress: { _ in })
        let starter = LocalRuntimeStarter(
            paths: runtimePaths, bundle: bundle, runner: runner,
            healthProbe: { p, token in await Health.probe(port: p, token: token)?.info })
        return try await starter.probe(port: port, baseEnvironment: hydrated.environment)
    }

    private func loadBundle() async throws -> LocalRuntimeBundle {
        if let bundleTask { return try await bundleTask.value }
        guard let arch = Arch.current else {
            throw LocalRuntimeError.manifest("无法确定当前 Mac 架构")
        }
        let resources = self.resources
        let hasher = self.hasher
        let task = Task.detached(priority: .userInitiated) {
            try await LocalRuntimeBundle.load(resources: resources, arch: arch, hasher: hasher)
        }
        bundleTask = task
        do { return try await task.value }
        catch {
            bundleTask = nil
            throw error
        }
    }

    private func hydratedEnvironment(progress: @escaping @MainActor (String) -> Void)
        async -> (environment: [String: String], warning: String?) {
        var env = ProcessInfo.processInfo.environment
        if let path = resources?.appendingPathComponent("device-tools/platform-tools/adb").path {
            env["LOOM_BUNDLED_ADB"] = path
        }
        let result: LocalShellPathResult
        if let hydration {
            result = await hydration.value
        } else {
            progress("正在读取登录 shell 的环境…")
            let task = Task.detached(priority: .userInitiated) {
                await LocalShellPathHydrator(runner: DarwinLocalCommandRunner()).hydrate(baseEnvironment: env)
            }
            hydration = task
            result = await task.value
            if !result.ok { hydration = nil }
        }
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
