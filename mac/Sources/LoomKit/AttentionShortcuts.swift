import Foundation

/// FT125-03: what Shortcuts, Spotlight, Raycast and argo:// links can do with
/// the Agents that wait for the user, read from the same AttentionCenter
/// entries as the menu bar panel. No new loomd endpoint.
public enum AttentionShortcuts {
    /// One waiting Agent as the list and the Agent picker show it.
    public struct Line: Equatable, Sendable {
        public let id: String
        public let title: String
        public let host: String
        public let question: String
        public let permission: Bool
    }

    public static let questionMax = 120

    /// One line per Agent (a team's several questions count once, its first
    /// question shown), in the panel's order.
    public static func lines(_ entries: [AttentionEntry], tags: (AttentionEntry) -> String = { _ in "" }) -> [Line] {
        var seen = Set<String>()
        return entries.filter { seen.insert($0.target.id).inserted }.map { e in
            let q = e.question
            var title = q.title.isEmpty ? q.name : q.title
            let tag = tags(e)
            if !tag.isEmpty { title += " · " + tag }
            let words = q.question.split(whereSeparator: \.isWhitespace).joined(separator: " ")
            let asked = words.isEmpty ? "问题内容见终端" : (words.count > questionMax ? String(words.prefix(questionMax - 1)) + "…" : words)
            return Line(id: e.id, title: title, host: e.hostName, question: asked, permission: q.kind == "permission")
        }
    }

    /// The text 「列出等我处理的 Agent」 returns.
    public static func summary(_ lines: [Line], online: Bool) -> String {
        guard online else { return "Argo 还没有连上远程，连接后再试" }
        guard !lines.isEmpty else { return "现在没有在等你的 Agent" }
        let rows = lines.enumerated().map { i, l in
            "\(i + 1). \(l.title) · \(l.host)\(l.permission ? " · 权限请求" : "")\n   \(l.question)"
        }
        return (["\(lines.count) 个 Agent 在等你："] + rows).joined(separator: "\n")
    }

    /// Why a message from outside Argo is not sent; nil when it may be. A
    /// permission prompt is never answered from a shortcut (same rule as
    /// remote replies, D69/U170): any text would be keys to that dialog.
    public static func refusal(_ question: AttentionQuestion, text: String) -> String? {
        if text.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty { return "消息是空的，没有发送" }
        if question.kind == "permission" { return "这是权限请求，快捷指令不回答权限；请在 Argo 里查看后处理" }
        return nil
    }

    /// argo://attention links. They show or navigate only; a reply link
    /// fills the panel's reply box and the user still presses 发送, so a web
    /// page that opens such a link cannot send anything.
    public enum Link: Equatable, Sendable {
        /// argo://attention: the 「等你回答」 panel.
        case panel
        /// argo://attention/next: the next waiting Agent (⌃⌥Space).
        case next
        /// argo://attention/open?run=…[&host=…]
        case open(run: String, host: UUID?)
        /// argo://attention/reply?run=…[&host=…]&text=…
        case reply(run: String, host: UUID?, text: String)
    }

    public static let scheme = "argo"
    public static let replyMax = 4000

    public static func link(_ url: URL) -> Link? {
        guard url.scheme?.lowercased() == scheme, url.host?.lowercased() == "attention",
              let parts = URLComponents(url: url, resolvingAgainstBaseURL: false) else { return nil }
        let query = Dictionary((parts.queryItems ?? []).map { ($0.name, $0.value ?? "") }, uniquingKeysWith: { first, _ in first })
        let run = query["run"] ?? ""
        var host: UUID?
        if let raw = query["host"], !raw.isEmpty {
            guard let id = UUID(uuidString: raw) else { return nil }
            host = id
        }
        switch url.path {
        case "", "/": return .panel
        case "/next": return .next
        case "/open": return run.isEmpty ? nil : .open(run: run, host: host)
        case "/reply":
            let text = query["text"] ?? ""
            guard !run.isEmpty, text.count <= replyMax else { return nil }
            return .reply(run: run, host: host, text: text)
        default: return nil
        }
    }

    /// BG237-01: what a reply link does to the panel's reply box. The user's
    /// own draft is never replaced: the link's text goes after it on a new
    /// line, with a note saying so. nil draft = leave the box as it is (an
    /// empty link text, or the same text again).
    public static func fill(draft: String?, linkText: String) -> (draft: String?, note: String?) {
        let text = linkText.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !text.isEmpty else { return (nil, nil) }
        let mine = (draft ?? "").trimmingCharacters(in: .whitespacesAndNewlines)
        if mine.isEmpty { return (linkText, nil) }
        if mine == text { return (nil, nil) }
        return ((draft ?? "") + "\n" + linkText, "链接里的文字已接在你的草稿后面，发送前请检查")
    }

    /// The waiting entry a link names: by run, on `host` when given. Several
    /// hosts with the same run id and no host: none (never guess a host).
    public static func entry(run: String, host: UUID?, in entries: [AttentionEntry]) -> AttentionEntry? {
        let hits = entries.filter { $0.question.run == run && (host == nil || $0.host == host) }
        guard Set(hits.map(\.host)).count == 1 else { return nil }
        return hits.first
    }
}
