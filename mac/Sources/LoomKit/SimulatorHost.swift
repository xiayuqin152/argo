import Foundation

/// One Mac-wide registry: a Simulator belongs to exactly one paired connection
/// and workspace. No operation here opens Simulator.app, shuts down, or erases.
public actor SimulatorHost {
    public typealias Command = @Sendable (String, [String], TimeInterval) async throws -> Data
    private struct Binding: Sendable {
        let id: String
        let scope: String
        let owner: String
        let workspace: String
        let device: SimulatorDevice
        let bootedByArgo: Bool
        let toolchain: SimulatorToolchain
        var json: [String: Any] {
            ["id": id, "workspace": workspace, "device": device.json, "state": "ready", "bootedByArgo": bootedByArgo]
        }
    }
    private struct Pending {
        let id: String
        let udid: String
        let task: Task<Binding, Error>
        let waiters: SimulatorConnectWaiters
        init(id: String, udid: String, task: Task<Binding, Error>) {
            self.id = id; self.udid = udid; self.task = task
            self.waiters = SimulatorConnectWaiters { task.cancel() }
        }
    }
    private let command: Command
    private let developerDirectoryOverride: @Sendable () -> String?
    private let registeredXcode: @Sendable () async -> String?
    private let input: any SimulatorInputDriver
    private let runtimeID = UUID().uuidString
    private var bindings: [String: Binding] = [:]
    private var pending: [String: Pending] = [:]
    private var reservations: [String: String] = [:] // UDID → scope
    private var jobs: [String: Task<Void, Error>] = [:] // cancel + drain before releasing a device
    private var detaching: Set<String> = [] // session IDs currently draining/releasing

    public init(command: @escaping Command = { p, a, t in try await SimulatorHost.execute(p, a, t) },
                developerDirectoryOverride: @escaping @Sendable () -> String? = { ProcessInfo.processInfo.environment["DEVELOPER_DIR"] },
                registeredXcode: @escaping @Sendable () async -> String? = { nil }, input: any SimulatorInputDriver) {
        self.command = command; self.input = input
        self.developerDirectoryOverride = developerDirectoryOverride; self.registeredXcode = registeredXcode
    }

    public func request(owner: String, op: String, args: [String: Any], filePolicy: MacCapFilePolicy? = nil) async throws -> [String: Any] {
        do { return try await performRequest(owner: owner, op: op, args: args, filePolicy: filePolicy) }
        catch let failure as SimulatorToolchainFailure { throw failure.error }
        catch let failure as SimulatorCommandFailure { throw MacCapError(.failed, failure.localizedDescription) }
    }

    private func performRequest(owner: String, op: String, args: [String: Any], filePolicy: MacCapFilePolicy?) async throws -> [String: Any] {
        guard let ws = args["workspace"] as? String, SimulatorProtocol.workspace(ws) else { throw MacCapError.usage("工作区标识无效") }
        let scope = owner + "\0" + ws
        var allowed: Set<String> = ["workspace"]
        switch op {
        case "devices", "status": break
        case "connect": allowed.formUnion(["udid", "session"])
        case "disconnect", "screenshot": allowed.insert("session")
        case "install": allowed.formUnion(["session", "path"])
        case "launch": allowed.formUnion(["session", "bundleId"])
        case "input": _ = try SimulatorInput(args); allowed = Set(args.keys)
        default: throw MacCapError.usage("不支持的模拟器操作")
        }
        guard Set(args.keys).isSubset(of: allowed) else { throw MacCapError.usage("模拟器操作含有未知参数") }
        switch op {
        case "devices": return try await devices()
        case "status":
            return ["available": true, "runtimeID": runtimeID, "session": bindings[scope]?.json ?? (NSNull() as Any), "connecting": pending[scope] != nil]
        case "connect":
            guard let udid = args["udid"] as? String, SimulatorProtocol.uuid(udid) else { throw MacCapError.usage("请使用完整的 Simulator UDID") }
            let requestID = args["session"] as? String ?? UUID().uuidString
            guard SimulatorProtocol.uuid(requestID) else { throw MacCapError.usage("连接请求标识无效") }
            return try await connect(owner: owner, ws: ws, scope: scope, udid: udid.uppercased(), requestID: requestID)
        default: break
        }
        if op == "disconnect", let token = args["session"] as? String, let job = pending[scope], job.id == token {
            pending[scope] = nil
            detaching.insert(token)
            defer { detaching.remove(token) }
            job.task.cancel()
            _ = await job.task.result
            await input.release(session: token)
            if reservations[job.udid] == scope { reservations[job.udid] = nil }
            return ["disconnected": true]
        }
        guard let token = args["session"] as? String, SimulatorProtocol.uuid(token),
              let bound = bindings[scope], bound.id == token else { throw MacCapError(.notFound, "此工作区的模拟器连接已失效，请重新连接；未发送操作") }
        if op == "disconnect" { await detach(bound); return ["disconnected": true] }
        // Verify it is still this user's default-set Simulator before every
        // action. A deleted/recreated device or external shutdown is explicit.
        let (devices, toolchain) = try await inventory(toolchain: bound.toolchain)
        guard let device = devices.first(where: { $0.udid == bound.device.udid }), device.available, device.state == "Booted" else {
            throw MacCapError(.unavailable, "模拟器已关闭或不可用，请刷新设备并重新连接；未发送操作")
        }
        guard bindings[scope]?.id == token else { throw MacCapError(.aborted, "模拟器连接已切换；未发送操作") }
        try Task.checkCancellation()
        if op == "screenshot" {
            let data = try await toolchain.run(["simctl", "io", device.udid, "screenshot", "--type=png", "-"], 30)
            guard bindings[scope]?.id == token else { throw MacCapError(.aborted, "模拟器连接已切换，已丢弃旧画面") }
            return try SimulatorProtocol.frame(data, session: token, udid: device.udid)
        }
        guard jobs[token] == nil else { throw MacCapError(.unavailable, "模拟器上一项操作尚未完成，请稍后重试") }
        var appID: String?
        let work: Task<Void, Error>
        let input = self.input
        switch op {
        case "input":
            let event = try SimulatorInput(args)
            if event == .button("home") {
                // Upstream uses SpringBoard launch for a single home press:
                // Xcode 26 drops the legacy home HID event on Face ID devices.
                work = Task { try Task.checkCancellation(); _ = try await toolchain.run(["simctl", "launch", device.udid, "com.apple.springboard"], 30) }
            } else {
                work = Task { try Task.checkCancellation(); try await input.send(session: token, udid: device.udid, input: event) }
            }
        case "launch":
            guard let id = args["bundleId"] as? String, SimulatorProtocol.bundleID(id) else { throw MacCapError.usage("App 标识无效") }
            work = Task { try Task.checkCancellation(); _ = try await toolchain.run(["simctl", "launch", device.udid, id], 45) }
        case "install":
            guard let raw = args["path"] as? String, let filePolicy else { throw MacCapError(.denied, "安装需要授权 Mac 上 .app 所在的文件夹") }
            let path = try filePolicy.resolve(raw)
            appID = try SimulatorApp.validate(path, policy: filePolicy)
            work = Task { try Task.checkCancellation(); _ = try await toolchain.run(["simctl", "install", device.udid, path], 120) }
        default: throw MacCapError.usage("不支持的模拟器操作")
        }
        jobs[token] = work
        defer { if jobs[token] == work { jobs[token] = nil } }
        try await withTaskCancellationHandler { try await work.value } onCancel: { work.cancel() }
        guard bindings[scope]?.id == token else { throw MacCapError(.aborted, "模拟器连接已结束") }
        var result: [String: Any] = ["ok": true, "session": token, "udid": device.udid]
        if let appID { result["bundleId"] = appID }
        return result
    }

    private func inventory(toolchain: SimulatorToolchain? = nil) async throws -> ([SimulatorDevice], SimulatorToolchain) {
        let selected: SimulatorToolchain
        if let toolchain { selected = toolchain }
        else { selected = try await SimulatorToolchain.discover(command: command, override: developerDirectoryOverride(), registeredXcode: registeredXcode) }
        let data: Data
        do { data = try await selected.run(["simctl", "list", "--json"], 30) }
        catch { throw await selected.diagnose(error, code: "simulator_enumeration_failed", stage: "enumeration", message: "simctl 设备枚举失败，请检查当前 Mac 的 CoreSimulator 状态后刷新。") }
        do { return (try SimulatorProtocol.inventory(data), selected) }
        catch { throw SimulatorToolchainFailure("simulator_inventory_invalid", "parsing", "无法解析 simctl 返回的设备清单。", error) }
    }

    private func devices() async throws -> [String: Any] {
        do {
            let (list, _) = try await inventory()
            let available = list.contains { $0.available }
            let message = available ? "选择设备后连接。模拟器运行在当前配对的 Mac 上。" : list.isEmpty
                ? "没有 iOS 模拟器。请在 Mac 的 Xcode 设置 → Components（或 Platforms）安装 iOS runtime，再在 Window → Devices and Simulators 添加设备。"
                : "iOS 设备不可用。请在 Mac 的 Xcode 设置中检查 iOS runtime，刷新后重试。"
            return ["available": available, "runtimeID": runtimeID, "devices": list.map(\.json), "message": message,
                    "code": available ? "ready" : list.isEmpty ? "runtime_or_device_missing" : "device_unavailable"]
        } catch let failure as SimulatorToolchainFailure {
            return ["available": false, "devices": [], "code": failure.code, "stage": failure.stage,
                    "causeCode": failure.error.code.rawValue, "runtimeID": runtimeID, "message": failure.error.message]
        }
    }

    private func connect(owner: String, ws: String, scope: String, udid: String, requestID: String) async throws -> [String: Any] {
        if let job = pending[scope] {
            guard job.udid == udid else { throw MacCapError(.unavailable, "此工作区正在连接另一台模拟器，请等连接结束") }
            return try await finish(job, scope: scope)
        }
        let (list, toolchain) = try await inventory(toolchain: bindings[scope]?.toolchain)
        try Task.checkCancellation()
        guard let device = list.first(where: { $0.udid == udid }), device.available else { throw MacCapError(.notFound, "所选 iOS 模拟器不存在或 runtime 不可用，请在 Xcode 中检查后刷新") }
        // Recheck after the inventory await: concurrent connect requests share
        // one boot/input preparation, including requests from another page.
        if let job = pending[scope] {
            guard job.udid == udid else { throw MacCapError(.unavailable, "此工作区正在连接另一台模拟器") }
            return try await finish(job, scope: scope)
        }
        if let bound = bindings[scope] {
            if bound.device.udid == udid && device.state == "Booted" { return ["session": bound.json, "reused": true, "runtimeID": runtimeID] }
            throw MacCapError(.unavailable, "请先断开当前模拟器，再选择另一台设备")
        }
        guard !bindings.values.contains(where: { $0.id == requestID }),
              !pending.values.contains(where: { $0.id == requestID }),
              !detaching.contains(requestID) else {
            throw MacCapError.usage("连接请求标识已被使用，请重新连接")
        }
        if let other = reservations[udid] {
            if other == scope { throw MacCapError(.unavailable, "此模拟器正在断开连接，请稍后重试") }
            throw MacCapError(.denied, "此模拟器已被另一个工作区连接，请选择其他设备或先在原工作区断开")
        }
        guard device.state == "Booted" || device.state == "Shutdown" else { throw MacCapError(.unavailable, "模拟器当前状态为 \(device.state)，请等设备操作结束后重试") }
        let id = requestID, input = self.input
        reservations[udid] = scope
        let work = Task<Binding, Error> {
            if device.state == "Shutdown" { _ = try await toolchain.run(["simctl", "boot", udid], 45) }
            // Boot was requested above. Xcode 27 can hang when bootstatus -b
            // tries to boot it again (serve-sim src/simctl.ts documents this).
            _ = try await toolchain.run(["simctl", "bootstatus", udid], 180)
            try Task.checkCancellation()
            try await input.prepare(session: id, udid: udid, developerDir: toolchain.developerDir)
            // A successful boot with a broken framebuffer is a failed attach.
            let png = try await toolchain.run(["simctl", "io", udid, "screenshot", "--type=png", "-"], 30)
            _ = try SimulatorProtocol.frame(png, session: id, udid: udid)
            try Task.checkCancellation()
            let ready = SimulatorDevice(udid: device.udid, name: device.name, runtime: device.runtime, version: device.version, state: "Booted", available: true, reason: "")
            return Binding(id: id, scope: scope, owner: owner, workspace: ws, device: ready, bootedByArgo: device.state == "Shutdown", toolchain: toolchain)
        }
        let job = Pending(id: id, udid: udid, task: work)
        pending[scope] = job
        return try await finish(job, scope: scope)
    }

    private func finish(_ job: Pending, scope: String) async throws -> [String: Any] {
        let waiter = job.waiters.add()
        defer { waiter.finish(cancelled: false) }
        do {
            let bound = try await withTaskCancellationHandler { try await job.task.value } onCancel: { waiter.finish(cancelled: true) }
            try Task.checkCancellation()
            if bindings[scope]?.id == job.id { return ["session": bound.json, "reused": true, "runtimeID": runtimeID] }
            guard pending[scope]?.id == job.id else { throw MacCapError(.aborted, "连接期间 Mac 通道已结束，请重新连接") }
            pending[scope] = nil; bindings[scope] = bound
            return ["session": bound.json, "reused": false, "runtimeID": runtimeID]
        } catch {
            // Cancellation can arrive after the handler exits. Remove this
            // waiter once and use ownership, including any published binding.
            let hasOtherWaiters = waiter.finish(cancelled: Task.isCancelled)
            if bindings[scope]?.id == job.id || (Task.isCancelled && hasOtherWaiters) { throw error }
            if pending[scope]?.id == job.id {
                pending[scope] = nil
                detaching.insert(job.id)
                defer { detaching.remove(job.id) }
                await input.release(session: job.id)
                if reservations[job.udid] == scope { reservations[job.udid] = nil }
            }
            throw error
        }
    }

    private func detach(_ binding: Binding) async {
        guard bindings[binding.scope]?.id == binding.id else { return }
        bindings[binding.scope] = nil
        await drainAndRelease(binding)
    }

    private func drainAndRelease(_ binding: Binding) async {
        detaching.insert(binding.id)
        defer { detaching.remove(binding.id) }
        if let work = jobs.removeValue(forKey: binding.id) {
            work.cancel()
            _ = await work.result
        }
        await input.release(session: binding.id)
        if reservations[binding.device.udid] == binding.scope {
            reservations[binding.device.udid] = nil
        }
    }

    public func abort(owner: String) async {
        let prefix = owner + "\0"
        let pendingJobs = pending.filter { $0.key.hasPrefix(prefix) }
        for (scope, job) in pendingJobs {
            pending[scope] = nil
            detaching.insert(job.id)
            job.task.cancel()
        }
        let activeBindings = bindings.values.filter { $0.owner == owner }
        for bound in activeBindings {
            bindings[bound.scope] = nil
            detaching.insert(bound.id)
            jobs[bound.id]?.cancel()
        }
        for (scope, job) in pendingJobs {
            defer { detaching.remove(job.id) }
            _ = await job.task.result
            await input.release(session: job.id)
            if reservations[job.udid] == scope { reservations[job.udid] = nil }
        }
        for bound in activeBindings {
            await drainAndRelease(bound)
        }
    }

    public static func execute(_ path: String, _ args: [String], _ timeout: TimeInterval) async throws -> Data {
        let output = SimulatorCommandOutput()
        let process = MacCapProcess()
        let status = try await process.run(path: path, args: args, timeout: timeout) { stream, data in try output.append(stream, data) }
        let (stdout, stderr) = output.value()
        guard status == 0 else { throw SimulatorCommandFailure(path: path, args: args, status: status, stderr: String(decoding: stderr, as: UTF8.self)) }
        return stdout
    }
}

private final class SimulatorConnectWaiters: @unchecked Sendable {
    private let lock = NSLock()
    private var count = 0
    private let cancel: @Sendable () -> Void
    init(cancel: @escaping @Sendable () -> Void) { self.cancel = cancel }
    func add() -> SimulatorConnectWaiter {
        lock.lock(); count += 1; lock.unlock()
        return SimulatorConnectWaiter { cancelled in self.remove(cancelled: cancelled) }
    }
    private func remove(cancelled: Bool) -> Bool {
        lock.lock(); count -= 1
        let hasOtherWaiters = count > 0
        lock.unlock()
        if cancelled && !hasOtherWaiters { cancel() }
        return hasOtherWaiters
    }
}

private final class SimulatorConnectWaiter: @unchecked Sendable {
    private let lock = NSLock()
    private var remainingWaiters: Bool?
    private let completion: @Sendable (Bool) -> Bool
    init(completion: @escaping @Sendable (Bool) -> Bool) { self.completion = completion }
    @discardableResult func finish(cancelled: Bool) -> Bool {
        lock.lock(); defer { lock.unlock() }
        if let remainingWaiters { return remainingWaiters }
        let remainingWaiters = completion(cancelled)
        self.remainingWaiters = remainingWaiters
        return remainingWaiters
    }
}

private final class SimulatorCommandOutput: @unchecked Sendable {
    private let lock = NSLock()
    private var stdout = Data(), stderr = Data()
    func append(_ stream: String, _ data: Data) throws {
        lock.lock(); defer { lock.unlock() }
        guard stdout.count + stderr.count + data.count <= 10 << 20 else { throw MacCapError(.tooLarge, "模拟器命令输出超过 10 MiB") }
        if stream == "stdout" { stdout.append(data) } else { stderr.append(data) }
    }
    func value() -> (Data, Data) { lock.lock(); defer { lock.unlock() }; return (stdout, stderr) }
}

public enum SimulatorApp {
    public static func validate(_ path: String, policy: MacCapFilePolicy) throws -> String {
        guard path.hasSuffix(".app") else { throw MacCapError.usage("请选择 Mac 上已有的 .app 文件夹") }
        let bundleRoot = try policy.resolve(path)
        let url = URL(fileURLWithPath: bundleRoot)
        let infoPath = try policy.resolve(url.appendingPathComponent("Info.plist").path)
        let info = try PropertyListSerialization.propertyList(from: Data(contentsOf: URL(fileURLWithPath: infoPath)), format: nil) as? [String: Any]
        guard let info, let id = info["CFBundleIdentifier"] as? String, SimulatorProtocol.bundleID(id),
              (info["CFBundleSupportedPlatforms"] as? [String])?.contains("iPhoneSimulator") == true else { throw MacCapError.usage("请选择为 iOS Simulator 编译的 .app（不是 iPhone 真机包）") }
        // Follow every member through the same authorized-root / credential
        // policy. A symlink in an app must not expose a private Mac file.
        var readError: Error?
        guard let entries = FileManager.default.enumerator(at: url, includingPropertiesForKeys: [.isSymbolicLinkKey], options: [], errorHandler: { _, error in readError = error; return false }) else { throw MacCapError(.notFound, "无法读取 .app 文件夹") }
        var count = 0
        for case let file as URL in entries {
            count += 1
            guard count <= 100_000 else { throw MacCapError(.tooLarge, ".app 文件过多") }
            let resolved = try policy.resolve(file.path)
            guard resolved.hasPrefix(bundleRoot + "/") else { throw MacCapError(.denied, ".app 含有指向包外的链接：\(file.lastPathComponent)") }
        }
        if let readError { throw MacCapError(.failed, "读取 .app 失败：\(readError.localizedDescription)") }
        return id
    }
}
