import Foundation

/// D66 修订: one decision covers every host. The Mac user allows Agents to use
/// the Argo browser once ("允许你所有主机上的 Agent 使用 Argo 浏览器（带你的登录
/// 状态）"); every host connection — those added later too, and every
/// reconnect — then holds a grant for all of its workspaces, and one revoke
/// ends them all. The decision persists across launches. Sleep, screen sleep
/// and a session switch only suspend it: the connections revoke their live
/// grants and grant again on wake.
public struct BrowserAgentAccessStore {
    private let defaults: UserDefaults
    private let key: String

    public init(defaults: UserDefaults = .standard, key: String = "loom.browser.agentAccess") {
        self.defaults = defaults
        self.key = key
    }

    /// R8: 默认允许 Agent 使用浏览器（双向通道全权限）；用户仍可在开关里手动关闭。
    /// 显式写入过的值（含 false）优先于默认值，所以关闭后重启仍保持关闭。
    public var allowed: Bool {
        get { defaults.object(forKey: key) as? Bool ?? true }
        nonmutating set { defaults.set(newValue, forKey: key) }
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
