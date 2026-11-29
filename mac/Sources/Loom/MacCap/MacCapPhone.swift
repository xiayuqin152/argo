import Foundation
import LoomKit

/// Android support on the Mac side: find adb, start its server on the Mac
/// (127.0.0.1:5037, which the gateway's adb channel forwards to), and report
/// versions for `loomd phone doctor`, which refuses a channel when the
/// client on the dev machine and this server disagree.
enum MacCapPhone {
    static func adbPath() throws -> String? {
        var candidates: [String] = []
        if let settings = try DeviceToolSettings.read("adb") {
            guard settings.disabled != true else { throw MacCapError(.denied, "ADB 插件已禁用，请在 Argo 设置→设备工具中启用") }
            if let path = settings.path, !path.isEmpty {
                guard FileManager.default.isExecutableFile(atPath: path) else { throw MacCapError(.notFound, "配置的 adb 不可执行：\(path)") }
                return path
            }
            if let version = settings.version, !version.isEmpty {
                guard version.range(of: #"^[A-Za-z0-9][A-Za-z0-9._+\-]{0,95}$"#, options: .regularExpression) != nil else { throw MacCapError(.failed, "托管 ADB 版本配置无效") }
                let path = LocalRuntimePaths.applicationSupport().data.appendingPathComponent("loom/platform-tools-\(version)/platform-tools/adb").path
                guard FileManager.default.isExecutableFile(atPath: path) else { throw MacCapError(.notFound, "托管 ADB 安装不完整，请在设备工具中重新安装") }
                return path
            }
        }
        if let path = Bundle.main.resourceURL?.appendingPathComponent("device-tools/platform-tools/adb").path { candidates.append(path) }
        let env = ProcessInfo.processInfo.environment
        for key in ["ANDROID_HOME", "ANDROID_SDK_ROOT"] {
            if let root = env[key], root.hasPrefix("/") { candidates.append(root + "/platform-tools/adb") }
        }
        let home = FileManager.default.homeDirectoryForCurrentUser.path
        candidates += [home + "/Library/Android/sdk/platform-tools/adb", "/opt/homebrew/bin/adb", "/usr/local/bin/adb"]
        return candidates.first { FileManager.default.isExecutableFile(atPath: $0) }
    }

    static func doctor() async -> [String: Any] {
        let found: String?
        do { found = try adbPath() }
        catch { return ["adb": NSNull(), "server": ["running": false], "hint": String(describing: error)] }
        guard let adb = found else {
            return ["adb": NSNull(), "server": ["running": false],
                    "hint": "Mac 上没有找到 adb：安装 Android platform-tools（brew install android-platform-tools 或 Android Studio）"]
        }
        var out: [String: Any] = ["adb": adb]
        if let text = try? await run(adb, ["version"], timeout: 10), let parsed = MacCapAdb.parseVersion(text) {
            out["version"] = parsed.version
            out["proto"] = parsed.proto
        }
        if let proto = await Task.detached(operation: { MacCapAdbProbe.serverVersion(port: 5037, timeout: 2) }).value {
            out["server"] = ["running": true, "port": 5037, "proto": proto]
        } else {
            out["server"] = ["running": false, "port": 5037]
        }
        return out
    }

    static func startServer() async throws -> [String: Any] {
        guard let adb = try adbPath() else { throw MacCapError(.notFound, "Mac 上没有找到 adb，请在 Argo 设置→设备工具中安装") }
        _ = try await run(adb, ["start-server"], timeout: 20)
        return await doctor()
    }

    static func restartServer() async throws {
        if try DeviceToolSettings.read("adb")?.disabled == true { return }
        guard let adb = try adbPath() else { throw MacCapError(.notFound, "ADB 尚未安装") }
        _ = try await run(adb, ["kill-server"], timeout: 10)
        _ = try await run(adb, ["start-server"], timeout: 20)
    }

    static func hdcPath() -> String? {
        let home = FileManager.default.homeDirectoryForCurrentUser.path
        let paths = (ProcessInfo.processInfo.environment["PATH"] ?? "").split(separator: ":").map { String($0) + "/hdc" }
        return (["/opt/homebrew/bin/hdc", "/usr/local/bin/hdc", home + "/Library/OpenHarmony/sdk/toolchains/hdc"] + paths)
            .first { $0.hasPrefix("/") && FileManager.default.isExecutableFile(atPath: $0) }
    }

    static func checkHDC() async throws {
        guard hdcPath() != nil else { throw MacCapError(.notFound, "Mac 没有安装 hdc，请安装 HarmonyOS SDK 并配置 PATH") }
        guard await listening(8710) else { throw MacCapError(.notFound, "Mac 的 hdc server 未监听 127.0.0.1:8710，请先在 Mac 启动服务") }
    }
    static func checkUSBMux() throws {
        if try DeviceToolSettings.read("usbmux")?.disabled == true { throw MacCapError(.denied, "iOS 插件已禁用，请在 Argo 设置→设备工具中启用") }
        var st = stat()
        guard lstat("/var/run/usbmuxd", &st) == 0, (st.st_mode & S_IFMT) == S_IFSOCK else { throw MacCapError(.notFound, "Mac 的 /var/run/usbmuxd 不可用") }
    }
    private static func listening(_ port: Int) async -> Bool {
        await Task.detached { MacCapSocketProbe.isListening(port: port) }.value
    }
    static func bridges() async -> [String: Any] {
        var hdc: [String: Any] = ["available": hdcPath() != nil, "running": await listening(8710)]
        if let path = hdcPath() {
            hdc["path"] = path
            do { hdc["version"] = try await run(path, ["-v"], timeout: 5) }
            catch { hdc["error"] = String(describing: error) }
        } else { hdc["error"] = "Mac 没有安装 hdc" }
        hdc["environment"] = "未核实 hdc 远程服务环境变量；仅提供端口通道"
        var mux: [String: Any] = ["path": "/var/run/usbmuxd", "protocol": "plist v1", "pairRecords": "每个连接会话默认拒绝，Mac 单独确认"]
        do { try checkUSBMux(); mux["available"] = true } catch { mux["available"] = false; mux["error"] = String(describing: error) }
        return ["adb": await doctor(), "hdc": hdc, "usbmux": mux]
    }

    private static func run(_ path: String, _ args: [String], timeout: TimeInterval) async throws -> String {
        let capture = PhoneCapture()
        let process = MacCapProcess()
        let code = try await process.run(path: path, args: args, timeout: timeout) { _, data in try capture.append(data) }
        if let warning = process.outputWarning { throw MacCapError(.failed, warning) }
        let text = capture.text
        guard code == 0 else { throw MacCapError(.failed, "\((path as NSString).lastPathComponent) 失败（\(code)）：\(text.prefix(400))") }
        return text
    }
}

private final class PhoneCapture: @unchecked Sendable {
    private let lock = NSLock()
    private var data = Data()
    func append(_ bytes: Data) throws {
        lock.lock(); defer { lock.unlock() }
        guard data.count + bytes.count <= 65536 else { throw MacCapError(.tooLarge, "设备工具诊断输出超过 64 KiB") }
        data.append(bytes)
    }
    var text: String { lock.lock(); defer { lock.unlock() }; return String(decoding: data, as: UTF8.self) }
}
