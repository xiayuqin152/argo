import Foundation
#if canImport(Darwin)
import Darwin
#elseif canImport(Glibc)
import Glibc
#endif

/// D08 remote-host network rule: browser tabs use the gateway SOCKS listener
/// by default (the host's fixed reserved port), so `localhost` and internal
/// names resolve on the dev machine. Only an explicit saved-host opt-out uses
/// the Mac's own network. `0` means direct; `nil` means the required reserved
/// port is unavailable, so no page navigation may start.
public enum BrowserEgressLiveUpdate: Equatable, Sendable {
    case none
    case apply(socksPort: Int?, report: Bool)
    case reconnect
}

public enum BrowserEgress {
    public static func socksPort(for host: LoomHost, reserved: Int) -> Int? {
        guard host.browserViaDevMachine else { return 0 }
        return reserved > 0 ? reserved : nil
    }

    /// How a live `HostSession` applies a change to `browserViaDevMachine` when
    /// the user edits a remote host:
    /// - Turning it off applies immediately (`socksPort = 0`), zero disconnect;
    /// - Turning it on reuses an already-listening tunnel SOCKS port if one is
    ///   open, or reconnects so the tunnel binds its reserved SOCKS listener;
    /// - While disconnected, updates the pending network configuration silently.
    public static func liveUpdateAction(previous: LoomHost, current: LoomHost,
                                        hasTunnel: Bool, tunnelSocksPort: Int,
                                        reserved: Int) -> BrowserEgressLiveUpdate {
        guard !current.isLocal, previous.browserViaDevMachine != current.browserViaDevMachine else {
            return .none
        }
        if !current.browserViaDevMachine {
            return .apply(socksPort: 0, report: true)
        }
        if hasTunnel {
            if tunnelSocksPort > 0 {
                return .apply(socksPort: tunnelSocksPort, report: true)
            }
            return .reconnect
        }
        return .apply(socksPort: socksPort(for: current, reserved: reserved), report: false)
    }

    /// A URL whose host only means the machine that resolves it. With direct
    /// egress (no SOCKS through the dev machine) such a URL in a dev machine's
    /// browser would reach this Mac's port of the same number instead (N1/R2).
    /// Pre-check and final check see different textual forms of the same host
    /// (Foundation keeps the original; WebKit may canonicalize), so the host is
    /// normalized first and the answer does not depend on the spelling.
    public static func isLoopback(_ url: URL) -> Bool {
        guard let host = url.host, !host.isEmpty else { return false }
        return isLoopbackHost(host)
    }

    /// `localhost.` and `foo.localhost.` are the same names; numeric IPv4 forms
    /// (`2130706433`, `0x7f.0.0.1`, `127.1`) and IPv4-mapped IPv6 addresses
    /// (`[::ffff:127.0.0.1]`, `[::ffff:7f00:1]`) resolve to this machine too.
    /// `::` and `::1` are loopback; a v4-mapped address is loopback exactly
    /// when its IPv4 part is 127.0.0.0/8 or 0.0.0.0.
    public static func isLoopbackHost(_ raw: String) -> Bool {
        // Pre-check gets Foundation's original host text and the final check gets
        // WebKit's canonical text; both normalize the same way first (N4).
        // NFKC maps full-width Latin/digits and circled letters, and the
        // ideographic full stop is a DNS dot in the WHATWG/IDNA form.
        var host = raw.precomposedStringWithCompatibilityMapping.lowercased()
            .replacingOccurrences(of: "\u{3002}", with: ".")
        host = host.trimmingCharacters(in: .whitespacesAndNewlines)
        if host.hasPrefix("["), host.hasSuffix("]") { host = String(host.dropFirst().dropLast()) }
        // A trailing dot is the DNS root: `localhost.` is `localhost`.
        while host.hasSuffix(".") { host.removeLast() }
        guard !host.isEmpty else { return false }
        if host == "localhost" || host.hasSuffix(".localhost") { return true }
        if host.contains(":") { return isLoopbackIPv6(host) }
        guard let bytes = parseIPv4(host) else { return false }
        return bytes[0] == 127 || (bytes[0] == 0 && bytes[1] == 0 && bytes[2] == 0 && bytes[3] == 0)
    }

    /// The one decision both sides share: a dev machine's browser that is not
    /// egressing through that machine must not navigate to a loopback host
    /// (R2/X1). The local host's loopback is this Mac itself, so `remote` is
    /// part of the decision rather than the caller's business.
    public static func refusesLoopback(url: URL, remote: Bool, viaDevMachine: Bool) -> Bool {
        remote && !viaDevMachine && isLoopback(url)
    }

    /// What a system-browser open must become: the dev machine's own port,
    /// path and scheme, so the shell can forward it through the tunnel. The
    /// path is percent-encoded as it appeared in the URL and always starts at
    /// `/`; the fragment is not sent to the server.
    public static func forwardTarget(_ url: URL) -> BrowserForwardTarget? {
        guard let scheme = url.scheme?.lowercased(), scheme == "http" || scheme == "https",
              let components = URLComponents(url: url, resolvingAgainstBaseURL: false) else { return nil }
        let rawPort = url.port ?? (scheme == "https" ? 443 : 80)
        guard (1...65535).contains(rawPort) else { return nil }
        let path = components.percentEncodedPath.isEmpty ? "/" : components.percentEncodedPath
        let query = components.percentEncodedQuery.map { "?" + $0 } ?? ""
        guard let checked = checkedForwardPath(path + query) else { return nil }
        return BrowserForwardTarget(port: rawPort, path: checked, secure: scheme == "https")
    }

    /// The URL the system browser opens for a forwarded port. Kept here so the
    /// path/query/scheme rule is one testable place; the fragment is never part
    /// of `forwardTarget`.
    public static func forwardedURL(port: Int, path: String, secure: Bool, host: String = "127.0.0.1") -> URL? {
        guard let checked = checkedForwardPath(path), (1...65535).contains(port) else { return nil }
        let scheme = secure ? "https" : "http"
        return URL(string: "\(scheme)://\(host):\(port)\(checked)")
    }

    /// The system-browser exit of the same boundary (X5/N1): a dev machine's
    /// loopback URL belongs to that machine whether or not its Argo browser
    /// egresses through it. Three outcomes, so the caller never has to guess
    /// whether nil meant "not ours" or "ours but unforwardable":
    ///   - `.notRemoteLoopback`: not a remote loopback; open it directly.
    ///   - `.forward(target)`: send it through the tunnel.
    ///   - `.refused(reason)`: a remote loopback that cannot be forwarded; show
    ///     the reason and do not open it anywhere.
    public static func systemOpen(url: URL, remote: Bool) -> BrowserSystemOpen {
        guard remote, isLoopback(url) else { return .notRemoteLoopback }
        if let target = forwardTarget(url) { return .forward(target) }
        return .refused(forwardRefusalReason(url))
    }

    /// Why a loopback URL cannot become a forwarding target. Only used for the
    /// user-facing message; the decision itself is `forwardTarget == nil`.
    public static func forwardRefusalReason(_ url: URL) -> String {
        let scheme = url.scheme?.lowercased() ?? ""
        guard scheme == "http" || scheme == "https" else { return "只支持 http 或 https 链接" }
        let port = url.port ?? (scheme == "https" ? 443 : 80)
        guard (1...65535).contains(port) else { return "端口 \(port) 超出 1–65535" }
        return "链接路径过长或包含无法经隧道转发的字符"
    }

    /// A page-supplied forwarding path: a path (plus optional query), never a
    /// new authority. The caller always builds `scheme://host:port` before this
    /// text, so a path starting `//` or containing `://` cannot change the host
    /// (verified against the WHATWG URL parser); only a value that does not
    /// start with `/` could. Control characters, spaces and backslashes are
    /// refused as defense in depth.
    public static func checkedForwardPath(_ raw: String) -> String? {
        guard raw.hasPrefix("/"), !raw.contains("\\"), !raw.contains(" "),
              !raw.unicodeScalars.contains(where: { $0.value < 0x20 || $0.value == 0x7f }),
              raw.utf8.count <= 4096 else { return nil }
        return raw
    }

    // MARK: Host normalization

    /// `::1` and `::`, or a v4-mapped address whose IPv4 part is loopback.
    private static func isLoopbackIPv6(_ host: String) -> Bool {
        var text = host
        // inet_pton accepts a dotted IPv4 tail on the platforms we ship, but
        // normalize it first so a parser difference cannot change the answer.
        if text.contains("."),
           let tail = text.range(of: #"\d{1,3}(\.\d{1,3}){3}$"#, options: .regularExpression),
           let bytes = parseIPv4(String(text[tail])), bytes.count == 4 {
            let pair = String(format: "%x:%x", (Int(bytes[0]) << 8) | Int(bytes[1]),
                              (Int(bytes[2]) << 8) | Int(bytes[3]))
            text = String(text[text.startIndex..<tail.lowerBound]) + pair
        }
        var address = in6_addr()
        guard inet_pton(AF_INET6, text, &address) == 1 else { return false }
        let bytes = withUnsafeBytes(of: &address) { Array($0) }
        guard bytes.count == 16 else { return false }
        if bytes.allSatisfy({ $0 == 0 }) { return true } // ::
        if bytes[0..<15].allSatisfy({ $0 == 0 }) && bytes[15] == 1 { return true } // ::1
        guard bytes[0..<10].allSatisfy({ $0 == 0 }), bytes[10] == 0xff, bytes[11] == 0xff else { return false }
        let v4 = Array(bytes[12..<16])
        return v4[0] == 127 || (v4[0] == 0 && v4[1] == 0 && v4[2] == 0 && v4[3] == 0)
    }

    /// inet_aton's textual forms: 1–4 parts, each decimal, `0x` hex or leading-0
    /// octal; the last part may cover the remaining bytes. This is what makes
    /// the Foundation pre-check agree with WebKit's canonical form.
    private static func parseIPv4(_ host: String) -> [UInt8]? {
        let parts = host.split(separator: ".", omittingEmptySubsequences: false).map(String.init)
        guard (1...4).contains(parts.count) else { return nil }
        var values: [UInt64] = []
        for part in parts {
            guard !part.isEmpty else { return nil }
            let value: UInt64?
            if part.hasPrefix("0x") {
                let digits = part.dropFirst(2)
                // `0x` alone is 0 in the WHATWG/inet_aton reading, not a parse
                // failure; otherwise the pre-check would miss it (N4).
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

/// A dev machine port plus the path and scheme a forwarded open must keep.
public struct BrowserForwardTarget: Equatable, Sendable {
    public var port: Int
    public var path: String
    public var secure: Bool

    public init(port: Int, path: String, secure: Bool) {
        self.port = port
        self.path = path
        self.secure = secure
    }
}

/// The three outcomes of a system-browser open for one host (N1).
public enum BrowserSystemOpen: Equatable, Sendable {
    /// Not a dev machine's loopback: open it normally.
    case notRemoteLoopback
    /// A dev machine's loopback that the shell can forward through its tunnel.
    case forward(BrowserForwardTarget)
    /// A dev machine's loopback that cannot be forwarded. The caller shows the
    /// reason and must not open it anywhere (never this Mac's own port).
    case refused(String)
}
