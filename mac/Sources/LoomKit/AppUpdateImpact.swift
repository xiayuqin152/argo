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

/// The installed Mac package changes only this Mac's local runtime.
public enum AppUpdateLoomdChange: Equatable, Sendable {
    case unchanged
    /// The package's manifest does not say which loomd it carries.
    case unknown
    /// Replaced on reconnect; ptyd and its terminals stay.
    case upgrade(from: Int, to: Int)
    /// The new protocol may leave local terminals unreachable.
    case ptyd(from: Int, to: Int)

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

    var interrupts: Bool { isLocal && loomd?.interrupts == true }
    var working: Int { agents?.filter(\.working).count ?? 0 }
}

/// Closing the Mac app leaves remote daemons and terminals running.
public enum AppUpdateImpact {
    /// The attention state of an Agent that is doing work right now.
    public static let workingState = "working"
    /// A suspicion this old means the run is not doing useful work.
    public static let stuckIgnoredAfter: TimeInterval = 10 * 60

    public static func working(_ hosts: [AppUpdateAgentHost]) -> Int {
        hosts.reduce(0) { $0 + $1.working }
    }

    public static func text(_ hosts: [AppUpdateAgentHost]) -> String {
        var lines: [String] = []
        for host in hosts where host.isLocal {
            switch host.loomd {
            case .ptyd(let from, let to):
                lines.append("本地终端协议将从 v\(from) 升至 v\(to)。打开本地项目时，Argo 会先列出无法接回的终端，请你确认后再切换。")
            case .upgrade(_, let to):
                lines.append("打开本地项目时，服务会更新到 build \(to)。本地终端和 Agent 会继续运行。")
            default:
                if let agents = host.agents, !agents.isEmpty {
                    lines.append("本地有 \(agents.count) 个 Agent。退出应用不会停止本地服务。")
                }
            }
        }
        let remote = hosts.filter { !$0.isLocal }
        if !remote.isEmpty {
            let working = working(remote)
            let count = working > 0 ? "（\(working) 个 Agent 正在工作）" : ""
            lines.append("远程服务版本保持不变。终端和 Agent 继续运行\(count)，应用重启后会自动重连。")
        }
        return lines.joined(separator: "\n")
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
            guard let host = current.first(where: { $0.id == id }) else {
                continue
            }
            guard host.loomd != nil, let agents = host.agents else {
                out.append("「\(host.name)」未连接")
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
