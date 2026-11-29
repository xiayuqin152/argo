import Foundation

/// 电脑操作的共同边界。前台操作已移交用户；任何授权档位都不能打开 HID 路径。
public enum MacCapBackgroundPolicy {
    public static let inputQuietSeconds: Double = 1
    public static let actions: Set<String> = ["AXPress", "AXConfirm", "AXPick", "AXIncrement", "AXDecrement", "AXShowMenu", "AXCancel"]

    public static func authorizeRequest(_ request: MacCapRequest) throws {
        if request.bool("allowForeground") {
            throw MacCapError(.denied, "电脑操作只在后台执行，不会接管你的鼠标或前台；这一步请你在 Mac 上操作")
        }
    }

    public static func authorizeTarget(_ pid: Int32?, hostPid: Int32, frontmostPid: Int32?,
                                       idleSeconds: Double, cancelled: Bool) throws {
        try MacCapInputGate.authorizeExternalTarget(pid, hostPid: hostPid)
        if cancelled { throw MacCapError(.aborted, "操作已取消") }
        guard let frontmostPid else { throw MacCapError(.unavailable, "读不到当前前台 App，已暂停电脑操作") }
        guard pid != frontmostPid else {
            throw MacCapError(.aborted, "你正在使用目标 App，电脑操作已暂停；切到其他 App 后再试")
        }
        guard idleSeconds.isFinite, idleSeconds >= inputQuietSeconds else {
            throw MacCapError(.aborted, "你正在使用键盘或鼠标，电脑操作已暂停；空闲后再试")
        }
    }

    public static func authorizeAction(_ action: String) throws {
        guard actions.contains(action) else {
            throw MacCapError(.denied, "后台电脑操作不支持 \(action)，这一步请你在 Mac 上操作")
        }
    }
}

/// 幂等启动：运行中的 App 不再收到 reopen，避免 App 自行把主窗口拉到前台。
public enum MacCapAppOpen {
    public struct Result: Equatable, Sendable {
        public let pid: Int32
        public let alreadyRunning: Bool
    }

    @MainActor
    public static func ensureRunning(existingPid: Int32?, launch: () async throws -> Int32) async throws -> Result {
        if let existingPid { return Result(pid: existingPid, alreadyRunning: true) }
        return Result(pid: try await launch(), alreadyRunning: false)
    }
}
