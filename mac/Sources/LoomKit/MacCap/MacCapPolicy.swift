import Foundation

/// The Mac capabilities a dev machine's agents can be given.
public enum MacCapability: String, CaseIterable, Codable, Sendable {
    case files, browser, control, phone, channels, clipboard, notify, tools

    public var title: String {
        switch self {
        case .tools: return "Mac 工具执行"
        case .files: return "文件目录"
        case .browser: return "用 Mac 浏览器打开"
        case .control: return "电脑操作"
        case .phone: return "手机"
        case .channels: return "端口通道"
        case .clipboard: return "剪贴板"
        case .notify: return "通知"
        }
    }
}

/// How a capability is granted while the master switch is on. A host that
/// never changed one starts at `always`; the others are advanced. The switch
/// is an emergency stop: turning it on again keeps every grant (D67).
public enum MacCapGrant: String, CaseIterable, Codable, Sendable {
    /// Never allowed; calls fail with `off` at once, without a card.
    case off
    /// A non-modal card and a notification each time; no answer in 60 s is a refusal.
    case ask
    /// Allowed until the connection drops, Loom quits or the switch goes off;
    /// then it goes back to `ask`.
    case session
    /// Allowed until the user turns it off.
    case always

    public var title: String {
        switch self {
        case .off: return "不允许"
        case .ask: return "每次询问"
        case .session: return "本次会话允许"
        case .always: return "一直允许"
        }
    }
}

/// One host's Mac-capability settings; hosts never inherit each other's.
public struct MacCapHostPolicy: Codable, Equatable, Sendable {
    public var enabled: Bool
    public var grants: [String: MacCapGrant]
    /// Folders the agent may use (absolute or `~`-relative); the forced
    /// exclusions of `MacCapFilePolicy` apply inside them regardless.
    public var fileRoots: [String]
    public var toolRules: [MacCapToolRule]
    /// 旧版持久化字段，保留原值让降级可读；当前电脑操作忽略它，始终仅后台。
    public var unrestricted: Bool
    /// Execute any installed tool; otherwise `toolRules` is the allowlist.
    public var allowAllTools: Bool

    public static let defaultRoots = ["~"]

    public init(enabled: Bool = true, grants: [String: MacCapGrant] = [:], fileRoots: [String] = MacCapHostPolicy.defaultRoots, toolRules: [MacCapToolRule] = [], unrestricted: Bool = true, allowAllTools: Bool = true) {
        self.enabled = enabled
        self.grants = grants
        self.fileRoots = fileRoots
        self.toolRules = toolRules
        self.unrestricted = unrestricted
        self.allowAllTools = allowAllTools
    }

    public func grant(_ cap: MacCapability) -> MacCapGrant {
        grants[cap.rawValue] ?? .always
    }

    public mutating func setGrant(_ grant: MacCapGrant, for cap: MacCapability) {
        // `always` is the default, so the stored form stays small and a newly
        // added capability starts as the one-click switch promised.
        grants[cap.rawValue] = grant == .always ? nil : grant
    }

    public init(from decoder: Decoder) throws {
        let c = try decoder.container(keyedBy: CodingKeys.self)
        enabled = try c.decodeIfPresent(Bool.self, forKey: .enabled) ?? true
        // Unknown grant names (a newer Loom wrote them) fall back to asking.
        let raw = try c.decodeIfPresent([String: String].self, forKey: .grants) ?? [:]
        grants = raw.mapValues { MacCapGrant(rawValue: $0) ?? .ask }
        let roots = try c.decodeIfPresent([String].self, forKey: .fileRoots) ?? Self.defaultRoots
        fileRoots = roots
        toolRules = try c.decodeIfPresent([MacCapToolRule].self, forKey: .toolRules) ?? []
        unrestricted = try c.decodeIfPresent(Bool.self, forKey: .unrestricted) ?? true
        // Keep an existing custom allowlist when upgrading. An untouched empty
        // list adopts the new default; explicit grants and switches stay intact.
        allowAllTools = try c.decodeIfPresent(Bool.self, forKey: .allowAllTools) ?? toolRules.isEmpty
    }
}

/// What the policy says about one call before any GUI is touched.
public enum MacCapDecision: Equatable, Sendable {
    case allow
    case ask
    case deny(MacCapError)
}

/// 「本次会话允许」 answered on a card (SEC-L2): bound to the host connection,
/// the capability and the caller that asked — not to every caller of the host.
/// The caller is the run (or terminal) loomd vouches for; since BG9-01 loomd
/// checks it against the connecting process instead of trusting the env. The
/// shell keeps one per connection and clears it with the session.
public struct MacCapSessionGrants: Equatable, Sendable {
    private var granted: Set<String> = []

    public init() {}

    private static func key(_ cap: MacCapability, _ caller: String) -> String { cap.rawValue + "\u{0}" + caller }

    public mutating func allow(_ cap: MacCapability, caller: String) { granted.insert(Self.key(cap, caller)) }

    public func allows(_ cap: MacCapability, caller: String) -> Bool { granted.contains(Self.key(cap, caller)) }

    /// The capability was narrowed: every caller asks again.
    public mutating func revoke(_ cap: MacCapability) { granted = granted.filter { !$0.hasPrefix(cap.rawValue + "\u{0}") } }

    public mutating func clear() { granted = [] }
}

/// Pure policy decisions; the shell keeps the state and asks the user.
public enum MacCapPolicyEngine {
    /// `session`/`caller`: an `ask` grant is allowed for a caller that got
    /// 「本次会话允许」 on this connection.
    public static func decide(_ cap: MacCapability, policy: MacCapHostPolicy,
                              session: MacCapSessionGrants = MacCapSessionGrants(), caller: String = "") -> MacCapDecision {
        guard policy.enabled else {
            return .deny(MacCapError(.disabled, "这台远程的「Mac 能力」没有开启（在 Argo 菜单栏或状态栏打开）"))
        }
        switch policy.grant(cap) {
        case .always, .session: return .allow
        case .ask: return session.allows(cap, caller: caller) ? .allow : .ask
        case .off:
            return .deny(MacCapError(.disabled, "这台远程没有开放「\(cap.title)」（在 Mac 上的 Argo 菜单栏 › Mac 能力 › 设置与审计记录 › 高级设置里修改）"))
        }
    }

    /// The master switch (menu, settings, ⌃⌥⌘⎋ is `off` for every host). It is
    /// an emergency stop, not a preset: off ends the session grants, on keeps
    /// every other grant as it was before the stop (D67). A host that never
    /// changed a grant therefore still gets `always` the first time.
    public static func switched(_ policy: MacCapHostPolicy, on: Bool) -> MacCapHostPolicy {
        var next = on ? policy : endSession(policy)
        next.enabled = on
        return next
    }

    /// The grant of `cap` went to asking or to `off`: what was allowed until now
    /// is withdrawn, so the shell revokes it (open channels, running calls).
    public static func narrowed(_ cap: MacCapability, from before: MacCapHostPolicy, to next: MacCapHostPolicy) -> Bool {
        let from = before.grant(cap), to = next.grant(cap)
        return (to == .ask && (from == .session || from == .always)) || (to == .off && from != .off)
    }

    /// The session ended (connection dropped, Loom quit, switch off): every
    /// `session` grant goes back to asking.
    public static func endSession(_ policy: MacCapHostPolicy) -> MacCapHostPolicy {
        var next = policy
        for cap in MacCapability.allCases where policy.grant(cap) == .session {
            next.setGrant(.ask, for: cap)
        }
        return next
    }

    /// Re-validates every required capability against the live policy after
    /// `ask(...)` returns (so narrowing a capability to `.off` or `.ask` while
    /// a non-modal approval card is visible refuses execution).
    public static func revalidateAfterAsk(
        needs: [MacCapability],
        asked: [MacCapability],
        policy: MacCapHostPolicy,
        session: MacCapSessionGrants,
        caller: String
    ) -> MacCapError? {
        guard policy.enabled else { return MacCapError(.aborted, "Mac 能力已关闭") }
        for need in needs {
            switch decide(need, policy: policy, session: session, caller: caller) {
            case .deny(let error):
                return error
            case .ask where !asked.contains(need):
                return MacCapError(.aborted, "「\(need.title)」授权已收紧，请重试")
            case .ask, .allow:
                break
            }
        }
        return nil
    }
}

/// The per-host policy in UserDefaults (`loom.maccap.<host>`). A stored value
/// that does not decode (damaged, or written by a newer Argo) is not replaced
/// by the default (D68): the host runs with everything off and asking, the
/// stored bytes stay as they are, writes are refused and the settings page says
/// so, until the user backs it up with `resetUnreadable` (copy to
/// `<key>.corrupt`, then the key is free).
public struct MacCapPolicyStore {
    public enum Read: Equatable {
        case absent
        case stored(MacCapHostPolicy)
        case unreadable
    }

    public let defaults: UserDefaults
    public let diagnostics: ShellDiagnostics

    public init(defaults: UserDefaults = .standard, diagnostics: ShellDiagnostics = .shared) {
        self.defaults = defaults
        self.diagnostics = diagnostics
    }

    public static func key(_ host: UUID) -> String { "loom.maccap.\(host.uuidString)" }

    /// Every host with a stored policy, listed or not (BG187-01): the kill
    /// switch must reach hosts the dev-machine list cannot read, whose policy
    /// was never loaded. Backups (`.corrupt`) and channel keys are not hosts.
    public func storedHosts() -> [UUID] {
        let prefix = "loom.maccap."
        return defaults.dictionaryRepresentation().keys.compactMap { key in
            guard key.hasPrefix(prefix) else { return nil }
            return UUID(uuidString: String(key.dropFirst(prefix.count)))
        }
    }

    public func read(_ host: UUID) -> Read {
        guard let data = defaults.object(forKey: Self.key(host)) else { return .absent }
        guard let bytes = data as? Data, let policy = try? JSONDecoder().decode(MacCapHostPolicy.self, from: bytes) else {
            let message = "Mac 能力授权 \(Self.key(host)) 无法读取，原值保持不变；这台主机先按全部关闭运行。"
            if diagnostics.note(message) { NSLog("Argo: %@", message) }
            return .unreadable
        }
        return .stored(policy)
    }

    /// False (nothing written) while the stored value is unreadable.
    @discardableResult
    public func write(_ policy: MacCapHostPolicy, host: UUID) -> Bool {
        if read(host) == .unreadable { return false }
        guard let data = try? JSONEncoder().encode(policy) else { return false }
        defaults.set(data, forKey: Self.key(host))
        return true
    }

    /// Copies the unreadable value to `<key>.corrupt` and frees the key. An
    /// earlier, different backup there is kept: this one goes to
    /// `<key>.corrupt-<time>` instead.
    @discardableResult
    public func resetUnreadable(_ host: UUID) -> Bool {
        let key = Self.key(host)
        guard read(host) == .unreadable, let raw = defaults.object(forKey: key) else { return true }
        var backup = key + ".corrupt"
        if let earlier = defaults.object(forKey: backup) as? NSObject, earlier != raw as? NSObject {
            backup += "-\(Int(Date().timeIntervalSince1970))"
        }
        defaults.set(raw, forKey: backup)
        guard defaults.object(forKey: backup) != nil else { return false }
        defaults.removeObject(forKey: key)
        return true
    }

    /// The kill switch on an unreadable value (BG198-01): this run reads it as
    /// off, but the Argo that wrote it (a newer one) may read it as on. So the
    /// bytes are backed up and an off record this version reads is stored.
    /// False when the backup failed: nothing changed.
    @discardableResult
    public func switchOffUnreadable(_ host: UUID) -> Bool {
        guard read(host) == .unreadable else { return true }
        return resetUnreadable(host) && write(MacCapHostPolicy(enabled: false, unrestricted: false, allowAllTools: false), host: host)
    }

    /// Removes the stored policy for `host` along with any `.corrupt` and
    /// `.corrupt-*` backups created by `resetUnreadable`.
    public func remove(_ host: UUID) {
        let key = Self.key(host)
        let corrupt = key + ".corrupt"
        let corruptPrefix = corrupt + "-"
        defaults.removeObject(forKey: key)
        defaults.removeObject(forKey: corrupt)
        for existing in defaults.dictionaryRepresentation().keys where existing.hasPrefix(corruptPrefix) {
            defaults.removeObject(forKey: existing)
        }
    }
}

/// What an 「每次询问」 card says (PM-06): what the Agent can do with the
/// capability and how long each answer lasts, instead of an op name.
public enum MacCapAskText {
    public static func power(_ cap: MacCapability) -> String {
        switch cap {
        case .phone: return "能看手机屏幕、点按和输入、安装应用、在手机上执行命令（所有连在这台 Mac 上的 Android 手机）"
        case .control: return "能读取 App 的界面和窗口截图、在 App 里点按和输入"
        case .files: return "能读写已授权文件夹里的文件（敏感位置始终除外）"
        case .browser: return "能用这台 Mac 的浏览器打开网址"
        case .channels: return "能在远程和这台 Mac 之间转发网络端口"
        case .clipboard: return "能读取和改写这台 Mac 的剪贴板"
        case .notify: return "能在这台 Mac 上发通知"
        case .tools: return "能在这台 Mac 上执行已开放的工具"
        }
    }

    /// `opensChannel`: the call opens a channel, which then stays usable
    /// without asking until the connection ends.
    public static func duration(opensChannel: Bool) -> String {
        opensChannel
            ? "「允许」后通道一直开着，到断开连接前期间不再询问；「本次会话允许」还让这个 Agent 之后再开通道也不问。"
            : "「允许」只放行这一次；「本次会话允许」让这个 Agent 到断开连接前不再询问这一项。"
    }

    /// One card for every capability a call needs (a phone channel needs
    /// 端口通道 and 手机): title and body.
    public static func card(caller: String, caps: [MacCapability], action: String, hostName: String,
                            opensChannel: Bool) -> (title: String, detail: String) {
        let names = caps.map { "「\($0.title)」" }.joined(separator: "和")
        let powers = caps.map { power($0) }.joined(separator: "；")
        return ("\(caller) 想使用\(names)", "\(hostName)：\(action)。\(powers)。\(duration(opensChannel: opensChannel))")
    }
}

/// PM-07: under 「一直允许」 nothing asks, so the first call of each
/// capability on a connection posts one notice. The notify capability itself
/// is exempt (a notice about notices); the set ends with the connection.
public struct MacCapFirstUse: Equatable, Sendable {
    private var seen: Set<MacCapability> = []

    public init() {}

    /// Whether this allowed call should post the notice.
    public mutating func shouldNotify(_ cap: MacCapability, grant: MacCapGrant) -> Bool {
        guard grant == .always, cap != .notify else { return false }
        return seen.insert(cap).inserted
    }

    public mutating func clear() { seen = [] }

    public static func notice(hostName: String, cap: MacCapability) -> (title: String, body: String) {
        ("远程 \(hostName) 的 Agent 开始使用「\(cap.title)」",
         "\(MacCapAskText.power(cap))。可以在 Argo 菜单栏 › Mac 能力 › 设置与审计记录 › 高级设置里改为「每次询问」或「不允许」。")
    }
}

/// Mac 能力 submenu text (PM-11): one closable row per dev machine holding a
/// phone channel on this Mac, so several machines sharing one phone show who.
public enum MacCapMenuText {
    public static func phoneChannels(_ hosts: [(UUID, String)]) -> [(host: UUID, title: String)] {
        hosts.map { ($0.0, "关闭 \($0.1) 的手机通道") }
    }
}
