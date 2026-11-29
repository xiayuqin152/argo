import Foundation

/// A selection belongs to this Simulator connection, never to xcode-select.
struct SimulatorToolchain: Sendable {
    let developerDir: String
    let command: SimulatorHost.Command

    func run(_ args: [String], _ timeout: TimeInterval) async throws -> Data {
        try await command("/usr/bin/env", ["DEVELOPER_DIR=" + developerDir, "/usr/bin/xcrun"] + args, timeout)
    }

    static func discover(command: @escaping SimulatorHost.Command, override: String?,
                         registeredXcode: @Sendable () async -> String?) async throws -> Self {
        if let override {
            guard override.hasPrefix("/"), !override.contains("\0") else {
                throw SimulatorToolchainFailure("developer_dir_invalid", "discovery", "DEVELOPER_DIR 无效：\(override)。请指定完整 Xcode.app 或 Contents/Developer 的绝对路径。", MacCapError(.unavailable, "DEVELOPER_DIR 必须是绝对路径"))
            }
            do { return try await find(command: command, developerDir: override) }
            catch {
                if interrupted(error) { throw SimulatorToolchainFailure("toolchain_discovery_failed", "discovery", "查找显式 DEVELOPER_DIR=\(override) 的 simctl 失败。", error) }
                throw await Self(developerDir: override, command: command).diagnose(error, code: "developer_dir_invalid", stage: "discovery", message: "无法使用显式 DEVELOPER_DIR=\(override)。请检查此 Xcode 路径后刷新。")
            }
        }
        do { return try await find(command: command, developerDir: nil) }
        catch {
            let original = error
            if interrupted(error) { throw SimulatorToolchainFailure("toolchain_discovery_failed", "discovery", "查找 simctl 失败。", error) }
            let selected: String
            do {
                selected = String(decoding: try await command("/usr/bin/xcode-select", ["-p"], 15), as: UTF8.self).trimmingCharacters(in: .whitespacesAndNewlines)
                guard selected.hasPrefix("/") else { throw MacCapError(.failed, "xcode-select 返回的开发目录无效：\(selected)") }
            } catch {
                throw SimulatorToolchainFailure("toolchain_discovery_failed", "discovery", "无法确定当前 Xcode 工具链。\n" + SimulatorToolchainFailure.reason(original), error)
            }
            if selected == "/Library/Developer/CommandLineTools" {
                // Called lazily by an already-authorized simulator.* request.
                // The app layer queries only com.apple.dt.Xcode registration.
                guard let developerDir = await registeredXcode() else {
                    throw SimulatorToolchainFailure("xcode_unavailable", "discovery", "当前命令行工具为 \(selected)，未找到已注册的可用完整 Xcode。若已安装，请打开一次 Xcode 后刷新；未安装请先安装完整 Xcode。", original)
                }
                do { return try await find(command: command, developerDir: developerDir) }
                catch {
                    if interrupted(error) { throw SimulatorToolchainFailure("toolchain_discovery_failed", "discovery", "查找已注册 Xcode 的 simctl 失败：\(developerDir)。", error) }
                    throw await Self(developerDir: developerDir, command: command).diagnose(error, code: "xcode_unavailable", stage: "discovery", message: "当前命令行工具为 \(selected)，已注册 Xcode 的 simctl 不可用：\(developerDir)。请检查该 Xcode 后刷新。")
                }
            }
            throw await Self(developerDir: selected, command: command).diagnose(original, code: "toolchain_discovery_failed", stage: "discovery", message: "当前开发目录 \(selected) 无法提供 simctl。")
        }
    }

    private static func find(command: @escaping SimulatorHost.Command, developerDir: String?) async throws -> Self {
        try Task.checkCancellation()
        let data: Data
        if let developerDir { data = try await Self(developerDir: developerDir, command: command).run(["--find", "simctl"], 15) }
        else { data = try await command("/usr/bin/xcrun", ["--find", "simctl"], 15) }
        let path = String(decoding: data, as: UTF8.self).trimmingCharacters(in: .whitespacesAndNewlines)
        let suffix = "/usr/bin/simctl"
        guard path.hasPrefix("/"), path.hasSuffix(suffix), path.count > suffix.count else { throw MacCapError(.failed, "xcrun 返回的 simctl 路径无效：\(path)") }
        return Self(developerDir: String(path.dropLast(suffix.count)), command: command)
    }

    /// Only actual, read-only Xcode checks may identify license/setup failures.
    /// Other failures keep their original stage, with check errors attached.
    func diagnose(_ error: Error, code: String, stage: String, message: String) async -> SimulatorToolchainFailure {
        guard error is SimulatorCommandFailure else { return SimulatorToolchainFailure(code, stage, message, error) }
        let original = error
        for (args, status, checkCode, checkStage, hint) in [
            (["xcodebuild", "-license", "check"], Int32(69), "xcode_license_required", "license", "Xcode 的只读许可检查未通过。请在 Mac 上打开 Xcode 并阅读、接受许可后刷新。"),
            (["xcodebuild", "-checkFirstLaunchStatus"], Int32(1), "xcode_first_launch_required", "first_launch", "Xcode 的只读首次启动检查未通过。请在 Mac 上打开 Xcode 完成首次设置后刷新。")
        ] {
            do { _ = try await run(args, 15) }
            catch let check as SimulatorCommandFailure where check.status == status {
                return SimulatorToolchainFailure(checkCode, checkStage, hint + "\n" + SimulatorToolchainFailure.reason(error), check)
            } catch {
                if Self.interrupted(error) { return SimulatorToolchainFailure(code, stage, message + "\n" + SimulatorToolchainFailure.reason(original) + "\n只读检查中断。", error) }
                return SimulatorToolchainFailure(code, stage, message + "\n只读 \(args.joined(separator: " ")) 检查未完成：" + SimulatorToolchainFailure.reason(error), original)
            }
        }
        return SimulatorToolchainFailure(code, stage, message, error)
    }

    private static func interrupted(_ error: Error) -> Bool {
        error is CancellationError || (error as? MacCapError).map { $0.code == .timeout || $0.code == .aborted } == true
    }
}

struct SimulatorToolchainFailure: Error, Sendable {
    let code: String
    let stage: String
    let error: MacCapError

    init(_ code: String, _ stage: String, _ message: String, _ error: Error) {
        self.code = code; self.stage = stage
        let cause = (error as? MacCapError)?.code ?? (error is CancellationError ? .aborted : .failed)
        self.error = MacCapError(cause, message + "\n" + Self.reason(error))
    }
    static func reason(_ error: Error) -> String {
        if let failure = error as? MacCapError { return failure.message }
        if error is CancellationError { return "操作已取消" }
        return error.localizedDescription
    }
}

struct SimulatorCommandFailure: LocalizedError, Sendable {
    let path: String
    let args: [String]
    let status: Int32
    let stderr: String
    var errorDescription: String? { "\(path) \(args.joined(separator: " "))：退出码 \(status)\n\(stderr)" }
}
