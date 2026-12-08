import Foundation

/// The page setting 「网页暗色」.
///   app   跟随 Argo 外观 (default): Dark Reader runs while Argo is dark, pages keep their own theme while it is light
///   dark  始终暗色: Dark Reader runs whatever Argo looks like
///   site  跟随网站: every page keeps its own theme
/// A site exception keeps a page's own theme in both darkening modes.
public enum BrowserDarkMode: String, Equatable, Sendable {
    case app
    case dark
    case site

    /// Pages and caches from before Argo had a light appearance say `force`:
    /// the one darkening mode of a window that was always dark, i.e. `app`.
    public static func requested(_ raw: Any?) -> BrowserDarkMode? {
        guard let raw = raw as? String else { return nil }
        return BrowserDarkMode(rawValue: raw == "force" ? "app" : raw)
    }

    /// A site exception is a hostname, not a URL, port, path or wildcard.
    public static func site(host raw: String) -> String? {
        let host = raw.lowercased()
        guard !host.isEmpty, host.count <= 253, host == raw,
              host.allSatisfy({ $0.isASCII && ($0.isLetter || $0.isNumber || $0 == "." || $0 == "-") }),
              let url = URL(string: "https://\(host)"),
              let components = URLComponents(url: url, resolvingAgainstBaseURL: false),
              components.host?.lowercased() == host, components.port == nil,
              components.user == nil, components.password == nil, components.path.isEmpty,
              components.query == nil, components.fragment == nil else { return nil }
        return host
    }

    public static func site(of url: URL?) -> String? {
        guard let url, let scheme = url.scheme?.lowercased(), ["http", "https"].contains(scheme),
              let host = url.host else { return nil }
        return site(host: host.lowercased())
    }
}

public struct BrowserDarkModeConfiguration: Equatable, Sendable {
    public var mode: BrowserDarkMode
    /// Argo's look on screen, as the page reports it with every update.
    public var appearance: Appearance
    public var excludedSites: Set<String>

    public init(mode: BrowserDarkMode = .app, appearance: Appearance = .dark, excludedSites: Set<String> = []) {
        self.mode = mode
        self.appearance = appearance
        self.excludedSites = excludedSites
    }

    /// Whether pages are darkened at all (before site exceptions).
    public var darkens: Bool {
        switch mode {
        case .dark: return true
        case .app: return appearance == .dark
        case .site: return false
        }
    }

    public func forces(_ url: URL?) -> Bool {
        guard darkens, let site = BrowserDarkMode.site(of: url) else { return false }
        return !excludedSites.contains(site)
    }

    /// True when pages already show what `other` would make them show: a change
    /// that only moves `appearance` under `dark` or `site` repaints nothing.
    public func rendersAs(_ other: BrowserDarkModeConfiguration) -> Bool {
        darkens == other.darkens && excludedSites == other.excludedSites
    }

    /// True when transitioning from `previous` to `self` changes whether `url`
    /// should be darkened (or when disabling darkening globally on a view whose
    /// URL is not yet known).
    public func needsApply(for url: URL?, after previous: BrowserDarkModeConfiguration) -> Bool {
        if previous.forces(url) != forces(url) { return true }
        if previous.darkens && !darkens && url == nil { return true }
        return false
    }

    /// The page's global settings message. Invalid entries reject the whole
    /// update instead of silently dropping one site's persisted exception. A
    /// page from before the light appearance sends no `appearance`: its window
    /// was always dark.
    public static func requested(_ body: [String: Any]) -> BrowserDarkModeConfiguration? {
        let appearance: Appearance
        if body["appearance"] == nil { appearance = .dark }
        else if let raw = body["appearance"] as? String, let given = Appearance(rawValue: raw) { appearance = given }
        else { return nil }
        guard let mode = BrowserDarkMode.requested(body["mode"]),
              let rawSites = body["exceptions"] as? [String], rawSites.count <= 1000 else { return nil }
        var sites = Set<String>()
        for raw in rawSites {
            guard let site = BrowserDarkMode.site(host: raw) else { return nil }
            sites.insert(site)
        }
        return .init(mode: mode, appearance: appearance, excludedSites: sites)
    }

    /// What the injected page script (loom-dark.js) reads: it knows two modes,
    /// darkening or leaving the page alone; the decision is made here.
    public var json: [String: Any] {
        ["mode": darkens ? "force" : "site", "exceptions": excludedSites.sorted()]
    }
}

/// A Mac-local cache of the page-owned setting. It covers the first document
/// before Argo's page has loaded; the page publishes its synchronized record as
/// soon as it starts and remains the import/export authority.
public struct BrowserDarkModeSettings {
    private let defaults: UserDefaults
    private let key: String

    public init(defaults: UserDefaults = .standard, key: String = "loom.browser.dark") {
        self.defaults = defaults
        self.key = key
    }

    public var configuration: BrowserDarkModeConfiguration {
        get {
            let mode = BrowserDarkMode.requested(defaults.string(forKey: key + ".mode")) ?? .app
            let appearance = defaults.string(forKey: key + ".appearance").flatMap(Appearance.init(rawValue:)) ?? .dark
            let raw = defaults.stringArray(forKey: key + ".exceptions") ?? []
            let sites = Set(raw.compactMap(BrowserDarkMode.site(host:)))
            return .init(mode: mode, appearance: appearance, excludedSites: sites)
        }
        nonmutating set {
            defaults.set(newValue.mode.rawValue, forKey: key + ".mode")
            defaults.set(newValue.appearance.rawValue, forKey: key + ".appearance")
            defaults.set(newValue.excludedSites.sorted(), forKey: key + ".exceptions")
        }
    }
}

/// Validation rules for the privileged Dark Reader cross-origin asset fetcher
/// (`argoDarkFetch` in the isolated `loom-dark-mode` WKContentWorld).
/// Cross-origin `<link rel="stylesheet">` from CDNs cannot be read through
/// `sheet.cssRules` or page-world `fetch` without CORS headers; fetching them
/// natively without cookies lets Dark Reader darken CDN stylesheets safely.
public enum BrowserDarkFetchPolicy {
    public static let maxURLBytes = 4096
    public static let maxResponseBytes = 4 * 1024 * 1024
    public static let maxRedirects = 8

    public static func validatedURL(_ raw: String, remote: Bool, viaDevMachine: Bool) -> URL? {
        let trimmed = raw.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !trimmed.isEmpty, trimmed.utf8.count <= maxURLBytes,
              let url = URL(string: trimmed),
              let scheme = url.scheme?.lowercased(),
              scheme == "http" || scheme == "https",
              let host = url.host, !host.isEmpty,
              url.user == nil, url.password == nil else {
            return nil
        }
        if BrowserEgress.refusesLoopback(url: url, remote: remote, viaDevMachine: viaDevMachine) {
            return nil
        }
        return url
    }

    public static func normalizedMimeType(_ headerValue: String?) -> String {
        guard let raw = headerValue else { return "" }
        return raw.split(separator: ";", maxSplits: 1).first?
            .trimmingCharacters(in: .whitespacesAndNewlines).lowercased() ?? ""
    }

    public static func isAllowedContentType(_ headerValue: String?, responseType: String) -> Bool {
        let mime = normalizedMimeType(headerValue)
        if mime.isEmpty { return true }
        if responseType == "data-url" {
            return mime.hasPrefix("image/") || mime.hasPrefix("font/") || mime == "application/octet-stream"
        }
        return mime == "text/css" || mime == "text/plain" || mime == "application/octet-stream"
    }

    public static func isTextResponse(_ headerValue: String?, responseType: String) -> Bool {
        if responseType == "data-url" { return false }
        let mime = normalizedMimeType(headerValue)
        return mime.isEmpty || mime.hasPrefix("text/") || mime.hasSuffix("+xml")
    }
}

/// Bounded in-memory cache for cross-origin Dark Reader resources, enforcing
/// both an entry count limit and a total encoded byte cap so large CDN assets
/// cannot grow memory unboundedly.
public struct BrowserDarkFetchCache<Value> {
    public static var defaultTTL: UInt64 { PerformanceMode.default.browserDarkCacheTTL }
    public static var defaultMaxEntries: Int { PerformanceMode.default.browserDarkCacheMaxEntries }
    public static var defaultMaxBytes: Int { PerformanceMode.default.browserDarkCacheMaxBytes }

    private struct Entry {
        let value: Value
        let byteCount: Int
        var expiresAt: UInt64
        let order: UInt64
    }

    public private(set) var ttl: UInt64
    public private(set) var maxEntries: Int
    public private(set) var maxBytes: Int
    private var entries: [String: Entry] = [:]
    private var nextOrder: UInt64 = 0
    public private(set) var totalBytes: Int = 0

    public init(ttl: UInt64 = BrowserDarkFetchCache.defaultTTL,
                maxEntries: Int = BrowserDarkFetchCache.defaultMaxEntries,
                maxBytes: Int = BrowserDarkFetchCache.defaultMaxBytes) {
        self.ttl = ttl
        self.maxEntries = max(1, maxEntries)
        self.maxBytes = max(1, maxBytes)
    }

    public init(mode: PerformanceMode) {
        self.init(ttl: mode.browserDarkCacheTTL,
                  maxEntries: mode.browserDarkCacheMaxEntries,
                  maxBytes: mode.browserDarkCacheMaxBytes)
    }

    /// Reconfigures cache limits at runtime (e.g. switching PerformanceMode),
    /// evicting oldest entries beyond the new entry or byte cap before clamping
    /// surviving deadlines to the new TTL.
    public mutating func apply(mode: PerformanceMode, now: UInt64) {
        ttl = mode.browserDarkCacheTTL
        maxEntries = max(1, mode.browserDarkCacheMaxEntries)
        maxBytes = max(1, mode.browserDarkCacheMaxBytes)
        pruneExpired(now: now)
        while entries.count > maxEntries || totalBytes > maxBytes {
            guard let oldest = oldestKey(), let removed = entries.removeValue(forKey: oldest) else {
                break
            }
            totalBytes -= removed.byteCount
        }
        let (maxDeadline, overflow) = now.addingReportingOverflow(ttl)
        let capDeadline = overflow ? UInt64.max : maxDeadline
        for key in Array(entries.keys) {
            if var entry = entries[key], entry.expiresAt > capDeadline {
                entry.expiresAt = capDeadline
                entries[key] = entry
            }
        }
    }

    public var count: Int { entries.count }

    public mutating func get(_ key: String, now: UInt64) -> Value? {
        guard let entry = entries[key] else { return nil }
        guard entry.expiresAt > now else {
            entries.removeValue(forKey: key)
            totalBytes -= entry.byteCount
            return nil
        }
        return entry.value
    }

    public mutating func store(_ key: String, value: Value, byteCount: Int, now: UInt64) {
        let size = max(0, byteCount)
        if let existing = entries.removeValue(forKey: key) {
            totalBytes -= existing.byteCount
        }
        pruneExpired(now: now)
        guard size <= maxBytes else { return }
        while entries.count >= maxEntries || totalBytes + size > maxBytes {
            guard let oldest = oldestKey(), let removed = entries.removeValue(forKey: oldest) else {
                break
            }
            totalBytes -= removed.byteCount
        }
        let (expiresAt, overflow) = now.addingReportingOverflow(ttl)
        nextOrder &+= 1
        entries[key] = Entry(value: value, byteCount: size, expiresAt: overflow ? .max : expiresAt, order: nextOrder)
        totalBytes += size
    }

    public mutating func removeAll() {
        entries.removeAll()
        totalBytes = 0
    }

    private func oldestKey() -> String? {
        entries.min(by: {
            if $0.value.expiresAt != $1.value.expiresAt { return $0.value.expiresAt < $1.value.expiresAt }
            if $0.value.order != $1.value.order { return $0.value.order < $1.value.order }
            return $0.key < $1.key
        })?.key
    }

    private mutating func pruneExpired(now: UInt64) {
        let expiredKeys = entries.compactMap { $0.value.expiresAt <= now ? $0.key : nil }
        for key in expiredKeys {
            if let removed = entries.removeValue(forKey: key) {
                totalBytes -= removed.byteCount
            }
        }
    }
}
