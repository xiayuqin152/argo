import Foundation

/// MAC-11: what the shell gives back when macOS reports sustained critical
/// memory pressure. Nothing is released while the system is fine or during
/// transient `.warning` spikes: every relief costs a reload or a replay later
/// (U154), so destructive relief is reserved strictly for sustained `.critical`
/// pressure, and each one is noted for 性能诊断.
public enum MemoryPressureLevel: String, Equatable, Sendable {
    case normal, warning, critical
}

public enum MemoryRelief: Equatable, Sendable {
    /// Put opted-in browser tabs out of sight for at least `idle` to sleep now
    /// (FT65-02's sleep without shortening its limit: same holds, last frame
    /// and scroll kept, loaded again when shown).
    case sleepIdleBrowserTabs(idle: TimeInterval)
    /// Tell the page; it lowers the live xterm budget on `.critical` (hidden
    /// terminals replay from ptyd when shown again) and restores it on `.normal`.
    case notifyPage
    /// End the windows MAC-10 keeps hidden.
    case releaseHiddenWindows
}

public enum MemoryPressurePlan {
    public static func reliefs(_ level: MemoryPressureLevel) -> [MemoryRelief] {
        switch level {
        case .normal: return [.notifyPage]
        case .warning: return []
        case .critical: return [.sleepIdleBrowserTabs(idle: BrowserSleep.idleLimit), .notifyPage, .releaseHiddenWindows]
        }
    }

    /// Only sustained `.critical` pressure clears the occlusion cover snapshot.
    public static func clearsOcclusionSnapshot(_ level: MemoryPressureLevel) -> Bool {
        level == .critical
    }

    /// The bridge message for the page: `{type:"memoryPressure", level}`.
    public static func pageMessage(_ level: MemoryPressureLevel) -> [String: String] {
        ["type": "memoryPressure", "level": level.rawValue]
    }
}

/// Decodes macOS memory-pressure signals from `DispatchSourceMemoryPressure`
/// and `kern.memorystatus_vm_pressure_level`.
public enum MemoryPressureDecoding {
    /// Maps XNU's `kern.memorystatus_vm_pressure_level` (1 = normal, 2 = warn,
    /// 4 = critical) to `MemoryPressureLevel`, or `nil` for unknown values.
    public static func fromSysctl(_ raw: Int32) -> MemoryPressureLevel? {
        switch raw {
        case 1: return .normal
        case 2: return .warning
        case 4: return .critical
        default: return nil
        }
    }

    /// Resolves coalesced `DispatchSourceMemoryPressure` flags. When multiple
    /// bits were ORed before the handler ran (e.g. `.critical` and `.normal`),
    /// prefers `liveLevel()` so a transient spike that already recovered cannot
    /// lock the gate into `.critical`.
    public static func resolve(hasNormal: Bool, hasWarning: Bool, hasCritical: Bool,
                               liveLevel: () -> MemoryPressureLevel?) -> MemoryPressureLevel {
        let bitCount = (hasNormal ? 1 : 0) + (hasWarning ? 1 : 0) + (hasCritical ? 1 : 0)
        if bitCount > 1, let live = liveLevel() {
            return live
        }
        return hasCritical ? .critical : hasWarning ? .warning : .normal
    }
}

/// Filters raw macOS memory-pressure transitions so transient `.warning` and
/// short `.critical` spikes never trigger destructive evictions. `.critical`
/// becomes effective only after staying continuously critical for
/// `criticalSustainDelay`; leaving `.critical` restores `.normal` once.
public struct MemoryPressureGate: Equatable, Sendable {
    public static let criticalSustainDelay: TimeInterval = 20

    public enum Action: Equatable, Sendable {
        case none
        case armCriticalTimer(delay: TimeInterval, token: UInt64)
        case cancelCriticalTimer
        case emit(MemoryPressureLevel)
    }

    public private(set) var rawLevel: MemoryPressureLevel = .normal
    public private(set) var effectiveLevel: MemoryPressureLevel = .normal
    private var pendingCriticalToken: UInt64?
    private var nextToken: UInt64 = 0

    public init() {}

    public mutating func receive(_ next: MemoryPressureLevel) -> Action {
        guard next != rawLevel else { return .none }
        rawLevel = next
        switch next {
        case .critical:
            if effectiveLevel == .critical { return .none }
            nextToken &+= 1
            pendingCriticalToken = nextToken
            return .armCriticalTimer(delay: Self.criticalSustainDelay, token: nextToken)
        case .normal, .warning:
            if pendingCriticalToken != nil {
                pendingCriticalToken = nil
                return .cancelCriticalTimer
            }
            if effectiveLevel == .critical {
                effectiveLevel = .normal
                return .emit(.normal)
            }
            return .none
        }
    }

    public mutating func confirmCritical(token: UInt64,
                                         liveLevel: () -> MemoryPressureLevel? = { nil }) -> Action {
        guard pendingCriticalToken == token, rawLevel == .critical else { return .none }
        pendingCriticalToken = nil
        if let live = liveLevel(), live != .critical {
            rawLevel = live
            if effectiveLevel == .critical {
                effectiveLevel = .normal
                return .emit(.normal)
            }
            return .none
        }
        guard effectiveLevel != .critical else { return .none }
        effectiveLevel = .critical
        return .emit(.critical)
    }

    public mutating func reset() {
        rawLevel = .normal
        effectiveLevel = .normal
        pendingCriticalToken = nil
    }
}

