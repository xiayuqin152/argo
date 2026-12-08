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
    public static let idleTab: TimeInterval = PerformanceMode.eco.pressureBrowserIdleLimit

    public static func reliefs(_ level: MemoryPressureLevel, mode: PerformanceMode = .default) -> [MemoryRelief] {
        switch (mode, level) {
        case (_, .normal):
            return [.notifyPage]
        case (.high, .warning):
            return []
        case (.eco, .warning):
            return [.sleepIdleBrowserTabs(idle: mode.pressureBrowserIdleLimit), .notifyPage]
        case (_, .critical):
            return [.sleepIdleBrowserTabs(idle: mode.pressureBrowserIdleLimit), .notifyPage, .releaseHiddenWindows]
        }
    }

    /// High mode only clears the occlusion snapshot on sustained `.critical`;
    /// eco mode clears it on both `.warning` and `.critical`.
    public static func clearsOcclusionSnapshot(_ level: MemoryPressureLevel, mode: PerformanceMode = .default) -> Bool {
        mode == .eco ? level != .normal : level == .critical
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

/// Filters raw macOS memory-pressure transitions according to `PerformanceMode`:
/// - `.high` (default): transient `.warning` and brief `.critical` spikes are
///   ignored; `.critical` becomes effective only after staying continuously
///   critical for `criticalSustainDelay`, and leaving `.critical` restores
///   `.normal` once.
/// - `.eco`: `.warning` and `.critical` take effect immediately with no sustain
///   delay, matching the conservative memory-saver behavior.
public struct MemoryPressureGate: Equatable, Sendable {
    public static let criticalSustainDelay: TimeInterval = 20

    public enum Action: Equatable, Sendable {
        case none
        case armCriticalTimer(delay: TimeInterval, token: UInt64)
        case cancelCriticalTimer
        case emit(MemoryPressureLevel)
        case emitAndArmCriticalTimer(MemoryPressureLevel, delay: TimeInterval, token: UInt64)
    }

    public private(set) var mode: PerformanceMode
    public private(set) var rawLevel: MemoryPressureLevel = .normal
    public private(set) var effectiveLevel: MemoryPressureLevel = .normal
    private var pendingCriticalToken: UInt64?
    private var nextToken: UInt64 = 0

    public init(mode: PerformanceMode = .default) {
        self.mode = mode
    }

    public mutating func setMode(_ nextMode: PerformanceMode,
                                 liveLevel: () -> MemoryPressureLevel? = { nil }) -> Action {
        guard nextMode != mode else { return .none }
        mode = nextMode
        let currentRaw = liveLevel() ?? rawLevel
        rawLevel = currentRaw
        let hadPending = pendingCriticalToken != nil
        pendingCriticalToken = nil
        if !nextMode.requiresSustainedCritical {
            // Switching to .eco: act immediately on the current system pressure.
            if currentRaw != effectiveLevel {
                effectiveLevel = currentRaw
                return .emit(currentRaw)
            }
            return hadPending ? .cancelCriticalTimer : .none
        }
        // Switching to .high: lift any .warning relief back to .normal; if
        // currently .critical and already active, keep it; if .critical was not
        // yet active (including lifting from .warning while liveLevel is
        // .critical), arm the sustain timer.
        if effectiveLevel == .warning {
            effectiveLevel = .normal
            if currentRaw == .critical {
                nextToken &+= 1
                pendingCriticalToken = nextToken
                return .emitAndArmCriticalTimer(.normal, delay: Self.criticalSustainDelay, token: nextToken)
            }
            return .emit(.normal)
        }
        if effectiveLevel == .critical && currentRaw != .critical {
            effectiveLevel = .normal
            return .emit(.normal)
        }
        if effectiveLevel == .normal && currentRaw == .critical {
            nextToken &+= 1
            pendingCriticalToken = nextToken
            return .armCriticalTimer(delay: Self.criticalSustainDelay, token: nextToken)
        }
        return hadPending ? .cancelCriticalTimer : .none
    }

    public mutating func receive(_ next: MemoryPressureLevel) -> Action {
        guard next != rawLevel else { return .none }
        rawLevel = next
        if !mode.requiresSustainedCritical {
            pendingCriticalToken = nil
            guard next != effectiveLevel else { return .none }
            effectiveLevel = next
            return .emit(next)
        }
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
        guard mode.requiresSustainedCritical, pendingCriticalToken == token, rawLevel == .critical else { return .none }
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

