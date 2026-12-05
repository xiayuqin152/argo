import Dispatch
import Foundation

/// One visited page for the address bar's completion (⌘L). Kept on the Mac,
/// per Loom host, like the browser's zoom levels (BrowserZoom.swift): no part
/// of it is uploaded to the dev machine, and nothing here logs a URL.
public struct BrowserVisit: Equatable, Sendable, Codable {
    public var url: String
    public var title: String
    /// Main-frame documents committed with this URL (reloads and restored tab
    /// views do not count, see BrowserVisitPolicy).
    public var visits: Int
    /// Unix seconds of the last commit; the eviction order when more than
    /// `BrowserVisitPrefs.maxEntries` are kept.
    public var lastVisited: Double

    public init(url: String, title: String = "", visits: Int = 1, lastVisited: Double = 0) {
        self.url = url
        self.title = title
        self.visits = visits
        self.lastVisited = lastVisited
    }
}

/// Visited http(s) pages of one Loom host. Bounded to 1000: adding past the
/// limit drops the entry that was visited longest ago. A damaged or
/// hand-edited value keeps what is valid, like BrowserZoomPrefs.
public struct BrowserVisitPrefs: Equatable, Sendable, Codable {
    public private(set) var entries: [BrowserVisit]
    public static let maxEntries = 1000
    /// Address-bar suggestions only ever show 8; these keep one entry from
    /// bloating every UserDefaults write (and the page never sees them).
    public static let maxURLLength = 1024
    public static let maxTitleLength = 200

    public init(entries: [BrowserVisit] = []) {
        var byURL: [String: BrowserVisit] = [:]
        for entry in entries {
            guard let clean = Self.clean(entry) else { continue }
            guard let old = byURL[clean.url] else { byURL[clean.url] = clean; continue }
            byURL[clean.url] = BrowserVisit(
                url: clean.url,
                title: clean.title.isEmpty ? old.title : clean.title,
                visits: max(old.visits, clean.visits),
                lastVisited: max(old.lastVisited, clean.lastVisited))
        }
        var kept = Array(byURL.values)
        Self.trim(&kept)
        self.entries = kept
    }

    private enum CodingKeys: String, CodingKey { case entries }

    /// Decoding goes through the validating initializer too.
    public init(from decoder: Decoder) throws {
        let c = try decoder.container(keyedBy: CodingKeys.self)
        self.init(entries: try c.decode([BrowserVisit].self, forKey: .entries))
    }

    /// A stored entry must already be sanitized (no userinfo/fragment/secret
    /// query). `clean` is the one place that makes one.
    static func valid(_ e: BrowserVisit) -> Bool {
        guard e.visits > 0, e.lastVisited.isFinite, e.lastVisited >= 0,
              e.title.count <= maxTitleLength, e.url.count <= maxURLLength,
              !e.url.isEmpty, let url = URL(string: e.url),
              let scheme = url.scheme?.lowercased(), scheme == "http" || scheme == "https",
              let host = url.host, !host.isEmpty else { return false }
        return true
    }

    static func clean(_ e: BrowserVisit) -> BrowserVisit? {
        guard e.visits > 0, e.lastVisited.isFinite, e.lastVisited >= 0,
              let url = BrowserRedact.historyURL(e.url), url.count <= maxURLLength else { return nil }
        let title = String(e.title.prefix(maxTitleLength))
        return BrowserVisit(url: url, title: title, visits: e.visits, lastVisited: e.lastVisited)
    }

    /// Only an http(s) URL with a host is a page history entry. The stored
    /// form is the sanitized one (BrowserRedact.historyURL).
    public static func accepts(url: String) -> Bool {
        guard let clean = BrowserRedact.historyURL(url) else { return false }
        return clean.count <= maxURLLength
    }

    /// A main-frame document committed: bump the URL's visit count and time.
    /// The same URL is one entry; a private/incognito-looking site is not
    /// special-cased (the requirement is to remember what was actually opened).
    public mutating func record(url rawURL: String, title: String, at time: Double) {
        guard let url = BrowserRedact.historyURL(rawURL), url.count <= Self.maxURLLength else { return }
        _ = recordSanitized(url: url, title: title, at: time)
    }

    private static func evictsBefore(_ a: BrowserVisit, _ b: BrowserVisit) -> Bool {
        if a.lastVisited != b.lastVisited { return a.lastVisited < b.lastVisited }
        if a.visits != b.visits { return a.visits < b.visits }
        return a.url < b.url
    }

    @discardableResult
    mutating func recordSanitized(url: String, title: String, at time: Double) -> (accepted: Bool, rebuilt: Bool, index: Int, evictedURL: String?) {
        guard url.count <= Self.maxURLLength else { return (false, false, -1, nil) }
        let entry = BrowserVisit(url: url, title: String(title.prefix(Self.maxTitleLength)), visits: 1,
                                 lastVisited: time.isFinite && time >= 0 ? time : 0)
        guard Self.valid(entry) else { return (false, false, -1, nil) }
        if let i = entries.firstIndex(where: { $0.url == entry.url }) {
            entries[i].visits = max(1, entries[i].visits + 1)
            entries[i].lastVisited = max(entries[i].lastVisited, entry.lastVisited)
            if !entry.title.isEmpty { entries[i].title = entry.title }
            return (true, false, i, nil)
        }
        if entries.count == Self.maxEntries, !entries.isEmpty {
            var victim = 0
            for i in 1..<entries.count where Self.evictsBefore(entries[i], entries[victim]) {
                victim = i
            }
            if Self.evictsBefore(entry, entries[victim]) {
                return (true, false, -1, nil)
            }
            let evicted = entries[victim].url
            entries[victim] = entry
            return (true, false, victim, evicted)
        }
        entries.append(entry)
        if entries.count > Self.maxEntries {
            Self.trim(&entries)
            return (true, true, entries.firstIndex(where: { $0.url == entry.url }) ?? -1, nil)
        }
        return (true, false, entries.count - 1, nil)
    }

    mutating func bumpExisting(at index: Int, title: String, at time: Double) {
        let clampedTime = time.isFinite && time >= 0 ? time : 0
        entries[index].visits = max(1, entries[index].visits + 1)
        entries[index].lastVisited = max(entries[index].lastVisited, clampedTime)
        let cleanTitle = String(title.prefix(Self.maxTitleLength))
        if !cleanTitle.isEmpty { entries[index].title = cleanTitle }
    }

    @discardableResult
    mutating func updateTitleExisting(at index: Int, title: String) -> Bool {
        let clean = String(title.prefix(Self.maxTitleLength))
        guard !clean.isEmpty, entries[index].title != clean else { return false }
        entries[index].title = clean
        return true
    }

    /// A title arrives after the load; update it without counting another visit.
    /// Returns true when something changed (so the caller may persist).
    @discardableResult
    public mutating func updateTitle(url rawURL: String, title: String) -> Bool {
        guard let url = BrowserRedact.historyURL(rawURL) else { return false }
        let clean = String(title.prefix(Self.maxTitleLength))
        guard !clean.isEmpty, let i = entries.firstIndex(where: { $0.url == url }),
              entries[i].title != clean else { return false }
        entries[i].title = clean
        return true
    }

    public mutating func clear() { entries = [] }

    /// The visits to hosts that a user-confirmed domain cleanup named, removed: the
    /// same domain match as the zoom levels and the old tab archive (D50 Q3, S12).
    public func removing(domains: [String]) -> (prefs: BrowserVisitPrefs, removed: Int) {
        let kept = entries.filter { entry in
            guard let host = URL(string: entry.url)?.host?.lowercased() else { return true }
            return !DomainCleanupRequest.matches(host, domains: domains)
        }
        return (BrowserVisitPrefs(entries: kept), entries.count - kept.count)
    }

    /// Most visited first, then most recent: the order inside each match class
    /// of BrowserAddressSuggest.
    public func ranked() -> [BrowserVisit] {
        entries.sorted {
            if $0.visits != $1.visits { return $0.visits > $1.visits }
            if $0.lastVisited != $1.lastVisited { return $0.lastVisited > $1.lastVisited }
            return $0.url < $1.url
        }
    }

    private static func trim(_ list: inout [BrowserVisit]) {
        guard list.count > maxEntries else { return }
        // Oldest first, so the newest maxEntries survive.
        list.sort {
            if $0.lastVisited != $1.lastVisited { return $0.lastVisited < $1.lastVisited }
            if $0.visits != $1.visits { return $0.visits < $1.visits }
            return $0.url < $1.url
        }
        list.removeFirst(list.count - maxEntries)
    }
}

/// Whether a finished main-frame document is a new visit. Reloads (⌘R, a
/// form re-post) and the first load of a tab the server restored after a Mac
/// restart are not.
public struct BrowserVisitPolicy: Equatable, Sendable {
    public init() {}
    public func counts(reload: Bool, restored: Bool) -> Bool { !reload && !restored }
}

/// A title can change every second (unread counts, timers). The same entry is
/// written to the Mac's preferences at most once per `interval`; the shell
/// keeps the latest title and schedules the trailing write.
public struct BrowserTitleWriteThrottle: Equatable, Sendable {
    public static let interval: TimeInterval = 10
    private var lastWrite: [String: Double] = [:]

    public init() {}

    /// True when this update may be persisted now (the leading edge).
    public func due(url: String, now: Double) -> Bool {
        guard let last = lastWrite[url] else { return true }
        return now - last >= Self.interval
    }

    /// Seconds until the url may be written again; 0 when it is due now.
    public func wait(url: String, now: Double) -> TimeInterval {
        guard let last = lastWrite[url] else { return 0 }
        return max(0, Self.interval - (now - last))
    }

    public mutating func wrote(url: String, now: Double) { lastWrite[url] = now }
    public mutating func reset() { lastWrite.removeAll() }
}

/// One row the shell returns to the page. The page never receives the full
/// history: only these bounded results for the query it just typed.
public struct BrowserAddressCandidate: Equatable, Sendable, Codable {
    public enum Source: String, Equatable, Sendable, Codable { case tab, history }
    public var url: String
    public var title: String
    public var source: Source

    public init(url: String, title: String, source: Source) {
        self.url = url
        self.title = title
        self.source = source
    }

    public var json: [String: Any] { ["url": url, "title": title, "source": source.rawValue] }
}

/// Address-bar matching, done in the shell (D47/F6) so the page only ever sees
/// the handful of rows for its current query. Prefix matches come first, then
/// a word inside the title or URL; inside a class open tabs precede history,
/// and history is ordered by visit count and recency.
public enum BrowserAddressSuggest {
    public static let maxCandidates = 8
    public static let maxQueryLength = 200

    public struct Item: Equatable, Sendable {
        public var url: String
        public var title: String
        public var source: BrowserAddressCandidate.Source
        public var visits: Int
        public var lastVisited: Double

        public init(url: String, title: String, source: BrowserAddressCandidate.Source,
                    visits: Int = 0, lastVisited: Double = 0) {
            self.url = url
            self.title = title
            self.source = source
            self.visits = visits
            self.lastVisited = lastVisited
        }
    }

    /// Lowercased, without the scheme and a leading www. — the comparison form.
    public static func normalize(_ text: String) -> String {
        var s = text.trimmingCharacters(in: .whitespacesAndNewlines).lowercased()
        if s.hasPrefix("https://") { s.removeFirst("https://".count) }
        else if s.hasPrefix("http://") { s.removeFirst("http://".count) }
        if s.hasPrefix("www.") { s.removeFirst("www.".count) }
        return s
    }

    static func isWebURL(_ url: String) -> Bool {
        guard let u = URL(string: url), let scheme = u.scheme?.lowercased(),
              scheme == "http" || scheme == "https", let host = u.host, !host.isEmpty else { return false }
        return true
    }

    private struct RankedCandidate {
        let url: String
        let title: String
        let source: BrowserAddressCandidate.Source
        let visits: Int
        let lastVisited: Double
        let group: Int
        let order: Int
    }

    private static func ranksBefore(_ a: RankedCandidate, _ b: RankedCandidate) -> Bool {
        if a.group != b.group { return a.group < b.group }
        if a.source != b.source { return a.source == .tab }
        if a.visits != b.visits { return a.visits > b.visits }
        if a.lastVisited != b.lastVisited { return a.lastVisited > b.lastVisited }
        return a.order < b.order
    }

    private static func insertTop(_ candidate: RankedCandidate, into top: inout [RankedCandidate]) {
        if top.count == maxCandidates, !ranksBefore(candidate, top[maxCandidates - 1]) { return }
        var pos = top.count
        while pos > 0 && ranksBefore(candidate, top[pos - 1]) { pos -= 1 }
        if top.count < maxCandidates {
            top.insert(candidate, at: pos)
        } else {
            top.removeLast()
            top.insert(candidate, at: pos)
        }
    }

    public static func candidates(query rawQuery: String, tabs: [Item], history: [Item]) -> [BrowserAddressCandidate] {
        let q = normalize(String(rawQuery.prefix(maxQueryLength)))
        guard !q.isEmpty else { return [] }
        var seen = Set<String>()
        var top: [RankedCandidate] = []
        top.reserveCapacity(maxCandidates)
        var order = 0
        for item in tabs + history where isWebURL(item.url) && seen.insert(item.url).inserted {
            let urlText = normalize(item.url)
            let titleText = item.title.lowercased()
            let prefix = urlText.hasPrefix(q) || titleText.hasPrefix(q)
            let contains = prefix || urlText.contains(q) || titleText.contains(q)
            guard contains else { continue }
            insertTop(RankedCandidate(url: item.url, title: item.title, source: item.source,
                                      visits: item.visits, lastVisited: item.lastVisited,
                                      group: prefix ? 0 : 1, order: order), into: &top)
            order += 1
        }
        return top.map {
            // A tab's URL must stay exact (selecting it navigates there); the
            // 1024-character bound is only for stored history, which is
            // already bounded by BrowserVisitPrefs.
            BrowserAddressCandidate(url: $0.url,
                                    title: String($0.title.prefix(BrowserVisitPrefs.maxTitleLength)),
                                    source: $0.source)
        }
    }
    /// Pre-validated, pre-normalized history projection so address-bar keystrokes
    /// scan plain in-memory strings with zero URL/JSON allocations.
    public struct IndexedHistoryItem: Equatable, Sendable {
        public let url: String
        public let title: String
        public let normalizedURL: String
        public let lowerTitle: String
        public let visits: Int
        public let lastVisited: Double

        public init(visit: BrowserVisit) {
            self.url = visit.url
            self.title = visit.title
            self.normalizedURL = BrowserAddressSuggest.normalize(visit.url)
            self.lowerTitle = visit.title.lowercased()
            self.visits = visit.visits
            self.lastVisited = visit.lastVisited
        }
    }

    public static func candidates(query rawQuery: String, tabs: [Item],
                                  indexedHistory: [IndexedHistoryItem]) -> [BrowserAddressCandidate] {
        let q = normalize(String(rawQuery.prefix(maxQueryLength)))
        guard !q.isEmpty else { return [] }
        var seen = Set<String>()
        var top: [RankedCandidate] = []
        top.reserveCapacity(maxCandidates)
        var order = 0
        for item in tabs where isWebURL(item.url) && seen.insert(item.url).inserted {
            let urlText = normalize(item.url)
            let titleText = item.title.lowercased()
            let prefix = urlText.hasPrefix(q) || titleText.hasPrefix(q)
            let contains = prefix || urlText.contains(q) || titleText.contains(q)
            guard contains else { continue }
            insertTop(RankedCandidate(url: item.url, title: item.title, source: item.source,
                                      visits: item.visits, lastVisited: item.lastVisited,
                                      group: prefix ? 0 : 1, order: order), into: &top)
            order += 1
        }
        for item in indexedHistory where seen.insert(item.url).inserted {
            let prefix = item.normalizedURL.hasPrefix(q) || item.lowerTitle.hasPrefix(q)
            let contains = prefix || item.normalizedURL.contains(q) || item.lowerTitle.contains(q)
            guard contains else { continue }
            insertTop(RankedCandidate(url: item.url, title: item.title, source: .history,
                                      visits: item.visits, lastVisited: item.lastVisited,
                                      group: prefix ? 0 : 1, order: order), into: &top)
            order += 1
        }
        return top.map {
            BrowserAddressCandidate(url: $0.url,
                                    title: String($0.title.prefix(BrowserVisitPrefs.maxTitleLength)),
                                    source: $0.source)
        }
    }
}

/// Serializes all `UserDefaults` history reads, writes, and removals across
/// `BrowserHistorySettings` and `BrowserHistoryCache` instances, tracking a
/// monotonic version per host key so a debounced background write can never
/// overwrite an authoritative purge or host deletion.
///
/// Lock hierarchy: `BrowserHistoryCache.lock` (outer) -> `BrowserHistoryStorage.lock` (leaf).
/// `BrowserHistoryStorage.lock` is never held while calling into a cache or posting notifications.
private final class BrowserHistoryStorage: @unchecked Sendable {
    static let shared = BrowserHistoryStorage()
    private let lock = NSLock()
    private var versions: [String: UInt64] = [:]
    private struct WeakCache {
        let id: ObjectIdentifier
        weak var value: BrowserHistoryCache?
    }
    private var caches: [String: [WeakCache]] = [:]

    func register(_ cache: BrowserHistoryCache, for key: String) {
        let id = ObjectIdentifier(cache)
        lock.lock()
        var list = (caches[key] ?? []).filter { $0.value != nil && $0.id != id }
        list.append(WeakCache(id: id, value: cache))
        caches[key] = list
        lock.unlock()
    }

    func unregister(_ id: ObjectIdentifier, for key: String) {
        lock.lock()
        if var list = caches[key] {
            list.removeAll { $0.value == nil || $0.id == id }
            if list.isEmpty { caches.removeValue(forKey: key) } else { caches[key] = list }
        }
        lock.unlock()
    }

    func activeCaches(for key: String) -> [BrowserHistoryCache] {
        lock.lock()
        defer { lock.unlock() }
        return (caches[key] ?? []).compactMap(\.value)
    }

    func version(for key: String) -> UInt64 {
        lock.lock()
        defer { lock.unlock() }
        return versions[key] ?? 0
    }

    func read(key: String, defaults: UserDefaults) -> (prefs: BrowserVisitPrefs, version: UInt64) {
        lock.lock()
        defer { lock.unlock() }
        let prefs = CorruptPreference.decode(BrowserVisitPrefs.self, raw: defaults.data(forKey: key),
                                             key: key, defaults: defaults) ?? BrowserVisitPrefs()
        return (prefs, versions[key] ?? 0)
    }

    @discardableResult
    func writeIfUnchanged(key: String, defaults: UserDefaults, data: Data?, expectedVersion: UInt64) -> Bool {
        lock.lock()
        defer { lock.unlock() }
        guard (versions[key] ?? 0) == expectedVersion else { return false }
        defaults.set(data, forKey: key)
        return true
    }

    func writeAuthoritative(key: String, defaults: UserDefaults, data: Data?) {
        lock.lock()
        versions[key] = (versions[key] ?? 0) &+ 1
        defaults.set(data, forKey: key)
        lock.unlock()
    }

    @discardableResult
    func removeAuthoritative(key: String, defaults: UserDefaults) -> UInt64 {
        lock.lock()
        let next = (versions[key] ?? 0) &+ 1
        versions[key] = next
        defaults.removeObject(forKey: key)
        // K-5: the backup of a damaged value contains the same URLs.
        defaults.removeObject(forKey: key + ".corrupt")
        lock.unlock()
        return next
    }

    func bumpVersion(for key: String) {
        lock.lock()
        versions[key] = (versions[key] ?? 0) &+ 1
        lock.unlock()
    }
}

/// The visited pages of one Loom host (the Mac's preferences, like the zoom
/// levels and the third-party cookie switch).
public struct BrowserHistorySettings {
    public static let didChangeNotification = Notification.Name("Argo.BrowserHistorySettings.didChange")

    private let host: UUID
    private let defaults: UserDefaults
    let key: String

    public init(host: UUID, defaults: UserDefaults = .standard) {
        self.host = host
        self.defaults = defaults
        key = "loom.browser.history." + host.uuidString.lowercased()
    }

    public var visits: BrowserVisitPrefs {
        get {
            Self.flushActiveCaches(for: key)
            return BrowserHistoryStorage.shared.read(key: key, defaults: defaults).prefs
        }
        nonmutating set { write(newValue, notify: true) }
    }

    func readStored() -> (prefs: BrowserVisitPrefs, version: UInt64) {
        BrowserHistoryStorage.shared.read(key: key, defaults: defaults)
    }

    var storageVersion: UInt64 {
        BrowserHistoryStorage.shared.version(for: key)
    }

    func write(_ value: BrowserVisitPrefs, notify: Bool, sender: ObjectIdentifier? = nil) {
        let data = try? JSONEncoder().encode(value)
        BrowserHistoryStorage.shared.writeAuthoritative(key: key, defaults: defaults, data: data)
        if notify { Self.notifyChange(host: host, sender: sender) }
    }

    @discardableResult
    func writeEncodedIfUnchanged(_ data: Data?, expectedVersion: UInt64) -> Bool {
        BrowserHistoryStorage.shared.writeIfUnchanged(key: key, defaults: defaults, data: data,
                                                      expectedVersion: expectedVersion)
    }

    /// Bumps the shared storage version under the storage lock and invalidates
    /// active in-memory caches for this host (used by DomainPurge even when
    /// zero entries matched on disk, preventing stale debounced writes from committing).
    public func invalidateCaches() {
        BrowserHistoryStorage.shared.bumpVersion(for: key)
        Self.notifyChange(host: host, sender: nil)
    }

    /// Removing a saved host must not leave its URL/title history behind; the
    /// history is the most sensitive per-host preference.
    public func removeAll() {
        BrowserHistoryStorage.shared.removeAuthoritative(key: key, defaults: defaults)
        Self.notifyChange(host: host, sender: nil)
    }

    @discardableResult
    func removeStoredDataAuthoritative() -> UInt64 {
        BrowserHistoryStorage.shared.removeAuthoritative(key: key, defaults: defaults)
    }

    private static func flushActiveCaches(for key: String) {
        for cache in BrowserHistoryStorage.shared.activeCaches(for: key) {
            cache.flushSync()
        }
    }

    static func notifyChange(host: UUID, sender: ObjectIdentifier?) {
        var info: [AnyHashable: Any] = ["host": host]
        if let sender { info["sender"] = sender }
        NotificationCenter.default.post(name: didChangeNotification, object: nil, userInfo: info)
    }
}

/// In-memory cached, indexed per-host address history backed by `BrowserHistorySettings`.
/// Loads from UserDefaults once on first access, serves address-bar suggestions from a
/// pre-normalized projection with zero URL/JSON allocations, coalesces writes onto a
/// background queue, and automatically invalidates when `BrowserHistorySettings` is
/// mutated externally (e.g. DomainCleanup or host deletion).
public final class BrowserHistoryCache: @unchecked Sendable {
    private static let defaultWriteQueue = DispatchQueue(label: "loom.browser.history.write", qos: .utility)

    private let host: UUID
    private let settings: BrowserHistorySettings
    private let writeQueue: DispatchQueue
    private let writeDelay: TimeInterval
    private let lock = NSLock()
    private var loaded = false
    private var prefs = BrowserVisitPrefs()
    private var indexed: [BrowserAddressSuggest.IndexedHistoryItem] = []
    private var indexByURL: [String: Int] = [:]
    private var storageVersion: UInt64 = 0
    private var writeGeneration: UInt64 = 0
    private var pendingSnapshot: BrowserVisitPrefs?
    private var pendingWork: DispatchWorkItem?
    private var observer: NSObjectProtocol?
    /// Number of full UserDefaults decodes performed (for tests).
    private(set) var decodeCount = 0

    public init(host: UUID, defaults: UserDefaults = .standard,
                writeQueue: DispatchQueue? = nil, writeDelay: TimeInterval = 0.25) {
        self.host = host
        self.settings = BrowserHistorySettings(host: host, defaults: defaults)
        self.writeQueue = writeQueue ?? Self.defaultWriteQueue
        self.writeDelay = writeDelay
        let selfID = ObjectIdentifier(self)
        self.observer = NotificationCenter.default.addObserver(
            forName: BrowserHistorySettings.didChangeNotification,
            object: nil,
            queue: nil
        ) { [weak self] note in
            guard let self,
                  (note.userInfo?["host"] as? UUID) == host,
                  (note.userInfo?["sender"] as? ObjectIdentifier) != selfID else { return }
            self.invalidate()
        }
        BrowserHistoryStorage.shared.register(self, for: settings.key)
    }

    deinit {
        BrowserHistoryStorage.shared.unregister(ObjectIdentifier(self), for: settings.key)
        if let observer { NotificationCenter.default.removeObserver(observer) }
    }

    public func suggest(query: String, tabs: [BrowserAddressSuggest.Item]) -> [BrowserAddressCandidate] {
        let snapshot: [BrowserAddressSuggest.IndexedHistoryItem] = {
            lock.lock(); defer { lock.unlock() }
            ensureLoadedLocked()
            return indexed
        }()
        return BrowserAddressSuggest.candidates(query: query, tabs: tabs, indexedHistory: snapshot)
    }

    public func record(url rawURL: String, title: String, at time: Double) {
        guard let url = BrowserRedact.historyURL(rawURL),
              url.count <= BrowserVisitPrefs.maxURLLength else { return }
        let snapshot: BrowserVisitPrefs?
        let generation: UInt64
        lock.lock()
        ensureLoadedLocked()
        if let idx = indexByURL[url] {
            prefs.bumpExisting(at: idx, title: title, at: time)
            indexed[idx] = BrowserAddressSuggest.IndexedHistoryItem(visit: prefs.entries[idx])
            snapshot = prefs
        } else {
            let outcome = prefs.recordSanitized(url: url, title: title, at: time)
            if outcome.accepted {
                if let evicted = outcome.evictedURL {
                    indexByURL.removeValue(forKey: evicted)
                }
                if outcome.rebuilt {
                    rebuildIndexLocked()
                } else if outcome.index >= 0 && outcome.index < prefs.entries.count {
                    let visit = prefs.entries[outcome.index]
                    let item = BrowserAddressSuggest.IndexedHistoryItem(visit: visit)
                    if outcome.index == indexed.count {
                        indexed.append(item)
                    } else {
                        indexed[outcome.index] = item
                    }
                    indexByURL[visit.url] = outcome.index
                }
                snapshot = outcome.index >= 0 || outcome.rebuilt ? prefs : nil
            } else {
                snapshot = nil
            }
        }
        if let snapshot {
            generation = schedulePersistLocked(snapshot)
        } else {
            generation = 0
        }
        lock.unlock()
        if snapshot != nil {
            enqueuePersist(generation: generation)
        }
    }

    @discardableResult
    public func updateTitle(url rawURL: String, title: String) -> Bool {
        guard let url = BrowserRedact.historyURL(rawURL) else { return false }
        let generation: UInt64?
        lock.lock()
        ensureLoadedLocked()
        if let idx = indexByURL[url], prefs.updateTitleExisting(at: idx, title: title) {
            indexed[idx] = BrowserAddressSuggest.IndexedHistoryItem(visit: prefs.entries[idx])
            generation = schedulePersistLocked(prefs)
        } else {
            generation = nil
        }
        lock.unlock()
        if let generation {
            enqueuePersist(generation: generation)
            return true
        }
        return false
    }

    /// Synchronously encodes and persists any coalesced pending write (e.g. on shutdown or before purge).
    public func flushSync() {
        lock.lock()
        pendingWork?.cancel()
        pendingWork = nil
        guard let snap = pendingSnapshot else {
            lock.unlock()
            return
        }
        writeGeneration &+= 1
        let gen = writeGeneration
        let expectedVersion = storageVersion
        lock.unlock()

        let data = try? JSONEncoder().encode(snap)
        lock.lock()
        if writeGeneration == gen {
            if settings.writeEncodedIfUnchanged(data, expectedVersion: expectedVersion) {
                pendingSnapshot = nil
            } else {
                resetCacheLocked()
            }
        }
        lock.unlock()
    }

    /// Clears both in-memory state and UserDefaults immediately.
    public func removeAll() {
        let selfID = ObjectIdentifier(self)
        lock.lock()
        pendingWork?.cancel()
        pendingWork = nil
        pendingSnapshot = nil
        writeGeneration &+= 1
        loaded = true
        prefs = BrowserVisitPrefs()
        indexed = []
        indexByURL = [:]
        storageVersion = settings.removeStoredDataAuthoritative()
        lock.unlock()
        BrowserHistorySettings.notifyChange(host: host, sender: selfID)
    }

    /// Drops the in-memory cache and cancels any stale pending write (e.g. after DomainCleanup).
    public func invalidate() {
        lock.lock()
        pendingWork?.cancel()
        pendingWork = nil
        writeGeneration &+= 1
        resetCacheLocked()
        lock.unlock()
    }

    var currentEntries: [BrowserVisit] {
        lock.lock(); defer { lock.unlock() }
        ensureLoadedLocked()
        return prefs.entries
    }

    private func resetCacheLocked() {
        pendingSnapshot = nil
        loaded = false
        prefs = BrowserVisitPrefs()
        indexed = []
        indexByURL = [:]
    }

    private func ensureLoadedLocked() {
        guard !loaded else { return }
        decodeCount += 1
        let stored = settings.readStored()
        prefs = stored.prefs
        storageVersion = stored.version
        rebuildIndexLocked()
        loaded = true
    }

    private func rebuildIndexLocked() {
        indexed.removeAll(keepingCapacity: true)
        indexed.reserveCapacity(prefs.entries.count)
        indexByURL.removeAll(keepingCapacity: true)
        indexByURL.reserveCapacity(prefs.entries.count)
        for (i, visit) in prefs.entries.enumerated() {
            indexed.append(BrowserAddressSuggest.IndexedHistoryItem(visit: visit))
            indexByURL[visit.url] = i
        }
    }

    private func schedulePersistLocked(_ snapshot: BrowserVisitPrefs) -> UInt64 {
        pendingWork?.cancel()
        pendingWork = nil
        pendingSnapshot = snapshot
        writeGeneration &+= 1
        return writeGeneration
    }

    private func enqueuePersist(generation: UInt64) {
        let work = DispatchWorkItem { [weak self] in
            self?.persistIfCurrent(generation: generation)
        }
        lock.lock()
        guard writeGeneration == generation else {
            lock.unlock()
            return
        }
        pendingWork = work
        lock.unlock()
        if writeDelay <= 0 {
            writeQueue.async(execute: work)
        } else {
            writeQueue.asyncAfter(deadline: .now() + writeDelay, execute: work)
        }
    }

    private func persistIfCurrent(generation: UInt64) {
        lock.lock()
        guard writeGeneration == generation, let snap = pendingSnapshot else {
            lock.unlock()
            return
        }
        pendingWork = nil
        let expectedVersion = storageVersion
        lock.unlock()

        let data = try? JSONEncoder().encode(snap)
        lock.lock()
        if writeGeneration == generation {
            if settings.writeEncodedIfUnchanged(data, expectedVersion: expectedVersion) {
                pendingSnapshot = nil
            } else {
                resetCacheLocked()
            }
        }
        lock.unlock()
    }
}
