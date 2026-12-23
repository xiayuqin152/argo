import Foundation
#if canImport(Darwin)
import Darwin
#elseif canImport(Glibc)
import Glibc
#endif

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

    /// A site exception is a hostname (or IPv6 literal), not a URL, port, path or wildcard.
    public static func site(host raw: String) -> String? {
        let host = raw.lowercased()
        guard !host.isEmpty, host.count <= 253, host == raw else { return nil }
        if host.contains(":") {
            return canonicalIPv6Site(host)
        }
        guard host.allSatisfy({ $0.isASCII && ($0.isLetter || $0.isNumber || $0 == "." || $0 == "-") }),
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

    /// Normalizes a bracketed or unbracketed lowercase IPv6 literal into its
    /// canonical WHATWG/RFC 5952 bracketed form (matching `location.hostname`).
    private static func canonicalIPv6Site(_ host: String) -> String? {
        let bare: String
        if host.hasPrefix("[") || host.hasSuffix("]") {
            guard host.hasPrefix("["), host.hasSuffix("]") else { return nil }
            bare = String(host.dropFirst().dropLast())
        } else {
            bare = host
        }
        guard !bare.isEmpty, bare.contains(":"),
              bare.allSatisfy({ ch in
                  ch.isASCII && ((ch >= "0" && ch <= "9") || (ch >= "a" && ch <= "f") || ch == ":" || ch == ".")
              }) else {
            return nil
        }
        var address = in6_addr()
        guard inet_pton(AF_INET6, bare, &address) == 1 else { return nil }
        let bytes = withUnsafeBytes(of: &address) { Array($0) }
        guard bytes.count == 16 else { return nil }
        var pieces: [UInt16] = []
        pieces.reserveCapacity(8)
        for i in stride(from: 0, to: 16, by: 2) {
            pieces.append((UInt16(bytes[i]) << 8) | UInt16(bytes[i + 1]))
        }
        var bestStart: Int?
        var bestLen = 1
        var i = 0
        while i < 8 {
            if pieces[i] == 0 {
                let start = i
                while i < 8 && pieces[i] == 0 { i += 1 }
                let len = i - start
                if len > bestLen {
                    bestLen = len
                    bestStart = start
                }
            } else {
                i += 1
            }
        }
        var out = "["
        var ignore0 = false
        for idx in 0..<8 {
            if ignore0 && pieces[idx] == 0 { continue }
            if ignore0 { ignore0 = false }
            if bestStart == idx {
                out += (idx == 0) ? "::" : ":"
                ignore0 = true
                continue
            }
            out += String(pieces[idx], radix: 16)
            if idx != 7 { out += ":" }
        }
        out += "]"
        return out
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
        if excludedSites.contains(site) { return false }
        if site.hasPrefix("["), site.hasSuffix("]") {
            let bare = String(site.dropFirst().dropLast())
            if excludedSites.contains(bare) { return false }
            if excludedSites.contains(where: { $0.contains(":") && BrowserDarkMode.site(host: $0) == site }) {
                return false
            }
        }
        return true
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

    /// Resolves the invoking frame's page URL from `WKFrameInfo` and `WKWebView`.
    /// Prefers `frameURL` (`frameInfo.request.url`); when it is nil (for example
    /// on an early document load), derives an origin URL from `securityOrigin`
    /// (`protocol`, `host`, `port`), and falls back to `webViewURL` only when
    /// both `frameURL` and `securityOrigin` are absent. Non-nil non-http(s)
    /// `frameURL` values (such as `about:blank` or `file:`) are preserved so
    /// callers reject them rather than inheriting `webViewURL`.
    public static func resolvePageURL(
        frameURL: URL?,
        originScheme: String?,
        originHost: String?,
        originPort: Int = 0,
        webViewURL: URL?
    ) -> URL? {
        if let frameURL { return frameURL }
        let scheme = originScheme?.trimmingCharacters(in: .whitespacesAndNewlines).lowercased() ?? ""
        let rawHost = originHost?.trimmingCharacters(in: .whitespacesAndNewlines) ?? ""
        if !scheme.isEmpty || !rawHost.isEmpty {
            guard scheme == "http" || scheme == "https", !rawHost.isEmpty else { return nil }
            let bareHost: String
            if rawHost.hasPrefix("["), rawHost.hasSuffix("]") {
                bareHost = String(rawHost.dropFirst().dropLast())
            } else {
                bareHost = rawHost
            }
            guard !bareHost.isEmpty, !bareHost.contains("/"), !bareHost.contains("@"),
                  !bareHost.contains("\\"), !bareHost.contains("%") else {
                return nil
            }
            let formattedHost = bareHost.contains(":") ? "[\(bareHost)]" : bareHost
            let portPart: String
            if originPort == 0 {
                portPart = ""
            } else if (1...65535).contains(originPort) {
                portPart = ":\(originPort)"
            } else {
                return nil
            }
            return URL(string: "\(scheme)://\(formattedHost)\(portPart)/")
        }
        return webViewURL
    }

    public static func isLoopback(_ url: URL) -> Bool {
        guard let host = url.host, !host.isEmpty else { return false }
        return isLoopbackHost(host)
    }

    public static func isLoopbackHost(_ raw: String) -> Bool {
        if BrowserEgress.isLoopbackHost(raw) { return true }
        guard let host = normalizeHost(raw) else { return false }
        if host == "localhost" || host.hasSuffix(".localhost") { return true }
        if host.contains(":") {
            guard let bytes = parseIPv6(host) else { return false }
            if bytes.allSatisfy({ $0 == 0 }) { return true }
            if bytes[0..<15].allSatisfy({ $0 == 0 }) && bytes[15] == 1 { return true }
            if let v4 = embeddedIPv4(bytes) {
                return v4[0] == 127 || v4[0] == 0
            }
            return false
        }
        guard let bytes = parseIPv4(host) else { return false }
        return bytes[0] == 127 || bytes[0] == 0
    }

    /// True for RFC 3927 IPv4 link-local (169.254/16), RFC 4291 IPv6 link-local
    /// (fe80::/10), their embedded IPv6 forms, and cloud metadata endpoints.
    /// Always blocked regardless of page origin or host egress mode.
    public static func isLinkLocalOrMetadata(_ url: URL) -> Bool {
        guard let host = url.host, !host.isEmpty else { return false }
        return isLinkLocalOrMetadataHost(host)
    }

    public static func isLinkLocalOrMetadataHost(_ raw: String) -> Bool {
        guard let host = normalizeHost(raw) else { return false }
        if host == "metadata.google.internal" || host == "metadata.goog" { return true }
        if host.contains(":") {
            guard let bytes = parseIPv6(host) else { return false }
            // fe80::/10
            if bytes[0] == 0xfe && (bytes[1] & 0xc0) == 0x80 { return true }
            // Cloud IPv6 metadata endpoint (fd00:ec2::254)
            if bytes == [0xfd, 0x00, 0x0e, 0xc2, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0x02, 0x54] {
                return true
            }
            if let v4 = embeddedIPv4(bytes) {
                return v4[0] == 169 && v4[1] == 254
            }
            return false
        }
        guard let bytes = parseIPv4(host) else { return false }
        return bytes[0] == 169 && bytes[1] == 254
    }

    public static func validatedURL(_ raw: String, remote: Bool, viaDevMachine: Bool) -> URL? {
        guard let parsed = parseHTTPURL(raw) else { return nil }
        if isLinkLocalOrMetadataHost(parsed.host) { return nil }
        if BrowserEgress.refusesLoopback(url: parsed.url, remote: remote, viaDevMachine: viaDevMachine) {
            return nil
        }
        return parsed.url
    }

    /// Origin-scoped validation for `argoDarkFetch` (both initial requests and
    /// HTTP redirects):
    /// - Requires main-frame execution (`isMainFrame == true`) and an `http`/`https` `pageURL`.
    /// - Always blocks link-local and cloud-metadata addresses (169.254/16, fe80::/10, v4-mapped).
    /// - Always blocks loopback targets on remote hosts so native `URLSession`
    ///   can never reach the local Mac's loopback instead of the remote machine.
    /// - Blocks non-loopback pages from fetching loopback targets.
    /// - Blocks mixed-content downgrades (`https` page fetching non-loopback `http` target).
    public static func validatedURL(
        _ raw: String,
        remote: Bool,
        viaDevMachine: Bool,
        pageURL: URL?,
        isMainFrame: Bool = true
    ) -> URL? {
        guard isMainFrame,
              let pageURL,
              let pageScheme = pageURL.scheme?.lowercased(),
              pageScheme == "http" || pageScheme == "https",
              let pageHost = pageURL.host, !pageHost.isEmpty else {
            return nil
        }
        guard let parsed = parseHTTPURL(raw) else { return nil }
        if isLinkLocalOrMetadataHost(parsed.host) {
            return nil
        }
        let targetIsLoopback = isLoopbackHost(parsed.host)
        if targetIsLoopback {
            if remote { return nil }
            if !isLoopbackHost(pageHost) { return nil }
        }
        if BrowserEgress.refusesLoopback(url: parsed.url, remote: remote, viaDevMachine: viaDevMachine) {
            return nil
        }
        if pageScheme == "https" && parsed.scheme == "http" && !targetIsLoopback {
            return nil
        }
        return parsed.url
    }

    /// Cache key scoped by response type and the invoking page's security class
    /// (scheme and loopback vs public), so a local loopback or HTTP page cannot
    /// populate cached redirects that would be forbidden for a public or HTTPS page.
    public static func cacheKey(url: URL, responseType: String, pageURL: URL) -> String {
        let pageScheme = pageURL.scheme?.lowercased() ?? ""
        let pageScope = isLoopback(pageURL) ? "loopback" : "public"
        return "\(responseType)\u{0}\(pageScheme)\u{0}\(pageScope)\u{0}\(url.absoluteString)"
    }

    public static func normalizedMimeType(_ headerValue: String?) -> String {
        guard let raw = headerValue else { return "" }
        return raw.split(separator: ";", maxSplits: 1, omittingEmptySubsequences: false).first?
            .trimmingCharacters(in: .whitespacesAndNewlines).lowercased() ?? ""
    }

    public static func isAllowedContentType(_ headerValue: String?, responseType: String) -> Bool {
        let mime = normalizedMimeType(headerValue)
        guard !mime.isEmpty else { return false }
        if responseType == "data-url" {
            return isAllowedDataURLMime(mime)
        }
        guard responseType == "text" else { return false }
        return mime == "text/css"
    }

    public static func isTextResponse(_ headerValue: String?, responseType: String) -> Bool {
        if responseType == "data-url" { return false }
        let mime = normalizedMimeType(headerValue)
        guard !mime.isEmpty else { return false }
        return mime.hasPrefix("text/") || mime.hasSuffix("+xml")
    }

    // MARK: Private URL & Host Helpers

    private static func parseHTTPURL(_ raw: String) -> (url: URL, scheme: String, host: String)? {
        let trimmed = raw.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !trimmed.isEmpty, trimmed.utf8.count <= maxURLBytes,
              let url = URL(string: trimmed),
              let components = URLComponents(url: url, resolvingAgainstBaseURL: false),
              let scheme = url.scheme?.lowercased(),
              scheme == "http" || scheme == "https",
              let host = url.host, !host.isEmpty,
              url.user == nil, url.password == nil,
              components.user == nil, components.password == nil else {
            return nil
        }
        if let encodedHost = components.percentEncodedHost, encodedHost.contains("%") {
            return nil
        }
        return (url, scheme, host)
    }

    private static func isAllowedDataURLMime(_ mime: String) -> Bool {
        if mime == "application/vnd.ms-fontobject" { return true }
        for prefix in ["image/", "font/", "application/font-", "application/x-font-"] where mime.hasPrefix(prefix) {
            let suffix = mime.dropFirst(prefix.count)
            return !suffix.isEmpty && suffix.allSatisfy(isMimeSubtypeChar)
        }
        return false
    }

    private static func isMimeSubtypeChar(_ ch: Character) -> Bool {
        ch.isASCII && (ch.isLetter || ch.isNumber || ch == "." || ch == "-" || ch == "+" || ch == "_")
    }

    private static func normalizeHost(_ raw: String) -> String? {
        var host = raw.precomposedStringWithCompatibilityMapping.lowercased()
            .replacingOccurrences(of: "\u{3002}", with: ".")
        host = host.trimmingCharacters(in: .whitespacesAndNewlines)
        if host.hasPrefix("["), host.hasSuffix("]") {
            host = String(host.dropFirst().dropLast())
        }
        if host.contains(":"), let pct = host.firstIndex(of: "%") {
            host = String(host[..<pct])
        }
        while host.hasSuffix(".") { host.removeLast() }
        return host.isEmpty ? nil : host
    }

    private static func parseIPv6(_ host: String) -> [UInt8]? {
        var text = host
        if text.contains("."), let colon = text.lastIndex(of: ":") {
            let tail = String(text[text.index(after: colon)...])
            guard let v4 = parseIPv4(tail), v4.count == 4 else { return nil }
            let pair = String(format: "%x:%x", (Int(v4[0]) << 8) | Int(v4[1]),
                              (Int(v4[2]) << 8) | Int(v4[3]))
            text = String(text[...colon]) + pair
        }
        var address = in6_addr()
        guard inet_pton(AF_INET6, text, &address) == 1 else { return nil }
        let bytes = withUnsafeBytes(of: &address) { Array($0) }
        return bytes.count == 16 ? bytes : nil
    }

    private static func embeddedIPv4(_ bytes: [UInt8]) -> [UInt8]? {
        // ::ffff:0:0/96 (IPv4-mapped)
        if bytes[0..<10].allSatisfy({ $0 == 0 }) && bytes[10] == 0xff && bytes[11] == 0xff {
            return Array(bytes[12..<16])
        }
        // ::/96 (IPv4-compatible)
        if bytes[0..<12].allSatisfy({ $0 == 0 }) {
            return Array(bytes[12..<16])
        }
        // ::ffff:0:0:0/96 (IPv4-translated, RFC 2765)
        if bytes[0..<8].allSatisfy({ $0 == 0 }) && bytes[8] == 0xff && bytes[9] == 0xff && bytes[10] == 0 && bytes[11] == 0 {
            return Array(bytes[12..<16])
        }
        // 64:ff9b::/96 (NAT64 well-known prefix, RFC 6052)
        if bytes[0] == 0x00 && bytes[1] == 0x64 && bytes[2] == 0xff && bytes[3] == 0x9b && bytes[4..<12].allSatisfy({ $0 == 0 }) {
            return Array(bytes[12..<16])
        }
        return nil
    }

    private static func parseIPv4(_ host: String) -> [UInt8]? {
        let parts = host.split(separator: ".", omittingEmptySubsequences: false).map(String.init)
        guard (1...4).contains(parts.count) else { return nil }
        var values: [UInt64] = []
        for part in parts {
            guard !part.isEmpty else { return nil }
            let value: UInt64?
            if part.hasPrefix("0x") {
                let digits = part.dropFirst(2)
                value = digits.isEmpty ? 0 : UInt64(digits, radix: 16)
            } else if part.count > 1 && part.hasPrefix("0") {
                value = UInt64(part.dropFirst(), radix: 8)
            } else {
                value = UInt64(part, radix: 10)
            }
            guard let value else { return nil }
            values.append(value)
        }
        let lastMax: UInt64
        switch values.count {
        case 1: lastMax = 0xffff_ffff
        case 2: lastMax = 0x00ff_ffff
        case 3: lastMax = 0x0000_ffff
        default: lastMax = 0xff
        }
        guard values[values.count - 1] <= lastMax, values.dropLast().allSatisfy({ $0 <= 0xff }) else { return nil }
        var number: UInt64 = 0
        for (index, value) in values.enumerated() {
            if index == values.count - 1 { number |= value }
            else { number |= value << UInt64(8 * (3 - index)) }
        }
        return [UInt8((number >> 24) & 0xff), UInt8((number >> 16) & 0xff),
                UInt8((number >> 8) & 0xff), UInt8(number & 0xff)]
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

    public mutating func pruneExpired(now: UInt64) {
        let expiredKeys = entries.compactMap { $0.value.expiresAt <= now ? $0.key : nil }
        for key in expiredKeys {
            if let removed = entries.removeValue(forKey: key) {
                totalBytes -= removed.byteCount
            }
        }
        if entries.isEmpty {
            entries.removeAll(keepingCapacity: false)
            totalBytes = 0
        }
    }
}

/// Bounded per-`(pageHost, cssURL)` sliding-window burst limiter for
/// `BrowserDarkModeController.fetchCrossOriginResource`. Stops pathological
/// stylesheet re-insertion loops from repeatedly invoking the cross-origin
/// fetch relay (even on cache hits) and pumping unbounded CSS payloads across XPC IPC.
public struct BrowserDarkFetchBurstGuard: Equatable, Sendable {
    public static let defaultMaxRequests = 8
    public static let defaultWindowNs: UInt64 = 10_000_000_000
    public static let defaultMaxKeys = 256

    private struct Key: Hashable, Sendable {
        let pageHost: String
        let cssURL: String
    }

    private struct Bucket: Equatable, Sendable {
        var timestamps: [UInt64]
        var lastSeen: UInt64
        var order: UInt64
    }

    public let maxRequests: Int
    public let windowNs: UInt64
    public let maxKeys: Int
    private var buckets: [Key: Bucket] = [:]
    private var nextOrder: UInt64 = 0

    public init(
        maxRequests: Int = Self.defaultMaxRequests,
        windowNs: UInt64 = Self.defaultWindowNs,
        maxKeys: Int = Self.defaultMaxKeys
    ) {
        self.maxRequests = max(1, maxRequests)
        self.windowNs = max(1, windowNs)
        self.maxKeys = max(1, maxKeys)
    }

    public var count: Int { buckets.count }

    public mutating func allow(pageURL: URL, url: URL, now: UInt64) -> Bool {
        let host = BrowserDarkMode.site(of: pageURL) ?? pageURL.host?.lowercased() ?? ""
        return allow(pageHost: host, cssURL: url.absoluteString, now: now)
    }

    public mutating func allow(pageHost: String, cssURL: String, now: UInt64) -> Bool {
        let key = Key(pageHost: pageHost.lowercased(), cssURL: cssURL)
        nextOrder &+= 1
        if var bucket = buckets[key] {
            bucket.timestamps.removeAll { !isWithinWindow($0, now: now) }
            bucket.lastSeen = now
            bucket.order = nextOrder
            guard bucket.timestamps.count < maxRequests else {
                buckets[key] = bucket
                return false
            }
            bucket.timestamps.append(now)
            buckets[key] = bucket
            return true
        }
        if buckets.count >= maxKeys {
            pruneExpired(now: now)
            while buckets.count >= maxKeys, let victim = oldestKey() {
                buckets.removeValue(forKey: victim)
            }
        }
        buckets[key] = Bucket(timestamps: [now], lastSeen: now, order: nextOrder)
        return true
    }

    public mutating func pruneExpired(now: UInt64) {
        let expiredKeys = buckets.compactMap { key, bucket -> Key? in
            bucket.timestamps.contains(where: { isWithinWindow($0, now: now) }) ? nil : key
        }
        for key in expiredKeys {
            buckets.removeValue(forKey: key)
        }
        if buckets.isEmpty {
            buckets.removeAll(keepingCapacity: false)
        }
    }

    public mutating func removeAll() {
        buckets.removeAll(keepingCapacity: false)
    }

    private func isWithinWindow(_ ts: UInt64, now: UInt64) -> Bool {
        if ts > now { return true }
        return (now - ts) < windowNs
    }

    private func oldestKey() -> Key? {
        buckets.min(by: {
            if $0.value.lastSeen != $1.value.lastSeen { return $0.value.lastSeen < $1.value.lastSeen }
            if $0.value.order != $1.value.order { return $0.value.order < $1.value.order }
            if $0.key.pageHost != $1.key.pageHost { return $0.key.pageHost < $1.key.pageHost }
            return $0.key.cssURL < $1.key.cssURL
        })?.key
    }
}
