import Foundation

/// EX1-03: a working run loomd suspects stuck or looping (`stuckSince`,
/// FT146-02), for the menu bar's and the 「等你回答」 panel's 「疑似卡住」 group.
/// Listed only: nothing here notifies.
public struct StuckAgent: Equatable, Sendable {
    public let target: AttentionTarget
    public let name: String
    public let hostName: String
    public let since: Date
    public var id: String { target.id }
}

public enum StuckAgents {
    /// The stuck runs of every host, longest stuck first.
    public static func list(_ hosts: [(id: UUID, name: String, agents: [AttentionAgent])]) -> [StuckAgent] {
        hosts.flatMap { host in
            host.agents.compactMap { a -> StuckAgent? in
                guard a.state == "working", let since = CacheSoon.date(a.stuckSince) else { return nil }
                return StuckAgent(target: AttentionTarget(host: host.id, ws: a.ws, run: a.run, terminal: a.terminal),
                                  name: a.displayName, hostName: host.name, since: since)
            }
        }.sorted { ($0.since, $0.id) < ($1.since, $1.id) }
    }

    /// 「疑似卡住 12 分」, at least one minute, hours past 60 minutes.
    public static func elapsed(since: Date, now: Date) -> String {
        let minutes = max(1, Int(now.timeIntervalSince(since) / 60))
        guard minutes >= 60 else { return "疑似卡住 \(minutes) 分" }
        let rest = minutes % 60
        return "疑似卡住 \(minutes / 60) 小时" + (rest > 0 ? " \(rest) 分" : "")
    }

    public static func menuRows(_ list: [StuckAgent], now: Date) -> [MenuBarStuck] {
        list.map { MenuBarStuck(target: $0.target, title: "\($0.name) · \($0.hostName) · \(elapsed(since: $0.since, now: now))") }
    }
}
