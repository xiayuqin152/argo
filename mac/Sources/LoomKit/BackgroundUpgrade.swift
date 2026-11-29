import Foundation

/// FT63-03: when the first connect after an Argo update pushes the bundled
/// loomd. The gateway receives the upload into a temporary file and keeps
/// serving the running loomd until it restarts (internal/gateway/upgrade.go),
/// so a plain upgrade runs after the page is shown; the new hello then
/// reloads the page through the existing path. A ptyd protocol change or a
/// downgrade or a same-build replacement (IN-05) asks the user first, so those
/// still run before the page.
public enum UpgradeTiming: Equatable, Sendable {
    /// Nothing to push.
    case none
    /// No window is open: launch never pushes a binary on its own.
    case deferToWindow
    case beforePage
    case afterPage

    public static func decide(plan: UpgradePlan, hasWindow: Bool) -> UpgradeTiming {
        guard plan.key != nil, plan.file != nil else { return .none }
        guard hasWindow else { return .deferToWindow }
        if plan.ptydConflict || plan.needsConfirmation { return .beforePage }
        return .afterPage
    }
}

/// The upload running behind a shown page and what the title bar strip says
/// about it. Each upload has its own token: callbacks of an upload that
/// failed or was replaced by a new connection pass change nothing.
public struct BackgroundUpgrade: Sendable {
    private enum Phase: Sendable {
        case idle
        case starting
        case uploading(sent: Int64, size: Int64)
        case restarting
    }

    private var phase = Phase.idle
    private var token = 0
    private var detail = ""

    public init() {}

    public var running: Bool {
        if case .idle = phase { return false }
        return true
    }

    /// nil while one is already running.
    public mutating func start(detail: String) -> Int? {
        guard !running else { return nil }
        token += 1
        self.detail = detail
        phase = .starting
        return token
    }

    /// Progress hops threads, so an older count arriving late is dropped.
    public mutating func progress(_ t: Int, sent: Int64, size: Int64) {
        guard t == token else { return }
        switch phase {
        case .starting: break
        case .uploading(let before, _) where sent >= before: break
        default: return
        }
        phase = .uploading(sent: sent, size: size)
    }

    /// The gateway took the binary; serve is restarting.
    public mutating func uploaded(_ t: Int) {
        guard t == token, running else { return }
        phase = .restarting
    }

    /// Done, failed or declined: the strip clears and a later pass may try again.
    public mutating func finish(_ t: Int) {
        guard t == token else { return }
        phase = .idle
    }

    /// A new connection pass replaces the tunnel the upload used. Its late
    /// callbacks find no upload running, and the next start has a new token.
    public mutating func cancel() { phase = .idle }

    /// The title bar strip: the first line is shown, the rest is its tooltip.
    public var status: String? {
        let tail = "\n终端和 Agent 照常可用，装好后页面会重新载入。"
        switch phase {
        case .idle: return nil
        case .starting: return "正在后台升级远程上的 Argo（\(detail)）…" + tail
        case .uploading(let sent, let size):
            return "正在后台上传 Argo（\(Self.mb(sent)) / \(Self.mb(size)) MB）\n升级 \(detail)；终端和 Agent 照常可用，装好后页面会重新载入。"
        case .restarting: return "正在等待远程上的 Argo 重启…" + tail
        }
    }

    private static func mb(_ bytes: Int64) -> String {
        String(format: "%.1f", Double(bytes) / 1_048_576)
    }
}
