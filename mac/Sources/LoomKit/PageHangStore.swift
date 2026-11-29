import Foundation

/// Page hangs the shell has seen and the dev machine has not been told about yet (freeze_s).
///
/// A page that never recovers cannot upload anything, and a window that is rebuilt or quit takes the
/// evidence with it, so the shell writes each incident down the moment it opens and again when it
/// ends. The next page that loads (or the same page, once it answers) is handed what is pending,
/// uploads it through `POST /api/diag/perf`, and tells the shell to forget it. One file per host,
/// replaced atomically; the oldest records go first when it grows past `maxRecords`.
///
/// A read failure is not "no records" (D68): a record this version cannot decode (damaged, or
/// written by a newer Argo) is kept verbatim in the file and not handed to the page; a file that is
/// not a record list at all is read-only, never replaced, and noted once in 性能诊断.
public final class PageHangStore {
    public static let maxRecords = 20

    /// An incident plus what the shell itself could see when it happened.
    public struct Record: Codable, Equatable, Sendable {
        public var incident: PageWatchdog.Incident
        public var window: WindowFacts
        /// The user pressed 「重新载入」 for this incident.
        public var reloadedByUser: Bool
        public var appVersion: String?

        public init(incident: PageWatchdog.Incident, window: WindowFacts, reloadedByUser: Bool, appVersion: String?) {
            self.incident = incident; self.window = window
            self.reloadedByUser = reloadedByUser; self.appVersion = appVersion
        }
    }

    public struct WindowFacts: Codable, Equatable, Sendable {
        public var visible: Bool
        public var key: Bool
        public var occluded: Bool
        public var webViewWidth: Int
        public var webViewHeight: Int
        /// Native browser panes the shell had on screen (its own view of it; the page's is in `pageState`).
        public var nativeBrowserViews: Int
        public var scale: Double

        public init(visible: Bool, key: Bool, occluded: Bool, webViewWidth: Int, webViewHeight: Int, nativeBrowserViews: Int, scale: Double) {
            self.visible = visible; self.key = key; self.occluded = occluded
            self.webViewWidth = webViewWidth; self.webViewHeight = webViewHeight
            self.nativeBrowserViews = nativeBrowserViews; self.scale = scale
        }
    }

    public let directory: URL
    private let manager: FileManager
    private let diagnostics: ShellDiagnostics
    private let lock = NSLock()

    public init(directory: URL? = nil, fileManager: FileManager = .default, diagnostics: ShellDiagnostics = .shared) {
        self.manager = fileManager
        self.diagnostics = diagnostics
        if let directory {
            self.directory = directory
        } else {
            let base = fileManager.urls(for: .applicationSupportDirectory, in: .userDomainMask).first
                ?? URL(fileURLWithPath: NSHomeDirectory()).appendingPathComponent("Library/Application Support")
            self.directory = base.appendingPathComponent("Loom/PageHangs", isDirectory: true)
        }
    }

    private func fileURL(_ hostID: UUID) -> URL {
        directory.appendingPathComponent("\(hostID.uuidString.lowercased()).json", isDirectory: false)
    }

    /// Forgets this host's hang records. A missing file is already the desired
    /// state; every other error is returned so the caller can tell the user.
    public func delete(hostID: UUID) throws {
        lock.lock(); defer { lock.unlock() }
        do {
            try manager.removeItem(at: fileURL(hostID))
        } catch let error as NSError where error.domain == NSCocoaErrorDomain
            && error.code == NSFileNoSuchFileError {
            return
        }
    }

    private static let encoder: JSONEncoder = {
        let e = JSONEncoder()
        e.dateEncodingStrategy = .iso8601
        e.outputFormatting = [.sortedKeys]
        return e
    }()
    private static let decoder: JSONDecoder = {
        let d = JSONDecoder()
        d.dateDecodingStrategy = .iso8601
        return d
    }()

    /// What the file holds: the records this version reads, the raw JSON of the ones it does not
    /// (kept on every write), or nil when the file exists but is not a record list (read-only).
    struct Contents {
        var records: [Record] = []
        var kept: [Any] = []
    }

    /// Everything not yet acknowledged, oldest first.
    public func pending(hostID: UUID) -> [Record] {
        lock.lock(); defer { lock.unlock() }
        return read(hostID)?.records ?? []
    }

    /// Writes the record, replacing the one with the same incident id. False when the disk refused
    /// it or the file is read-only.
    @discardableResult
    public func save(_ record: Record, hostID: UUID) -> Bool {
        lock.lock(); defer { lock.unlock() }
        guard var file = read(hostID) else { return false }
        if let i = file.records.firstIndex(where: { $0.incident.id == record.incident.id }) { file.records[i] = record } else { file.records.append(record) }
        if file.records.count > Self.maxRecords { file.records.removeFirst(file.records.count - Self.maxRecords) }
        return write(file, hostID: hostID)
    }

    /// The page has uploaded these incidents.
    @discardableResult
    public func remove(ids: [String], hostID: UUID) -> Bool {
        lock.lock(); defer { lock.unlock() }
        let drop = Set(ids)
        guard var file = read(hostID) else { return false }
        let before = file.records.count
        file.records.removeAll { drop.contains($0.incident.id) }
        return file.records.count == before || write(file, hostID: hostID)
    }

    private func read(_ hostID: UUID) -> Contents? {
        let url = fileURL(hostID)
        guard manager.fileExists(atPath: url.path) else { return Contents() }
        guard let data = try? Data(contentsOf: url),
              let list = (try? JSONSerialization.jsonObject(with: data)) as? [Any] else {
            let message = "页面卡顿记录 \(url.lastPathComponent) 无法读取，原文件保持不变，新的卡顿记录暂不保存。"
            if diagnostics.note(message) { NSLog("Argo: %@", message) }
            return nil
        }
        var out = Contents()
        for item in list {
            if let one = try? JSONSerialization.data(withJSONObject: item), let record = try? Self.decoder.decode(Record.self, from: one) {
                out.records.append(record)
            } else {
                out.kept.append(item)
            }
        }
        if !out.kept.isEmpty {
            let message = "页面卡顿记录 \(url.lastPathComponent) 有 \(out.kept.count) 条这个版本读不懂，已原样保留。"
            if diagnostics.note(message) { NSLog("Argo: %@", message) }
        }
        return out
    }

    private func write(_ file: Contents, hostID: UUID) -> Bool {
        guard let encoded = try? Self.encoder.encode(file.records),
              let readable = (try? JSONSerialization.jsonObject(with: encoded)) as? [Any],
              let data = try? JSONSerialization.data(withJSONObject: file.kept + readable, options: [.sortedKeys]) else { return false }
        let records = file.kept + readable
        do {
            try manager.createDirectory(at: directory, withIntermediateDirectories: true, attributes: [.posixPermissions: 0o700])
            if records.isEmpty {
                try? manager.removeItem(at: fileURL(hostID))
                return true
            }
            try data.write(to: fileURL(hostID), options: [.atomic])
            try? manager.setAttributes([.posixPermissions: 0o600], ofItemAtPath: fileURL(hostID).path)
            return true
        } catch {
            return false
        }
    }

    /// The JSON the page receives in `loom:native` `{type:"hangReports", reports:[…]}`: one object per
    /// record with the incident's times in milliseconds, so the page needs no date parsing.
    public static func reportsJSON(_ records: [Record]) -> String {
        let reports: [[String: Any]] = records.map { r in
            func ms(_ d: Date) -> Int64 { Int64((d.timeIntervalSince1970 * 1000).rounded()) }
            var out: [String: Any] = [
                "id": r.incident.id,
                "startedAtMs": ms(r.incident.startedAt),
                "recovered": r.incident.recovered,
                "prompted": r.incident.prompted,
                "reloadedByUser": r.reloadedByUser,
                "window": [
                    "visible": r.window.visible, "key": r.window.key, "occluded": r.window.occluded,
                    "webView": ["w": r.window.webViewWidth, "h": r.window.webViewHeight],
                    "nativeBrowserViews": r.window.nativeBrowserViews, "scale": r.window.scale,
                ] as [String: Any],
            ]
            if let last = r.incident.lastAliveAt { out["lastAliveAtMs"] = ms(last) }
            if let end = r.incident.endedAt {
                out["endedAtMs"] = ms(end)
                out["durationMs"] = Int((end.timeIntervalSince(r.incident.startedAt) * 1000).rounded())
            }
            if let version = r.appVersion { out["appVersion"] = version }
            // The page's own words about itself, kept as the object it sent when it parses.
            if let state = r.incident.pageState, let data = state.data(using: .utf8),
               let object = try? JSONSerialization.jsonObject(with: data) as? [String: Any] {
                out["pageState"] = object
            }
            return out
        }
        let data = (try? JSONSerialization.data(withJSONObject: reports, options: [.sortedKeys])) ?? Data("[]".utf8)
        return String(decoding: data, as: UTF8.self)
    }
}
