import Foundation
#if canImport(Darwin)
import Darwin
#endif

/// Process incarnation identity (`uid`, start timestamp) read from `proc_bsdinfo`
/// so a delayed fallback SIGKILL can never hit a recycled PID or another user's process.
public struct BrowserProcessStartTime: Equatable, Sendable {
    public let uid: UInt32
    public let sec: UInt64
    public let usec: UInt64

    public init(uid: UInt32, sec: UInt64, usec: UInt64) {
        self.uid = uid
        self.sec = sec
        self.usec = usec
    }
}

/// Darwin process memory & identity helpers for WebKit WebContent processes.
/// On non-Darwin platforms (Linux `swift test`) OS probes return nil / false while
/// the pure identity matching helper stays directly testable.
public enum BrowserProcessMemory {
    /// Physical memory footprint (`ri_phys_footprint`) in bytes via `proc_pid_rusage`.
    public static func physicalFootprint(pid: Int32) -> UInt64? {
        #if canImport(Darwin)
        guard pid > 1 else { return nil }
        var info = rusage_info_v4()
        let rc = withUnsafeMutablePointer(to: &info) { ptr -> Int32 in
            ptr.withMemoryRebound(to: rusage_info_t?.self, capacity: 1) {
                proc_pid_rusage(pid, RUSAGE_INFO_V4, $0)
            }
        }
        guard rc == 0 else { return nil }
        return info.ri_phys_footprint
        #else
        return nil
        #endif
    }

    /// Reads process UID and start timestamp (`pbi_uid`, `pbi_start_tvsec`, `pbi_start_tvusec`).
    public static func processStartTime(pid: Int32) -> BrowserProcessStartTime? {
        #if canImport(Darwin)
        guard pid > 1 else { return nil }
        var info = proc_bsdinfo()
        let size = Int32(MemoryLayout<proc_bsdinfo>.stride)
        let got = proc_pidinfo(pid, PROC_PIDTBSDINFO, 0, &info, size)
        guard got == size else { return nil }
        return BrowserProcessStartTime(
            uid: UInt32(info.pbi_uid),
            sec: UInt64(info.pbi_start_tvsec),
            usec: UInt64(info.pbi_start_tvusec)
        )
        #else
        return nil
        #endif
    }

    /// Pure identity verification: returns true only when `current` and `expected`
    /// both exist, belong to `currentUID`, and share the exact start timestamp.
    public static func matchesExpectedProcess(
        current: BrowserProcessStartTime?,
        expected: BrowserProcessStartTime?,
        currentUID: UInt32
    ) -> Bool {
        guard let current, let expected else { return false }
        return current.uid == currentUID
            && expected.uid == currentUID
            && current.sec == expected.sec
            && current.usec == expected.usec
    }

    /// Sends SIGKILL only if `pid` is still alive, is not our own process, belongs
    /// to the current UID, and matches `expectedStart`.
    @discardableResult
    public static func forceKillIfSameProcess(pid: Int32, expectedStart: BrowserProcessStartTime?) -> Bool {
        #if canImport(Darwin)
        guard pid > 1, pid != getpid(), let expectedStart else { return false }
        let uid = UInt32(getuid())
        let current = processStartTime(pid: pid)
        guard matchesExpectedProcess(current: current, expected: expectedStart, currentUID: uid) else {
            return false
        }
        return kill(pid, SIGKILL) == 0
        #else
        return false
        #endif
    }
}

/// Hard & soft memory ceiling policy for browser tab and ephemeral offscreen
/// WebContent processes. Pure decision logic lives in `LoomKit` so Linux tests
/// verify every threshold, exclusion, and ordering rule.
public enum BrowserMemoryWatchdog {
    /// Polling cadence for active browser views (seconds).
    public static let pollInterval: TimeInterval = 5
    /// Hard memory ceiling for ephemeral offscreen capture views: 1.5 GB.
    public static let ephemeralHardLimitBytes: UInt64 = 1_500 * 1024 * 1024
    /// Hard memory ceiling for regular browser tab views: 3.5 GB.
    public static let tabHardLimitBytes: UInt64 = 3_500 * 1024 * 1024
    /// Soft memory ceiling for parked non-visible idle tabs: 2.0 GB.
    public static let parkedSoftLimitBytes: UInt64 = 2_000 * 1024 * 1024

    public static let evictionLoadError =
        "网页内存占用异常（超过 3.5 GB）已自动中止，避免耗尽系统内存；点击重试可重新加载（CLI/MCP 可执行 reload 或 goto 重新加载）"

    /// Agent-facing alias kept explicit at the throw site.
    public static let agentEvictionLoadError = evictionLoadError

    public static let ephemeralEvictionError =
        "离屏截图网页内存占用超过 1.5 GB，已自动中止"

    public enum ViewKind: Equatable, Sendable {
        case tab(id: String, parked: Bool, idle: Bool)
        case provisional(id: String)
        case ephemeral(key: UInt64)
    }

    public struct Sample: Equatable, Sendable {
        public let kind: ViewKind
        public let pid: Int32
        public let footprintBytes: UInt64

        public init(kind: ViewKind, pid: Int32, footprintBytes: UInt64) {
            self.kind = kind
            self.pid = pid
            self.footprintBytes = footprintBytes
        }
    }

    public enum Action: Equatable, Sendable {
        case releaseEphemeral(key: UInt64, pid: Int32, footprintBytes: UInt64)
        case evictTab(id: String, pid: Int32, footprintBytes: UInt64)
        case dropProvisional(id: String, pid: Int32, footprintBytes: UInt64)
        case softSleepTab(id: String, pid: Int32, footprintBytes: UInt64)
    }

    /// Evaluates active browser views and returns ordered remediation actions:
    /// ephemeral releases (> 1.5 GB) first, then hard tab/provisional evictions
    /// (> 3.5 GB), then soft sleeps (parked idle tabs > 2.0 GB or `.critical`
    /// system pressure). Views sharing `pagePID` are strictly excluded.
    public static func evaluate(
        samples: [Sample],
        pagePID: Int32,
        pressure: MemoryPressureLevel = .normal
    ) -> [Action] {
        var ephemeralActions: [Action] = []
        var hardActions: [Action] = []
        var softActions: [Action] = []

        for sample in samples {
            guard sample.pid > 1 else { continue }
            if pagePID > 1 && sample.pid == pagePID { continue }

            switch sample.kind {
            case .ephemeral(let key):
                if sample.footprintBytes > ephemeralHardLimitBytes {
                    ephemeralActions.append(.releaseEphemeral(
                        key: key, pid: sample.pid, footprintBytes: sample.footprintBytes
                    ))
                }
            case .provisional(let id):
                if sample.footprintBytes > tabHardLimitBytes {
                    hardActions.append(.dropProvisional(
                        id: id, pid: sample.pid, footprintBytes: sample.footprintBytes
                    ))
                }
            case .tab(let id, let parked, let idle):
                if sample.footprintBytes > tabHardLimitBytes {
                    hardActions.append(.evictTab(
                        id: id, pid: sample.pid, footprintBytes: sample.footprintBytes
                    ))
                } else if parked && idle && (sample.footprintBytes > parkedSoftLimitBytes || pressure == .critical) {
                    softActions.append(.softSleepTab(
                        id: id, pid: sample.pid, footprintBytes: sample.footprintBytes
                    ))
                }
            }
        }
        return ephemeralActions + hardActions + softActions
    }
}

/// Concurrency cap for ephemeral offscreen capture views per host so stacked
/// widescreen/hide-selector screenshots cannot spawn unbounded WebContent processes.
public enum BrowserOffscreenCaptureLimit {
    public static let maxPerSourceTab = 1
    public static let maxPerHost = 2

    public static func refusal(activeTotal: Int, activeForSourceTab: Int) -> BrowserError? {
        if activeForSourceTab >= maxPerSourceTab {
            return BrowserError("busy", "该标签已有离屏截图正在进行，请稍后重试")
        }
        if activeTotal >= maxPerHost {
            return BrowserError("busy", "当前主机同时进行的离屏截图已达上限（最多 \(maxPerHost) 个），请稍后重试")
        }
        return nil
    }
}

/// Classifies popup `window.open` URLs (supporting empty / `about:blank` SSO popups
/// that navigate asynchronously after creation) and bounds automatic script popup
/// bursts per opener tab so `while (true) window.open(...)` cannot spawn a tab storm.
public struct BrowserPopupRateGate: Equatable, Sendable {
    public enum Target: Equatable, Sendable {
        case adopt(URL)
        case external(URL)
        case reject
    }

    public static let defaultMaxAutomatic = 4
    public static let defaultWindowSeconds: Double = 10

    public let maxAutomatic: Int
    public let windowSeconds: Double
    private var timestampsByTab: [String: [Double]] = [:]

    public init(
        maxAutomatic: Int = Self.defaultMaxAutomatic,
        windowSeconds: Double = Self.defaultWindowSeconds
    ) {
        self.maxAutomatic = max(1, maxAutomatic)
        self.windowSeconds = max(0.1, windowSeconds)
    }

    public static func classify(_ rawURL: URL?) -> Target {
        guard let url = rawURL, !url.absoluteString.isEmpty else {
            return .adopt(URL(string: "about:blank")!)
        }
        guard let scheme = url.scheme?.lowercased(), !scheme.isEmpty else {
            return .adopt(URL(string: "about:blank")!)
        }
        switch scheme {
        case "about":
            return .adopt(URL(string: "about:blank")!)
        case "http", "https":
            guard let host = url.host, !host.isEmpty else { return .reject }
            return .adopt(url)
        default:
            return .external(url)
        }
    }

    public mutating func allow(tab: String, automatic: Bool, now: Double) -> Bool {
        guard automatic else { return true }
        let cutoff = now - windowSeconds
        var recent = (timestampsByTab[tab] ?? []).filter { $0 > cutoff }
        guard recent.count < maxAutomatic else {
            timestampsByTab[tab] = recent
            return false
        }
        recent.append(now)
        timestampsByTab[tab] = recent
        return true
    }

    public mutating func forget(_ tab: String) {
        timestampsByTab.removeValue(forKey: tab)
    }

    public mutating func clearAll() {
        timestampsByTab.removeAll()
    }
}

