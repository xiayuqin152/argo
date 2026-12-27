import Foundation

/// Origins accepted by the workspace web view and its native dialogs.
public enum WorkspaceOrigin {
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

    public static func trustedMainFrame(isMainFrame: Bool, sourceOrigin: String?, pageOrigin: String) -> Bool {
        guard isMainFrame, let local = canonical(pageOrigin) else { return false }
        return sourceOrigin == local
    }

    public static func allowsAboutFrame(url: URL, targetIsMainFrame: Bool, sourceIsMainFrame: Bool,
                                        sourceOrigin: String?, pageOrigin: String) -> Bool {
        guard !targetIsMainFrame, trustedMainFrame(isMainFrame: sourceIsMainFrame,
                                                 sourceOrigin: sourceOrigin, pageOrigin: pageOrigin) else { return false }
        let target = url.absoluteString.lowercased()
        return target == "about:blank" || target == "about:srcdoc"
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
}
