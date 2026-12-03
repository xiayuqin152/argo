import Foundation

/// Policy for handing a web page's custom URL scheme (`feishu://`, `lark://`,
/// `zoommtg://`, etc.) to macOS's `NSWorkspace.shared.open`.
///
/// Modern web auth flows (such as Feishu desktop device authorization) launch
/// native clients from a button's click handler via `location.href`, a hidden
/// `<iframe>`, `window.open`, or an HTTP 302 redirect rather than a bare `<a href>`.
/// Allowing those safely requires:
/// 1. Blocking web/internal and dangerous schemes unconditionally;
/// 2. Blocking autonomous Agent navigations (only visible, user-initiated tabs
///    may prompt or open a local Mac app);
/// 3. Deduplicating simultaneous multi-vector probes (`location.href` + iframe);
/// 4. Remembering explicit user approvals only per `(originHost, scheme)`.
public enum BrowserExternalAppPolicy {
    public static let maxURLBytes = 32 * 1024

    /// WebKit-owned schemes that must never be delegated to external apps.
    public static let webSchemes: Set<String> = [
        "http", "https", "about", "blob", "data",
    ]

    /// Schemes that are either local/script execution primitives or sensitive
    /// macOS system surfaces and must never be opened from a web page.
    public static let blockedSchemes: Set<String> = [
        "file", "javascript", "vbscript", "ws", "wss",
        "applescript", "osascript", "x-apple.systempreferences",
        "x-man-page", "view-source", "filesystem", "chrome", "webkit", "safari",
    ]

    public static func canOpenExternalScheme(_ url: URL) -> Bool {
        guard let rawScheme = url.scheme?.lowercased(), !rawScheme.isEmpty else { return false }
        guard !webSchemes.contains(rawScheme), !blockedSchemes.contains(rawScheme) else { return false }
        let text = url.absoluteString
        guard text.utf8.count <= maxURLBytes else { return false }
        if text.unicodeScalars.contains(where: { $0.value < 0x20 || $0.value == 0x7f }) { return false }
        return true
    }

    /// The site shown in the confirmation prompt and used as the scope for
    /// 「总是允许」. Prefer the tab's top-level HTTP(S) host so a hidden
    /// `about:blank` iframe still attributes the request to the page the user
    /// sees; fall back to the source frame's HTTP(S) host for early popups.
    public static func originHost(pageURL: URL?, sourceFrameURL: URL?) -> String? {
        for candidate in [pageURL, sourceFrameURL] {
            guard let candidate,
                  let scheme = candidate.scheme?.lowercased(),
                  scheme == "http" || scheme == "https",
                  var host = candidate.host?.trimmingCharacters(in: .whitespacesAndNewlines).lowercased(),
                  !host.isEmpty else { continue }
            while host.hasSuffix(".") { host.removeLast() }
            if !host.isEmpty { return host }
        }
        return nil
    }

    /// Persistent allowlist key `"<host>|<scheme>"`, or nil when the origin is
    /// opaque (e.g. `about:blank`) or the scheme is disallowed.
    public static func allowKey(originHost: String?, scheme: String) -> String? {
        guard var host = originHost?.trimmingCharacters(in: .whitespacesAndNewlines).lowercased(),
              !host.isEmpty else { return nil }
        while host.hasSuffix(".") { host.removeLast() }
        guard !host.isEmpty, !host.contains("|") else { return nil }
        let normalizedScheme = scheme.trimmingCharacters(in: .whitespacesAndNewlines).lowercased()
        guard !normalizedScheme.isEmpty,
              !webSchemes.contains(normalizedScheme),
              !blockedSchemes.contains(normalizedScheme),
              !normalizedScheme.contains("|") else { return nil }
        return "\(host)|\(normalizedScheme)"
    }

    /// Grace window (10 s) during which a freshly opened popup may inherit its
    /// visible opener's visibility and user-initiated status for 302 deep links.
    public static let openerGrace: UInt64 = 10_000_000_000

    /// True while a popup opened at `openedAt` is still within its initial grace window.
    public static func isOpenerFresh(openedAt: UInt64, now: UInt64,
                                     grace: UInt64 = BrowserExternalAppPolicy.openerGrace) -> Bool {
        openedAt > 0 && now >= openedAt && now - openedAt <= grace
    }

    /// True when the user (not an autonomous Agent command) is driving `tab`.
    /// An Agent tab that the user has clicked in (e.g. during `browser_ask_user`
    /// or takeover) sets `actors.userLast(tab) == true` and is permitted.
    public static func isUserInitiated(agentTab: Bool, actors: BrowserTabActors,
                                       tab: String, now: UInt64) -> Bool {
        if actors.userLast(tab) { return true }
        if agentTab || actors.agentRecent(tab, now: now) { return false }
        return true
    }

    /// True when a freshly opened popup may inherit its opener's user-initiated
    /// authorization: the opener link is non-nil, still within the 10 s initial
    /// popup grace window, no Agent command has acted on `viewTabID`, and the
    /// user was the last actor on `openerTabID`.
    public static func isOpenerUserInitiated(openerTabID: String?, openerOpenedAt: UInt64,
                                             viewTabID: String, actors: BrowserTabActors,
                                             now: UInt64,
                                             grace: UInt64 = BrowserExternalAppPolicy.openerGrace) -> Bool {
        guard let openerTabID,
              isOpenerFresh(openedAt: openerOpenedAt, now: now, grace: grace),
              !actors.agentActed(viewTabID, since: openerOpenedAt),
              !actors.agentRecent(viewTabID, now: now) else { return false }
        return actors.userLast(openerTabID)
    }
}

/// Persisted `(originHost, scheme)` allowlist for 「总是允许此网站打开「App」」.
public final class BrowserExternalAppStore {
    public static let defaultKey = "Argo.browserExternalAppAllowlist"
    public static let maxEntries = 200

    private let defaults: UserDefaults
    private let key: String

    public init(defaults: UserDefaults = .standard, key: String = BrowserExternalAppStore.defaultKey) {
        self.defaults = defaults
        self.key = key
    }

    public func isAllowed(originHost: String?, scheme: String) -> Bool {
        guard let token = BrowserExternalAppPolicy.allowKey(originHost: originHost, scheme: scheme) else {
            return false
        }
        return entries().contains(token)
    }

    public func allow(originHost: String?, scheme: String) {
        guard let token = BrowserExternalAppPolicy.allowKey(originHost: originHost, scheme: scheme) else {
            return
        }
        var list = entries().filter { $0 != token }
        list.append(token)
        if list.count > Self.maxEntries {
            list.removeFirst(list.count - Self.maxEntries)
        }
        defaults.set(list, forKey: key)
    }

    public func clear() {
        defaults.removeObject(forKey: key)
    }

    private func entries() -> [String] {
        defaults.stringArray(forKey: key) ?? []
    }
}

/// Suppresses simultaneous multi-vector probes (e.g. a page setting both
/// `location.href` and a hidden `<iframe>` to the same `feishu://` URL on one
/// button click) while still allowing the user to retry shortly afterwards.
public struct BrowserExternalAppDeduper: Sendable {
    public static let defaultCooldown: UInt64 = 1_500_000_000

    private var inFlight: Set<String> = []
    private var recent: [String: UInt64] = [:]

    public init() {}

    public mutating func begin(tab: String, url: String, now: UInt64,
                               cooldown: UInt64 = BrowserExternalAppDeduper.defaultCooldown) -> Bool {
        prune(now: now, cooldown: cooldown)
        let key = "\(tab)\u{0}\(url)"
        if inFlight.contains(key) { return false }
        if let last = recent[key], now >= last, now - last <= cooldown { return false }
        inFlight.insert(key)
        return true
    }

    public mutating func end(tab: String, url: String, now: UInt64) {
        let key = "\(tab)\u{0}\(url)"
        inFlight.remove(key)
        recent[key] = now
    }

    private mutating func prune(now: UInt64, cooldown: UInt64) {
        recent = recent.filter { _, ts in now >= ts && now - ts <= cooldown }
    }
}
