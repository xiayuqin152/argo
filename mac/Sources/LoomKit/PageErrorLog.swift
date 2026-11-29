import Foundation

/// FT27-02: the page's script errors (web/js/pageerrors.js), one JSON line each in
/// `~/Library/Logs/Argo/page-errors.jsonl`, for Argo 体检.
///
/// The page sends `{type:"pageError", error}` once when an error first happens and once more
/// with the folded count when its minute is over, both under the same id; a reader keeps the
/// last line per id. The page has already redacted the text (no user input, no credentials);
/// the shell bounds every field, stamps the window's own host, and never takes a host from
/// the page.
///
/// Writes run on one serial queue off the main thread. A line the disk refused stays queued
/// (at most `maxPending`) and goes out with the next one. A line cut short by an earlier
/// failure is ended before the next write, so it is one unreadable line that readers skip,
/// never glued to a good one. When the file would grow past `maxBytes` it becomes
/// `page-errors.1.jsonl` (the previous one is dropped) and a new file starts.
public final class PageErrorLog: @unchecked Sendable {
    public static let shared = PageErrorLog()
    public static let fileName = "page-errors.jsonl"
    public static let rotatedName = "page-errors.1.jsonl"
    public static let defaultMaxBytes = 512 * 1024
    static let maxPending = 50

    public struct Entry: Codable, Equatable, Sendable {
        public var id: String
        public var kind: String
        public var name: String
        public var message: String
        public var stack: [String]
        public var build: String?
        public var view: String?
        /// Milliseconds since 1970 (the page's clock): first time, last folded repeat.
        public var at: Int64
        public var lastAt: Int64
        public var count: Int
        public var host: String
        public var hostName: String

        public var lastDate: Date { Date(timeIntervalSince1970: Double(lastAt) / 1000) }
    }

    /// The page's record, bounded; nil when it is not one.
    public static func entry(from body: [String: Any], host: UUID, hostName: String) -> Entry? {
        func text(_ key: String, _ max: Int) -> String? { (body[key] as? String).map { String($0.prefix(max)) } }
        func millis(_ key: String) -> Int64? { (body[key] as? NSNumber).map { $0.int64Value }.flatMap { $0 > 0 ? $0 : nil } }
        guard let id = text("id", 64), !id.isEmpty,
              let kind = body["kind"] as? String, ["error", "rejection"].contains(kind),
              let name = text("name", 80), let message = text("message", 500),
              let at = millis("at") else { return nil }
        let stack = ((body["stack"] as? [Any]) ?? []).compactMap { $0 as? String }.prefix(20).map { String($0.prefix(300)) }
        let count = min(max((body["count"] as? NSNumber)?.intValue ?? 1, 1), 1_000_000)
        return Entry(id: id, kind: kind, name: name, message: message, stack: Array(stack),
                     build: text("build", 80), view: text("view", 80), at: at, lastAt: max(millis("lastAt") ?? at, at),
                     count: count, host: host.uuidString.lowercased(), hostName: String(hostName.prefix(80)))
    }

    public let directory: URL
    private let maxBytes: Int
    private let manager: FileManager
    private let queue = DispatchQueue(label: "dev.loom.page-errors")
    private var pending: [Data] = []

    public init(directory: URL? = nil, maxBytes: Int = PageErrorLog.defaultMaxBytes, fileManager: FileManager = .default) {
        self.manager = fileManager
        self.maxBytes = maxBytes
        if let directory {
            self.directory = directory
        } else {
            let library = fileManager.urls(for: .libraryDirectory, in: .userDomainMask).first
                ?? URL(fileURLWithPath: NSHomeDirectory()).appendingPathComponent("Library")
            self.directory = library.appendingPathComponent("Logs/Argo", isDirectory: true)
        }
    }

    private var fileURL: URL { directory.appendingPathComponent(Self.fileName) }
    private var rotatedURL: URL { directory.appendingPathComponent(Self.rotatedName) }

    private static let encoder: JSONEncoder = {
        let e = JSONEncoder()
        e.outputFormatting = [.sortedKeys, .withoutEscapingSlashes]
        return e
    }()

    public func append(_ entry: Entry) {
        guard var line = try? Self.encoder.encode(entry) else { return }
        line.append(0x0A)
        queue.async { [self] in
            pending.append(line)
            if pending.count > Self.maxPending { pending.removeFirst(pending.count - Self.maxPending) }
            flush()
        }
    }

    /// Waits for every queued write (tests, and the reader below).
    public func sync() { queue.sync {} }

    private func flush() {
        let bytes = pending.reduce(into: Data()) { $0.append($1) }
        do {
            try manager.createDirectory(at: directory, withIntermediateDirectories: true, attributes: [.posixPermissions: 0o700])
            var size = ((try? manager.attributesOfItem(atPath: fileURL.path))?[.size] as? NSNumber)?.intValue ?? -1
            if size > 0, size + bytes.count > maxBytes {
                try? manager.removeItem(at: rotatedURL)
                try manager.moveItem(at: fileURL, to: rotatedURL)
                size = -1
            }
            if size < 0, !manager.createFile(atPath: fileURL.path, contents: nil, attributes: [.posixPermissions: 0o600]) {
                throw CocoaError(.fileWriteNoPermission)
            }
            let handle = try FileHandle(forUpdating: fileURL)
            defer { try? handle.close() }
            let end = try handle.seekToEnd()
            var data = Data()
            if end > 0 {
                try handle.seek(toOffset: end - 1)
                if try handle.read(upToCount: 1) != Data([0x0A]) { data.append(0x0A) }
                _ = try handle.seekToEnd()
            }
            data.append(bytes)
            try handle.write(contentsOf: data)
            pending.removeAll()
        } catch {
            // Kept for the next append.
        }
    }

    /// Every record in both files, the last line of each id; unreadable lines are skipped.
    /// Throws when a file exists but cannot be read (that is not "no errors").
    public func entries() throws -> [Entry] {
        try queue.sync {
            var byID: [String: Entry] = [:]
            let decoder = JSONDecoder()
            for url in [rotatedURL, fileURL] where manager.fileExists(atPath: url.path) {
                let data = try Data(contentsOf: url)
                for line in data.split(separator: 0x0A) {
                    if let entry = try? decoder.decode(Entry.self, from: line) { byID[entry.id] = entry }
                }
            }
            return Array(byID.values)
        }
    }

    /// Seen within `window` of `now`, newest first.
    public static func recent(_ entries: [Entry], now: Date, window: TimeInterval = 3600) -> [Entry] {
        let since = Int64((now.timeIntervalSince1970 - window) * 1000)
        return entries.filter { $0.lastAt >= since }.sorted { ($0.lastAt, $0.id) > ($1.lastAt, $1.id) }
    }

    static let shown = 5

    /// 体检's row: the last hour's count, and the newest few to expand and copy.
    public static func doctorCheck(_ entries: Result<[Entry], Error>, now: Date) -> DoctorCheck {
        let id = "mac.pageErrors", label = "页面脚本错误"
        let all: [Entry]
        switch entries {
        case .failure(let error):
            return DoctorCheck(id: id, label: label, status: .unknown, detail: "\(fileName) 无法读取：\(error.localizedDescription)")
        case .success(let list):
            all = list
        }
        let hour = recent(all, now: now)
        guard let newest = hour.first else {
            return DoctorCheck(id: id, label: label, status: .ok, detail: "最近 1 小时没有")
        }
        let times = hour.reduce(0) { $0 + $1.count }
        let detail = "最近 1 小时 \(hour.count) 条\(times > hour.count ? "（共 \(times) 次）" : "")；最新：\(newest.name): \(newest.message.prefix(120))"
        return DoctorCheck(id: id, label: label, status: .warn, detail: detail,
                           remedy: "展开「最近几条」复制给开发者；完整记录在 ~/Library/Logs/Argo/\(fileName)",
                           more: hour.prefix(shown).map(text).joined(separator: "\n"))
    }

    private static let clock: DateFormatter = {
        let f = DateFormatter()
        f.locale = Locale(identifier: "en_US_POSIX")
        f.dateFormat = "HH:mm:ss"
        return f
    }()

    static func text(_ e: Entry) -> String {
        func time(_ ms: Int64) -> String { clock.string(from: Date(timeIntervalSince1970: Double(ms) / 1000)) }
        let repeats = e.count > 1 ? " ×\(e.count)（至 \(time(e.lastAt))）" : ""
        let kind = e.kind == "rejection" ? "未处理的 Promise 拒绝 " : ""
        let where_ = [e.hostName.isEmpty ? nil : e.hostName, e.view.map { "视图 \($0)" }, e.build.map { "build \($0)" }]
            .compactMap { $0 }.joined(separator: " · ")
        return ([time(e.at) + repeats + " " + kind + e.name + ": " + e.message, "  " + where_] + e.stack.map { "    " + $0 })
            .joined(separator: "\n")
    }
}
