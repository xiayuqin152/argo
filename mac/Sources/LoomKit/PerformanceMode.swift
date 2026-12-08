import Foundation

/// 「性能模式」 (设置 › 终端与显示): high (default) prioritizes resident
/// windows, terminals, editors, tunnels, and caches; eco restores conservative
/// eviction and idle-unload timers for memory-constrained machines.
public enum PerformanceMode: String, Equatable, Sendable, CaseIterable {
    case high
    case eco

    public static let `default`: PerformanceMode = .high

    public static func requested(_ raw: Any?) -> PerformanceMode? {
        (raw as? String).flatMap(PerformanceMode.init(rawValue:))
    }

    // MARK: Single-source-of-truth policy profiles

    /// MAC-10: hidden main window retention duration.
    public var windowRetentionKeep: TimeInterval {
        switch self {
        case .high: return 24 * 60 * 60
        case .eco: return 10 * 60
        }
    }

    /// MAC-10: whether `.warning` memory pressure forces a closed window to tear down.
    public var closeHiddenWindowOnWarning: Bool {
        self == .eco
    }

    /// MAC-11: whether memory pressure requires sustained `.critical` gating
    /// (`.high`) or acts immediately on `.warning` and `.critical` (`.eco`).
    public var requiresSustainedCritical: Bool {
        self == .high
    }

    /// FT65-02: idle hidden browser tab sleep limit when browserSleep is enabled.
    public var browserSleepIdleLimit: TimeInterval {
        switch self {
        case .high: return 3 * 60 * 60
        case .eco: return 30 * 60
        }
    }

    /// MAC-11: browser tab sleep idle threshold used during memory pressure relief.
    public var pressureBrowserIdleLimit: TimeInterval {
        switch self {
        case .high: return browserSleepIdleLimit
        case .eco: return 10 * 60
        }
    }

    /// PortForwardTable idle reclamation timeout.
    public var portForwardIdleTimeout: TimeInterval {
        switch self {
        case .high: return 12 * 60 * 60
        case .eco: return 5 * 60
        }
    }

    /// WarmPool idle stream target after `warmPoolIdleAfter` of inactivity.
    public var warmPoolIdleTarget: Int {
        switch self {
        case .high: return 6
        case .eco: return 2
        }
    }

    /// WarmPool inactivity duration before dropping from `target` to `idleTarget`.
    public var warmPoolIdleAfter: TimeInterval {
        switch self {
        case .high: return 30 * 60
        case .eco: return 2 * 60
        }
    }

    /// WarmPool maximum age of an idle pre-warmed stream.
    public var warmPoolMaxAge: TimeInterval {
        switch self {
        case .high: return 150
        case .eco: return 60
        }
    }

    /// BrowserDarkFetchCache entry TTL in nanoseconds.
    public var browserDarkCacheTTL: UInt64 {
        switch self {
        case .high: return 1_800_000_000_000 // 30 minutes
        case .eco: return 60_000_000_000     // 60 seconds
        }
    }

    /// BrowserDarkFetchCache maximum cached resources.
    public var browserDarkCacheMaxEntries: Int {
        switch self {
        case .high: return 512
        case .eco: return 64
        }
    }

    /// BrowserDarkFetchCache maximum total cached bytes.
    public var browserDarkCacheMaxBytes: Int {
        switch self {
        case .high: return 128 * 1024 * 1024
        case .eco: return 32 * 1024 * 1024
        }
    }
}

/// Mac-local persistence for 「性能模式」 (default `.high`).
public struct PerformanceModeSettings {
    public static let key = "loom.performanceMode"
    private let defaults: UserDefaults
    private let key: String

    public init(defaults: UserDefaults = .standard, key: String = PerformanceModeSettings.key) {
        self.defaults = defaults
        self.key = key
    }

    public var mode: PerformanceMode {
        get { PerformanceMode.requested(defaults.string(forKey: key)) ?? .default }
        nonmutating set { defaults.set(newValue.rawValue, forKey: key) }
    }
}

/// The page's `performanceMode` message: `{type: 'performanceMode', mode, persist?}`.
public struct PerformanceModeRequest: Equatable, Sendable {
    public var mode: PerformanceMode
    /// False while the page could not read its own settings: apply live without
    /// replacing the cached UserDefaults value with page defaults.
    public var persist: Bool

    public init?(body: [String: Any]) {
        guard let mode = PerformanceMode.requested(body["mode"]) else { return nil }
        self.mode = mode
        persist = (body["persist"] as? Bool) ?? true
    }
}

extension NativeBridge {
    /// Settings › 终端与显示 「性能模式」 (`window.loomNative.performanceMode`).
    public static func performanceMode(_ mode: PerformanceMode) -> String {
        script(#"{"type":"performanceMode","mode":"\#(mode.rawValue)"}"#)
    }
}
