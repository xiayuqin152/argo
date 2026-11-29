import Foundation

// The user's element pick (toolbar 选取元素, api.md 2026-11-02): the design
// mode work merged into the browser. Everything here is pure and runs on Linux
// under LoomKitTests: the stable selector, the scrubbed HTML and the compact
// `@page:` reference. The shell collects the DOM facts with
// __loomAgent.pickInfo in the loom-agent content world.

/// One ancestor step of the picked element, as pickInfo reports it.
public struct BrowserDesignSelectorStep: Codable, Equatable, Sendable {
    public var tag: String
    public var id: String?
    public var testId: String?
    public var idUnique: Bool
    public var testIdUnique: Bool
    public var classes: [String]
    /// 1-based index among same-tag siblings.
    public var index: Int
    /// Number of same-tag siblings.
    public var count: Int

    public init(tag: String, id: String? = nil, testId: String? = nil,
                idUnique: Bool = false, testIdUnique: Bool = false,
                classes: [String] = [], index: Int = 1, count: Int = 1) {
        self.tag = tag; self.id = id; self.testId = testId
        self.idUnique = idUnique; self.testIdUnique = testIdUnique
        self.classes = classes; self.index = index; self.count = count
    }

    public var isAnchor: Bool {
        (id?.isEmpty == false && idUnique) || (testId?.isEmpty == false && testIdUnique)
    }
}

/// Stable CSS selector: a unique id first, then a unique data-testid, then a
/// short `tag.class:nth-of-type(n)` path anchored at the nearest unique
/// ancestor.
public enum BrowserDesignSelector {
    public static func format(_ steps: [BrowserDesignSelectorStep], maxLength: Int = 800) -> String {
        guard !steps.isEmpty else { return "" }
        var anchor = -1
        for i in stride(from: steps.count - 1, through: 0, by: -1) where steps[i].isAnchor {
            anchor = i
            break
        }
        if anchor == steps.count - 1 {
            return anchorSegment(steps[anchor])
        }
        let start = anchor >= 0 ? anchor : 0
        var parts: [String] = []
        for i in start..<steps.count {
            let step = steps[i]
            if i == start, step.isAnchor {
                parts.append(anchorSegment(step))
                continue
            }
            var segment = safeTag(step.tag)
            for name in step.classes.prefix(2) where isSafeClass(name) {
                segment += "." + escapeIdentifier(name)
            }
            if step.count > 1 {
                segment += ":nth-of-type(\(max(1, step.index)))"
            }
            parts.append(segment)
        }
        var out = parts.joined(separator: " > ")
        // A very deep path is less stable and may exceed the server limit.
        while out.utf8.count > maxLength, parts.count > 1 {
            parts.removeFirst()
            out = parts.joined(separator: " > ")
        }
        if out.utf8.count > maxLength {
            out = String(out.prefix(maxLength))
        }
        return out
    }

    /// CSS.escape-compatible enough for ids/classes used by real pages.
    public static func escapeIdentifier(_ raw: String) -> String {
        guard !raw.isEmpty else { return "_" }
        var out = ""
        for (i, scalar) in raw.unicodeScalars.enumerated() {
            if isIdentifierScalar(scalar, first: i == 0) {
                out.unicodeScalars.append(scalar)
            } else if scalar.value == 0 {
                out += "\u{FFFD}"
            } else {
                out += "\\" + String(scalar.value, radix: 16) + " "
            }
        }
        return out.isEmpty ? "_" : out
    }

    public static func escapeAttribute(_ raw: String) -> String {
        var out = ""
        for scalar in raw.unicodeScalars {
            switch scalar {
            case "\\": out += "\\\\"
            case "\"": out += "\\\""
            case "\n": out += "\\a "
            case "\r": out += "\\d "
            case "\u{0}": out += "\u{FFFD}"
            default:
                if scalar.value < 0x20 || scalar.value == 0x7f {
                    out += "\\" + String(scalar.value, radix: 16) + " "
                } else {
                    out.unicodeScalars.append(scalar)
                }
            }
        }
        return out
    }

    private static func anchorSegment(_ step: BrowserDesignSelectorStep) -> String {
        if let id = step.id, !id.isEmpty, step.idUnique {
            return "#" + escapeIdentifier(id)
        }
        if let testId = step.testId, !testId.isEmpty, step.testIdUnique {
            return "[data-testid=\"" + escapeAttribute(testId) + "\"]"
        }
        return safeTag(step.tag)
    }

    private static func safeTag(_ raw: String) -> String {
        let lower = raw.lowercased()
        guard let first = lower.unicodeScalars.first, first.value >= 97, first.value <= 122 else { return "*" }
        for scalar in lower.unicodeScalars {
            if scalar.value == 45 || scalar.value == 95 || (scalar.value >= 48 && scalar.value <= 57)
                || (scalar.value >= 97 && scalar.value <= 122) { continue }
            return "*"
        }
        return lower
    }

    private static func isSafeClass(_ raw: String) -> Bool {
        guard let first = raw.unicodeScalars.first,
              first.value == 45 || first.value == 95 || (first.value >= 65 && first.value <= 90)
                || (first.value >= 97 && first.value <= 122) else { return false }
        for scalar in raw.unicodeScalars {
            if scalar.value == 45 || scalar.value == 95 || (scalar.value >= 48 && scalar.value <= 57)
                || (scalar.value >= 65 && scalar.value <= 90) || (scalar.value >= 97 && scalar.value <= 122) {
                continue
            }
            return false
        }
        return true
    }

    private static func isIdentifierScalar(_ scalar: Unicode.Scalar, first: Bool) -> Bool {
        if scalar.value == 45 || scalar.value == 95 { return true }
        if scalar.value >= 48 && scalar.value <= 57 { return !first }
        if (scalar.value >= 65 && scalar.value <= 90) || (scalar.value >= 97 && scalar.value <= 122) { return true }
        return scalar.value >= 0x80
    }
}

/// HTML context is read-only, bounded and scrubbed: password and hidden input
/// values never leave the Mac, URL credentials and secret parameters are
/// redacted like console/network records, long opaque runs (session ids,
/// JWTs, hashes) are masked, and the result is at most `maxBytes` UTF-8 bytes.
public enum BrowserDesignHTML {
    public static let defaultMaxBytes = 4096

    public static func sanitize(_ html: String, maxBytes: Int = defaultMaxBytes) -> String {
        var s = scrubInputValues(String(html.prefix(64 * 1024)))
        s = BrowserRedact.replace(s, #"[A-Za-z][A-Za-z0-9+.-]*://[^\s"'<>()]+"#) { BrowserRedact.url($0) }
        s = BrowserRedact.replace(s, #"([A-Za-z_][\w-]*)=([^\s&"'<>,;]+)"#) { m in
            guard let eq = m.firstIndex(of: "=") else { return m }
            let name = String(m[..<eq])
            return BrowserRedact.isSecretName(name) ? name + "=" + BrowserRedact.mask : m
        }
        return truncateUTF8(maskLongTokens(s), maxBytes: max(16, maxBytes))
    }

    /// Long opaque runs are replaced by `prefix…suffix`; normal words, paths
    /// and short values are untouched.
    public static func maskLongTokens(_ text: String) -> String {
        BrowserRedact.replace(text, "[A-Za-z0-9+/=_\\-]{32,}") { String($0.prefix(6)) + "…" + String($0.suffix(4)) }
    }

    /// `<input type=password|hidden value="…">` never contributes its value.
    public static func scrubInputValues(_ html: String) -> String {
        BrowserRedact.replace(html, "(?i)<input\\b[^>]*>") { tag in
            guard tag.range(of: "type\\s*=\\s*[\"']?(password|hidden)\\b", options: [.regularExpression, .caseInsensitive]) != nil else { return tag }
            return tag.replacingOccurrences(of: "\\s+value\\s*=\\s*(\"[^\"]*\"|'[^']*'|[^\\s>]+)", with: "",
                                            options: [.regularExpression, .caseInsensitive])
        }
    }

    public static func truncateUTF8(_ text: String, maxBytes: Int) -> String {
        guard text.utf8.count > maxBytes else { return text }
        let marker = "…"
        let budget = max(0, maxBytes - marker.utf8.count)
        var out = ""
        var used = 0
        for scalar in text.unicodeScalars {
            let size = String(scalar).utf8.count
            if used + size > budget { break }
            out.unicodeScalars.append(scalar)
            used += size
        }
        return out + marker
    }
}

public enum BrowserDesignReference {
    /// `@page:<host><path>#<selector>`, or nil for a non-http(s)/invalid URL.
    public static func compact(url: String, selector: String) -> String? {
        let raw = url.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !raw.isEmpty, raw.utf8.count <= 8192,
              let parsed = URL(string: raw),
              let scheme = parsed.scheme?.lowercased(),
              scheme == "http" || scheme == "https",
              let host = parsed.host, !host.isEmpty else { return nil }
        let path = parsed.path.isEmpty ? "/" : parsed.path
        var hostPart = host
        if let port = parsed.port { hostPart += ":\(port)" }
        var ref = "@page:" + hostPart + path
        let sel = selector.trimmingCharacters(in: .whitespacesAndNewlines)
        if !sel.isEmpty {
            let clean = sel.unicodeScalars.filter { $0.value >= 0x20 && $0.value != 0x7f }
            ref += "#" + String(String.UnicodeScalarView(clean))
        }
        return String(ref.prefix(2000))
    }
}

public struct BrowserDesignRect: Codable, Equatable, Sendable {
    public var x: Double
    public var y: Double
    public var width: Double
    public var height: Double
    public init(x: Double = 0, y: Double = 0, width: Double = 0, height: Double = 0) {
        self.x = x; self.y = y; self.width = width; self.height = height
    }
    public var isUsable: Bool {
        [x, y, width, height].allSatisfy(\.isFinite) && width > 0 && height > 0
    }
}

/// What __loomAgent.pickInfo returns.
public struct BrowserDesignPickRaw: Codable, Equatable, Sendable {
    public var url: String
    public var title: String?
    public var frameURL: String?
    public var ref: String?
    public var selectorPath: [BrowserDesignSelectorStep]
    public var shadow: Bool?
    public var html: String?
    /// [[name, value]] in a fixed order.
    public var styles: [[String]]?
    public var rect: BrowserDesignRect
    public var tag: String
    public var classes: [String]?
    public var role: String?
    public var name: String?
    public var label: String?
    public var password: Bool?
    /// FT42-03: a picked table as TSV (loom-agent.js pickTable).
    public var table: BrowserDesignTable?

    public static func decode(_ object: Any?) -> BrowserDesignPickRaw? {
        guard let object, JSONSerialization.isValidJSONObject(object),
              let data = try? JSONSerialization.data(withJSONObject: object) else { return nil }
        return try? JSONDecoder().decode(Self.self, from: data)
    }
}

/// FT42-03: the visible rows of a picked table as TSV (header + at most 500
/// rows, cell text only), redacted like every other page text the shell
/// reports and capped at 512 KiB.
public struct BrowserDesignTable: Codable, Equatable, Sendable {
    public static let maxBytes = 512 * 1024
    public var tsv: String
    public var header: Bool
    public var rows: Int
    public var kept: Int

    public func sanitized() -> BrowserDesignTable {
        var out = self
        var text = tsv.split(separator: "\n", omittingEmptySubsequences: false).map { BrowserRedact.text(String($0)) }.joined(separator: "\n")
        if text.utf8.count > Self.maxBytes {
            var cut = text.utf8.prefix(Self.maxBytes)
            while String(cut) == nil { cut = cut.dropLast() }
            text = String(cut)!
            if let nl = text.lastIndex(of: "\n") { text = String(text[..<nl]) }
            out.kept = max(0, text.split(separator: "\n", omittingEmptySubsequences: false).count - (header ? 1 : 0))
        }
        out.tsv = text
        out.rows = max(0, rows)
        return out
    }

    public var json: [String: Any] { ["tsv": tsv, "header": header, "rows": rows, "kept": kept] }
}

/// The finished pick the web page turns into an Agent draft. The PNG is
/// base64 only on the wire.
public struct BrowserDesignSelection: Equatable, Sendable {
    public var tab: String
    public var url: String
    public var title: String
    public var pageRef: String
    public var selector: String
    public var ref: String
    public var frameURL: String?
    public var shadow: Bool
    public var html: String
    public var styles: [[String]]
    public var rect: BrowserDesignRect
    public var tag: String
    public var role: String
    public var name: String
    public var password: Bool
    public var screenshot: Data?
    public var screenshotError: String?
    public var table: BrowserDesignTable?

    /// nil when the page is not http(s) (nothing an Agent could open).
    public init?(raw: BrowserDesignPickRaw, tab: String) {
        let selector = BrowserDesignSelector.format(raw.selectorPath)
        guard let pageRef = BrowserDesignReference.compact(url: raw.url, selector: selector) else { return nil }
        self.tab = tab
        url = BrowserRedact.url(raw.url)
        title = String((raw.title ?? "").prefix(300))
        self.pageRef = pageRef
        self.selector = selector
        ref = BrowserDesignSelection.validRef(raw.ref) ?? ""
        frameURL = raw.frameURL.map(BrowserRedact.url)
        shadow = raw.shadow ?? false
        html = BrowserDesignHTML.sanitize(raw.html ?? "")
        styles = (raw.styles ?? []).prefix(30).compactMap { pair in
            pair.count == 2 ? [String(pair[0].prefix(40)), String(pair[1].prefix(200))] : nil
        }
        rect = raw.rect
        tag = String(raw.tag.prefix(60))
        role = String((raw.role ?? "").prefix(40))
        // A password field has no name worth sending; its value is never read.
        password = raw.password ?? false
        name = password ? "" : String((raw.name ?? "").prefix(200))
        table = raw.table?.sanitized()
    }

    static func validRef(_ s: String?) -> String? {
        guard let s, s.range(of: "^(f[0-9]{1,6})?e[0-9]{1,9}$", options: .regularExpression) != nil else { return nil }
        return s
    }

    public func json() -> [String: Any] {
        var out: [String: Any] = [
            "tab": tab, "url": url, "title": title, "pageRef": pageRef, "selector": selector,
            "shadow": shadow, "html": html, "styles": styles,
            "rect": [rect.x, rect.y, rect.width, rect.height].map { ($0 * 10).rounded() / 10 },
            "tag": tag, "role": role, "name": name, "password": password,
        ]
        if !ref.isEmpty { out["ref"] = ref }
        if let frameURL { out["frameURL"] = frameURL }
        if let screenshot { out["png"] = screenshot.base64EncodedString() }
        if let screenshotError { out["screenshotError"] = screenshotError }
        if let table { out["table"] = table.json }
        return out
    }
}
