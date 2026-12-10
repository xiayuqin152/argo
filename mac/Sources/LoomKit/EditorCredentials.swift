import Foundation

/// One editor origin issued by the local router for a remote host (E_host).
/// The server sends the cookie only over the Bearer-authenticated native
/// registration connection; the shell installs it in `WKHTTPCookieStore`
/// before the page loads an iframe from `origin`.
public struct EditorCookie: Equatable, Sendable {
    public let name: String
    public let value: String
    public let path: String
    public let httpOnly: Bool
    public let sameSite: String
    public let expires: Date

    public init?(json: Any?) {
        guard let object = json as? [String: Any],
              let name = object["name"] as? String,
              let value = object["value"] as? String,
              let path = object["path"] as? String,
              let sameSite = object["sameSite"] as? String,
              let httpOnly = object["httpOnly"] as? Bool,
              let expires = EditorDates.date(object["expires"]) else { return nil }
        // The editor credential is narrow on purpose. Anything else is not the
        // instruction this shell knows how to install, so nothing is guessed.
        guard httpOnly, path == "/vscode/", sameSite == "Strict", name.hasPrefix("loom_editor_"),
              !value.isEmpty else { return nil }
        self.name = name
        self.value = value
        self.path = path
        self.httpOnly = httpOnly
        self.sameSite = sameSite
        self.expires = expires
    }
}

/// The `{type:"editor"}` native reply. `ok` and every credential field must be
/// present; a malformed instruction is dropped rather than partially applied.
public struct EditorCredentials: Equatable, Sendable {
    public let hostID: UUID
    public let origin: String
    public let expiresAt: Date
    public let cookie: EditorCookie

    public init?(message: [String: Any]) {
        guard message["type"] as? String == "editor",
              message["ok"] as? Bool == true,
              let rawID = message["hostID"] as? String,
              let hostID = UUID(uuidString: rawID),
              let editor = message["editor"] as? [String: Any],
              let rawOrigin = editor["origin"] as? String,
              let origin = EditorOrigins.canonical(rawOrigin),
              let expiresAt = EditorDates.date(editor["expiresAt"]),
              let cookie = EditorCookie(json: message["cookie"]) else { return nil }
        self.hostID = hostID
        self.origin = origin
        self.expiresAt = expiresAt
        self.cookie = cookie
    }
}

public enum EditorOrigins {
    /// Canonical `http://127.0.0.1:<port>` only: no localhost alias, DNS name,
    /// https, path, query, userinfo, alternate spelling or port 0.
    public static func canonical(_ value: String) -> String? {
        let prefix = "http://127.0.0.1:"
        guard value.hasPrefix(prefix), value.count <= 40 else { return nil }
        let portText = String(value.dropFirst(prefix.count))
        guard !portText.isEmpty, portText.count <= 5, portText.allSatisfy(\.isNumber),
              !portText.hasPrefix("0"), let port = Int(portText), (1...65535).contains(port) else { return nil }
        return prefix + String(port)
    }

    /// An iframe may navigate only to a registered E_host, and the top-level
    /// page never navigates to one. `pageOrigin` is this window's own page
    /// origin: an E_host can never be the local daemon.
    public static func acceptsFrame(isMainFrame: Bool, url: URL, registered: Set<String>,
                                    pageOrigin: String = "") -> Bool {
        guard !isMainFrame, url.scheme == "http", url.host == "127.0.0.1",
              let port = url.port, let origin = canonical("http://127.0.0.1:\(port)") else { return false }
        if !pageOrigin.isEmpty, origin == canonical(pageOrigin) { return false }
        return registered.contains(origin)
    }

    /// A native JS panel opened by a dev machine's editor says whose editor it
    /// came from; a panel from this page keeps its text unchanged.
    public static func panelMessage(_ message: String, editorHostName: String?) -> String {
        guard let editorHostName, !editorHostName.isEmpty else { return message }
        return "来自远程 \(editorHostName) 的编辑器\n\n\(message)"
    }

    /// Attributes a native JS modal panel (`alert`/`confirm`/`prompt`) to its
    /// initiating frame and fails closed (`nil`) for opaque/sandboxed or
    /// retired/unknown frames so untrusted subframes cannot spoof native dialogs.
    public static func resolvePanelMessage(
        _ message: String,
        sourceOrigin: String?,
        pageOrigin: String,
        editorHostName: (String) -> String?
    ) -> String? {
        if let local = canonical(pageOrigin), sourceOrigin == local {
            return message
        }
        if let sourceOrigin, let hostName = editorHostName(sourceOrigin), !hostName.isEmpty {
            return panelMessage(message, editorHostName: hostName)
        }
        return nil
    }

    public static func origin(of url: URL) -> String? {
        guard url.scheme == "http", url.host == "127.0.0.1", let port = url.port else { return nil }
        return canonical("http://127.0.0.1:\(port)")
    }

    /// Derives a canonical loopback HTTP origin from a WebKit `WKSecurityOrigin`
    /// tuple. Opaque/sandboxed origins (`protocol == ""`, `host == ""`, `port == 0`)
    /// stay `nil` rather than falling back to a frame's request URL.
    public static func origin(protocol scheme: String, host: String, port: Int) -> String? {
        guard scheme == "http", host == "127.0.0.1", (1...65535).contains(port) else { return nil }
        return canonical("http://127.0.0.1:\(port)")
    }

    /// `about:` navigations are restricted to `about:blank` / `about:srcdoc` in
    /// subframes initiated either by the trusted main page (e.g. unloading an
    /// editor iframe via `iframe.src = 'about:blank'`) or by a registered
    /// `E_host` editor within its own origin (never targeting the main frame or
    /// a frame belonging to another origin).
    public static func allowsAboutFrame(
        url: URL,
        targetIsMainFrame: Bool,
        sourceIsMainFrame: Bool,
        sourceOrigin: String?,
        sourceEditor: String?,
        currentOrigin: String?,
        pageOrigin: String
    ) -> Bool {
        guard !targetIsMainFrame else { return false }
        let target = url.absoluteString.lowercased()
        guard target == "about:blank" || target == "about:srcdoc" else { return false }
        if sourceIsMainFrame {
            guard let local = canonical(pageOrigin), sourceOrigin == local else { return false }
            return true
        }
        if let sourceEditor {
            return currentOrigin == nil || currentOrigin == sourceEditor
        }
        return false
    }

    /// Whether `url` targets the Mac's local daemon port via any loopback host
    /// spelling (`127.0.0.1`, `localhost`, `[::1]`, numeric IPv4, etc.).
    public static func targetsLocalPort(_ url: URL, port: Int) -> Bool {
        guard port > 0, let scheme = url.scheme?.lowercased(), scheme == "http" || scheme == "https" else {
            return false
        }
        guard BrowserEgress.isLoopback(url) else { return false }
        let effectivePort = url.port ?? (scheme == "https" ? 443 : 80)
        return effectivePort == port
    }

    public enum PopupHostResolution: Equatable, Sendable {
        case focusedHost
        case editorHost(UUID)
        case reject
    }

    /// Attributes a popup (`window.open` / `target="_blank"`) to its initiating
    /// frame: the trusted main page uses `focusedHost`, a registered editor
    /// frame (or its inherited-origin `about:blank` child) uses its owning
    /// remote host, and opaque/unknown subframes are rejected.
    public static func resolvePopupHost(
        sourceIsMainFrame: Bool,
        sourceOrigin: String?,
        pageOrigin: String,
        editorHostID: (String) -> UUID?
    ) -> PopupHostResolution {
        if sourceIsMainFrame, let local = canonical(pageOrigin), sourceOrigin == local {
            return .focusedHost
        }
        if let sourceOrigin, let hostID = editorHostID(sourceOrigin) {
            return .editorHost(hostID)
        }
        return .reject
    }
}

public enum EditorDates {
    /// Go's `time.Time` is RFC 3339 with nanoseconds; Foundation accepts three
    /// fractional digits, so a longer fraction is shortened before the retry.
    public static func date(_ value: Any?) -> Date? {
        guard let text = value as? String else { return nil }
        let formatter = ISO8601DateFormatter()
        formatter.formatOptions = [.withInternetDateTime, .withFractionalSeconds]
        if let date = formatter.date(from: text) { return date }
        formatter.formatOptions = [.withInternetDateTime]
        if let date = formatter.date(from: text) { return date }
        guard let dot = text.firstIndex(of: ".") else { return nil }
        var end = text.index(after: dot)
        while end < text.endIndex, text[end].isNumber { end = text.index(after: end) }
        let digits = text[text.index(after: dot)..<end]
        guard digits.count > 3 else { return nil }
        var shortened = text
        shortened.replaceSubrange(text.index(after: dot)..<end, with: String(digits.prefix(3)))
        formatter.formatOptions = [.withInternetDateTime, .withFractionalSeconds]
        return formatter.date(from: shortened)
    }
}

public enum EditorCookieScript {
    /// The page waits for this event after asking the router for an editor
    /// origin; only then does it load the iframe, so the HttpOnly cookie is in
    /// the store before the first request. `ok:false` carries a Chinese
    /// message and no credential.
    public static func event(hostID: UUID, credentials: EditorCredentials?, ok: Bool, message: String? = nil) -> String {
        var detail: [String: Any] = [
            "type": "editorCookie",
            "hostID": hostID.uuidString.lowercased(),
            "ok": ok,
        ]
        if ok, let credentials {
            detail["origin"] = credentials.origin
            let formatter = ISO8601DateFormatter()
            formatter.formatOptions = [.withInternetDateTime, .withFractionalSeconds]
            detail["expiresAt"] = formatter.string(from: credentials.expiresAt)
        }
        if let message, !message.isEmpty { detail["message"] = message }
        guard let data = try? JSONSerialization.data(withJSONObject: detail),
              let json = String(data: data, encoding: .utf8) else {
            return "window.dispatchEvent(new CustomEvent('loom:native',{detail:{type:'editorCookie',hostID:'\(hostID.uuidString.lowercased())',ok:false,message:'编辑器 Cookie 指令无效'}}));"
        }
        // The JSON is embedded as a JavaScript object literal; escaping the
        // HTML end-tag sequence keeps it safe even if a value ever carried one.
        let escaped = json.replacingOccurrences(of: "</", with: "<\\/")
        return "window.dispatchEvent(new CustomEvent('loom:native',{detail:\(escaped)}));"
    }
}

public enum EditorCookieSameSite: String, Equatable, Sendable {
    case strict
    case lax
    case none
}

/// The platform-neutral installation policy for one editor credential. The
/// AppKit shell maps it to `HTTPCookiePropertyKey` values; keeping the policy
/// here lets the Linux tests pin it (the public SameSite constants only exist
/// in Apple Foundation).
public struct EditorCookieInstall: Equatable, Sendable {
    public let name: String
    public let value: String
    public let domain: String
    public let path: String
    public let expires: Date
    public let httpOnly: Bool
    public let sameSite: EditorCookieSameSite
    /// The editor origin is plain loopback HTTP, so the credential is never
    /// Secure: a Secure cookie would not be sent to `http://127.0.0.1:<E>`.
    public let secure: Bool

    public init(cookie: EditorCookie) {
        name = cookie.name
        value = cookie.value
        domain = "127.0.0.1"
        path = cookie.path
        expires = cookie.expires
        httpOnly = cookie.httpOnly
        sameSite = cookie.sameSite.lowercased() == "strict" ? .strict
            : cookie.sameSite.lowercased() == "lax" ? .lax : .none
        secure = false
    }
}
