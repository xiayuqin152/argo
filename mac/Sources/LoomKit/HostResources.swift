import Foundation
#if canImport(FoundationNetworking)
import FoundationNetworking
#endif

/// GET /api/host/resources (docs/api.md v1.26 item 6): load, memory, disk,
/// loomd/ptyd/VS Code RSS and the code index counters of one dev machine.
public struct HostResourceSnapshot: Codable, Sendable, Equatable {
    public struct Load: Codable, Sendable, Equatable {
        public var one: Double?
        public var five: Double?
        public var fifteen: Double?
        /// CPUs the load is measured against (OR-027); nil from an older loomd.
        public var cpus: Int?

        public init(one: Double? = nil, five: Double? = nil, fifteen: Double? = nil, cpus: Int? = nil) {
            self.one = one; self.five = five; self.fifteen = fifteen; self.cpus = cpus
        }
    }

    /// The busy share of all CPUs (D71 status bar reading). `iowait` is nil on
    /// a Darwin loomd; the whole object is null before loomd has two readings.
    public struct CPU: Codable, Sendable, Equatable {
        public var percent: Double?
        public var iowait: Double?
        public var spanSec: Double?

        public init(percent: Double? = nil, iowait: Double? = nil, spanSec: Double? = nil) {
            self.percent = percent; self.iowait = iowait; self.spanSec = spanSec
        }
    }

    public struct Memory: Codable, Sendable, Equatable {
        public var totalBytes: UInt64?
        public var usedBytes: UInt64?
        public var availableBytes: UInt64?
        public var usedPercent: Double?

        public init(totalBytes: UInt64? = nil, usedBytes: UInt64? = nil, availableBytes: UInt64? = nil, usedPercent: Double? = nil) {
            self.totalBytes = totalBytes; self.usedBytes = usedBytes
            self.availableBytes = availableBytes; self.usedPercent = usedPercent
        }
    }

    public struct Disk: Codable, Sendable, Equatable {
        public var path: String?
        public var totalBytes: UInt64?
        public var usedBytes: UInt64?
        public var availableBytes: UInt64?
        public var usedPercent: Double?
        /// FT47-01: what is on this disk (「状态目录」, 「12 个仓库」) and
        /// whether it is under 5 % / 5 GiB free.
        public var users: [String]?
        public var low: Bool?

        public init(path: String? = nil, totalBytes: UInt64? = nil, usedBytes: UInt64? = nil,
                    availableBytes: UInt64? = nil, usedPercent: Double? = nil, users: [String]? = nil, low: Bool? = nil) {
            self.path = path; self.totalBytes = totalBytes; self.usedBytes = usedBytes
            self.availableBytes = availableBytes; self.usedPercent = usedPercent
            self.users = users; self.low = low
        }
    }

    public struct Process: Codable, Sendable, Equatable {
        public var name: String?
        public var pid: Int?
        public var rssBytes: UInt64?
        public var processCount: Int?
        public var running: Bool?

        public init(name: String? = nil, pid: Int? = nil, rssBytes: UInt64? = nil,
                    processCount: Int? = nil, running: Bool? = nil) {
            self.name = name; self.pid = pid; self.rssBytes = rssBytes
            self.processCount = processCount; self.running = running
        }
    }

    /// The index shares loomd's process, so `rssBytes` is null. The counts
    /// are exact; `estimatedBytes` follows `estimate`'s documented formula.
    public struct Index: Codable, Sendable, Equatable {
        public var sharedProcess: Bool?
        public var rssBytes: UInt64?
        public var roots: Int?
        public var files: Int?
        public var symbols: Int?
        public var estimatedBytes: UInt64?
        public var estimate: String?

        public init(sharedProcess: Bool? = nil, rssBytes: UInt64? = nil, roots: Int? = nil,
                    files: Int? = nil, symbols: Int? = nil, estimatedBytes: UInt64? = nil,
                    estimate: String? = nil) {
            self.sharedProcess = sharedProcess; self.rssBytes = rssBytes; self.roots = roots
            self.files = files; self.symbols = symbols; self.estimatedBytes = estimatedBytes
            self.estimate = estimate
        }
    }

    /// FT25-02: the levels the page colours with (the dispatch limits as the
    /// 偏高 line). Carried through untouched; nil from an older loomd.
    public struct Levels: Codable, Sendable, Equatable {
        public struct Level: Codable, Sendable, Equatable {
            public var warn: Double?
            public var bad: Double?
            public init(warn: Double? = nil, bad: Double? = nil) { self.warn = warn; self.bad = bad }
        }
        public var cpu: Level?
        public var mem: Level?
        public var disk: Level?
        public var maxLoad: Double?
        public var error: String?

        public init(cpu: Level? = nil, mem: Level? = nil, disk: Level? = nil, maxLoad: Double? = nil, error: String? = nil) {
            self.cpu = cpu; self.mem = mem; self.disk = disk; self.maxLoad = maxLoad; self.error = error
        }
    }

    public var host: String?
    /// The daemon's timestamp (RFC 3339 with nanoseconds); kept as text so a
    /// decoding client never depends on a particular date format.
    public var at: String?
    public var load: Load?
    public var cpu: CPU?
    public var levels: Levels?
    public var memory: Memory?
    public var disk: Disk?
    /// FT47-01: every disk Argo writes to, least room first (disk is the first).
    public var disks: [Disk]?
    public var diskProblems: [String]?
    public var processes: [Process]?
    public var index: Index?

    public init(host: String? = nil, at: String? = nil, load: Load? = nil, cpu: CPU? = nil, memory: Memory? = nil,
                disk: Disk? = nil, processes: [Process]? = nil, index: Index? = nil) {
        self.host = host; self.at = at; self.load = load; self.cpu = cpu; self.memory = memory
        self.disk = disk; self.processes = processes; self.index = index
    }

    /// One request through a host's own tunnel. The token only ever goes to
    /// that host's loopback port, which the window checked free before use.
    /// A hard deadline counts a stalled reply as missing after `timeout`.
    public static func fetch(port: Int, token: String, timeout: TimeInterval = 3) async -> HostResourceSnapshot? {
        guard let url = URL(string: "http://127.0.0.1:\(port)/api/host/resources") else { return nil }
        var request = URLRequest(url: url, cachePolicy: .reloadIgnoringLocalCacheData, timeoutInterval: timeout)
        request.setValue("Bearer \(token)", forHTTPHeaderField: "Authorization")
        let once = Once<(Data, URLResponse)?>()
        let data: (Data, URLResponse)? = await withCheckedContinuation { continuation in
            let task = Health.session.dataTask(with: request) { data, response, _ in
                once.resume(continuation, data.flatMap { d in response.map { (d, $0) } })
            }
            DispatchQueue.global().asyncAfter(deadline: .now() + timeout) {
                once.resume(continuation, nil)
                task.cancel()
            }
            task.resume()
        }
        guard let (body, response) = data, (response as? HTTPURLResponse)?.statusCode == 200 else { return nil }
        return try? JSONDecoder().decode(HostResourceSnapshot.self, from: body)
    }
}

/// GET /api/host/metrics of another host for the page's machine monitor
/// (U164). The page owns the cadence (every 5 s while the monitor shows that
/// host); the shell only relays one request through that host's own tunnel.
/// The body is passed through as JSON, not decoded into a Swift struct, so a
/// field loomd adds later is never dropped on the way to the page.
public enum HostMetrics {
    /// What the page may read through the relay; nothing else is forwarded.
    /// `processes` is the resources tab (U166); `tps` is the Token speed tab,
    /// which U165 counts per host like everything else.
    public static let paths = ["metrics": "/api/host/metrics", "processes": "/api/host/processes", "tps": "/api/tps/history"]

    /// The JSON object loomd answered, or nil for a failed, stalled (after
    /// `timeout`), non-200 or non-object reply, or an unknown `what`.
    /// `step` (seconds) asks metrics for buckets (FT25-01: 300 for 6 / 24 hours).
    public static func fetch(port: Int, token: String, what: String = "metrics", since: Int64, step: Int = 0, timeout: TimeInterval = 5) async -> Data? {
        guard let path = paths[what] else { return nil }
        var components = URLComponents()
        components.scheme = "http"; components.host = "127.0.0.1"; components.port = port
        components.path = path
        if what == "metrics" {
            var items: [URLQueryItem] = []
            if since > 0 { items.append(URLQueryItem(name: "since", value: String(since))) }
            if step > 0 { items.append(URLQueryItem(name: "step", value: String(step))) }
            if !items.isEmpty { components.queryItems = items }
        }
        guard let url = components.url else { return nil }
        var request = URLRequest(url: url, cachePolicy: .reloadIgnoringLocalCacheData, timeoutInterval: timeout)
        request.setValue("Bearer \(token)", forHTTPHeaderField: "Authorization")
        let once = Once<(Data, URLResponse)?>()
        let data: (Data, URLResponse)? = await withCheckedContinuation { continuation in
            let task = Health.session.dataTask(with: request) { data, response, _ in
                once.resume(continuation, data.flatMap { d in response.map { (d, $0) } })
            }
            DispatchQueue.global().asyncAfter(deadline: .now() + timeout) {
                once.resume(continuation, nil)
                task.cancel()
            }
            task.resume()
        }
        guard let (body, response) = data, (response as? HTTPURLResponse)?.statusCode == 200 else { return nil }
        return objectJSON(body)
    }

    /// BG46-01 (LD): what this window may see of another host. Its own host
    /// is relayed as is. Another host's answer keeps numbers, booleans and
    /// nulls only; of strings just timestamps and the fixed enums below, so
    /// no workspace, project, task, Agent, terminal, CLI or model name, no
    /// path or host name reaches this page. nil for anything but an object.
    public static func relayBody(_ body: Data?, own: Bool) -> Data? {
        guard let body, let object = objectJSON(body) else { return nil }
        if own { return object }
        guard let dict = try? JSONSerialization.jsonObject(with: object) as? [String: Any],
              let clean = numbersOnly(dict, key: nil) else { return nil }
        return try? JSONSerialization.data(withJSONObject: clean, options: [.sortedKeys])
    }

    /// String fields kept: timestamps (checked by shape) and enums (checked
    /// against the values loomd sends).
    static let timestampKeys: Set<String> = ["at", "now", "start", "estimatedFrom", "peakAt"]
    static let enums: [String: Set<String>] = [
        "kind": ["terminal", "agent", "task", "vscode", "ptyd", "loomd"],
        "unsupported": ["iowait", "net", "diskio", "browser", "processCPU"],
    ]

    static func numbersOnly(_ value: Any, key: String?) -> Any? {
        switch value {
        case let dict as [String: Any]:
            var out: [String: Any] = [:]
            for (k, v) in dict { if let kept = numbersOnly(v, key: k) { out[k] = kept } }
            return out
        case let list as [Any]:
            return list.compactMap { numbersOnly($0, key: key) }
        case let text as String:
            if let key, let allowed = enums[key] { return allowed.contains(text) ? text : nil }
            if let key, timestampKeys.contains(key), text.count <= 40,
               text.allSatisfy({ "0123456789-:.TZ+".contains($0) }) { return text }
            return nil
        case is NSNull, is NSNumber:
            return value
        default:
            return nil
        }
    }

    /// `body` when it is one JSON object, nil otherwise. The page receives it
    /// inside a script, so anything else must never be embedded.
    public static func objectJSON(_ body: Data) -> Data? {
        guard (try? JSONSerialization.jsonObject(with: body)) is [String: Any] else { return nil }
        return body
    }
}

/// One host's row in the payload the Mac shell pushes to a page. `resources`
/// is nil for a host whose tunnel is open but whose fetch failed; the page
/// then shows 「状态未知」 instead of pretending it is disconnected.
public struct HostResourceEntry: Encodable, Sendable, Equatable {
    public var id: String
    public var name: String
    public var current: Bool
    public var connected: Bool
    /// The Mac's own runtime (U165). It never has a server-style snapshot:
    /// its numbers are the push's `local` sample, and its machine monitor
    /// reads the Mac's loomd through the hostMetrics relay.
    public var local: Bool
    public var resources: HostResourceSnapshot?

    public init(id: String, name: String, current: Bool, connected: Bool, local: Bool = false, resources: HostResourceSnapshot?) {
        self.id = id; self.name = name; self.current = current
        self.connected = connected; self.local = local; self.resources = resources
    }
}

public enum HostResourcesPayload {
    /// Builds the rows for every connected host in the user's saved host
    /// order (HostStore keeps that order).
    /// Saved hosts with no open connection are left out; open hosts whose
    /// fetch failed stay in with `resources: nil`. A connected local host is
    /// listed with `local: true` and never a snapshot (U165).
    public static func entries(hosts: [LoomHost], connected: Set<UUID>,
                               snapshots: [UUID: HostResourceSnapshot], current: UUID) -> [HostResourceEntry] {
        hosts.compactMap { host in
            guard connected.contains(host.id) else { return nil }
            return HostResourceEntry(
                id: host.id.uuidString.lowercased(),
                name: host.displayName,
                current: host.id == current,
                connected: true,
                local: host.isLocal,
                resources: host.isLocal ? nil : snapshots[host.id])
        }
    }
}
