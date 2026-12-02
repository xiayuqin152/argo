import Foundation

/// Redaction the Mac applies before an Agent sees page data (console text and
/// request URLs). Page-world code is untrusted — a page can patch URL or
/// console — so this pass is authoritative; loom-observe.js only does a first
/// pass with the same parameter names.
public enum BrowserRedact {
    /// Credential-like parameter names, lowercased with "_" removed.
    static let secretNames: Set<String> = [
        "accesstoken", "idtoken", "refreshtoken", "token", "auth", "authorization", "code", "password",
        "passwd", "pwd", "secret", "clientsecret", "session", "sessionid", "sid", "key", "apikey",
        "signature", "sig", "x-amz-signature", "x-amz-credential", "x-amz-security-token", "ticket",
        "credential", "jwt", "assertion", "otp",
    ]
    public static let mask = "***"

    private static let jwtRegex = try! NSRegularExpression(pattern: #"^eyJ[\w-]+\.[\w-]+\.[\w-]*$"#)
    private static let tokenCharsRegex = try! NSRegularExpression(pattern: #"^[\w\-+/=.]+$"#)
    private static let userinfoRegex = try! NSRegularExpression(pattern: #"^[A-Za-z][A-Za-z0-9+.-]*://[^/?#@]*@"#)
    private static let bearerRegex = try! NSRegularExpression(pattern: #"(?i)\b(bearer|basic)\s+[A-Za-z0-9\-._~+/=]+"#)
    private static let urlRegex = try! NSRegularExpression(pattern: #"[A-Za-z][A-Za-z0-9+.-]*://[^\s"'<>()]+"#)
    private static let kvRegex = try! NSRegularExpression(pattern: #"([A-Za-z_][\w-]*)=([^\s&"',;]+)"#)
    private static let jsonKVRegex = try! NSRegularExpression(pattern: #""([A-Za-z_][\w-]*)"\s*:\s*"[^"]*""#)
    private static let tokenRegex = try! NSRegularExpression(pattern: #"[\w\-+/=.]{32,}"#)

    public static func isSecretName(_ name: String) -> Bool {
        secretNames.contains(name.lowercased().replacingOccurrences(of: "_", with: ""))
    }

    /// Raw UTF-8 pre-check for `bearerRegex`: minimum match length is 7 ("basic x")
    /// and every match contains ASCII `b`/`B` immediately followed by `e`/`E` or `a`/`A`.
    private static func hasBearerOrBasic(_ s: String) -> Bool {
        let utf8 = s.utf8
        guard utf8.count >= 7 else { return false }
        var prevB = false
        for b in utf8 {
            if prevB && (b == 0x65 || b == 0x45 || b == 0x61 || b == 0x41) { return true }
            prevB = (b == 0x62 || b == 0x42)
        }
        return false
    }

    /// Raw UTF-8 3-state scan for `://`.
    private static func hasSchemeSeparator(_ s: String) -> Bool {
        var state = 0
        for b in s.utf8 {
            if b == 0x3A {
                state = 1
            } else if b == 0x2F {
                if state == 1 { state = 2 }
                else if state == 2 { return true }
                else { state = 0 }
            } else {
                state = 0
            }
        }
        return false
    }

    /// A JWT, or 32+ characters of token alphabet mixing upper, lower case and
    /// digits (hex commit hashes and UUIDs stay readable).
    public static func looksLikeToken(_ value: String) -> Bool {
        let utf8 = value.utf8
        if utf8.starts(with: "eyJ".utf8) {
            let ns = value as NSString
            if jwtRegex.firstMatch(in: value, range: NSRange(location: 0, length: ns.length)) != nil {
                return true
            }
        }
        guard utf8.count >= 32, value.count >= 32 else { return false }
        let ns = value as NSString
        guard tokenCharsRegex.firstMatch(in: value, range: NSRange(location: 0, length: ns.length)) != nil else { return false }
        return value.rangeOfCharacter(from: .uppercaseLetters) != nil
            && value.rangeOfCharacter(from: .lowercaseLetters) != nil
            && value.rangeOfCharacter(from: .decimalDigits) != nil
    }

    static func params(_ text: String) -> String {
        text.split(separator: "&", omittingEmptySubsequences: false).map { pair -> String in
            guard let eq = pair.utf8.firstIndex(of: UInt8(ascii: "=")) else { return String(pair) }
            let name = String(pair[..<eq])
            let value = String(pair[pair.utf8.index(after: eq)...])
            let decoded = value.replacingOccurrences(of: "+", with: " ").removingPercentEncoding ?? value
            return isSecretName(name) || looksLikeToken(decoded) ? name + "=" + mask : String(pair)
        }.joined(separator: "&")
    }

    /// Drops userinfo and masks credential-like query/fragment parameters.
    public static func url(_ raw: String) -> String {
        var s = raw.utf8.count > 4000 ? String(raw.prefix(4000)) : raw
        if s.utf8.contains(UInt8(ascii: "@")) {
            let ns = s as NSString
            if let m = userinfoRegex.firstMatch(in: s, range: NSRange(location: 0, length: ns.length)) {
                let matched = ns.substring(with: m.range)
                let scheme = matched.prefix { $0 != ":" }
                s = String(scheme) + "://" + ns.substring(from: m.range.location + m.range.length)
            }
        }
        var fragment: String?
        if let hash = s.utf8.firstIndex(of: UInt8(ascii: "#")) {
            fragment = String(s[s.utf8.index(after: hash)...])
            s = String(s[..<hash])
        }
        if let q = s.utf8.firstIndex(of: UInt8(ascii: "?")) {
            s = String(s[..<q]) + "?" + params(String(s[s.utf8.index(after: q)...]))
        }
        if let fragment {
            s += "#" + (fragment.utf8.contains(UInt8(ascii: "=")) ? params(fragment) : fragment)
        }
        return s.utf8.count > 2000 ? String(s.prefix(2000)) : s
    }

    /// A URL persisted for the address bar's completion: no userinfo, no
    /// fragment, and only the query parameters that look like credentials are
    /// removed (the rest of the query survives, so a search/view URL still
    /// points at the same page). A `+` is a space before percent-decoding,
    /// exactly as `params()` treats it. Nil when it is not an http(s) URL
    /// with a host.
    public static func historyURL(_ raw: String) -> String? {
        let s = String(raw.prefix(4000))
        guard var c = URLComponents(string: s),
              let scheme = c.scheme?.lowercased(), scheme == "http" || scheme == "https",
              let host = c.host, !host.isEmpty else { return nil }
        c.user = nil
        c.password = nil
        // OAuth implicit flows carry the token in the fragment: always drop it.
        c.fragment = nil
        if let rawQuery = c.percentEncodedQuery, !rawQuery.isEmpty {
            let decode = { (v: String) in
                let spaced = v.replacingOccurrences(of: "+", with: " ")
                return spaced.removingPercentEncoding ?? spaced
            }
            let kept = rawQuery.split(separator: "&", omittingEmptySubsequences: false).filter { pair in
                let text = String(pair)
                let eq = text.firstIndex(of: "=")
                let name = eq.map { String(text[..<$0]) } ?? text
                let value = eq.map { String(text[text.index(after: $0)...]) } ?? ""
                return !(isSecretName(decode(name)) || looksLikeToken(decode(value)))
            }
            // Keep the original encoding of the surviving pairs (a `+` in a
            // search term must not be rewritten); an empty query is dropped.
            c.percentEncodedQuery = kept.isEmpty ? nil : kept.joined(separator: "&")
        }
        return c.string
    }

    /// Console text: bearer credentials, URLs, name=value and "name":"value"
    /// secrets, and bare token-looking words.
    public static func text(_ raw: String) -> String {
        var s = raw.utf8.count > 4000 ? String(raw.prefix(4000)) : raw
        if hasBearerOrBasic(s) {
            s = replace(s, bearerRegex) { m in
                String(m.prefix { !$0.isWhitespace }) + " " + mask
            }
        }
        if hasSchemeSeparator(s) {
            s = replace(s, urlRegex) { url($0) }
        }
        if s.utf8.contains(UInt8(ascii: "=")) {
            s = replace(s, kvRegex) { m in
                guard let eq = m.utf8.firstIndex(of: UInt8(ascii: "=")) else { return m }
                let name = String(m[..<eq]), value = String(m[m.utf8.index(after: eq)...])
                return isSecretName(name) && value != mask ? name + "=" + mask : m
            }
        }
        if s.utf8.contains(UInt8(ascii: "\"")), s.utf8.contains(UInt8(ascii: ":")) {
            s = replace(s, jsonKVRegex) { m in
                let afterOpen = m.utf8.index(after: m.utf8.startIndex)
                guard let close = m.utf8[afterOpen...].firstIndex(of: UInt8(ascii: "\"")) else { return m }
                let name = String(m[afterOpen..<close])
                return isSecretName(name) ? "\"\(name)\":\"\(mask)\"" : m
            }
        }
        if s.utf8.count >= 32 {
            s = replace(s, tokenRegex) { looksLikeToken($0) ? mask : $0 }
        }
        return s.utf8.count > 2000 ? String(s.prefix(2000)) : s
    }

    static func replace(_ s: String, _ re: NSRegularExpression, _ transform: (String) -> String) -> String {
        let ns = s as NSString
        let matches = re.matches(in: s, range: NSRange(location: 0, length: ns.length))
        if matches.isEmpty { return s }
        var out = ""
        out.reserveCapacity(s.utf8.count)
        var last = 0
        for m in matches {
            out += ns.substring(with: NSRange(location: last, length: m.range.location - last))
            out += transform(ns.substring(with: m.range))
            last = m.range.location + m.range.length
        }
        out += ns.substring(from: last)
        return out
    }

    static func replace(_ s: String, _ pattern: String, _ transform: (String) -> String) -> String {
        guard let re = try? NSRegularExpression(pattern: pattern) else { return s }
        return replace(s, re, transform)
    }
}

/// Which iframe a console/network record came from (v1.42): the tab's frame
/// name when the Mac could tell, and the redacted frame URL.
public struct BrowserObserveSource: Equatable, Sendable {
    public let frame: String?
    public let url: String
    public init(frame: String?, url: String) {
        self.frame = frame
        self.url = BrowserRedact.url(url)
    }
    func add(to out: inout [String: Any]) {
        if let frame { out["frame"] = frame }
        out["frameURL"] = url
    }
}

public struct BrowserConsoleEntry: Equatable, Sendable {
    public let seq: Int
    public let level: String
    public let text: String
    public let uncaught: Bool
    public let at: Date
    /// nil: the main frame
    public var source: BrowserObserveSource? = nil
    /// FT119-01: an error's stack, redacted, at most 20 lines.
    public var stack: String? = nil
}

public struct BrowserNetworkEntry: Equatable, Sendable {
    public let seq: Int
    public let type: String
    public let method: String
    public let url: String
    public let status: Int
    public let ok: Bool
    public let duration: Int?
    public let size: Int?
    public let contentType: String?
    public let error: String?
    public let at: Date
    public var source: BrowserObserveSource? = nil
    /// FT119-02: the head of a failed text response, redacted, at most 2 KB.
    public var body: String? = nil
    /// Where a redirected request ended, redacted (a sign-in page, usually).
    public var redirect: String? = nil
}

/// FT119-02: whose failed responses may keep the head of their body: the
/// Mac's own and the dev machine's loopback (localhost, 127/8, ::1,
/// *.localhost) and the project hosts. Internal platforms and SSO pages keep
/// none.
public struct BrowserObserveBodyRule: Sendable {
    public static let maxBytes = 2048
    public let projectHosts: Set<String>

    public init(projectHosts: Set<String> = []) {
        self.projectHosts = Set(projectHosts.map(Self.bare))
    }

    static func bare(_ host: String) -> String {
        host.lowercased().trimmingCharacters(in: CharacterSet(charactersIn: "[]"))
    }

    public func allows(_ url: String) -> Bool {
        guard let raw = URLComponents(string: url)?.host, !raw.isEmpty else { return false }
        let host = Self.bare(raw)
        if host == "localhost" || host.hasSuffix(".localhost") || host == "::1" { return true }
        let quad = host.split(separator: ".")
        if quad.count == 4, quad[0] == "127", quad.allSatisfy({ UInt8($0) != nil }) { return true }
        return projectHosts.contains(host)
    }

    /// Redacted first, then cut on a character so it stays within maxBytes.
    static func clip(_ body: String) -> String {
        let redacted = BrowserRedact.text(body)
        if redacted.utf8.count <= maxBytes { return redacted }
        var out = ""
        out.reserveCapacity(maxBytes)
        var bytes = 0
        for ch in redacted {
            let n = ch.utf8.count
            if bytes + n > maxBytes { break }
            out.append(ch)
            bytes += n
        }
        return out
    }
}

/// Per-tab console and fetch/XHR records, kept on the Mac only while the tab's
/// workspace has an Agent grant (cleared when it ends). Bounded rings; `seq`
/// numbers let an Agent ask for only what is new (--since).
public struct BrowserObserveBuffer {
    public static let capacity = 500
    public private(set) var console: [BrowserConsoleEntry] = []
    public private(set) var network: [BrowserNetworkEntry] = []
    /// Last seq handed out per kind; 0 before the first record.
    public private(set) var consoleSeq = 0
    public private(set) var networkSeq = 0
    /// Records evicted from the rings, and dropped by the page-side burst
    /// limit (either kind).
    public private(set) var consoleDropped = 0
    public private(set) var networkDropped = 0
    public private(set) var burstDropped = 0
    /// FT119-01: where the current document's records start (didCommit).
    public private(set) var pageConsoleSeq = 0
    public private(set) var pageNetworkSeq = 0

    public init() {}

    /// A new document in the tab: what the user sees counted starts again.
    /// The records stay for the Agent's --since.
    public mutating func pageStarted() {
        pageConsoleSeq = consoleSeq
        pageNetworkSeq = networkSeq
    }

    static let levels: Set<String> = ["log", "info", "warn", "error", "debug"]

    static func validMethod(_ method: String) -> Bool {
        let utf8 = method.utf8
        return (1...20).contains(utf8.count) && utf8.allSatisfy { $0 >= 65 && $0 <= 90 }
    }

    /// One batch posted by the page-world hook. The page is untrusted: unknown
    /// shapes are skipped, strings are redacted and truncated, one batch adds
    /// at most 250 records. `source` is set for a batch from an iframe.
    public mutating func ingest(_ raw: Any, now: Date = Date(), source: BrowserObserveSource? = nil, bodies: BrowserObserveBodyRule? = nil) {
        guard let list = raw as? [Any] else { return }
        for item in list.prefix(250) {
            guard let e = item as? [String: Any], let kind = e["kind"] as? String else { continue }
            switch kind {
            case "console":
                guard let level = e["level"] as? String, Self.levels.contains(level),
                      let text = e["text"] as? String else { continue }
                consoleSeq += 1
                let stack = (e["stack"] as? String).map { BrowserRedact.text($0.split(separator: "\n", omittingEmptySubsequences: false).prefix(20).joined(separator: "\n")) }
                console.append(BrowserConsoleEntry(seq: consoleSeq, level: level, text: BrowserRedact.text(text),
                                                   uncaught: (e["uncaught"] as? Bool) ?? false, at: now, source: source,
                                                   stack: stack.flatMap { $0.isEmpty ? nil : $0 }))
            case "network":
                guard let url = e["url"] as? String, let method = e["method"] as? String,
                      Self.validMethod(method) else { continue }
                let type = (e["type"] as? String) == "xhr" ? "xhr" : "fetch"
                let status = Self.int(e["status"]).map { max(0, min(999, $0)) } ?? 0
                let contentType = (e["contentType"] as? String).map { String($0.prefix(100)) }
                var body: String?
                if status >= 400, let text = e["body"] as? String, let bodies, bodies.allows(url),
                   Self.textual(contentType ?? "") {
                    body = BrowserObserveBodyRule.clip(text)
                }
                networkSeq += 1
                network.append(BrowserNetworkEntry(
                    seq: networkSeq, type: type, method: method, url: BrowserRedact.url(url), status: status,
                    ok: (e["ok"] as? Bool) ?? false, duration: Self.int(e["duration"]).map { max(0, $0) },
                    size: Self.int(e["size"]).map { max(0, $0) },
                    contentType: contentType,
                    error: (e["error"] as? String).map { String($0.prefix(200)) }, at: now, source: source, body: body,
                    redirect: (e["redirect"] as? String).flatMap { $0.isEmpty ? nil : BrowserRedact.url($0) }))
            case "dropped":
                burstDropped += max(0, min(1_000_000, Self.int(e["count"]) ?? 0))
            default:
                continue
            }
        }
        if console.count > Self.capacity {
            let excess = console.count - Self.capacity
            console.removeFirst(excess)
            consoleDropped += excess
        }
        if network.count > Self.capacity {
            let excess = network.count - Self.capacity
            network.removeFirst(excess)
            networkDropped += excess
        }
    }

    /// Text media types: the page script reads only these; checked again here.
    static func textual(_ type: String) -> Bool {
        let t = type.lowercased()
        return t.hasPrefix("text/") || ["json", "xml", "javascript", "x-www-form-urlencoded"].contains { t.hasSuffix("/" + $0) || t.hasSuffix("+" + $0) }
    }

    static func int(_ v: Any?) -> Int? {
        guard let n = v as? NSNumber, !(v is Bool) else { return nil }
        let d = n.doubleValue
        guard d.isFinite, abs(d) < 1e12 else { return nil }
        return Int(d)
    }

    /// Console errors recorded after `seq` (action feedback).
    public func errors(since seq: Int) -> Int {
        console.reduce(0) { $0 + ($1.seq > seq && $1.level == "error" ? 1 : 0) }
    }

    /// Failed requests recorded after `seq` (action feedback): how many, and
    /// the newest `limit` in the shape `network` lists them.
    public func failures(since seq: Int, limit: Int = 3) -> (count: Int, newest: [[String: Any]]) {
        let failed = network.filter { $0.seq > seq && !$0.ok }
        let newest = failed.suffix(limit).map { e -> [String: Any] in
            var out: [String: Any] = ["method": e.method, "url": e.url, "status": e.status]
            if let err = e.error { out["error"] = err }
            return out
        }
        return (failed.count, newest)
    }

    static let iso: ISO8601DateFormatter = {
        let f = ISO8601DateFormatter()
        f.formatOptions = [.withInternetDateTime, .withFractionalSeconds]
        return f
    }()

    /// `console [--errors] [--since N] [--limit N]`: the newest matches, oldest first.
    public func consoleResult(errorsOnly: Bool, since: Int?, limit: Int) -> [String: Any] {
        let matches = console.filter { (since == nil || $0.seq > since!) && (!errorsOnly || $0.level == "error") }
        let shown = matches.suffix(max(1, limit)).map { e -> [String: Any] in
            var out: [String: Any] = ["seq": e.seq, "level": e.level, "text": e.text, "at": Self.iso.string(from: e.at)]
            if e.uncaught { out["uncaught"] = true }
            if let stack = e.stack { out["stack"] = stack }
            e.source?.add(to: &out)
            return out
        }
        return ["entries": shown, "total": matches.count, "last": consoleSeq, "dropped": consoleDropped + burstDropped]
    }

    // MARK: FT119-01 the user's view: this document's errors and failed requests

    /// Console errors and failed requests of the current document.
    public var problemCounts: (errors: Int, failed: Int) {
        (console.reduce(0) { $0 + ($1.seq > pageConsoleSeq && $1.level == "error" ? 1 : 0) },
         network.reduce(0) { $0 + ($1.seq > pageNetworkSeq && !$1.ok ? 1 : 0) })
    }

    /// The newest `limit` of them, oldest first: what the toolbar's list shows
    /// and what goes to an Agent. Already redacted at ingest.
    public func problems(limit: Int = 20) -> [[String: Any]] {
        let errors = console.filter { $0.seq > pageConsoleSeq && $0.level == "error" }.map { e -> (Date, [String: Any]) in
            var out: [String: Any] = ["kind": "console", "seq": e.seq, "text": e.text, "at": Self.iso.string(from: e.at)]
            if e.uncaught { out["uncaught"] = true }
            if let stack = e.stack { out["stack"] = stack }
            e.source?.add(to: &out)
            return (e.at, out)
        }
        let failed = network.filter { $0.seq > pageNetworkSeq && !$0.ok }.map { e -> (Date, [String: Any]) in
            var out: [String: Any] = ["kind": "network", "seq": e.seq, "method": e.method, "url": e.url,
                                      "status": e.status, "at": Self.iso.string(from: e.at)]
            if let d = e.duration { out["duration"] = d }
            if let err = e.error { out["error"] = err }
            if let body = e.body { out["body"] = body }
            e.source?.add(to: &out)
            return (e.at, out)
        }
        // Stable: within one instant, console before network, each by seq.
        let all = (errors + failed).enumerated().sorted { a, b in
            a.element.0 != b.element.0 ? a.element.0 < b.element.0 : a.offset < b.offset
        }
        return all.suffix(max(1, limit)).map { $0.element.1 }
    }

    /// `network [--failed] [--filter 子串] [--since N] [--limit N]`.
    public func networkResult(failedOnly: Bool, filter: String?, since: Int?, limit: Int) -> [String: Any] {
        let needle = filter?.lowercased() ?? ""
        let matches = network.filter {
            (since == nil || $0.seq > since!) && (!failedOnly || !$0.ok)
                && (needle.isEmpty || $0.url.lowercased().contains(needle) || $0.method.lowercased() == needle)
        }
        let shown = matches.suffix(max(1, limit)).map { e -> [String: Any] in
            var out: [String: Any] = ["seq": e.seq, "type": e.type, "method": e.method, "url": e.url,
                                      "status": e.status, "ok": e.ok, "at": Self.iso.string(from: e.at)]
            if let d = e.duration { out["duration"] = d }
            if let s = e.size { out["size"] = s }
            if let c = e.contentType { out["contentType"] = c }
            if let err = e.error { out["error"] = err }
            if let body = e.body { out["body"] = body }
            if let redirect = e.redirect { out["redirect"] = redirect }
            e.source?.add(to: &out)
            return out
        }
        return ["entries": shown, "total": matches.count, "last": networkSeq, "dropped": networkDropped + burstDropped]
    }
}

/// FT119-01: the events the page's toolbar count and list are built from.
public enum BrowserProblems {
    /// `recording` is whether the tab has a buffer at all: without one the
    /// toolbar offers 「记录报错」 instead of a count.
    public static func state(tab: String, ws: String, buffer: BrowserObserveBuffer?) -> [String: Any] {
        let c = buffer?.problemCounts ?? (errors: 0, failed: 0)
        return ["type": "problems", "ws": ws, "tab": tab, "recording": buffer != nil, "errors": c.errors, "failed": c.failed]
    }

    public static func list(tab: String, ws: String, url: String, title: String, buffer: BrowserObserveBuffer?) -> [String: Any] {
        let c = buffer?.problemCounts ?? (errors: 0, failed: 0)
        return ["type": "problemList", "ws": ws, "tab": tab, "url": BrowserRedact.url(url), "title": BrowserRedact.text(title),
                "entries": buffer?.problems() ?? [], "total": c.errors + c.failed]
    }
}
