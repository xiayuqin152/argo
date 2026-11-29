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
        let entry = BrowserVisit(url: url, title: String(title.prefix(Self.maxTitleLength)), visits: 1,
                                 lastVisited: time.isFinite && time >= 0 ? time : 0)
        guard Self.valid(entry) else { return }
        if let i = entries.firstIndex(where: { $0.url == entry.url }) {
            entries[i].visits = max(1, entries[i].visits + 1)
            entries[i].lastVisited = max(entries[i].lastVisited, entry.lastVisited)
            if !entry.title.isEmpty { entries[i].title = entry.title }
        } else {
            entries.append(entry)
        }
        Self.trim(&entries)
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

    public static func candidates(query rawQuery: String, tabs: [Item], history: [Item]) -> [BrowserAddressCandidate] {
        let q = normalize(String(rawQuery.prefix(maxQueryLength)))
        guard !q.isEmpty else { return [] }
        var seen = Set<String>()
        var pool: [(item: Item, group: Int, order: Int)] = []
        for item in tabs + history where isWebURL(item.url) && seen.insert(item.url).inserted {
            let urlText = normalize(item.url)
            let titleText = item.title.lowercased()
            let prefix = urlText.hasPrefix(q) || titleText.hasPrefix(q)
            let contains = urlText.contains(q) || titleText.contains(q)
            guard prefix || contains else { continue }
            pool.append((item, prefix ? 0 : 1, pool.count))
        }
        pool.sort { a, b in
            if a.group != b.group { return a.group < b.group }
            if a.item.source != b.item.source { return a.item.source == .tab }
            if a.item.visits != b.item.visits { return a.item.visits > b.item.visits }
            if a.item.lastVisited != b.item.lastVisited { return a.item.lastVisited > b.item.lastVisited }
            return a.order < b.order
        }
        return pool.prefix(maxCandidates).map {
            // A tab's URL must stay exact (selecting it navigates there); the
            // 1024-character bound is only for stored history, which is
            // already bounded by BrowserVisitPrefs.
            BrowserAddressCandidate(url: $0.item.url,
                                    title: String($0.item.title.prefix(BrowserVisitPrefs.maxTitleLength)),
                                    source: $0.item.source)
        }
    }
}

/// The visited pages of one Loom host (the Mac's preferences, like the zoom
/// levels and the third-party cookie switch).
public struct BrowserHistorySettings {
    private let defaults: UserDefaults
    private let key: String

    public init(host: UUID, defaults: UserDefaults = .standard) {
        self.defaults = defaults
        key = "loom.browser.history." + host.uuidString.lowercased()
    }

    public var visits: BrowserVisitPrefs {
        get {
            CorruptPreference.decode(BrowserVisitPrefs.self, raw: defaults.data(forKey: key),
                                     key: key, defaults: defaults) ?? BrowserVisitPrefs()
        }
        nonmutating set { defaults.set(try? JSONEncoder().encode(newValue), forKey: key) }
    }

    /// Removing a saved host must not leave its URL/title history behind; the
    /// history is the most sensitive per-host preference.
    public func removeAll() {
        defaults.removeObject(forKey: key)
        // K-5: the backup of a damaged value contains the same URLs.
        defaults.removeObject(forKey: key + ".corrupt")
    }
}
