import Foundation

/// B-05: the browser pane's own context-menu entries that quote a web page into
/// an Agent's composer. 「引用给 Agent」 sends the selected text, 「引用此页」 the
/// page's title, URL and tab id. The page turns the event into a reference chip
/// (web/js/quote-model.js webQuote, the same chips as a terminal quote, U158);
/// nothing is sent to the Agent by itself. Foundation-only so the decisions run
/// under `swift test` on Linux; the AppKit glue is LoomBrowserView.willOpenMenu.
public enum BrowserQuote {
    public enum Kind: String, Sendable {
        case selection
        case page
    }

    public struct Entry: Equatable, Sendable {
        public let title: String
        public let kind: Kind
    }

    /// WebKit puts its Copy item into the context menu only when the page has a
    /// text selection; its identifier, or the standard copy: action, is the
    /// signal that there is something to quote.
    public static let copyIdentifier = "WKMenuItemIdentifierCopy"
    public static let copyAction = "copy:"

    /// The entries to add to the page's menu, given the items WebKit built
    /// (identifier raw values and action selector names).
    public static func entries(identifiers: [String], actions: [String]) -> [Entry] {
        let selected = identifiers.contains(copyIdentifier) || actions.contains(copyAction)
        return (selected ? [Entry(title: "引用给 Agent", kind: .selection)] : []) + [Entry(title: "引用此页", kind: .page)]
    }

    /// One quote at most (the page enforces the same, quote-model.js QUOTE_MAX).
    public static let maxText = 64 * 1024

    /// Run with callAsyncJavaScript in the agent world of one frame: the text
    /// that frame has selected ("" when none). The DOM selection is shared
    /// between content worlds.
    public static let selectionScript = "const s = window.getSelection ? window.getSelection() : null; return s ? String(s) : '';"

    /// The first frame answer with selected text: the main frame is asked
    /// first, then the page's other frames (a selection inside an iframe).
    public static func firstSelection(_ answers: [String?]) -> String? {
        answers.lazy.compactMap { $0 }.first { !$0.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty }
    }

    /// The event the page receives (browser.js onNativeBrowser → onQuote).
    /// A selection the page would refuse is reported as an error here, so the
    /// bridge never carries an oversized payload.
    public static func event(ws: String, tab: String, kind: Kind, text: String?, title: String, url: String) -> [String: Any] {
        var event: [String: Any] = ["type": "quote", "ws": ws, "tab": tab, "kind": kind.rawValue, "title": title, "url": url]
        guard kind == .selection else { return event }
        guard let text, !text.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty else {
            event["error"] = "网页里没有选中文字"
            return event
        }
        guard text.utf8.count <= maxText else {
            event["error"] = "选中内容超过 64 KiB，请缩小选区"
            return event
        }
        event["text"] = text
        return event
    }

    /// FT42-02: the page's 「把选中文字引用给 Agent」 (command palette, the
    /// toolbar's 选取元素 menu, ⇧⌘L on a browser pane): the selection, or the
    /// page itself (title + URL) when nothing is selected.
    public static func commandEvent(ws: String, tab: String, text: String?, title: String, url: String) -> [String: Any] {
        let selected = text.map { !$0.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty } ?? false
        return event(ws: ws, tab: tab, kind: selected ? .selection : .page, text: text, title: title, url: url)
    }
}
