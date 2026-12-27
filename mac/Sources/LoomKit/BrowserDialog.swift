import Foundation

/// A page dialog (alert/confirm/prompt) or file chooser waiting for the Agent
/// (api.md 2026-11-02). One per tab: the page's script is suspended while an
/// alert/confirm/prompt is open.
public struct BrowserPageDialog: Equatable, Sendable {
    public let id: String
    public let tab: String
    /// alert | confirm | prompt | file
    public let kind: String
    public let message: String
    public let defaultPrompt: String?
    public let origin: String
    /// File chooser only: the page accepts several files.
    public let multiple: Bool
    /// Opened by an iframe (v1.42): its redacted URL; nil for the main frame.
    public var frameURL: String? = nil

    /// alert/confirm/prompt block page scripts until answered; a file chooser does not.
    public var blocksScript: Bool { kind != "file" }

    public var json: [String: Any] {
        var out: [String: Any] = ["id": id, "kind": kind, "message": String(message.prefix(2000)), "origin": origin]
        if let defaultPrompt { out["defaultPrompt"] = String(defaultPrompt.prefix(2000)) }
        if kind == "file" { out["multiple"] = multiple }
        if let frameURL { out["frameURL"] = frameURL }
        return out
    }

    /// The explicit gap for commands that need the page's script.
    public var pendingError: BrowserError {
        if kind == "file" {
            return BrowserError("dialog_pending", "页面打开了文件选择框；用 argo browser upload <文件>… 选择文件，或 dialog dismiss 取消")
        }
        let text = message.count > 200 ? String(message.prefix(200)) + "…" : message
        return BrowserError("dialog_pending", "页面有待处理的 \(kind) 对话框「\(text)」；先用 argo browser dialog accept|dismiss 处理")
    }
}

public enum BrowserDialogAnswer: Equatable, Sendable {
    case accept(String?)
    case dismiss
}

/// Formats the security-origin title shown on native JS alert/confirm/prompt sheets.
/// Uses the initiating frame's security origin (never Argo's shell WebView URL),
/// appending non-default ports and falling back to `pageURL` only for the main frame.
public enum BrowserDialogOrigin {
    public static let fallbackTitle = "网页"

    public static func title(host: String, port: Int, scheme: String,
                             isMainFrame: Bool, pageURL: URL?) -> String {
        if let formatted = format(host: host, port: port, scheme: scheme) {
            return formatted
        }
        if isMainFrame, let pageHost = pageURL?.host,
           let formatted = format(host: pageHost, port: pageURL?.port ?? 0, scheme: pageURL?.scheme ?? "") {
            return formatted
        }
        return fallbackTitle
    }

    private static func format(host: String, port: Int, scheme: String) -> String? {
        let trimmed = host.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !trimmed.isEmpty else { return nil }
        let proto = scheme.trimmingCharacters(in: .whitespacesAndNewlines).lowercased()
        let isDefaultPort = port <= 0 || (proto == "http" && port == 80) || (proto == "https" && port == 443)
        if isDefaultPort { return trimmed }
        if trimmed.contains(":"), !(trimmed.hasPrefix("[") && trimmed.hasSuffix("]")) {
            return "[\(trimmed)]:\(port)"
        }
        return "\(trimmed):\(port)"
    }
}

/// Who started a tab's dialog, file chooser or download (BG5-01). The Agent
/// gets one only when it caused it: an Agent command is running on the tab
/// or ended a moment ago, and the user has not used the tab since that
/// command started. A click or key of the user's in the tab (or the toolbar's
/// navigation) makes what follows the user's, also in an Agent tab.
public struct BrowserTabActors: Sendable {
    /// After an Agent command ends, what the page does within this time is
    /// still its doing (a click's confirm, a submit's download).
    public static let agentGrace: UInt64 = 2_000_000_000

    private var running: [String: Int] = [:]
    private var agentStart: [String: UInt64] = [:]
    private var agentEnd: [String: UInt64] = [:]
    private var userInput: [String: UInt64] = [:]

    public init() {}

    public mutating func agentBegan(_ tab: String, now: UInt64) {
        running[tab, default: 0] += 1
        agentStart[tab] = now
    }

    public mutating func agentEnded(_ tab: String, now: UInt64) {
        guard let n = running[tab] else { return }
        running[tab] = n > 1 ? n - 1 : nil
        agentEnd[tab] = now
    }

    public mutating func userUsed(_ tab: String, now: UInt64) { userInput[tab] = now }

    public mutating func forget(_ tab: String) {
        running[tab] = nil; agentStart[tab] = nil; agentEnd[tab] = nil; userInput[tab] = nil
    }

    /// The user acted in the tab after the Agent's latest command started.
    public func userLast(_ tab: String) -> Bool {
        guard let user = userInput[tab] else { return false }
        guard let start = agentStart[tab] else { return true }
        return user >= start
    }

    /// An Agent command is running on the tab or ended within the grace.
    public func agentRecent(_ tab: String, now: UInt64) -> Bool {
        if running[tab] != nil { return true }
        guard let end = agentEnd[tab], now >= end else { return false }
        return now - end <= Self.agentGrace
    }

    /// True when an Agent command is running on `tab` or started at or after `since`.
    public func agentActed(_ tab: String, since: UInt64) -> Bool {
        if running[tab] != nil { return true }
        if let start = agentStart[tab], start >= since { return true }
        return false
    }
}

/// Who answers a page dialog (and gets a chooser or download). The Agent does
/// only while the tab's workspace holds the grant, the user has not taken the
/// tab over, the user has not used the tab since the Agent's latest command
/// began, and the tab is the Agent's own or that command is running or just
/// ended; otherwise the user gets the native Mac dialog as before (BG5-01).
public enum BrowserDialogRoute {
    public static func toAgent(granted: Bool, takeover: Bool, agentTab: Bool,
                               actors: BrowserTabActors, tab: String, now: UInt64) -> Bool {
        guard granted, !takeover, !actors.userLast(tab) else { return false }
        return agentTab || actors.agentRecent(tab, now: now)
    }
}

public struct BrowserDialogBook {
    public private(set) var byTab: [String: BrowserPageDialog] = [:]
    private var seq = 0

    public init() {}

    /// nil when the tab already has one waiting (WebKit shows one at a time).
    public mutating func open(tab: String, kind: String, message: String, defaultPrompt: String?,
                              origin: String, multiple: Bool = false, frameURL: String? = nil) -> BrowserPageDialog? {
        guard byTab[tab] == nil, ["alert", "confirm", "prompt", "file"].contains(kind) else { return nil }
        seq += 1
        let d = BrowserPageDialog(id: "pd\(seq)", tab: tab, kind: kind, message: String(message.prefix(64 * 1024)),
                                  defaultPrompt: defaultPrompt.map { String($0.prefix(64 * 1024)) },
                                  origin: origin, multiple: multiple, frameURL: frameURL.map(BrowserRedact.url))
        byTab[tab] = d
        return d
    }

    public func pending(_ tab: String) -> BrowserPageDialog? { byTab[tab] }

    /// `dialog accept [--text]` / `dialog dismiss` from the Agent.
    public mutating func answer(tab: String, action: String, text: String?) throws -> (BrowserPageDialog, BrowserDialogAnswer) {
        guard let d = byTab[tab] else { throw BrowserError("not_found", "这个标签没有待处理的对话框") }
        let answer: BrowserDialogAnswer
        switch action {
        case "accept":
            if d.kind == "file" { throw BrowserError.badArgs("文件选择框用 argo browser upload <文件>… 选择文件") }
            if text != nil, d.kind != "prompt" { throw BrowserError.badArgs("只有 prompt 对话框接受 --text") }
            answer = .accept(d.kind == "prompt" ? (text ?? d.defaultPrompt ?? "") : nil)
        case "dismiss":
            if text != nil { throw BrowserError.badArgs("dismiss 不接受 --text") }
            answer = .dismiss
        default:
            throw BrowserError.badArgs("dialog 只接受 accept 或 dismiss")
        }
        byTab[tab] = nil
        return (d, answer)
    }

    /// Removes a dialog that was answered another way (native fallback, file
    /// chooser fulfilled, tab closed).
    @discardableResult
    public mutating func take(_ tab: String) -> BrowserPageDialog? { byTab.removeValue(forKey: tab) }

    public mutating func takeAll(where match: (BrowserPageDialog) -> Bool) -> [BrowserPageDialog] {
        let hit = byTab.values.filter(match)
        for d in hit { byTab[d.tab] = nil }
        return hit.sorted { $0.id < $1.id }
    }
}

/// `upload` files as the server validated them (paths inside the workspace or
/// the Agent's cwd, sizes checked). The Mac downloads each through the
/// managed /api/download path into a private staging directory.
public struct BrowserUploadFile: Equatable, Sendable {
    public let path: String
    public let name: String
    public let size: Int64
    public let terminal: String?

    public static let maxFiles = 10
    public static let maxFileBytes: Int64 = 50 * 1024 * 1024
    public static let maxTotalBytes: Int64 = 100 * 1024 * 1024

    public static func parse(_ raw: Any?) throws -> [BrowserUploadFile] {
        guard let list = raw as? [[String: Any]], !list.isEmpty, list.count <= maxFiles else {
            throw BrowserError.badArgs("upload 需要 1 到 \(maxFiles) 个文件")
        }
        var total: Int64 = 0
        let files = try list.map { item -> BrowserUploadFile in
            guard let path = item["path"] as? String, path.hasPrefix("/"), path.utf8.count <= 4096,
                  !path.unicodeScalars.contains(where: { CharacterSet.controlCharacters.contains($0) }),
                  let size = (item["size"] as? NSNumber)?.int64Value, size >= 0, size <= maxFileBytes else {
                throw BrowserError.badArgs("upload 的文件参数无效")
            }
            total += size
            let terminal = (item["terminal"] as? String).flatMap { $0.isEmpty ? nil : $0 }
            return BrowserUploadFile(path: path, name: cleanName(item["name"] as? String ?? URL(fileURLWithPath: path).lastPathComponent),
                                     size: size, terminal: terminal)
        }
        guard total <= maxTotalBytes else { throw BrowserError.badArgs("upload 一次最多 100 MiB") }
        return files
    }

    /// APFS takes 255 UTF-8 bytes per name; this leaves room for Finder's 「 2」.
    public static let maxNameBytes = 240

    /// A file name the Mac can create: no path separators or control
    /// characters, at most maxNameBytes. A long name loses the end of its
    /// stem, never its extension: the extension decides what a double-click
    /// does (BG109-01: `<long>.command.txt` must not become `….command`).
    public static func cleanName(_ raw: String) -> String {
        let scalars = raw.unicodeScalars.filter { !CharacterSet.controlCharacters.contains($0) && $0 != "/" && $0 != ":" }
        var name = String(String.UnicodeScalarView(scalars)).trimmingCharacters(in: .whitespaces)
        if name.isEmpty || name == "." || name == ".." { name = "file" }
        guard name.utf8.count > maxNameBytes else { return name }
        let ext = (name as NSString).pathExtension
        let tail = ext.isEmpty || ext.utf8.count > 32 ? "" : "." + ext
        var stem = String(name.dropLast(tail.count))
        while stem.utf8.count + tail.utf8.count > maxNameBytes { stem.removeLast() }
        return stem + tail
    }
}

/// Per-tab exclusivity for Agent `upload` commands. Prevents concurrent uploads
/// on the same tab from racing on file staging, chooser fulfillment, or
/// overwriting each other's armed file chooser.
public struct BrowserUploadReservations: Equatable, Sendable {
    public static let busyMessage = "这个标签已有正在进行的文件上传，请等待完成后重试"
    public static var busyError: BrowserError { BrowserError("failed", busyMessage) }

    public private(set) var byTab: [String: UUID] = [:]

    public init() {}

    public var tabs: Set<String> { Set(byTab.keys) }

    public func isReserved(_ tab: String) -> Bool { byTab[tab] != nil }

    /// Reserves `tab` for one Agent upload and returns its ownership token.
    /// Throws `busyError` when another upload already holds `tab`.
    public mutating func reserve(_ tab: String, token: UUID = UUID()) throws -> UUID {
        guard byTab[tab] == nil else { throw Self.busyError }
        byTab[tab] = token
        return token
    }

    /// Releases `tab` only when `token` matches the active reservation owner.
    @discardableResult
    public mutating func release(_ tab: String, token: UUID) -> Bool {
        guard byTab[tab] == token else { return false }
        byTab.removeValue(forKey: tab)
        return true
    }

    /// Unconditionally removes any reservation for `tab` during tab teardown.
    @discardableResult
    public mutating func forget(_ tab: String) -> Bool {
        byTab.removeValue(forKey: tab) != nil
    }

    public mutating func clearAll() {
        byTab.removeAll()
    }
}

/// One server `grantRequest` (api.md 2026-11-02): Agents waiting for the Mac
/// user to allow a workspace's browser on this connection. The same id comes
/// again when more Agents join the wait.
public struct BrowserGrantPrompt: Equatable, Identifiable, Sendable {
    public let id: String
    public let workspace: String
    public let workspaceName: String
    public let agents: [String]
    /// The workspace this connection currently allows, "" for none.
    public let current: String

    public init(id: String, workspace: String, workspaceName: String, agents: [String], current: String) {
        self.id = id; self.workspace = workspace; self.workspaceName = workspaceName
        self.agents = agents; self.current = current
    }

    public static func parse(_ object: [String: Any]) -> BrowserGrantPrompt? {
        guard (object["type"] as? String) == "grantRequest", let id = object["id"] as? String, !id.isEmpty, id.count <= 64,
              let workspace = object["workspace"] as? String, !workspace.isEmpty else { return nil }
        let list = (object["agents"] as? [[String: Any]] ?? []).compactMap { $0["label"] as? String }
        let name = (object["workspaceName"] as? String).flatMap { $0.isEmpty ? nil : $0 } ?? workspace
        return BrowserGrantPrompt(id: id, workspace: workspace, workspaceName: String(name.prefix(200)),
                                  agents: list.prefix(20).map { String($0.prefix(300)) },
                                  current: object["current"] as? String ?? "")
    }

    /// D66 修订: one answer covers every host and workspace.
    public static let globalTitle = "允许你所有主机上的 Agent 使用 Argo 浏览器（带你的登录状态）？"
    public static let globalDetail = "一次允许覆盖本地和所有远程（包括以后添加的），重连后不用再允许；在浏览器工具栏点「停止 Agent」一次撤销全部。休眠或切换用户时暂停，回来后自动恢复。"

    public var title: String { "Agent 请求使用 Argo 浏览器（「\(workspaceName)」）" }

    public var detail: String {
        var lines: [String] = []
        if agents.count == 1 { lines.append("请求方：\(agents[0])") }
        else if !agents.isEmpty { lines.append("请求方（\(agents.count) 个）：" + agents.joined(separator: "、")) }
        lines.append("允许你所有主机上的 Agent 使用 Argo 浏览器（带你的登录状态）。")
        lines.append(Self.globalDetail)
        return lines.joined(separator: "\n")
    }
}

/// Open prompts in arrival order; one per workspace (the server merges).
public struct BrowserGrantPrompts: Equatable {
    public private(set) var items: [BrowserGrantPrompt] = []
    public init() {}

    /// true when the prompt is new (not an update of an open one).
    @discardableResult
    public mutating func upsert(_ p: BrowserGrantPrompt) -> Bool {
        if let i = items.firstIndex(where: { $0.id == p.id }) { items[i] = p; return false }
        items.removeAll { $0.workspace == p.workspace }
        items.append(p)
        return true
    }

    @discardableResult
    public mutating func remove(id: String) -> BrowserGrantPrompt? {
        guard let i = items.firstIndex(where: { $0.id == id }) else { return nil }
        return items.remove(at: i)
    }

    public mutating func remove(workspace: String) {
        items.removeAll { $0.workspace == workspace }
    }

    public mutating func removeAll() -> [BrowserGrantPrompt] {
        defer { items = [] }
        return items
    }
}
