import Foundation

/// MAC-11: what the shell gives back when macOS reports memory pressure.
/// Nothing is released while the system is fine: every relief costs a reload
/// or a replay later (U154), so it only happens when the Mac is short of
/// memory, and each one is noted for 性能诊断.
public enum MemoryPressureLevel: String, Equatable, Sendable {
    case normal, warning, critical
}

public enum MemoryRelief: Equatable, Sendable {
    /// Put browser tabs out of sight for at least this long to sleep now
    /// (FT65-02's sleep with a shorter limit: same holds, last frame and
    /// scroll kept, loaded again when shown).
    case sleepIdleBrowserTabs(idle: TimeInterval)
    /// Tell the page; it lowers the live xterm budget (hidden terminals
    /// replay from ptyd when shown again).
    case notifyPage
    /// End the windows MAC-10 keeps hidden.
    case releaseHiddenWindows
}

public enum MemoryPressurePlan {
    public static let idleTab: TimeInterval = 10 * 60

    public static func reliefs(_ level: MemoryPressureLevel) -> [MemoryRelief] {
        switch level {
        case .normal: return [.notifyPage]
        case .warning: return [.sleepIdleBrowserTabs(idle: idleTab), .notifyPage]
        case .critical: return [.sleepIdleBrowserTabs(idle: idleTab), .notifyPage, .releaseHiddenWindows]
        }
    }

    /// The bridge message for the page: `{type:"memoryPressure", level}`.
    public static func pageMessage(_ level: MemoryPressureLevel) -> [String: String] {
        ["type": "memoryPressure", "level": level.rawValue]
    }
}

