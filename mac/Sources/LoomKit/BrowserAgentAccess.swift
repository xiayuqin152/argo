import Foundation

/// D66 修订: one decision covers every host. The Mac user allows Agents to use
/// the Argo browser once ("允许你所有主机上的 Agent 使用 Argo 浏览器（带你的登录
/// 状态）"); every host connection — those added later too, and every
/// reconnect — then holds a grant for all of its workspaces, and one revoke
/// ends them all. The decision persists across launches. Sleep, screen sleep
/// and a session switch only suspend it: the connections revoke their live
/// grants and grant again on wake.
public struct BrowserAgentAccessStore {
    public static let defaultKey = "loom.browser.agentAccess"
    public static let defaultAllowWhenLockedKey = "loom.browser.allowWhenLocked"
    private let defaults: UserDefaults
    private let key: String
    private let allowWhenLockedKey: String

    public init(defaults: UserDefaults = .standard,
                key: String = Self.defaultKey,
                allowWhenLockedKey: String = Self.defaultAllowWhenLockedKey) {
        self.defaults = defaults
        self.key = key
        self.allowWhenLockedKey = allowWhenLockedKey
    }

    /// R8: 默认允许 Agent 使用浏览器（双向通道全权限）；用户仍可在开关里手动关闭。
    /// 显式写入过的值（含 false）优先于默认值，所以关闭后重启仍保持关闭。
    public var allowed: Bool {
        get { defaults.object(forKey: key) as? Bool ?? true }
        nonmutating set { defaults.set(newValue, forKey: key) }
    }

    /// Settings › 浏览器 「锁屏或熄屏时仍允许 Agent 使用浏览器」.
    /// 默认开启：Mac 未进入系统休眠时，锁屏、熄屏或切换会话不撤销浏览器授权；
    /// 关闭后锁屏/熄屏暂停授权，亮屏或回到会话时自动恢复。
    public var allowWhenLocked: Bool {
        get { defaults.object(forKey: allowWhenLockedKey) as? Bool ?? true }
        nonmutating set { defaults.set(newValue, forKey: allowWhenLockedKey) }
    }

    /// The page's `{type:"browserLockAccess", allowWhenLocked}`; nil when malformed.
    public static func requestedAllowWhenLocked(_ body: [String: Any]) -> Bool? {
        body["allowWhenLocked"] as? Bool
    }
}

/// Live Mac sleep / lock facts feeding `BrowserAgentAccess`. System sleep
/// always suspends grants; screen sleep, lock screen and user-session switches
/// suspend only when `allowWhenLocked` is false.
public struct BrowserSuspensionState: Equatable, Sendable {
    public var systemSleeping = false
    public var screenAsleep = false
    public var screenLocked = false
    public var sessionInactive = false

    public init(systemSleeping: Bool = false, screenAsleep: Bool = false,
                screenLocked: Bool = false, sessionInactive: Bool = false) {
        self.systemSleeping = systemSleeping
        self.screenAsleep = screenAsleep
        self.screenLocked = screenLocked
        self.sessionInactive = sessionInactive
    }

    public func reason(allowWhenLocked: Bool) -> String? {
        if systemSleeping { return "sleep" }
        guard !allowWhenLocked else { return nil }
        if screenLocked || sessionInactive { return "lock" }
        if screenAsleep { return "sleep" }
        return nil
    }
}

public extension NativeBridge {
    /// Settings › 浏览器 「锁屏或熄屏时仍允许 Agent 使用浏览器」 (`window.loomNative.browserLockAccess`).
    static func browserLockAccess(allowWhenLocked: Bool) -> String {
        script(#"{"type":"browserLockAccess","allowWhenLocked":\#(allowWhenLocked)}"#)
    }
}

public extension BrowserGrant {
    /// The workspace of a grant that covers all of a loomd's workspaces.
    static let allWorkspaces = "*"

    func covers(_ workspace: String) -> Bool { Self.scope(self.workspace, covers: workspace) }

    static func scope(_ scope: String, covers workspace: String) -> Bool {
        scope == allWorkspaces || scope == workspace
    }
}

/// What one host connection does to match the global decision.
public enum BrowserGrantAction: Equatable, Sendable {
    case none
    /// Grant every workspace (a loomd whose hello lists the "all" scope).
    case grantAll
    /// An older loomd only takes workspace grants: answer its request for
    /// this workspace without asking again.
    case grantWorkspace(String)
    case revoke
}

public enum BrowserGrantPlan {
    /// `held` is the scope of the grant this connection holds or has asked
    /// for (nil: none); `requested` is a workspace the server is asking for.
    public static func reconcile(allowed: Bool, suspended: Bool, ready: Bool, supportsAll: Bool,
                                 held: String?, requested: String? = nil) -> BrowserGrantAction {
        guard ready else { return .none }
        guard allowed, !suspended else { return held == nil ? .none : .revoke }
        if supportsAll { return held == BrowserGrant.allWorkspaces ? .none : .grantAll }
        guard let requested, !requested.isEmpty, held != requested else { return .none }
        return .grantWorkspace(requested)
    }

    /// The hello's `grantScopes` (absent before D66 修订).
    public static func supportsAll(hello: [String: Any]) -> Bool {
        (hello["grantScopes"] as? [String])?.contains("all") == true
    }
}
