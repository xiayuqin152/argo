import Foundation

/// Whether a credential can be read without any UI prompt.
public enum TokenAccess: Equatable, Sendable {
    case available
    /// No (valid) token is stored for the host.
    case missing
    /// The credential store would have to ask the user (locked legacy keychain,
    /// authorization) or failed.
    case unavailable(reason: String)
}

/// What launch does with one host.
public enum HostLaunchOutcome: Equatable, Sendable {
    /// Start the connection pass in the background.
    case connect
    /// Not paired, or the credential is gone: only repairing the pairing helps.
    case needsPairing(reason: String)
    /// Not tried: reading the credential would have to ask the user. The click
    /// on the host's connect action makes the one interactive attempt.
    case deferred(reason: String)
}

public enum HostLaunch {
    public static let missingTokenReason = "本地凭据存储里没有这台远程的设备凭据。请在远程上执行 \(RemoteHint.command("pair"))，然后在 Argo 里重新配对。"
    public static let missingTailcatReason = "本地凭据存储里没有 Tailcat 凭据，请编辑远程并粘贴 argo tailcat code 的连接码。"

    /// `token` (and `tailcat` for Tailcat hosts) are only consulted for a paired
    /// remote host, so credential stores stay untouched for the local host and
    /// for hosts that cannot connect anyway.
    public static func outcome(
        for host: LoomHost,
        token: () -> TokenAccess,
        tailcat: (() -> TokenAccess)? = nil
    ) -> HostLaunchOutcome {
        if host.isLocal { return .connect }
        do { try host.validate() } catch {
            return .needsPairing(reason: error.localizedDescription)
        }
        switch token() {
        case .available:
            break
        case .missing:
            return .needsPairing(reason: missingTokenReason)
        case .unavailable(let reason):
            return .deferred(reason: "凭据存储暂时不能免交互读取（\(reason)）。打开这台远程时会请求访问。")
        }
        if host.transport == .tailcat, let tailcat {
            switch tailcat() {
            case .available:
                return .connect
            case .missing:
                return .needsPairing(reason: missingTailcatReason)
            case .unavailable(let reason):
                return .deferred(reason: "凭据存储暂时不能免交互读取（\(reason)）。打开这台远程时会请求访问。")
            }
        }
        return .connect
    }
}
