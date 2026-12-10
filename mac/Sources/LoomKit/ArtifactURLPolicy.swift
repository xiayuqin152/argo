import Foundation

/// Strict allowlist for local Argo artifact URLs requested by the web shell.
/// Only `/api/image`, `/api/artifact`, and `/api/terminals/<id>/chat/image`
/// (with a single safe terminal ID segment) may be fetched with the local
/// Bearer token.
public enum ArtifactURLPolicy {
    /// Validates a relative path-and-query string from the web shell and builds
    /// the loopback URL targeting `127.0.0.1:<port>`.
    public static func validatedURL(for path: String, port: Int) -> URL? {
        guard (1...65535).contains(port),
              let relative = URLComponents(string: path),
              isAllowed(relative),
              let url = URL(string: "http://127.0.0.1:\(port)" + path),
              url.scheme == "http",
              url.host == "127.0.0.1",
              url.port == port else {
            return nil
        }
        return url
    }

    /// Returns true only for relative URLs targeting an allowed Argo artifact
    /// endpoint without authority, fragment, or percent-encoded path smuggling.
    public static func isAllowed(_ components: URLComponents) -> Bool {
        guard components.scheme == nil,
              components.host == nil,
              components.user == nil,
              components.password == nil,
              components.port == nil,
              components.fragment == nil else {
            return false
        }
        let rawPath = components.percentEncodedPath
        guard rawPath == components.path else { return false }
        if rawPath == "/api/image" || rawPath == "/api/artifact" {
            return true
        }
        let prefix = "/api/terminals/"
        let suffix = "/chat/image"
        guard rawPath.hasPrefix(prefix),
              rawPath.hasSuffix(suffix),
              rawPath.count > prefix.count + suffix.count else {
            return false
        }
        let id = rawPath.dropFirst(prefix.count).dropLast(suffix.count)
        guard id != ".", id != "..", id.utf8.count <= 128 else { return false }
        return id.utf8.allSatisfy { b in
            (b >= 0x30 && b <= 0x39) || // 0-9
            (b >= 0x41 && b <= 0x5A) || // A-Z
            (b >= 0x61 && b <= 0x7A) || // a-z
            b == 0x2D || // -
            b == 0x2E || // .
            b == 0x5F    // _
        }
    }
}
