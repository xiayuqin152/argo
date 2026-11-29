import Foundation

/// FT46-02: the web tabs the user closed, per workspace, newest first, at most
/// `limit`. In memory only (never written, so the D47 history rules and the
/// stored surface are unchanged): the full URL as it was, its title and when.
/// Tabs closed for the user (an Agent's tabs when its terminal ends, OR-025)
/// or by the page itself (`window.close()`) are not recorded.
public struct BrowserClosedTabs: Sendable {
    public struct Entry: Equatable, Sendable {
        public let key: String
        public let url: String
        public let title: String
        public let closedAt: Date
        public var json: [String: Any] {
            ["key": key, "url": url, "title": title, "closedAt": ISO8601DateFormatter().string(from: closedAt)]
        }
    }

    public static let limit = 10
    private var byWorkspace: [String: [Entry]] = [:]
    private var seq = 0

    public init() {}

    /// Records a tab the user closed; about:blank and non-web pages are not worth reopening.
    public mutating func add(ws: String, url: String, title: String, at: Date = Date()) {
        guard !ws.isEmpty, url.hasPrefix("http://") || url.hasPrefix("https://") else { return }
        seq += 1
        var list = byWorkspace[ws] ?? []
        list.insert(Entry(key: "c\(seq)", url: url, title: String(title.prefix(300)), closedAt: at), at: 0)
        byWorkspace[ws] = Array(list.prefix(Self.limit))
    }

    public func list(_ ws: String) -> [Entry] { byWorkspace[ws] ?? [] }

    /// The newest entry, or the one named; it leaves the list (reopened once).
    public mutating func take(ws: String, key: String? = nil) -> Entry? {
        guard var list = byWorkspace[ws], let i = key.map({ k in list.firstIndex { $0.key == k } }) ?? (list.isEmpty ? nil : 0) else { return nil }
        let entry = list.remove(at: i)
        byWorkspace[ws] = list
        return entry
    }
}
