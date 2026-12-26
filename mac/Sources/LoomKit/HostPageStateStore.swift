import Foundation

/// Page user keys the shell keeps per host (D68 item 5). The page origin is
/// `127.0.0.1:<tunnel port>`; when the saved port is taken the origin changes
/// and its localStorage starts empty. Layout has `HostLayoutStore`; this
/// keeps every other user key (settings, sidebar folds, recently closed
/// terminals, restore offers, ＋ menu order, review choices, notice dedupe)
/// under the stable host id. Same list as `web/js/page-state.js`
/// (page-state's node test compares them).
public enum PageStateKeys {
    public static let exact: [String] = [
        "loom.settings", "loom.sidebar.projects.collapsed", "loom.sidebar.workspaces.collapsed",
        "loom.ctxMru", "loom.agent.recent", "loom.race.recent", "loom.fork.recent",
        "loom.review.last", "loom.review.cli", "loom.seenHealthWarnings",
        "loom.scheduled.notices", "loom.automation.notices", "loom.autonomy.last", "loom.seen", "loom.selfNotes", "loom.cmdRecent",
    ]
    /// `<prefix><workspace id>`; the 「我先走了」 keys are `<prefix><host id>`
    /// (BG41-01).
    public static let prefixes: [String] = ["loom.closed.", "loom.restore.", "loom.leave.active:", "loom.leave.prefs:"]

    private static let scopedExact = [
        "loom.sidebar.projects.collapsed", "loom.sidebar.workspaces.collapsed", "loom.ctxMru",
        "loom.agent.recent", "loom.race.recent", "loom.fork.recent", "loom.review.last", "loom.review.cli",
        "loom.scheduled.notices", "loom.automation.notices", "loom.selfNotes",
    ]
    public static func accepts(_ key: String) -> Bool {
        func id(_ value: Substring, max: Int) -> Bool {
            !value.isEmpty && value.count <= max && value.unicodeScalars.allSatisfy { $0.isASCII && (CharacterSet.alphanumerics.contains($0) || $0 == "_" || $0 == "-") }
        }
        for prefix in scopedExact where key.hasPrefix(prefix + ".") {
            if id(key.dropFirst(prefix.count + 1), max: 64) { return true }
        }
        for prefix in ["loom.closed.", "loom.restore."] where key.hasPrefix(prefix) {
            let parts = key.dropFirst(prefix.count).split(separator: ".", omittingEmptySubsequences: false)
            if parts.count == 2 && id(parts[0], max: 64) && id(parts[1], max: 200) { return true }
        }
        if exact.contains(key) { return true }
        for prefix in prefixes where key.hasPrefix(prefix) {
            let id = key.dropFirst(prefix.count)
            return !id.isEmpty && id.count <= 200
                && id.unicodeScalars.allSatisfy { CharacterSet.alphanumerics.contains($0) && $0.isASCII || $0 == "_" || $0 == "-" }
        }
        return false
    }
}

/// `Application Support/Loom/PageState/<host>.json`:
/// `{"version":1,"hostID":"…","keys":{"<key>":{"at":<ms>,"value":"<localStorage text>"|null}}}`.
///
/// Versioned like every user store since D68: an older file goes through the
/// numbered `steps`; a newer one (a newer Argo wrote it) is read-only: not
/// served to the page and never replaced. A file that is not this format is
/// moved aside to `<file>.corrupt-<time>` (bytes kept) and noted in 性能诊断;
/// if even that fails the store stays read-only. Entries this version does not
/// understand are kept verbatim when another key is written.
public final class HostPageStateStore: @unchecked Sendable {
    public static let version = 1
    /// N → N+1, pure. None yet: version 1 is the first.
    static let steps: [Int: ([String: Any]) -> [String: Any]?] = [:]
    public static let maxValueBytes = 64 << 10
    public static let maxBytes = 1 << 20
    public static let maxKeys = 1_000
    /// A removal only has to outlive the stale copies other origins may still
    /// hold; after this it is dropped.
    public static let tombstoneMs: Int64 = 30 * 86_400_000

    public enum State: Equatable {
        case absent, current, newer, unreadable
    }

    public let directory: URL
    private let manager: FileManager
    private let diagnostics: ShellDiagnostics
    private let lock = NSLock()
    private struct CachedDoc {
        let doc: [String: Any]
        let stat: RegularFileStat
        let revision: UInt64
        var bootstrap: String?
    }
    private var cache: [UUID: CachedDoc] = [:]
    private var cacheRevision: UInt64 = 0
    private(set) var diskReads = 0
    private(set) var cacheHits = 0
    private(set) var compactions = 0

    public init(directory: URL? = nil, fileManager: FileManager = .default, diagnostics: ShellDiagnostics = .shared) {
        self.manager = fileManager
        self.diagnostics = diagnostics
        if let directory {
            self.directory = directory
        } else {
            let base = fileManager.urls(for: .applicationSupportDirectory, in: .userDomainMask).first
                ?? URL(fileURLWithPath: NSHomeDirectory()).appendingPathComponent("Library/Application Support")
            self.directory = base.appendingPathComponent("Loom/PageState", isDirectory: true)
        }
    }

    func fileURL(_ hostID: UUID) -> URL {
        directory.appendingPathComponent("\(hostID.uuidString.lowercased()).json", isDirectory: false)
    }

    /// The stored document at the current version, or why there is none.
    /// Caller must hold `lock`.
    func load(_ hostID: UUID) -> (State, [String: Any]) {
        let url = fileURL(hostID)
        let currentStat = RegularFileStat.read(path: url.path)
        if let entry = cache[hostID] {
            if let currentStat, entry.stat == currentStat {
                cacheHits += 1
                return (.current, entry.doc)
            }
            cache[hostID] = nil
        }
        guard manager.fileExists(atPath: url.path) else { return (.absent, [:]) }
        diskReads += 1
        guard let data = try? Data(contentsOf: url) else { return (.unreadable, [:]) }
        guard let object = (try? JSONSerialization.jsonObject(with: data)) as? [String: Any],
              let version = HostLayoutSanitizer.int(object["version"]), version >= 1,
              (object["hostID"] as? String)?.lowercased() == hostID.uuidString.lowercased(),
              object["keys"] is [String: Any] else {
            return quarantine(url) ? (.absent, [:]) : (.unreadable, [:])
        }
        if version > Self.version { return (.newer, object) }
        var doc = object
        var n = version
        while n < Self.version {
            guard let step = Self.steps[n], let next = step(doc) else { return (.unreadable, [:]) }
            doc = next
            n += 1
        }
        doc["version"] = Self.version
        if let currentStat {
            cacheRevision &+= 1
            cache[hostID] = CachedDoc(doc: doc, stat: currentStat, revision: cacheRevision)
        }
        return (.current, doc)
    }

    private func quarantine(_ url: URL) -> Bool {
        let aside = url.deletingLastPathComponent()
            .appendingPathComponent(url.lastPathComponent + ".corrupt-\(Int(Date().timeIntervalSince1970))")
        do { try manager.moveItem(at: url, to: aside) } catch { return false }
        let message = "页面状态副本 \(url.lastPathComponent) 无法解析，已原样移到 \(aside.lastPathComponent)；从空副本继续。"
        if diagnostics.note(message) { NSLog("Argo: %@", message) }
        return true
    }

    public func state(hostID: UUID) -> State {
        lock.lock(); defer { lock.unlock() }
        return load(hostID).0
    }

    /// Evicts any cached page-state document for `hostID`.
    public func forgetCache(hostID: UUID) {
        lock.withLock {
            cache[hostID] = nil
        }
    }

    /// Forgets this host's saved page state. A missing file is already the desired
    /// state; every other error is returned so the caller can tell the user.
    public func delete(hostID: UUID) throws {
        try lock.withLock {
            cache[hostID] = nil
            do {
                try manager.removeItem(at: fileURL(hostID))
            } catch let error as NSError where error.domain == NSCocoaErrorDomain
                && error.code == NSFileNoSuchFileError {
                return
            }
        }
    }

    /// The usable entries, each checked on its own.
    public func entries(hostID: UUID) -> [String: (at: Int64, value: String?)] {
        lock.lock(); defer { lock.unlock() }
        let (state, doc) = load(hostID)
        guard state == .current else { return [:] }
        return Self.usable(doc["keys"] as? [String: Any] ?? [:])
    }

    static func usable(_ keys: [String: Any]) -> [String: (at: Int64, value: String?)] {
        var out: [String: (at: Int64, value: String?)] = [:]
        for (key, raw) in keys {
            guard PageStateKeys.accepts(key), let rec = raw as? [String: Any], let at = (rec["at"] as? NSNumber)?.int64Value else { continue }
            if rec["value"] is NSNull { out[key] = (at, nil); continue }
            guard let value = rec["value"] as? String, validValue(value) else { continue }
            out[key] = (at, value)
        }
        return out
    }

    static func validValue(_ value: String) -> Bool {
        let data = Data(value.utf8)
        return data.count <= maxValueBytes && (try? JSONSerialization.jsonObject(with: data, options: [.fragmentsAllowed])) != nil
    }

    /// Applies page writes (value nil = removal, kept as a tombstone so another
    /// origin does not bring the key back). Per key the newer `at` wins; an
    /// older write is a no-op. A malformed write is skipped (the others still
    /// apply) and makes the result false; so do a newer or unreadable file and
    /// a refused disk write, both of which leave the previous file untouched.
    @discardableResult
    public func apply(hostID: UUID, writes: [(key: String, value: String?, at: Int64)],
                      now: Int64 = Int64(Date().timeIntervalSince1970 * 1000)) -> Bool {
        lock.lock(); defer { lock.unlock() }
        let (state, loaded) = load(hostID)
        guard state == .absent || state == .current else { return false }
        var keys = loaded["keys"] as? [String: Any] ?? [:]
        var rejected = false
        for w in writes {
            guard PageStateKeys.accepts(w.key), w.at >= 0, w.value.map(Self.validValue) ?? true else { rejected = true; continue }
            if let rec = keys[w.key] as? [String: Any], let at = (rec["at"] as? NSNumber)?.int64Value, at > w.at { continue }
            keys[w.key] = ["at": NSNumber(value: w.at), "value": w.value.map { $0 as Any } ?? NSNull()]
        }
        let keep = Set(writes.map(\.key))
        Self.pruneExpiredTombstones(&keys, keep: keep, now: now)
        var doc = loaded
        doc["version"] = Self.version
        doc["hostID"] = hostID.uuidString.lowercased()
        doc["keys"] = keys
        let data: Data
        if keys.count <= Self.maxKeys,
           let fastData = try? JSONSerialization.data(withJSONObject: doc, options: [.sortedKeys]),
           fastData.count <= Self.maxBytes - 4_096 {
            data = fastData
        } else {
            compactions += 1
            guard let dropped = Self.compact(&keys, keep: keep, now: now) else { return false }
            if dropped > 0 {
                let message = "页面状态副本已满，丢掉了 \(dropped) 个最久没用的工作区记录（最近关闭、恢复提示）；页面本地仍保留它们。"
                if diagnostics.note(message) { NSLog("Argo: %@", message) }
            }
            doc["keys"] = keys
            guard let encoded = try? JSONSerialization.data(withJSONObject: doc, options: [.sortedKeys]),
                  encoded.count <= Self.maxBytes else { return false }
            data = encoded
        }
        let url = fileURL(hostID)
        do {
            try manager.createDirectory(at: directory, withIntermediateDirectories: true, attributes: [.posixPermissions: 0o700])
            try data.write(to: url, options: [.atomic])
            try? manager.setAttributes([.posixPermissions: 0o600], ofItemAtPath: url.path)
            if let stat = RegularFileStat.read(path: url.path) {
                cacheRevision &+= 1
                cache[hostID] = CachedDoc(doc: doc, stat: stat, revision: cacheRevision)
            } else {
                cache[hostID] = nil
            }
            return !rejected
        } catch {
            cache[hostID] = nil
            return false
        }
    }

    private static func pruneExpiredTombstones(_ keys: inout [String: Any], keep: Set<String>, now: Int64) {
        for (k, v) in keys {
            guard let rec = v as? [String: Any],
                  rec["value"] is NSNull,
                  !keep.contains(k) else { continue }
            let at = (rec["at"] as? NSNumber)?.int64Value ?? 0
            if now - at > tombstoneMs { keys[k] = nil }
        }
    }

    /// Keeps the copy within `maxKeys`/`maxBytes` (BG11-02): expired tombstones
    /// go, then per-workspace keys (`loom.closed.*`, `loom.restore.*`) not in
    /// this write, tombstones before values, oldest `at` first. The page still
    /// has those in its localStorage. Fixed keys (settings, …) are never
    /// dropped. Returns how many live values were dropped; nil only when the
    /// writes themselves do not fit.
    static func compact(_ keys: inout [String: Any], keep: Set<String>, now: Int64) -> Int? {
        func at(_ v: Any?) -> Int64 { ((v as? [String: Any])?["at"] as? NSNumber)?.int64Value ?? 0 }
        func tomb(_ v: Any?) -> Bool { (v as? [String: Any])?["value"] is NSNull }
        func size(_ k: String, _ v: Any) -> Int {
            ((try? JSONSerialization.data(withJSONObject: [k: v], options: [.sortedKeys]))?.count ?? 0) + 1
        }
        pruneExpiredTombstones(&keys, keep: keep, now: now)
        // Each entry's own encoding; the document around them stays far below the slack.
        var total = keys.reduce(0) { $0 + size($1.key, $1.value) }
        let budget = maxBytes - 4_096
        if keys.count <= maxKeys && total <= budget { return 0 }
        let victims = keys.filter { k, _ in !keep.contains(k) && PageStateKeys.prefixes.contains(where: { k.hasPrefix($0) }) }
            .sorted { a, b in tomb(a.value) != tomb(b.value) ? tomb(a.value) : at(a.value) < at(b.value) }
        var dropped = 0
        for (k, v) in victims where keys.count > maxKeys || total > budget {
            keys[k] = nil
            total -= size(k, v)
            if !tomb(v) { dropped += 1 }
        }
        return keys.count <= maxKeys && total <= budget ? dropped : nil
    }

    /// `window.loomNative.pageState` for the document-start bootstrap:
    /// `{status:"ok",keys}` | `{status:"absent"}` | `{status:"newer"}` |
    /// `{status:"unreadable"}` (the page neither reads nor sends then).
    public func bootstrapJSON(hostID: UUID) -> String {
        lock.lock()
        let (state, doc) = load(hostID)
        let loadedStat: RegularFileStat?
        let loadedRevision: UInt64?
        if state == .current, let entry = cache[hostID] {
            if let cached = entry.bootstrap {
                lock.unlock()
                return cached
            }
            loadedStat = entry.stat
            loadedRevision = entry.revision
        } else {
            loadedStat = nil
            loadedRevision = nil
        }
        lock.unlock()
        let object: [String: Any]
        switch state {
        case .absent: object = ["status": "absent"]
        case .newer: object = ["status": "newer"]
        case .unreadable: object = ["status": "unreadable"]
        case .current:
            var keys: [String: Any] = [:]
            for (key, e) in Self.usable(doc["keys"] as? [String: Any] ?? [:]) {
                keys[key] = ["at": NSNumber(value: e.at), "value": e.value.map { $0 as Any } ?? NSNull()]
            }
            object = ["status": "ok", "keys": keys]
        }
        guard let data = try? JSONSerialization.data(withJSONObject: object, options: [.sortedKeys]) else { return "null" }
        let rendered = HostLayoutSanitizer.javascriptJSON(String(decoding: data, as: UTF8.self))
        if let loadedStat, let loadedRevision {
            lock.lock()
            if var entry = cache[hostID], entry.stat == loadedStat, entry.revision == loadedRevision {
                entry.bootstrap = rendered
                cache[hostID] = entry
            }
            lock.unlock()
        }
        return rendered
    }
}
