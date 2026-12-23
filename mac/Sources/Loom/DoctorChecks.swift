import AppKit
import LocalAuthentication
import LoomKit
import Security
import UserNotifications

@MainActor
final class DoctorModel: ObservableObject {
    @Published private(set) var local: [DoctorCheck] = []
    @Published private(set) var remote: DoctorGatewayResult?
    @Published private(set) var running = false
    @Published private(set) var timestamp = ""

    private static let isoFormatter = ISO8601DateFormatter()
    private var runGeneration: UInt64 = 0

    func run(host: LoomHost?) async {
        runGeneration &+= 1
        let gen = runGeneration
        running = true
        defer { if runGeneration == gen { running = false } }
        remote = nil
        timestamp = Self.isoFormatter.string(from: Date())
        let signing = await Task.detached(priority: .userInitiated) { Self.readSigningIdentity() }.value
        guard !Task.isCancelled, runGeneration == gen else { return }
        local = [
            DoctorCheck(id: "mac.accessibility", label: "辅助功能", status: MacCapPermissions.accessibility ? .ok : .warn,
                        detail: MacCapPermissions.accessibility ? "已授予" : "未授予；可在系统设置 → 隐私与安全性 → 辅助功能中开启"),
            DoctorCheck(id: "mac.screenRecording", label: "屏幕录制", status: MacCapPermissions.screenRecording ? .ok : .warn,
                        detail: MacCapPermissions.screenRecording ? "已授予" : "未授予；可在系统设置 → 隐私与安全性 → 屏幕录制中开启"),
            DoctorCheck(id: "mac.folders", label: "文件夹访问", status: .unknown,
                        detail: "macOS 按目标文件夹授权；本次未访问受保护文件夹。可在系统设置 → 隐私与安全性 → 文件与文件夹中核对"),
            signing,
        ]
        let notification = await UNUserNotificationCenter.current().notificationSettings()
        guard !Task.isCancelled, runGeneration == gen else { return }
        let allowed = notification.authorizationStatus == .authorized || notification.authorizationStatus == .provisional
        local.append(DoctorCheck(id: "mac.notifications", label: "通知", status: allowed ? .ok : .warn,
                                 detail: allowed ? "已允许" : "未允许；可在系统设置 → 通知 → Argo 中开启"))
        let pageErrors = await Task.detached { Result { try PageErrorLog.shared.entries() } }.value
        guard !Task.isCancelled, runGeneration == gen else { return }
        local.append(PageErrorLog.doctorCheck(pageErrors, now: Date()))
        if let host, !Task.isCancelled, runGeneration == gen {
            do {
                let hostID = host.id
                let tokenResult = await Task.detached(priority: .userInitiated) { Result { try DeviceTokenStore.read(hostID) } }.value
                guard !Task.isCancelled, runGeneration == gen else { return }
                guard let token = try tokenResult.get() else {
                    throw LoomError.message("本地凭据存储里没有这台远程的设备凭据，请重新配对")
                }
                let tailcatAddress: String?
                if host.transport == .tailcat {
                    let tailcatResult = await Task.detached(priority: .userInitiated) { Result { try TailcatCredentialStore.read(hostID) } }.value
                    guard !Task.isCancelled, runGeneration == gen else { return }
                    guard let address = try tailcatResult.get() else {
                        throw LoomError.message("本地凭据存储里没有 Tailcat 凭据，请编辑远程并粘贴 argo tailcat code 的连接码")
                    }
                    tailcatAddress = address
                } else {
                    tailcatAddress = nil
                }
                var result = await DoctorGateway.inspect(host: host, token: token, tailcatAddress: tailcatAddress)
                guard !Task.isCancelled, runGeneration == gen else { return }
                // What the running tunnel did with its own streams lately: the
                // checks above open their own, so they cannot show this.
                if let report = HostSessionCenter.shared.tunnelOpenReport(for: host.id) {
                    result.checks.append(DoctorCheck(
                        id: "mac.tunnel", label: "隧道通道", status: report.failed == 0 ? .ok : .warn,
                        detail: report.summary ?? "最近 60 秒没有为本地连接打开过通道"))
                }
                remote = result
            } catch {
                guard !Task.isCancelled, runGeneration == gen else { return }
                remote = DoctorGatewayResult(checks: [DoctorCheck(id: "mac.credential", label: "远程凭据", status: .error,
                                                                  detail: error.localizedDescription)], report: nil)
            }
        }
    }

    var text: String {
        let system = ProcessInfo.processInfo.operatingSystemVersionString
        var text = "Argo 体检 · Mac · \(timestamp)\n\(system)\n" + local.map(\.text).joined(separator: "\n")
        if let remote {
            text += "\n\n" + remote.checks.map(\.text).joined(separator: "\n")
            if let report = remote.report { text += "\n\n" + report.text }
        }
        return text
    }

    /// Ask the keychain for identities without showing an unlock/auth dialog.
    nonisolated private static func readSigningIdentity() -> DoctorCheck {
        var value: CFTypeRef?
        let authentication = LAContext()
        authentication.interactionNotAllowed = true
        let query: [String: Any] = [kSecClass as String: kSecClassIdentity, kSecReturnRef as String: true,
                                    kSecMatchLimit as String: kSecMatchLimitAll,
                                    kSecUseAuthenticationContext as String: authentication]
        let status = SecItemCopyMatching(query as CFDictionary, &value)
        var found = false
        if status == errSecSuccess, let identities = value as? [SecIdentity] {
            found = identities.contains { identity in
                var certificate: SecCertificate?
                guard SecIdentityCopyCertificate(identity, &certificate) == errSecSuccess, let certificate else { return false }
                return (SecCertificateCopySubjectSummary(certificate) as String?) == "Loom Local Signing"
            }
        }
        let state: DoctorStatus = found ? .ok : (status == errSecSuccess || status == errSecItemNotFound ? .warn : .unknown)
        let detail = found ? "钥匙串中存在 Loom Local Signing 证书及私钥"
            : (state == .warn ? "钥匙串中未找到 Loom Local Signing 签名身份；在 Mac 上运行 mac/build.sh 创建"
               : "钥匙串查询失败（OSStatus \(status)）；解锁登录钥匙串后重新体检")
        return DoctorCheck(id: "mac.signing", label: "本地签名证书", status: state, detail: detail)
    }
}
