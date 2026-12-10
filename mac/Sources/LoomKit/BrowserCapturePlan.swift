import Foundation

/// Pure screenshot capture plan shared by the Mac shell and Linux unit tests.
/// Decides whether a screenshot should run against the live tab or an ephemeral
/// offscreen WKWebView sharing the same website data store, so the user's
/// visible split-pane tab is never resized, scrolled, or mutated.
public struct BrowserCapturePlan: Equatable, Sendable {
    public enum Mode: Equatable, Sendable {
        /// Capture the live tab directly.
        case live
        /// Explicit widescreen or hideSelectors request: must run offscreen and
        /// never fall back to mutating the user's visible tab.
        case required(size: CGSize)
    }

    public static let defaultWidth: CGFloat = 1440
    public static let defaultHeight: CGFloat = 900
    public static let minWidth: CGFloat = 320
    public static let maxWidth: CGFloat = 3840
    public static let minHeight: CGFloat = 240
    public static let maxHeight: CGFloat = 2160
    public static let maxHideSelectors = 50
    public static let maxSelectorLength = 2000

    public let mode: Mode
    public let hideSelectors: [String]
    public let scrollSelector: String?

    public init(mode: Mode, hideSelectors: [String] = [], scrollSelector: String? = nil) {
        self.mode = mode
        self.hideSelectors = hideSelectors
        self.scrollSelector = scrollSelector
    }

    public var isOffscreen: Bool {
        if case .required = mode { return true }
        return false
    }

    public var size: CGSize? {
        if case .required(let size) = mode { return size }
        return nil
    }

    /// Best-effort non-throwing extraction of hideSelectors for authorization checks.
    public static func hideSelectors(from raw: Any?) -> [String] {
        guard let list = raw as? [Any] else { return [] }
        return list.compactMap { item -> String? in
            guard let text = item as? String else { return nil }
            let trimmed = text.trimmingCharacters(in: .whitespacesAndNewlines)
            return trimmed.isEmpty ? nil : trimmed
        }
    }

    /// Strict validation of `hideSelectors` (array of non-empty CSS selectors).
    public static func parseHideSelectors(_ raw: Any?) throws -> [String] {
        guard let raw, !(raw is NSNull) else { return [] }
        guard let list = raw as? [Any] else {
            throw BrowserError.badArgs("hideSelectors 应为 CSS 选择器数组")
        }
        guard list.count <= maxHideSelectors else {
            throw BrowserError.badArgs("hideSelectors 最多支持 \(maxHideSelectors) 个选择器")
        }
        var out: [String] = []
        out.reserveCapacity(list.count)
        for item in list {
            guard let text = item as? String else {
                throw BrowserError.badArgs("hideSelectors 的每一项都应为字符串")
            }
            let trimmed = text.trimmingCharacters(in: .whitespacesAndNewlines)
            guard !trimmed.isEmpty else {
                throw BrowserError.badArgs("hideSelectors 不能包含空的选择器")
            }
            guard trimmed.count <= maxSelectorLength else {
                throw BrowserError.badArgs("hideSelectors 中的选择器太长（最多 \(maxSelectorLength) 字符）")
            }
            out.append(trimmed)
        }
        return out
    }

    /// Strict validation of `scrollSelector`.
    public static func parseScrollSelector(_ raw: Any?) throws -> String? {
        guard let raw, !(raw is NSNull) else { return nil }
        guard let text = raw as? String else {
            throw BrowserError.badArgs("scrollSelector 应为 CSS 选择器字符串")
        }
        let trimmed = text.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !trimmed.isEmpty else {
            throw BrowserError.badArgs("scrollSelector 不能为空")
        }
        guard trimmed.count <= maxSelectorLength else {
            throw BrowserError.badArgs("scrollSelector 太长（最多 \(maxSelectorLength) 字符）")
        }
        return trimmed
    }

    /// Validates an optional viewport dimension from raw JSON arguments.
    public static func parseDimension(_ raw: Any?, name: String, min: CGFloat, max: CGFloat) throws -> CGFloat? {
        guard let raw, !(raw is NSNull) else { return nil }
        let value: Double?
        if let n = MacCapJSON.double(raw) {
            value = n
        } else if let s = raw as? String {
            value = Double(s)
        } else {
            value = nil
        }
        guard let value, value.isFinite else {
            throw BrowserError.badArgs("\(name) 应为 \(Int(min)) 到 \(Int(max)) 的数字")
        }
        let rounded = value.rounded()
        guard rounded >= Double(min), rounded <= Double(max) else {
            throw BrowserError.badArgs("\(name) 应在 \(Int(min)) 到 \(Int(max)) 之间")
        }
        return CGFloat(rounded)
    }

    /// Resolves target offscreen viewport size (defaults to 1440x900 when either
    /// width or height is omitted; validates 320..3840 x 240..2160).
    public static func resolveViewport(width: Double?, height: Double?) throws -> CGSize {
        let w: CGFloat
        if let width {
            guard width.isFinite, width.rounded() >= Double(minWidth), width.rounded() <= Double(maxWidth) else {
                throw BrowserError.badArgs("width 应在 \(Int(minWidth)) 到 \(Int(maxWidth)) 之间")
            }
            w = CGFloat(width.rounded())
        } else {
            w = defaultWidth
        }
        let h: CGFloat
        if let height {
            guard height.isFinite, height.rounded() >= Double(minHeight), height.rounded() <= Double(maxHeight) else {
                throw BrowserError.badArgs("height 应在 \(Int(minHeight)) 到 \(Int(maxHeight)) 之间")
            }
            h = CGFloat(height.rounded())
        } else {
            h = defaultHeight
        }
        return CGSize(width: w, height: h)
    }

    /// Only http/https URLs with a non-empty host can be loaded independently
    /// in an ephemeral offscreen view (about:blank, blob:, data: cannot).
    public static func isOffscreenEligibleURL(_ url: URL?) -> Bool {
        guard let url, let scheme = url.scheme?.lowercased(),
              scheme == "http" || scheme == "https",
              let host = url.host, !host.isEmpty else {
            return false
        }
        return true
    }

    /// Resolves whether a screenshot runs on the live tab or requires an
    /// ephemeral offscreen view (only when explicit `width`, `height`, or
    /// `hideSelectors` are requested, so live SPA/POST/modal/sessionStorage
    /// state is never lost to an unexpected GET reload).
    public static func resolve(
        full: Bool,
        annotate: Bool,
        ref: String?,
        selector: String?,
        hasClip: Bool,
        widthRaw: Any? = nil,
        heightRaw: Any? = nil,
        hideSelectorsRaw: Any? = nil,
        scrollSelectorRaw: Any? = nil,
        sourceURL: URL?
    ) throws -> BrowserCapturePlan {
        let parsedWidth = try parseDimension(widthRaw, name: "width", min: minWidth, max: maxWidth)
        let parsedHeight = try parseDimension(heightRaw, name: "height", min: minHeight, max: maxHeight)
        let hideSelectors = try parseHideSelectors(hideSelectorsRaw)
        let scrollSelector = try parseScrollSelector(scrollSelectorRaw)
        let hasRef = ref?.isEmpty == false
        let hasSelector = selector?.isEmpty == false

        let explicitOffscreen = parsedWidth != nil || parsedHeight != nil || !hideSelectors.isEmpty
        if explicitOffscreen {
            if hasRef {
                throw BrowserError.badArgs("离屏宽屏截图（width/height/hideSelectors）不支持 ref，请改用 selector")
            }
            if annotate {
                throw BrowserError.badArgs("离屏宽屏截图（width/height/hideSelectors）不支持 annotate")
            }
        }
        if scrollSelector != nil {
            if hasRef {
                throw BrowserError.badArgs("scrollSelector 不能与 ref 同时使用，请改用 selector 或去掉 scrollSelector")
            }
            if hasClip || (!full && !hasSelector) {
                throw BrowserError.badArgs("scrollSelector 只能配合 full 或 selector 使用")
            }
        }
        if explicitOffscreen {
            guard isOffscreenEligibleURL(sourceURL) else {
                let schemeLabel = sourceURL?.scheme.map { "\($0):" } ?? "空白页"
                throw BrowserError("unsupported", "离屏宽屏截图需要源标签为 http/https 页面（当前为 \(schemeLabel)，不支持独立重载）")
            }
            let size = CGSize(width: parsedWidth ?? defaultWidth, height: parsedHeight ?? defaultHeight)
            return BrowserCapturePlan(mode: .required(size: size), hideSelectors: hideSelectors, scrollSelector: scrollSelector)
        }

        return BrowserCapturePlan(mode: .live, hideSelectors: [], scrollSelector: scrollSelector)
    }

    // MARK: Login redirect detection

    private static let loginHostLabels: Set<String> = [
        "login", "signin", "sign-in", "sso", "auth", "oauth", "oauth2", "accounts", "passport", "cas",
    ]
    private static let loginPathSegments: Set<String> = [
        "login", "signin", "sign-in", "sso", "oauth", "oauth2", "authorize", "cas", "passport",
    ]

    /// True when `url` looks like an authentication / SSO login destination.
    public static func looksLikeLoginURL(_ url: URL) -> Bool {
        if let host = url.host?.lowercased(), !host.isEmpty {
            let labels = host.split(separator: ".").map(String.init)
            // Check leftmost subdomain labels (e.g., login.x.com, sso.x.com, auth.x.com, accounts.google.com).
            let subdomainCount = labels.count >= 3 ? labels.count - 2 : (labels.count >= 2 ? 1 : 0)
            for label in labels.prefix(subdomainCount) {
                if loginHostLabels.contains(label) { return true }
            }
        }
        if pathLooksLikeLogin(url.path) { return true }
        if let fragment = url.fragment, fragment.hasPrefix("/") || fragment.hasPrefix("!/") {
            let clean = fragment.hasPrefix("!/") ? String(fragment.dropFirst()) : fragment
            let fragPath = clean.split(separator: "?", maxSplits: 1).first.map(String.init) ?? clean
            if pathLooksLikeLogin(fragPath) { return true }
        }
        return false
    }

    private static func pathLooksLikeLogin(_ path: String) -> Bool {
        for raw in path.lowercased().split(separator: "/") {
            let seg = String(raw)
            if loginPathSegments.contains(seg) { return true }
            // Handle extensions like login.html, signin.php, cas.jsp
            if let dot = seg.firstIndex(of: "."), loginPathSegments.contains(String(seg[..<dot])) {
                return true
            }
        }
        return false
    }

    /// True when `source` and `final` point to the same route (ignoring trailing slash and query).
    public static func sameLocation(_ a: URL, _ b: URL) -> Bool {
        guard (a.scheme ?? "").lowercased() == (b.scheme ?? "").lowercased(),
              (a.host ?? "").lowercased() == (b.host ?? "").lowercased(),
              a.port == b.port else {
            return false
        }
        let normPath: (String) -> String = { p in
            let trimmed = p.trimmingCharacters(in: CharacterSet(charactersIn: "/"))
            return "/" + trimmed
        }
        if normPath(a.path) != normPath(b.path) { return false }
        let fragRoute: (URL) -> String = { u in
            guard let f = u.fragment, f.hasPrefix("/") || f.hasPrefix("!/") else { return "" }
            let clean = f.hasPrefix("!/") ? String(f.dropFirst()) : f
            let pathOnly = clean.split(separator: "?", maxSplits: 1).first.map(String.init) ?? clean
            return normPath(pathOnly)
        }
        return fragRoute(a) == fragRoute(b)
    }

    /// Detects when an offscreen load redirected from a non-login source URL to
    /// an SSO / OAuth / CAS / login page (so we never silently return a login screen).
    public static func looksLikeLoginRedirect(source: URL, final: URL) -> Bool {
        guard !sameLocation(source, final) else { return false }
        return !looksLikeLoginURL(source) && looksLikeLoginURL(final)
    }
}
