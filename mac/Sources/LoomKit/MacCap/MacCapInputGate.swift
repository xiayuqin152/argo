import Foundation

/// Focus readback used by the native input boundary. The AppKit caller fills
/// it from real AX reads; tests can exercise the same gate with explicit
/// identities and a post closure.
public struct MacCapFocusReadback: Equatable, Sendable {
    public let frontmostPid: Int32?
    public let focusedElementMatches: Bool
    public let focusedWindowMatches: Bool

    public init(frontmostPid: Int32?, focusedElementMatches: Bool,
                focusedWindowMatches: Bool) {
        self.frontmostPid = frontmostPid
        self.focusedElementMatches = focusedElementMatches
        self.focusedWindowMatches = focusedWindowMatches
    }
}

public enum MacCapInputGate {
    /// 只核验已有焦点，不建立或修改焦点；前台目标属于用户。
    public static func canPost(targetPid: Int32, hasElement: Bool, hasWindow: Bool,
                               focus: MacCapFocusReadback) -> Bool {
        guard let front = focus.frontmostPid, front != targetPid else { return false }
        if hasElement, !focus.focusedElementMatches { return false }
        guard hasWindow, focus.focusedWindowMatches else { return false }
        return true
    }

}

/// Native confirmation cards/settings are part of the host process. A grant
/// for computer control must never let an Agent approve its own tool or pair
/// record request by AXPress, text input, key events or a coordinate click.
extension MacCapInputGate {
    public static func authorizeExternalTarget(_ targetPid: Int32?, hostPid: Int32) throws {
        guard let targetPid, targetPid > 0 else { throw MacCapError(.denied, "无法识别目标 App，未执行输入") }
        guard targetPid != hostPid else { throw MacCapError(.denied, "Agent 不可操作 Argo 自身的授权卡片或设置，请用户在 Mac 上操作") }
    }
}
