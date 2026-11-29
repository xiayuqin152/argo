import Foundation

/// Playwright-style actionability for click/hover/fill/select/press (api.md
/// 2026-11-02): the shell repeats one page-side attempt (scroll into view,
/// visible, enabled, editable, stable over two frames, hit target) with
/// backoff until the action timeout, then names what blocked the element.
public enum BrowserActionability {
    public static let defaultTimeoutMs = 5_000
    public static let maxTimeoutMs = 600_000
    /// Waits between attempts, as in Playwright's retrying actions.
    public static let backoffMs = [0, 20, 100, 100, 500]

    /// `timeout` arg in milliseconds; 0 means a single check without waiting.
    public static func timeoutMs(_ raw: Double?) -> Int {
        guard let raw, raw.isFinite else { return defaultTimeoutMs }
        return Int(max(0, min(Double(maxTimeoutMs), raw.rounded())))
    }

    public static func wait(attempt: Int) -> Int {
        backoffMs[min(max(0, attempt), backoffMs.count - 1)]
    }

    public static func reason(_ code: String, detail: String?) -> String {
        switch code {
        case "not_visible": return "元素不可见"
        case "disabled": return "元素处于禁用状态"
        case "readonly": return "元素是只读的"
        case "not_stable": return "元素还在移动（动画或布局未稳定）"
        case "outside_viewport": return "元素滚动后仍不在可见区域内"
        case "covered":
            let who = BrowserRedact.text(detail ?? "").trimmingCharacters(in: .whitespacesAndNewlines)
            return who.isEmpty ? "点击位置被其他元素遮挡" : "点击位置被 \(String(who.prefix(300))) 遮挡"
        default: return code.isEmpty ? "元素不可操作" : "元素不可操作（\(code)）"
        }
    }

    public static func failure(op: String, ref: String, tab: String, reason code: String, detail: String?, timeoutMs: Int) -> BrowserError {
        let waited = timeoutMs == 0 ? "（未等待）" : "（已等待 \(seconds(timeoutMs))）"
        // The view's resolved tab is server-owned, even when another page is
        // current. Page text and old refs never become recovery command args.
        let snapshot = "argo-cli browser --tab \(tab) snapshot"
        let retry = "重新 find/snapshot 获取当前 ref，再重试原操作"
        let hint: String
        switch code {
        case "covered":
            hint = "；下一步：\(snapshot) --viewport --max 80 查看遮挡；按页面状态处理后，\(retry)"
        case "outside_viewport":
            hint = "；下一步：\(snapshot) --max 80 确认目标与滚动容器；用同一 --tab 的 scroll 主动滚动后，\(retry)"
        case "not_visible":
            hint = "；下一步：\(snapshot) --viewport --max 80 确认当前可见区域；按页面入口展开目标所在区域后，\(retry)"
        default:
            hint = ""
        }
        return BrowserError("timeout", "\(op) @\(ref) 无法执行\(waited)：\(reason(code, detail: detail))\(hint)")
    }

    static func seconds(_ ms: Int) -> String {
        if ms % 1000 == 0 { return "\(ms / 1000) 秒" }
        return String(format: "%.1f 秒", Double(ms) / 1000)
    }
}

/// Where the page was before a write op, to tell the Agent what the action
/// changed without a follow-up snapshot.
public struct BrowserPageMark: Equatable, Sendable {
    public var url: String
    /// Main-frame documents committed in this view so far.
    public var commits: Int
    /// HTTP status of the main-frame response WebKit last decided on (nil:
    /// none yet, or not HTTP). Only the mark taken after the action is used.
    public var status: Int?
    public init(url: String, commits: Int, status: Int? = nil) {
        self.url = url; self.commits = commits; self.status = status
    }
}

public enum BrowserFeedback {
    /// Write ops whose reply carries the page after the action.
    public static let ops: Set<String> = ["goto", "back", "forward", "reload", "click", "hover", "fill",
                                          "select", "type", "press", "scroll", "dialog", "upload", "drag"]

    /// `page` of a write reply: URL and title after the action; `navigated`
    /// is a new document or a same-document URL change (pushState, #hash).
    /// `committed` (only when true) says a new document really replaced the
    /// old one: WebKit reports the *pending* URL (and keeps the old title)
    /// while a navigation has not been answered, so `navigated` alone cannot
    /// tell a loaded page from one that never started. `status` is the HTTP
    /// status of that document's response when WebKit gave one.
    public static func page(before: BrowserPageMark, after: BrowserPageMark, title: String, loading: Bool) -> [String: Any] {
        var out: [String: Any] = ["url": after.url, "title": String(title.prefix(300)),
                                  "navigated": after.commits != before.commits || after.url != before.url]
        if loading { out["loading"] = true }
        if after.commits != before.commits {
            out["committed"] = true
            if let status = after.status { out["status"] = status }
        }
        return out
    }

    /// `effect` of a write reply: what the action changed on the page, from
    /// every frame's `effectsFinish` (dialogs opened/closed, dropdown options,
    /// controls whose value or state changed, validation errors with the form's buttons). Lists are
    /// capped as in the page script; every string goes through `redact`
    /// (refs and roles are the page script's own identifiers and stay).
    /// Empty when nothing changed.
    public static func effect(_ parts: [[String: Any]], redact: (String) -> String) -> [String: Any] {
        func rows(_ key: String, in part: [String: Any]) -> [[String: Any]] { part[key] as? [[String: Any]] ?? [] }
        func clean(_ v: Any) -> Any {
            if let s = v as? String { return redact(s) }
            if let a = v as? [Any] { return a.map(clean) }
            if let d = v as? [String: Any] {
                return Dictionary(uniqueKeysWithValues: d.map { k, x in (k, ["ref", "role"].contains(k) ? x : clean(x)) })
            }
            return v
        }
        func capped(_ key: String, _ limit: Int) -> [[String: Any]] {
            Array(parts.flatMap { rows(key, in: $0) }.prefix(limit)).map { clean($0) as? [String: Any] ?? [:] }
        }
        var out: [String: Any] = [:]
        var dialogs: [String: Any] = [:]
        let opened = Array(parts.flatMap { rows("opened", in: $0["dialogs"] as? [String: Any] ?? [:]) }.prefix(3))
        let closed = Array(parts.flatMap { rows("closed", in: $0["dialogs"] as? [String: Any] ?? [:]) }.prefix(3))
        if !opened.isEmpty { dialogs["opened"] = opened.map { clean($0) } }
        if !closed.isEmpty { dialogs["closed"] = closed.map { clean($0) } }
        if !dialogs.isEmpty { out["dialogs"] = dialogs }
        let options = parts.compactMap { $0["options"] as? [String: Any] }
        if !options.isEmpty {
            let items = Array(options.flatMap { rows("items", in: $0) }.prefix(12)).map { clean($0) }
            out["options"] = ["total": options.reduce(0) { $0 + (($1["total"] as? NSNumber)?.intValue ?? 0) }, "items": items] as [String: Any]
        }
        let changed = capped("changed", 6)
        if !changed.isEmpty { out["changed"] = changed }
        let errors = capped("errors", 5)
        if !errors.isEmpty { out["errors"] = errors }
        let buttons = capped("buttons", 4)
        if !buttons.isEmpty { out["buttons"] = buttons }
        return out
    }

    /// snapshotView options for --snapshot (interactive) or --diff.
    public static func snapshotOptions(_ args: [String: Any]) -> [String: Any]? {
        if (args["diff"] as? Bool) == true { return ["diff": true] }
        if (args["snapshot"] as? Bool) == true { return ["interactive": true] }
        return nil
    }
}
