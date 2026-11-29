import Foundation

/// One Agent as the update confirmation sees it (FT146-02).
public struct AppUpdateAgent: Equatable, Sendable {
    public let name: String
    public let state: String
    /// When loomd started suspecting it stuck or looping; nil otherwise.
    public let stuckSince: Date?

    public init(name: String, state: String, stuckSince: Date? = nil) {
        self.name = name
        self.state = state
        self.stuckSince = stuckSince
    }

    public init(_ agent: AttentionAgent) {
        self.init(name: agent.displayName, state: agent.state, stuckSince: agent.stuckSince.flatMap(AppUpdateImpact.date))
    }

    var working: Bool { state == AppUpdateImpact.workingState }

    /// Working, and not suspected stuck or looping for 10 minutes: only such
    /// a run is worth waiting for.
    func busy(at now: Date) -> Bool {
        guard working else { return false }
        if let stuckSince, now.timeIntervalSince(stuckSince) >= AppUpdateImpact.stuckIgnoredAfter { return false }
        return true
    }
}

/// FT138-01: what the relaunched app does to one host's loomd, computed the
/// way it will be then — `LoomdSkew` and `UpgradePlan`'s ptyd rule — from the
/// host's hello and the loomd the offered package carries.
public enum AppUpdateLoomdChange: Equatable, Sendable {
    case unchanged
    /// The package's manifest does not say which loomd it carries.
    case unknown
    /// It differs, but this host does not auto-upgrade.
    case autoOff
    /// This measured old release stays online until a service-side migration.
    case serviceSideMigration
    /// The host runs a newer build; a push waits for a confirmation.
    case kept(running: Int)
    /// Replaced on reconnect; ptyd and its terminals stay.
    case upgrade(from: Int, to: Int)
    /// Another ptyd protocol: the upgrade ends the host's terminals.
    case ptyd(from: Int, to: Int)

    public static func remote(hello: GatewayHello, next: LoomdVersion?, autoInstall: Bool) -> Self {
        guard let next else { return .unknown }
        guard let skew = LoomdSkew(hello: hello, bundled: next) else { return .unchanged }
        if !autoInstall { return .autoOff }
        if LoomdFirstMigration.matches(version: hello.version, build: hello.build, commit: hello.commit) {
            return .serviceSideMigration
        }
        if skew.isDowngrade { return .kept(running: skew.runningBuild) }
        if let running = hello.ptyd, running != next.ptyd { return .ptyd(from: running, to: next.ptyd ?? 0) }
        return .upgrade(from: skew.runningBuild, to: skew.bundledBuild)
    }

    /// The local runtime always installs the bundled loomd; `current` is the
    /// one this app carries (the local loomd it installed).
    public static func local(current: LoomdVersion?, next: LoomdVersion?) -> Self {
        guard let next, let current else { return .unknown }
        if current == next { return .unchanged }
        if let running = current.ptyd, running != next.ptyd { return .ptyd(from: running, to: next.ptyd ?? 0) }
        return .upgrade(from: current.buildNumber, to: next.buildNumber)
    }

    public var interrupts: Bool {
        if case .ptyd = self { return true }
        return false
    }

    /// The reconnect replaces the host's loomd.
    public var replaces: Bool {
        switch self {
        case .upgrade, .ptyd: return true
        default: return false
        }
    }
}

/// One host's Agents (nil when the shell does not know them: not
/// connected, no snapshot yet) and what the update does to its loomd (nil
/// when not connected).
public struct AppUpdateAgentHost: Equatable, Sendable {
    public let id: UUID
    public let name: String
    public let isLocal: Bool
    public let agents: [AppUpdateAgent]?
    public let loomd: AppUpdateLoomdChange?

    public init(id: UUID, name: String, isLocal: Bool, agents: [AppUpdateAgent]?, loomd: AppUpdateLoomdChange?) {
        self.id = id
        self.name = name
        self.isLocal = isLocal
        self.agents = agents
        self.loomd = loomd
    }

    var interrupts: Bool { loomd?.interrupts ?? false }
    var working: Int { agents?.filter(\.working).count ?? 0 }
}

/// What 「更新并重启」 does to running Agents. Only the Mac app restarts:
/// - remote Agents run on their dev machine and the app reconnects; the
///   reconnect may replace the host's loomd (FT138-01), and a new ptyd
///   protocol ends its terminals;
/// - the local loomd is a separate daemon that quitting Argo does not stop
///   (AppDelegate.applicationWillTerminate); when the new app carries another
///   loomd, LocalRuntimeStarter runs `loomd stop` (serve and supervisor only)
///   and starts the new serve, and ptyd keeps the terminals
///   (TestLocalDaemonLifecycle, testVersionUpgradeInstallsStopsThenStartsWithLink).
public enum AppUpdateImpact {
    /// The attention state of an Agent that is doing work right now.
    public static let workingState = "working"
    /// A suspicion this old means the run is not doing useful work.
    public static let stuckIgnoredAfter: TimeInterval = 10 * 60

    public static func working(_ hosts: [AppUpdateAgentHost]) -> Int {
        hosts.reduce(0) { $0 + $1.working }
    }

    public static func text(_ hosts: [AppUpdateAgentHost], now: Date = Date()) -> String {
        var lines: [String] = []
        // Terminals that end come first: that is what the user must know.
        for host in hosts {
            guard case .ptyd(let from, let to) = host.loomd else { continue }
            let agents = host.agents.map { $0.isEmpty ? "" : "，其中 \($0.count) 个 Agent 要在「全部续接」里接回来" } ?? ""
            lines.append(host.isLocal
                ? "本地的终端协议要换（v\(from) → v\(to)）：新版打开本地项目时会断开本地的全部终端\(agents)。"
                : "「\(host.name)」的终端协议要换（v\(from) → v\(to)）：重连升级 Argo 时会断开它上面的全部终端\(agents)。")
        }
        let remote = hosts.filter { !$0.isLocal }
        var unknown: [String] = []
        for host in remote {
            switch host.loomd {
            case .upgrade(let from, let to)?:
                lines.append("重连后会把「\(host.name)」的 Argo 从 build \(from) 换成 \(to)（几秒，终端和 Agent 留在 ptyd 里）。")
            case .kept(let running)?:
                lines.append("「\(host.name)」上的 Argo（build \(running)）比新版自带的新，不会自动替换。")
            case .autoOff?:
                lines.append("「\(host.name)」关闭了自动升级，Argo 不会被换。")
            case .serviceSideMigration?:
                lines.append("「\(host.name)」：" + LoomdFirstMigration.notice.title)
            case .unknown?:
                unknown.append("「\(host.name)」")
            case .unchanged?, .ptyd?, nil:
                break
            }
        }
        if !unknown.isEmpty {
            lines.append("发布包没有记录自带的 Argo 版本，无法判断\(unknown.joined(separator: "、"))的 Argo 会不会被换；要换的话重连时会升级（终端协议变了会先问你）。")
        }
        let staying = remote.filter { $0.loomd != nil && !$0.interrupts }
        let agents = staying.reduce(0) { $0 + ($1.agents?.count ?? 0) }
        let unconnected = remote.contains { $0.loomd == nil } ? "（未连接的远程没有计入）" : ""
        let others = remote.contains(where: \.interrupts) ? "其余" : ""
        if agents > 0 {
            lines.append("\(others)远程上的 \(count(agents, working: working(staying)))在远程上继续运行，Argo 重启后自动重连。\(unconnected)")
        } else if !unconnected.isEmpty {
            lines.append("\(others)远程上的 Agent 和终端在远程上继续运行，Argo 重启后自动重连。\(unconnected)")
        }
        for host in hosts where host.isLocal && !host.interrupts {
            guard let list = host.agents, !list.isEmpty else { continue }
            let head = "本地项目的 \(count(list.count, working: working([host])))继续运行：退出 Argo 不会停止本地 Argo"
            switch host.loomd {
            case .unchanged?:
                lines.append(head + "，新版自带的 Argo 和现在的一样。")
            case .upgrade(_, let to)?:
                lines.append(head + "；新版打开本地项目时会把它换成 build \(to)、重启一次（几秒），终端和 Agent 留在 ptyd 里不中断。")
            default:
                lines.append(head + "；新版打开本地项目时，如果自带的 Argo 版本不同，会把本地 Argo 换成新版本、重启一次（几秒），终端和 Agent 留在 ptyd 里不中断。")
            }
        }
        if lines.isEmpty { lines.append("现在没有正在运行的 Agent。") }
        return lines.joined(separator: "\n")
    }

    /// The confirmation's checkbox (FT138-01). It turns automatic loomd
    /// upgrade off for these hosts, and says so.
    public static func keepRemoteLabel(_ hosts: [String]) -> String {
        "这次不升级\(hosts.map { "「\($0)」" }.joined(separator: "、"))的 Argo（关闭自动升级，之后可在「管理远程…」里打开）"
    }

    private static func count(_ agents: Int, working: Int) -> String {
        "\(agents) 个 Agent" + (working > 0 ? "（其中 \(working) 个正在工作）" : " ")
    }

    /// loomd writes RFC 3339 with or without fractional seconds.
    static func date(_ text: String) -> Date? {
        let f = ISO8601DateFormatter()
        f.formatOptions = [.withInternetDateTime, .withFractionalSeconds]
        if let d = f.date(from: text) { return d }
        f.formatOptions = [.withInternetDateTime]
        return f.date(from: text)
    }
}

/// 「等 Agent 都空闲时提醒我」 (FT146-02): only hosts whose terminals this
/// update ends (a new ptyd protocol) are waited for; the others, by the
/// confirmation's own words, keep running. A run suspected stuck or looping
/// for 10 minutes is not waited for. Due once every armed host is seen with
/// no such busy Agent, or no longer needs a ptyd change; offline is unknown.
public struct AppUpdateIdleWatch: Equatable, Sendable {
    public let hosts: Set<UUID>

    public init?(hosts: [AppUpdateAgentHost], now: Date = Date()) {
        let busy = Set(hosts.filter { $0.interrupts && ($0.agents ?? []).contains { $0.busy(at: now) } }.map(\.id))
        guard !busy.isEmpty else { return nil }
        self.hosts = busy
    }

    public func isDue(_ current: [AppUpdateAgentHost], now: Date = Date()) -> Bool {
        remaining(current, now: now).isEmpty
    }

    /// 「「CN」lead（工作中）」 per Agent still waited for; 「「CN」未连接」 for
    /// an armed host whose state is unknown.
    public func remaining(_ current: [AppUpdateAgentHost], now: Date = Date()) -> [String] {
        var out: [String] = []
        for id in hosts.sorted(by: { $0.uuidString < $1.uuidString }) {
            guard let host = current.first(where: { $0.id == id }), host.loomd != nil, let agents = host.agents else {
                let name = current.first(where: { $0.id == id })?.name ?? "远程"
                out.append("「\(name)」未连接")
                continue
            }
            guard host.interrupts else { continue }
            out += agents.filter { $0.busy(at: now) }.map { "「\(host.name)」\($0.name)（工作中）" }
        }
        return out
    }

    /// The dialog behind the waiting menu row.
    public static func waitingText(_ remaining: [String]) -> String {
        "还在等 \(remaining.count) 个 Agent：\n" + remaining.joined(separator: "\n")
            + "\n\n「现在更新」会照常显示更新确认框；「取消提醒」不再等待。"
    }

    public static func message(build: String) -> String {
        "Agent 都空闲了，可以更新 Argo 到 build \(build)：菜单栏 Argo 图标 →「Agent 都空闲了 · 更新到 build \(build)」"
    }
}
