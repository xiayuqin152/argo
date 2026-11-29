import Foundation

/// Lives with the tab, independently of the pane currently displaying it.
@MainActor
public final class BrowserAssistance {
    public struct Request {
        public let id: String
        public let ws: String
        public let message: String
        public var completed: Bool?
        public var reason = ""
        /// `ask-user --point`: what the pane shows for the control; nil without `point`.
        public var point: BrowserPointState?
        public var json: [String: Any] {
            var out: [String: Any] = ["id": id, "ws": ws, "message": message]
            if let point { out["point"] = point.rawValue }
            return out
        }
    }
    private var requests: [String: Request] = [:]
    public init() {}
    public func request(_ tab: String) -> Request? { requests[tab] }
    public func begin(tab: String, ws: String, message: String) throws -> Request {
        guard requests[tab] == nil else { throw BrowserError("failed", "这个标签已有等待中的用户协助请求") }
        guard !message.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty, message.count <= 200 else {
            throw BrowserError.badArgs("协助说明应为 1..200 字")
        }
        let r = Request(id: UUID().uuidString, ws: ws, message: String(BrowserRedact.text(message).prefix(200)))
        requests[tab] = r
        return r
    }
    @discardableResult
    public func answer(tab: String, id: String, completed: Bool, reason: String) -> Bool {
        guard var r = requests[tab], r.id == id, r.completed == nil else { return false }
        r.completed = completed
        r.reason = String(BrowserRedact.text(reason).prefix(200))
        requests[tab] = r
        return true
    }
    public func setPoint(_ tab: String, id: String, _ state: BrowserPointState) {
        guard var r = requests[tab], r.id == id else { return }
        r.point = state
        requests[tab] = r
    }
    public func remove(_ tab: String, id: String) {
        if requests[tab]?.id == id { requests[tab] = nil }
    }
}

/// B-02: `ask-user --until-url <prefix>` finishes by itself once the main
/// frame has loaded a page under the prefix. A tab that is already there when
/// the request starts (a login form shown in place) must leave it first, so
/// the request never completes before the user did anything.
public struct BrowserUntilURL: Equatable, Sendable {
    public let prefix: String
    private var left: Bool

    public init?(prefix: String?, startURL: String) {
        guard let prefix, !prefix.isEmpty else { return nil }
        self.prefix = prefix
        left = !Self.under(startURL, prefix: prefix)
    }

    /// One look at the main frame; true when the request is done.
    public mutating func observe(url: String, loading: Bool) -> Bool {
        guard !loading else { return false }
        guard Self.under(url, prefix: prefix) else { left = true; return false }
        return left
    }

    /// BG51-02: by URL parts, not text. Scheme and host compare without case
    /// and exactly (a longer host such as `sso.example.com.evil.io` is not
    /// under `sso.example.com`), the port with its default filled in, the path
    /// by whole segments after percent-decoding; a query in the prefix must
    /// start the page's query.
    public static func under(_ url: String, prefix: String) -> Bool {
        guard let u = URLComponents(string: url), let p = URLComponents(string: prefix),
              let us = u.scheme?.lowercased(), let ps = p.scheme?.lowercased(), us == ps,
              let uh = u.host?.lowercased(), let ph = p.host?.lowercased(), !ph.isEmpty, uh == ph,
              (u.port ?? defaultPort(us)) == (p.port ?? defaultPort(ps)) else { return false }
        let segments = { (c: URLComponents) in c.path.split(separator: "/").map { $0.removingPercentEncoding ?? String($0) } }
        let want = segments(p), have = segments(u)
        guard have.count >= want.count, Array(have.prefix(want.count)) == want else { return false }
        // BG73-03: query by items: each of the prefix's name=value pairs must be on the page (a=1 is not a=10).
        let wanted = (p.queryItems ?? []).filter { !$0.name.isEmpty }
        guard !wanted.isEmpty else { return true }
        let present = Set((u.queryItems ?? []).map { "\($0.name)=\($0.value ?? "")" })
        return wanted.allSatisfy { present.contains("\($0.name)=\($0.value ?? "")") }
    }

    private static func defaultPort(_ scheme: String) -> Int? {
        scheme == "https" ? 443 : scheme == "http" ? 80 : nil
    }
}
