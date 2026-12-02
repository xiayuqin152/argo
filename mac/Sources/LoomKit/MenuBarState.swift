import Foundation

/// One host as the status menu sees it. The connection status is the host
/// session's real state, not a single boolean: a running connection, a retrying
/// tunnel and an exhausted budget mean different things to the user.
public enum MenuBarHostStatus: Equatable {
    /// The runtime is up and the window can show its projects.
    case connected
    /// A connection attempt is running for the first time.
    case connecting
    /// This saved host has no connection (not started, or removed while quitting).
    case offline
    /// The link dropped and an automatic retry is scheduled or running.
    case reconnecting(attempt: Int, max: Int)
    /// The automatic budget is exhausted; only a manual reconnect resets it.
    case reconnectStopped(attempt: Int, max: Int)
    /// Certificate changed or the device credential was refused.
    case needsPairing
    /// Launch left this host alone because connecting would ask the user first
    /// (locked keychain); its connect action asks.
    case deferred
    /// A known failure that reconnecting can retry.
    case failed(reason: String)
    /// The connection state cannot be determined; the reason is always shown.
    case unknown(reason: String)

    /// SF Symbol name for the status dot, also used in the middle of a title
    /// for non-menu surfaces. Text always accompanies it.
    public var symbolName: String {
        switch self {
        case .connected: return "circle.fill"
        case .connecting, .reconnecting: return "circle.lefthalf.filled"
        case .offline: return "circle"
        case .reconnectStopped: return "slash.circle"
        case .needsPairing: return "exclamationmark.triangle.fill"
        case .deferred: return "circle.dashed"
        case .failed: return "xmark.circle.fill"
        case .unknown: return "questionmark.circle"
        }
    }

    /// Host states that should mark the status icon even when no agent waits.
    public var needsUserAction: Bool {
        switch self {
        case .reconnectStopped, .needsPairing, .failed: return true
        case .connected, .connecting, .offline, .reconnecting, .deferred, .unknown: return false
        }
    }
}

public struct MenuBarHost: Equatable {
    public let id: UUID
    public var name: String
    public var isLocal: Bool
    /// Used only when the saved host has no name.
    public var address: String
    public var status: MenuBarHostStatus
    public var waiting: Int
    public var errors: Int
    /// Argo runs no loomd for this host: the local runtime failed to start, so
    /// there are no counts behind it to call unknown (UN-L:mh_mac_s §8).
    public var notRunning: Bool

    public init(id: UUID, name: String, isLocal: Bool = false, address: String = "",
                status: MenuBarHostStatus = .offline, waiting: Int = 0, errors: Int = 0,
                notRunning: Bool = false) {
        self.notRunning = notRunning
        self.id = id
        self.name = name
        self.isLocal = isLocal
        self.address = address
        self.status = status
        self.waiting = max(0, waiting)
        self.errors = max(0, errors)
    }

    /// HostStore's display name rules: a saved name wins, then the address.
    /// The local runtime is never presented as a development machine.
    public var displayName: String {
        let trimmed = name.trimmingCharacters(in: .whitespacesAndNewlines)
        if !trimmed.isEmpty { return trimmed }
        if isLocal { return "本地" }
        let address = address.trimmingCharacters(in: .whitespacesAndNewlines)
        return address.isEmpty ? "未命名主机" : address
    }

    public var connected: Bool { status == .connected }

    /// The text after the status dot, including confirmed counts only while
    /// the host is connected. Zero counts add nothing.
    public var statusText: String {
        switch status {
        case .connected:
            var parts = [isLocal ? "运行中" : "已连接"]
            if waiting > 0 { parts.append("\(waiting) 个等你回答") }
            if errors > 0 { parts.append("\(errors) 个出错") }
            return parts.joined(separator: " · ")
        case .connecting:
            return "连接中…"
        case .offline:
            return "未连接"
        case .reconnecting(let attempt, let max):
            return "连接中断 · 自动重连中（\(attempt)/\(max)）"
        case .reconnectStopped(let attempt, let max):
            return "重连已停止（\(attempt)/\(max)）· 点击重连"
        case .needsPairing:
            return "需要重新配对"
        case .deferred:
            return "待连接 · 点击连接"
        case .failed:
            return "连接失败 · 点击重试"
        case .unknown(let reason):
            return "状态未知：\(reason)"
        }
    }

    public var title: String { "\(displayName) · \(statusText)" }

    /// The click always follows the real state: focus, connect, open, reconnect
    /// or pair.
    public var command: MenuBarCommand {
        switch status {
        case .needsPairing: return .pairHost(id)
        case .reconnectStopped, .failed: return .reconnectHost(id)
        case .deferred: return .connectHost(id)
        case .connected, .connecting, .offline, .reconnecting, .unknown: return .host(id)
        }
    }

    public var accessibilityLabel: String {
        var parts = [displayName, statusText]
        switch status {
        case .connected: parts.append("点击在窗口里切到这台")
        case .connecting: parts.append("正在连接")
        case .offline: parts.append("点击在窗口里查看")
        case .reconnecting: parts.append("正在自动重连")
        case .reconnectStopped: parts.append("点击重新连接")
        case .needsPairing: parts.append("点击重新配对")
        case .deferred: parts.append("点击连接")
        case .failed(let reason): parts.append("原因：\(reason)；点击重新连接")
        case .unknown(let reason): parts.append("原因：\(reason)")
        }
        return parts.joined(separator: "；")
    }
}

public enum MacCapabilityActivity: Equatable {
    case off, on, working, foreground

    public init(enabled: Bool, working: Int, foreground: Bool) {
        if foreground { self = .foreground }
        else if working > 0 { self = .working }
        else { self = enabled ? .on : .off }
    }

    public var label: String {
        switch self {
        case .off: return "Mac 能力：已关闭"
        case .on: return "Mac 能力：已开启"
        case .working: return "Mac 能力：Agent 正在后台工作"
        case .foreground: return "Mac 能力：Agent 正在前台接管"
        }
    }

    /// Protocol activity stays independent of whether any menu is visible.
    public var protocolActivity: String {
        switch self {
        case .foreground: return "foreground"
        case .working: return "working"
        case .off, .on: return "idle"
        }
    }
}

public enum MenuBarCommand: Equatable {
    case open, addHost, host(UUID), connectHost(UUID), reconnectHost(UUID), pairHost(UUID)
    case attention, nextAttention, macCapabilities, disableAll, quit
    case checkUpdate, updateNow
    case presentation
    case leave
    /// Dock menu (MAC-07): one waiting Agent, and 「新建 Agent…」 in the
    /// window used last.
    case focusAgent(AttentionTarget)
    case newAgent
    /// EX1-03: the 「疑似卡住」 group's header (disabled) and one row per run.
    case stuckHeader, stuckAgent(AttentionTarget)
}

/// One Agent that waits for the user, as the Dock menu lists it.
public struct DockAgent: Equatable {
    public let target: AttentionTarget
    public let title: String
    public let hostName: String

    public init(target: AttentionTarget, title: String, hostName: String) {
        self.target = target; self.title = title; self.hostName = hostName
    }

    /// The menu bar panel's rows, one per run (a team's several questions
    /// are one Agent), in the panel's order.
    public static func from(_ entries: [AttentionEntry]) -> [DockAgent] {
        var seen = Set<String>()
        return entries.compactMap { entry in
            guard seen.insert(entry.target.id).inserted else { return nil }
            let q = entry.question
            let title = q.title.isEmpty ? (q.name.isEmpty ? "Agent" : q.name) : q.title
            return DockAgent(target: entry.target, title: title, hostName: entry.hostName)
        }
    }
}

/// One 「疑似卡住」 row, its text rendered when the menu opens.
public struct MenuBarStuck: Equatable {
    public let target: AttentionTarget
    public let title: String
    public init(target: AttentionTarget, title: String) { self.target = target; self.title = title }
}

/// What the menu bar says about the app's own update. The Mac only offers an
/// install while a newer build exists, and the row is the user's click; the
/// confirmation sheet with version, sha, host and size appears after it.
public enum MenuBarUpdate: Equatable {
    case checking
    case available(build: String, host: String)
    /// FT45-03: the user asked to be reminded once every Agent is idle; the
    /// row still installs now when clicked.
    /// `remaining`: the Agents still waited for (FT146-02).
    case awaitingIdle(build: String, host: String, remaining: [String])
    /// The reminder fired: every Agent that was working is idle.
    case idleReady(build: String, host: String)
    /// Several hosts offered the same build with different commits (D50 Q2);
    /// the row only explains the conflict, it does not install.
    case conflict(build: String)
    /// Every source failed the signature requirement (K-2); the row explains
    /// why and never offers an install. A manual re-check stays available.
    case rejected(build: String)
    case downloading(progress: Double)
    case installing
    /// The bundle is installed but the automatic relaunch failed (S-13); the
    /// same build must not be offered as an update again.
    case installed(build: String)
    case unavailable(reason: String)
}

public struct MenuBarEntry: Equatable {
    public let title: String
    public let command: MenuBarCommand
    public let enabled: Bool
    public let symbolName: String?
    public let accessibilityLabel: String

    public init(title: String, command: MenuBarCommand, enabled: Bool = true,
                symbolName: String? = nil, accessibilityLabel: String? = nil) {
        self.title = title
        self.command = command
        self.enabled = enabled
        self.symbolName = symbolName
        self.accessibilityLabel = accessibilityLabel ?? title
    }
}

/// A first-level menu row: either an action or a structural separator, so the
/// AppKit adapter and the tests share exactly the same layout.
public enum MenuBarRow: Equatable {
    case separator
    case item(MenuBarEntry)
}

public struct MenuBarState: Equatable {
    public enum Emphasis: Equatable { case normal, attention, working, foreground }

    public var hosts: [MenuBarHost]
    public var attentionCount: Int
    /// D81: the 「下一个等你处理的 Agent」 queue's length (waiting, error,
    /// stuck, finished unseen) across connected hosts.
    public var queued: Int
    public var macActivity: MacCapabilityActivity
    /// Explicit so the kill switch can disappear the moment the last host
    /// capability is disabled, independent of foreground/working activity.
    public var macCapabilitiesEnabled: Bool
    /// The app's own update, when there is something to report. nil keeps the
    /// menu unchanged for a client that does not check.
    public var update: MenuBarUpdate?
    /// 「演示中」 (FT124-02): the menu row shows it checked and the icon carries a mark.
    public var presenting: Bool
    /// The shell currently holds its PreventUserIdleSystemSleep assertion.
    public var keepAwake: Bool
    /// Deduplicated Agent/phone/browser/away reason for the same assertion.
    public var keepAwakeReason: String
    /// EX1-03: suspected stuck runs, listed only (StuckAgents).
    public var stuck: [MenuBarStuck]

    public init(hosts: [MenuBarHost] = [], attentionCount: Int = 0, queued: Int = 0,
                macActivity: MacCapabilityActivity = .off,
                macCapabilitiesEnabled: Bool? = nil,
                update: MenuBarUpdate? = nil, presenting: Bool = false, keepAwake: Bool = false,
                keepAwakeReason: String = "", stuck: [MenuBarStuck] = []) {
        self.presenting = presenting
        self.hosts = hosts
        self.attentionCount = attentionCount
        self.queued = queued
        self.macActivity = macActivity
        self.macCapabilitiesEnabled = macCapabilitiesEnabled ?? (macActivity != .off)
        self.update = update
        self.keepAwake = keepAwake
        self.keepAwakeReason = keepAwakeReason
        self.stuck = stuck
    }

    /// Host lifecycle operations are shared by Overview and its tests.
    public mutating func addHost(id: UUID, name: String, isLocal: Bool = false, address: String = "") {
        if let index = hosts.firstIndex(where: { $0.id == id }) {
            hosts[index].name = name
            hosts[index].isLocal = isLocal
            hosts[index].address = address
        } else {
            hosts.append(MenuBarHost(id: id, name: name, isLocal: isLocal, address: address))
        }
    }

    public mutating func updateHost(_ id: UUID, status: MenuBarHostStatus? = nil,
                                    waiting: Int? = nil, errors: Int? = nil) {
        guard let index = hosts.firstIndex(where: { $0.id == id }) else { return }
        if let status { hosts[index].status = status }
        if let waiting { hosts[index].waiting = max(0, waiting) }
        if let errors { hosts[index].errors = max(0, errors) }
    }

    public mutating func removeHost(_ id: UUID) { hosts.removeAll { $0.id == id } }

    /// Host rows in the user's saved order (HostStore, OR-015). A host that has
    /// a session but is no longer saved follows, by name and then id, so the
    /// order never depends on UUIDs or on dictionary iteration.
    public static func ordered(_ rows: [MenuBarHost], savedOrder: [UUID]) -> [MenuBarHost] {
        ordered(rows, id: \.id, name: \.displayName, savedOrder: savedOrder)
    }

    /// The same order for any per-host list (the attention panel's hosts, L4),
    /// so every surface lists the user's hosts the way the menu does.
    public static func ordered<Item>(_ items: [Item], id: (Item) -> UUID, name: (Item) -> String,
                                     savedOrder: [UUID]) -> [Item] {
        let rank = Dictionary(savedOrder.enumerated().map { ($1, $0) }, uniquingKeysWith: { first, _ in first })
        return items.sorted { a, b in
            let (ia, ib) = (id(a), id(b))
            switch (rank[ia], rank[ib]) {
            case let (x?, y?): return x < y
            case (_?, nil): return true
            case (nil, _?): return false
            case (nil, nil):
                let (na, nb) = (name(a), name(b))
                if na != nb { return na < nb }
                return ia.uuidString < ib.uuidString
            }
        }
    }

    /// Replaces the host list with the rows of the hosts that have a live
    /// session, in the saved host order. A host that stays keeps the attention
    /// counts its page reported; a host without a session is dropped, so a
    /// saved host nobody connected cannot mark the Dock badge unknown.
    public mutating func sync(hosts rows: [MenuBarHost], savedOrder: [UUID]) {
        let counts = Dictionary(hosts.map { ($0.id, ($0.waiting, $0.errors)) }, uniquingKeysWith: { $1 })
        hosts = Self.ordered(rows, savedOrder: savedOrder).map { row in
            var next = row
            if let old = counts[row.id] { (next.waiting, next.errors) = old }
            return next
        }
    }

    public var waiting: Int {
        var total = 0
        for host in hosts where host.connected { total += host.waiting }
        return total
    }
    public var errors: Int {
        var total = 0
        for host in hosts where host.connected { total += host.errors }
        return total
    }
    /// Only a genuinely undeterminable state counts as unknown; a closed
    /// window or a stopped reconnect is a known, actionable state.
    public var unknown: Int {
        var total = 0
        for host in hosts {
            if case .unknown = host.status { total += 1 }
        }
        return total
    }
    /// Hosts whose confirmed counts cannot be trusted right now. A deferred host
    /// was never tried and a local runtime that failed to start runs nothing, so
    /// neither hides anything; the failed start still counts as a fault.
    public var disconnected: Int {
        var total = 0
        for host in hosts where !host.connected && host.status != .deferred && !host.notRunning {
            total += 1
        }
        return total
    }
    public var hostFaults: Int {
        var total = 0
        for host in hosts where host.status.needsUserAction { total += 1 }
        return total
    }

    public var dockBadge: String? {
        let count = waiting + errors
        if disconnected > 0 { return count > 0 ? "\(count)?" : "?" }
        return count > 0 ? "\(count)" : nil
    }

    public var emphasis: Emphasis {
        switch macActivity {
        case .foreground: return .foreground
        case .working: return .working
        case .off, .on: return attentionCount > 0 || waiting + errors > 0 ? .attention : .normal
        }
    }

    /// The status-item symbol: Mac work in the foreground or running first,
    /// then 「演示中」, then whether Mac capabilities are on.
    public func iconSymbol(macEnabled: Bool) -> String {
        switch emphasis {
        case .foreground: return "exclamationmark.triangle.fill"
        case .working: return "hand.point.up.left.fill"
        case .attention, .normal:
            if presenting { return "play.rectangle.fill" }
            return macEnabled ? "hand.raised" : "rectangle.stack.fill"
        }
    }

    /// The icon's small attention dot: confirmed agent work exists.
    public var needsAttentionBadge: Bool { attentionCount > 0 || waiting + errors > 0 }

    /// A second, independent mark for hosts that cannot recover on their own.
    public var needsHostFaultBadge: Bool { hosts.contains { $0.status.needsUserAction } }

    public var tooltip: String {
        let hostStatus: String
        if hosts.isEmpty {
            hostStatus = "尚未添加主机"
        } else {
            var parts = ["\(waiting) 个 Agent 等你回答", "\(errors) 个出错"]
            let disc = disconnected
            let faults = hostFaults
            if disc > 0 { parts.append("\(disc) 台主机未连接") }
            if faults > 0 { parts.append("\(faults) 台主机需要处理") }
            if !stuck.isEmpty { parts.append("\(stuck.count) 个疑似卡住") }
            hostStatus = parts.joined(separator: " · ")
        }
        let awake = keepAwake ? "；\(KeepAwake.tooltip(reason: keepAwakeReason))" : ""
        return "Argo；\(presenting ? "演示中；" : "")\(macActivity.label)；等你回答 \(attentionCount)；\(hostStatus)\(awake)"
    }

    /// The generic check row would duplicate the status row while an update
    /// runs; it stays available next to an offer so the user can re-check.
    private var showsManualCheck: Bool {
        switch update {
        case .checking, .downloading, .installing, .installed, .unavailable: return false
        default: return true
        }
    }

    private func updateEntry(_ update: MenuBarUpdate) -> MenuBarEntry {
        switch update {
        case .checking:
            return MenuBarEntry(title: "正在检查更新…", command: .checkUpdate, enabled: false,
                                symbolName: "arrow.triangle.2.circlepath",
                                accessibilityLabel: "正在检查 Argo 更新")
        case .available(let build, let host):
            return MenuBarEntry(title: "有新版本 build \(build) · 更新并重启", command: .updateNow,
                                symbolName: "arrow.down.circle.fill",
                                accessibilityLabel: "有新版本 build \(build)，来自 \(host)；点击确认后更新并重启")
        case .awaitingIdle(let build, let host, let remaining):
            let names = remaining.prefix(2).map { $0.replacingOccurrences(of: "（工作中）", with: "") }.joined(separator: "、")
            let more = remaining.count > 2 ? "…" : ""
            return MenuBarEntry(title: "等 Agent 空闲后更新（还剩 \(remaining.count) 个：\(names)\(more)）", command: .updateNow,
                                symbolName: "clock",
                                accessibilityLabel: "build \(build) 来自 \(host)，等 \(remaining.count) 个 Agent 空闲后提醒；点击查看名单，可以现在更新或取消提醒")
        case .idleReady(let build, let host):
            return MenuBarEntry(title: "Agent 都空闲了 · 更新到 build \(build)", command: .updateNow,
                                symbolName: "arrow.down.circle.fill",
                                accessibilityLabel: "Agent 都空闲了，可以更新到 build \(build)，来自 \(host)；点击确认后更新并重启")
        case .conflict(let build):
            return MenuBarEntry(title: "更新冲突（build \(build)）· 查看", command: .updateNow,
                                symbolName: "exclamationmark.triangle",
                                accessibilityLabel: "多台远程发布了同一个 build \(build) 但提交不同；点击查看，不会安装")
        case .rejected(let build):
            return MenuBarEntry(title: "更新不可用：build \(build) 的签名者不一致", command: .checkUpdate, enabled: false,
                                symbolName: "exclamationmark.triangle",
                                accessibilityLabel: "远程提供的 build \(build) 都不是由当前 Argo 的签名者签名的；可在签名一致的远程上重新发布后再次检查")
        case .downloading(let progress):
            let percent = Int((min(max(progress, 0), 1) * 100).rounded())
            return MenuBarEntry(title: "正在下载更新… \(percent)%", command: .updateNow, enabled: false,
                                symbolName: "arrow.down.circle",
                                accessibilityLabel: "正在下载 Argo 更新，\(percent)%")
        case .installing:
            return MenuBarEntry(title: "正在安装更新…", command: .updateNow, enabled: false,
                                symbolName: "gearshape",
                                accessibilityLabel: "正在安装 Argo 更新")
        case .installed(let build):
            return MenuBarEntry(title: "新版本已安装（build \(build)）", command: .checkUpdate, enabled: false,
                                symbolName: "checkmark.circle",
                                accessibilityLabel: "新版本 build \(build) 已安装，请手动打开 Argo")
        case .unavailable(let reason):
            return MenuBarEntry(title: "更新不可用：\(reason)", command: .checkUpdate, enabled: false,
                                symbolName: "exclamationmark.triangle",
                                accessibilityLabel: "Argo 更新不可用，\(reason)")
        }
    }

    /// How many waiting Agents the Dock menu names before it summarizes.
    public static let dockAgentLimit = 8

    /// The Dock's right-click menu (MAC-07): the same host rows and
    /// 「需要我处理」 Agents as the status menu, for a menu bar icon the notch
    /// or a menu bar manager hides. AppKit appends the standard Dock items
    /// (Options, Show All Windows, Hide, Quit) itself.
    public func dockEntries(agents: [DockAgent], nextShortcut: String) -> [MenuBarRow] {
        var rows: [MenuBarRow] = []
        if !agents.isEmpty {
            rows.append(.item(MenuBarEntry(title: "需要我处理（\(agents.count)）", command: .attention, enabled: false)))
            for agent in agents.prefix(Self.dockAgentLimit) {
                let host = hosts.count > 1 ? " · \(agent.hostName)" : ""
                rows.append(.item(MenuBarEntry(title: "\(agent.title)\(host)", command: .focusAgent(agent.target),
                                               accessibilityLabel: "\(agent.title)，\(agent.hostName)，在等你；点击打开这个 Agent")))
            }
            if agents.count > Self.dockAgentLimit {
                rows.append(.item(MenuBarEntry(title: "还有 \(agents.count - Self.dockAgentLimit) 个，按 \(nextShortcut) 依次打开",
                                               command: .attention, enabled: false)))
            }
            rows.append(.separator)
        }
        rows += hosts.map { host in
            .item(MenuBarEntry(title: host.title, command: host.command,
                               symbolName: host.status.symbolName,
                               accessibilityLabel: host.accessibilityLabel))
        }
        if !hosts.isEmpty { rows.append(.separator) }
        rows.append(.item(MenuBarEntry(title: "新建 Agent…", command: .newAgent, enabled: !hosts.isEmpty,
                                       accessibilityLabel: "在最近使用的窗口里新建 Agent")))
        return rows
    }

    /// FT23-01: opens the confirm on the front host's page.
    public static let leaveLabel = "我先走了：离开前一次设好通知、本地唤醒和给 Agent 的交代"

    /// Ordered first-level actions. The AppKit adapter attaches the existing
    /// Mac-capability submenu to `macCapabilities`; the kill switch is direct
    /// and only present while at least one capability is enabled.
    public var menuEntries: [MenuBarRow] {
        var rows: [MenuBarRow] = [
            .item(MenuBarEntry(title: "打开 Argo", command: .open,
                               accessibilityLabel: "打开 Argo 窗口，快捷键 Command-O")),
            .separator,
        ]
        rows += hosts.map { host in
            .item(MenuBarEntry(title: host.title, command: host.command,
                               symbolName: host.status.symbolName,
                               accessibilityLabel: host.accessibilityLabel))
        }
        rows.append(.item(MenuBarEntry(title: "添加远程…", command: .addHost,
                                       accessibilityLabel: "添加远程")))
        rows.append(.separator)
        if let update { rows.append(.item(updateEntry(update))) }
        if showsManualCheck {
            rows.append(.item(MenuBarEntry(title: "检查更新…", command: .checkUpdate,
                                           accessibilityLabel: "检查 Argo 更新")))
        }
        rows.append(.separator)
        rows.append(.item(MenuBarEntry(
            title: attentionCount > 0 ? "等你回答（\(attentionCount)）…" : "等你回答…",
            command: .attention,
            enabled: attentionCount > 0,
            accessibilityLabel: attentionCount > 0
                ? "等你回答，\(attentionCount) 项"
                : "当前没有等你回答的 Agent")))
        // D81: the same queue as ⌃⌘J and ⌃⌥Space.
        rows.append(.item(MenuBarEntry(
            title: "下一个等你处理的 Agent",
            command: .nextAttention,
            enabled: queued > 0,
            accessibilityLabel: "跳到下一个等你处理的 Agent，快捷键 Control-Command-J")))
        if !stuck.isEmpty {
            rows.append(.item(MenuBarEntry(title: "疑似卡住（\(stuck.count)）", command: .stuckHeader, enabled: false,
                                           accessibilityLabel: "疑似卡住的 Agent，\(stuck.count) 个，只列出，不发通知")))
            rows += stuck.map { .item(MenuBarEntry(title: $0.title, command: .stuckAgent($0.target),
                                                   accessibilityLabel: "\($0.title)，点击打开这个 Agent")) }
        }
        rows.append(.item(MenuBarEntry(title: "我先走了…", command: .leave,
                                       enabled: hosts.contains(where: \.connected),
                                       accessibilityLabel: Self.leaveLabel)))
        rows.append(.separator)
        rows.append(.item(MenuBarEntry(
            title: macActivity.label, command: .macCapabilities,
            accessibilityLabel: "\(macActivity.label)，打开 Mac 能力子菜单")))
        if macCapabilitiesEnabled {
            rows.append(.item(MenuBarEntry(title: "全部关闭 Mac 能力", command: .disableAll,
                                           accessibilityLabel: "全部关闭 Mac 能力")))
        }
        // FT124-02: not the kill switch (D67); every grant stays as it is.
        rows.append(.item(MenuBarEntry(
            title: presenting ? "结束演示" : "开始演示",
            command: .presentation,
            symbolName: presenting ? "checkmark" : "play.rectangle",
            accessibilityLabel: presenting
                ? "正在演示，Agent 不会在前台操作 App；点击结束演示"
                : "开始演示：Agent 要在前台操作 App 时不弹卡片、不等空闲接管")))
        rows.append(.separator)
        rows.append(.item(MenuBarEntry(title: "退出 Argo", command: .quit,
                                       accessibilityLabel: "退出 Argo，快捷键 Command-Q")))
        return rows
    }
}
