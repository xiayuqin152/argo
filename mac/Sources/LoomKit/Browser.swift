import Foundation

/// One browser tab as the server catalog and native page see it. The server is
/// the sole authority for id/ws/order/name/owner/active; the host reports page
/// state (url/title/loading/back/forward/takeover) only.
public struct BrowserTab: Codable, Equatable, Sendable {
    public var id: String
    public var ws: String
    public var order: Int
    public var url: String
    /// Page title reported by navigation.
    public var title: String
    /// User-visible saved name; wins over title in the tab label.
    public var name: String?
    public var favicon: String?
    /// "user", "agent:<run>", "terminal:<id>" or "session:<id>".
    public var owner: String
    public var context: String?
    public var group: String?
    public var active: Bool
    public var takeover: Bool
    /// The server refused an Agent write while the user held the tab (UD-04).
    /// Absent from older servers.
    public var agentWaiting: Bool?
    public var loading: Bool
    public var canGoBack: Bool
    public var canGoForward: Bool
    public var created: String?

    public init(id: String, ws: String = "", order: Int = 0, url: String, title: String = "",
                name: String? = nil, favicon: String? = nil, owner: String = "user",
                context: String? = nil, active: Bool = false, takeover: Bool = false,
                agentWaiting: Bool? = nil,
                loading: Bool = false, canGoBack: Bool = false, canGoForward: Bool = false,
                created: String? = nil, group: String? = nil) {
        self.id = id; self.ws = ws; self.order = order; self.url = url; self.title = title
        self.name = name; self.favicon = favicon; self.owner = owner; self.context = context
        self.active = active; self.takeover = takeover; self.agentWaiting = agentWaiting; self.loading = loading
        self.canGoBack = canGoBack; self.canGoForward = canGoForward; self.created = created
        self.group = group
    }

    public var isAgent: Bool { owner.hasPrefix("agent:") || owner.hasPrefix("terminal:") || owner.hasPrefix("session:") }
    public var run: String? { owner.hasPrefix("agent:") ? String(owner.dropFirst("agent:".count)) : nil }
    public var label: String {
        let n = name?.trimmingCharacters(in: .whitespacesAndNewlines) ?? ""
        if !n.isEmpty { return n }
        let t = title.trimmingCharacters(in: .whitespacesAndNewlines)
        if !t.isEmpty { return t }
        return URL(string: url)?.host ?? url
    }

    public func json() -> [String: Any] {
        var out: [String: Any] = [
            "id": id, "ws": ws, "order": order, "url": url, "title": title,
            "owner": owner, "active": active, "takeover": takeover, "loading": loading,
            "canGoBack": canGoBack, "canGoForward": canGoForward,
        ]
        if let name { out["name"] = name }
        if let favicon { out["favicon"] = favicon }
        if let context { out["context"] = context }
        if let group { out["group"] = group }
        if let created { out["created"] = created }
        if agentWaiting == true { out["agentWaiting"] = true }
        return out
    }
}

/// Full server catalog, shared across workspaces. Host never writes this from
/// UserDefaults or a local-only list; it applies server revisions in order.
public struct BrowserGroup: Codable, Sendable, Equatable {
    public var id: String
    public var ws: String
    public var session: String?
    public var terminal: String?
    public var name: String?
    public var current: String?

    public func json() -> [String: Any] {
        var out: [String: Any] = ["id": id, "ws": ws]
        if let session { out["session"] = session }
        if let terminal { out["terminal"] = terminal }
        if let name { out["name"] = name }
        if let current { out["current"] = current }
        return out
    }
}

public struct BrowserCatalog: Codable, Sendable, Equatable {
    public var revision: Int
    public var tabs: [BrowserTab]
    public var active: [String: String]
    public var current: [String: String]
    public var groups: [BrowserGroup]?

    public init(revision: Int = 0, tabs: [BrowserTab] = [], active: [String: String] = [:],
                current: [String: String] = [:], groups: [BrowserGroup]? = nil) {
        self.revision = revision; self.tabs = tabs; self.active = active; self.current = current
        self.groups = groups
    }

    public func tab(_ id: String) -> BrowserTab? { tabs.first { $0.id == id } }
    public func tabs(ws: String) -> [BrowserTab] { tabs.filter { $0.ws == ws }.sorted { $0.order < $1.order } }
    public func activeID(ws: String) -> String? { active[ws] }
    public func currentTab(ws: String, run: String?) -> String? {
        if let run { return current["\(ws)/run/\(run)"] }
        return current["\(ws)/user"]
    }
}

/// Page state fields the host may report. Server applies only these; page title
/// never overwrites the user-visible `name`.
public struct BrowserTabState: Codable, Sendable, Equatable {
    public var url: String
    public var title: String
    public var loading: Bool
    public var canGoBack: Bool
    public var canGoForward: Bool
    public var takeover: Bool
    public var seq: Int

    public init(url: String, title: String = "", loading: Bool = false,
                canGoBack: Bool = false, canGoForward: Bool = false,
                takeover: Bool = false, seq: Int = 1) {
        self.url = url; self.title = title; self.loading = loading
        self.canGoBack = canGoBack; self.canGoForward = canGoForward
        self.takeover = takeover; self.seq = seq
    }

    public var json: [String: Any] {
        ["url": url, "title": title, "loading": loading, "canGoBack": canGoBack,
         "canGoForward": canGoForward, "takeover": takeover, "seq": seq]
    }
}

/// One server command. The host rechecks epoch/grant/workspace/catalog revision
/// before every awaited continuation. `tabMeta` is present for Agent `open`
/// (preallocated, not committed until the host replies successfully).
public struct BrowserCommand {
    public var id: Int
    public var epoch: String
    public var grant: String
    public var workspace: String
    public var tab: String?
    public var op: String
    public var args: [String: Any]
    public var tabMeta: BrowserTab?
    public var caller: BrowserCaller
    public var catalogRevision: Int
    public var deadlineMs: Int

    public init(id: Int, epoch: String, grant: String, workspace: String, tab: String?,
                op: String, args: [String: Any], tabMeta: BrowserTab?, caller: BrowserCaller,
                catalogRevision: Int, deadlineMs: Int) {
        self.id = id; self.epoch = epoch; self.grant = grant; self.workspace = workspace
        self.tab = tab; self.op = op; self.args = args; self.tabMeta = tabMeta
        self.caller = caller; self.catalogRevision = catalogRevision; self.deadlineMs = deadlineMs
    }

    public static func parse(_ object: [String: Any]) -> BrowserCommand? {
        guard (object["type"] as? String) == "command",
              let id = integer(object["id"]), let epoch = object["epoch"] as? String,
              let grant = object["grant"] as? String, let workspace = object["workspace"] as? String,
              let op = object["op"] as? String else { return nil }
        let args = object["args"] as? [String: Any] ?? [:]
        let caller = BrowserCaller.parse(object["caller"])
        let meta = (object["tabMeta"] as? [String: Any]).flatMap { decodeObject(BrowserTab.self, $0) }
        return BrowserCommand(id: id, epoch: epoch, grant: grant, workspace: workspace,
                              tab: object["tab"] as? String, op: op, args: args, tabMeta: meta,
                              caller: caller, catalogRevision: integer(object["catalogRevision"]) ?? 0,
                              deadlineMs: integer(object["deadlineMs"]) ?? 30_000)
    }

    public var owner: String {
        if caller.user { return "user" }
        return tabMeta?.owner ?? caller.run.map { "agent:\($0)" } ?? caller.terminal.map { "terminal:\($0)" } ?? "user"
    }
    public func string(_ key: String) -> String? { args[key] as? String }
    public func number(_ key: String) -> Double? {
        if let n = args[key] as? NSNumber, !(args[key] is Bool) { return n.doubleValue }
        if let s = args[key] as? String { return Double(s) }
        return nil
    }
    public func bool(_ key: String) -> Bool { (args[key] as? Bool) ?? false }
}

public struct BrowserCaller: Codable, Sendable, Equatable {
    public var run: String?
    public var terminal: String?
    public var user: Bool
    public init(run: String? = nil, terminal: String? = nil, user: Bool = false) {
        self.run = run; self.terminal = terminal; self.user = user
    }
    static func parse(_ raw: Any?) -> BrowserCaller {
        guard let object = raw as? [String: Any] else { return BrowserCaller() }
        return BrowserCaller(run: object["run"] as? String, terminal: object["terminal"] as? String,
                             user: (object["user"] as? Bool) ?? false)
    }
}

/// Native local grant, validated against the server ack. Expiry uses monotonic
/// uptime, never a wall-clock comparison.
public struct BrowserGrant: Equatable, Sendable {
    public var epoch: String
    public var token: String
    public var workspace: String
    public var expiresAtUptime: UInt64
    public init(epoch: String, token: String, workspace: String, expiresAtUptime: UInt64) {
        self.epoch = epoch; self.token = token; self.workspace = workspace
        self.expiresAtUptime = expiresAtUptime
    }
    public func isActive(epoch: String, workspace: String, now: UInt64) -> Bool {
        self.epoch == epoch && covers(workspace) && now < expiresAtUptime
    }
}

/// Why a parked page is temporarily un-hidden (perf_audit M1). Every Agent
/// command that may render — snapshot, screenshot, trusted input — holds one;
/// the pages stay visible to WebKit for the command and hidden again after it.
/// The view is parked below Argo's own page throughout, so the user never sees
/// it (OR-016's error overlay is drawn by the page above it).
public struct BrowserRenderReveal: Equatable, Sendable {
    public private(set) var holds = 0
    public init() {}
    public mutating func begin() { holds += 1 }
    public mutating func end() { if holds > 0 { holds -= 1 } }
    public var active: Bool { holds > 0 }
}

public struct BrowserError: Error, Equatable {
    public var code: String
    public var message: String
    public init(_ code: String, _ message: String) { self.code = code; self.message = message }
    public static let takenOver = BrowserError("takeover", "用户已接管这个标签")
    public static let controlRequired = BrowserError("control_required", "没有 Agent 操作授权")
    public static let controlRevoked = BrowserError("control_revoked", "Agent 操作授权已撤销")
    public static let hostNotReady = BrowserError("host_not_ready", "本地浏览器尚未就绪")
    public static let catalogStale = BrowserError("catalog_stale", "本地目录版本落后，已请求重同步")
    public static let unsupported = BrowserError("unsupported", "本地 WKWebView 不支持这个操作")
    public static let cancelled = BrowserError("cancelled", "命令已取消")
    public static func badArgs(_ text: String) -> BrowserError { BrowserError("usage", text) }
}

public enum BrowserFrames {
    public static func result(_ id: Int, epoch: String, result: Any) -> [String: Any] {
        ["type": "reply", "id": id, "epoch": epoch, "ok": true, "result": result]
    }
    public static func error(_ id: Int, epoch: String, _ error: BrowserError) -> [String: Any] {
        ["type": "reply", "id": id, "epoch": epoch, "ok": false, "error": error.message, "code": error.code]
    }
    public static func tabs(_ tabs: [BrowserTab], ws: String, revision: Int, active: String?) -> [String: Any] {
        var out: [String: Any] = ["type": "tabs", "ws": ws, "revision": revision,
                                  "tabs": tabs.map { $0.json() }]
        out["active"] = active as Any? ?? NSNull()
        return out
    }
    public static func takeover(tab: String, active: Bool, ws: String = "") -> [String: Any] {
        var out: [String: Any] = ["type": "takeover", "tab": tab, "active": active]
        if !ws.isEmpty { out["ws"] = ws }
        return out
    }
    /// The shell took the keyboard back from a native view that went out of sight; the
    /// page puts DOM focus where typing makes sense (`window.loom.browser`).
    public static func focusReturn(tab: String) -> [String: Any] {
        ["type": "focusReturn", "tab": tab]
    }
    /// One answer to a browser `find` op. WKWebView.find reports only whether
    /// there is a match (never a count or index); `unavailable` says the page
    /// view was covered by an Argo popup, so the find could not run.
    public static func find(tab: String, ws: String, query: String, found: Bool,
                            unavailable: Bool = false) -> [String: Any] {
        ["type": "find", "tab": tab, "ws": ws, "query": query,
         "found": found, "unavailable": unavailable]
    }

    /// A new main-frame document committed (same URL or not): the find bar's
    /// old verdict no longer describes the page.
    public static func findReset(tab: String, ws: String) -> [String: Any] {
        ["type": "findReset", "tab": tab, "ws": ws]
    }
    /// A page could not be loaded (OR-016): the pane shows `message` over the
    /// page area with a retry button. A nil message means a new document
    /// committed, so the pane goes back to the live page.
    public static func loadError(tab: String, ws: String, url: String, message: String?) -> [String: Any] {
        var out: [String: Any] = ["type": "loadError", "tab": tab, "ws": ws, "url": url]
        if let message { out["message"] = message } else { out["message"] = NSNull() }
        return out
    }
    public static func activity(run: String, tab: String, op: String, at: String, ws: String = "") -> [String: Any] {
        var out: [String: Any] = ["type": "activity", "run": run, "tab": tab, "op": op, "at": at]
        if !ws.isEmpty { out["ws"] = ws }
        return out
    }
    public static func encode(_ object: [String: Any]) -> String? {
        guard JSONSerialization.isValidJSONObject(object),
              let data = try? JSONSerialization.data(withJSONObject: object) else { return nil }
        return String(decoding: data, as: UTF8.self)
    }
    public static func decode(_ text: String) -> [String: Any]? {
        (try? JSONSerialization.jsonObject(with: Data(text.utf8))) as? [String: Any]
    }
    public static let maxScreenshot = 8 * 1024 * 1024
    public static let maxMessage = 16 * 1024 * 1024
    public static func isoNow() -> String {
        ISO8601DateFormatter().string(from: Date())
    }
}

/// Public WK-command arg keys retained from the historical 22-op control method.
public struct BrowserRequest {
    public var id: Any
    public var op: String
    public var tab: String?
    public var run: String?
    public var args: [String: Any]
    public static let ops: Set<String> = [
        "history", "ask-user", "tabs", "open", "goto", "back", "forward", "reload", "stop", "close", "use",
        "snapshot", "find", "locate", "click", "hover", "fill", "select", "type", "press", "scroll",
        "wait", "screenshot", "pdf", "eval", "text", "console", "network", "dialog", "upload", "drag", "batch",
    ]
    public static let argKeys: [String: [String]] = [
        "history": ["limit"], "ask-user": ["message", "timeout", "untilUrl", "point"], "open": ["url", "owner", "timeout"], "goto": ["url", "snapshot", "diff", "timeout"], "back": ["snapshot", "diff", "timeout"],
        "forward": ["snapshot", "diff", "timeout"], "reload": ["hard", "snapshot", "diff", "timeout"],
        "snapshot": ["interactive", "diff", "viewport", "max", "root", "timeout"],
        "find": ["role", "name", "text", "label", "placeholder", "testId", "exact", "limit", "root", "frame", "scroll", "scrollSteps", "timeout"],
        "locate": ["target", "state", "timeout"],
        "click": ["ref", "x", "y", "button", "clickCount", "timeout", "snapshot", "diff"],
        "hover": ["ref", "x", "y", "timeout", "snapshot", "diff"],
        "fill": ["ref", "text", "timeout", "snapshot", "diff"], "select": ["ref", "value", "values", "timeout", "snapshot", "diff"],
        "type": ["text", "timeout", "snapshot", "diff"], "press": ["key", "ref", "timeout", "snapshot", "diff"],
        "scroll": ["ref", "dx", "dy", "timeout", "snapshot", "diff"], "wait": ["ms", "text", "url", "load", "timeout"],
        "screenshot": ["full", "annotate", "ref", "selector", "clip", "dpr", "padding", "waitIdle", "copy", "width", "height", "hideSelectors", "scrollSelector", "timeout"],
        "pdf": ["paper", "landscape", "timeout"], "eval": ["script", "timeout"], "text": [], "close": [],
        "console": ["errors", "since", "limit"], "network": ["failed", "filter", "since", "limit"],
        "dialog": ["action", "text", "snapshot", "diff"], "upload": ["ref", "files", "timeout", "snapshot", "diff"],
        "drag": ["ref", "to", "offset", "by", "timeout", "snapshot", "diff"],
    ]
    public static let mutating: Set<String> = [
        "ask-user", "goto", "back", "forward", "reload", "stop", "close", "click", "hover", "fill",
        "select", "type", "press", "scroll", "eval", "dialog", "upload", "drag",
    ]
    public static func mutates(_ op: String, args: [String: Any]) -> Bool {
        mutating.contains(op) || (op == "find" && args["scroll"] as? Bool == true)
    }
    public var mutates: Bool { Self.mutates(op, args: args) }
    public init(id: Any, op: String, tab: String? = nil, run: String? = nil, args: [String: Any] = [:]) {
        self.id = id; self.op = op; self.tab = tab; self.run = run; self.args = args
    }
    public var owner: String { run.map { "agent:\($0)" } ?? "user" }
    /// The broker validates navigation timeout as 1..585000 milliseconds.
    public var navigationTimeout: TimeInterval { (number("timeout") ?? 15_000) / 1_000 }
    public func string(_ key: String) -> String? { args[key] as? String }
    public func number(_ key: String) -> Double? {
        if let n = args[key] as? NSNumber, !(args[key] is Bool) { return n.doubleValue }
        if let s = args[key] as? String { return Double(s) }
        return nil
    }
    public func bool(_ key: String) -> Bool { (args[key] as? Bool) ?? false }
}

/// Per-IPC timeout budget for WebKit calls inside one browser command.
/// The default cap is 15 s, lifted by an explicit `args.timeout` (milliseconds)
/// or by a generous remaining command deadline, never past 600 s.
public enum BrowserCallBudget {
    public static let defaultCap: TimeInterval = 15
    public static let maximum: TimeInterval = 600

    public static func timeout(
        cap: TimeInterval = defaultCap,
        requestedMilliseconds: Double?,
        remainingSeconds: TimeInterval?
    ) -> TimeInterval {
        let requested = requestedMilliseconds.flatMap { $0.isFinite ? max(0, $0) / 1_000 : nil } ?? 0
        let generous = (remainingSeconds ?? 0) > cap
        guard requested > 0 || generous else {
            guard let remainingSeconds else { return cap }
            return min(cap, max(0, remainingSeconds))
        }
        let budget = remainingSeconds ?? max(cap, requested)
        return min(maximum, max(0, budget))
    }
}

/// Where a click target points: a snapshot ref or viewport coordinates.
public enum BrowserTarget: Equatable {
    case ref(String)
    case point(Double, Double)
    public static func parse(_ text: String) -> BrowserTarget? {
        let t = text.trimmingCharacters(in: .whitespaces)
        let parts = t.split(separator: ",", omittingEmptySubsequences: false)
        if parts.count == 2, let x = Double(parts[0].trimmingCharacters(in: .whitespaces)),
           let y = Double(parts[1].trimmingCharacters(in: .whitespaces)), x.isFinite, y.isFinite, x >= 0, y >= 0 {
            return .point(x, y)
        }
        var ref = t
        if ref.hasPrefix("@") { ref.removeFirst() } else if ref.hasPrefix("ref=") { ref.removeFirst(4) }
        guard ref.range(of: #"^(f[0-9]+)?e[0-9]+$"#, options: .regularExpression) != nil else { return nil }
        return .ref(ref)
    }
    public static func from(_ request: BrowserRequest) -> BrowserTarget? {
        if let s = request.string("ref") ?? request.string("target") { return parse(s) }
        if let x = request.number("x"), let y = request.number("y"), x.isFinite, y.isFinite, x >= 0, y >= 0 {
            return .point(x, y)
        }
        return nil
    }
    public static func from(_ command: BrowserCommand) -> BrowserTarget? {
        if let s = command.string("ref") ?? command.string("target") { return parse(s) }
        if let x = command.number("x"), let y = command.number("y"), x.isFinite, y.isFinite, x >= 0, y >= 0 {
            return .point(x, y)
        }
        return nil
    }
}

// MARK: URL / key / link / UA

public enum BrowserURL {
    public static func check(_ raw: String) -> URL? {
        let text = raw.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !text.isEmpty, text.count <= 8192 else { return nil }
        if text == "about:blank" { return URL(string: text) }
        if let url = URL(string: text), let scheme = url.scheme?.lowercased() {
            if ["http", "https"].contains(scheme) { return url.host?.isEmpty == false ? url : nil }
            let rest = text.dropFirst(scheme.count + 1)
            if rest.hasPrefix("//") || !(rest.first?.isNumber ?? false) { return nil }
        }
        guard !text.contains(" "), text.contains(".") || text.hasPrefix("localhost") || text.hasPrefix("127.") || text.hasPrefix("[") else { return nil }
        let local = text.hasPrefix("localhost") || text.hasPrefix("127.") || text.hasPrefix("[::1]")
        guard let url = URL(string: (local ? "http://" : "https://") + text), url.host?.isEmpty == false else { return nil }
        return url
    }
}

public struct KeyModifiers: OptionSet, Sendable, Hashable {
    public let rawValue: Int
    public init(rawValue: Int) { self.rawValue = rawValue }
    public static let shift = KeyModifiers(rawValue: 1)
    public static let control = KeyModifiers(rawValue: 2)
    public static let option = KeyModifiers(rawValue: 4)
    public static let command = KeyModifiers(rawValue: 8)
}

public struct KeyChord: Equatable, Sendable {
    public var keyCode: UInt16
    public var characters: String
    public var charactersIgnoringModifiers: String
    public var modifiers: KeyModifiers

    static let letters: [Character: UInt16] = [
        "a": 0, "s": 1, "d": 2, "f": 3, "h": 4, "g": 5, "z": 6, "x": 7, "c": 8, "v": 9, "b": 11, "q": 12,
        "w": 13, "e": 14, "r": 15, "y": 16, "t": 17, "1": 18, "2": 19, "3": 20, "4": 21, "6": 22, "5": 23,
        "=": 24, "9": 25, "7": 26, "-": 27, "8": 28, "0": 29, "]": 30, "o": 31, "u": 32, "[": 33, "i": 34,
        "p": 35, "l": 37, "j": 38, "'": 39, "k": 40, ";": 41, "\\": 42, ",": 43, "/": 44, "n": 45, "m": 46,
        ".": 47, "`": 50,
    ]
    static let shifted: [Character: Character] = [
        "!": "1", "@": "2", "#": "3", "$": "4", "%": "5", "^": "6", "&": "7", "*": "8", "(": "9", ")": "0",
        "_": "-", "+": "=", "{": "[", "}": "]", "|": "\\", ":": ";", "\"": "'", "<": ",", ">": ".", "?": "/", "~": "`",
    ]
    static let named: [String: (UInt16, String)] = [
        "enter": (36, "\r"), "return": (36, "\r"), "tab": (48, "\t"), "space": (49, " "),
        "backspace": (51, "\u{7f}"), "escape": (53, "\u{1b}"), "esc": (53, "\u{1b}"),
        "delete": (117, "\u{F728}"), "arrowup": (126, "\u{F700}"), "arrowdown": (125, "\u{F701}"),
        "arrowleft": (123, "\u{F702}"), "arrowright": (124, "\u{F703}"), "home": (115, "\u{F729}"),
        "end": (119, "\u{F72B}"), "pageup": (116, "\u{F72C}"), "pagedown": (121, "\u{F72D}"),
        "f1": (122, "\u{F704}"), "f2": (120, "\u{F705}"), "f3": (99, "\u{F706}"), "f4": (118, "\u{F707}"),
        "f5": (96, "\u{F708}"), "f6": (97, "\u{F709}"), "f7": (98, "\u{F70A}"), "f8": (100, "\u{F70B}"),
        "f9": (101, "\u{F70C}"), "f10": (109, "\u{F70D}"), "f11": (103, "\u{F70E}"), "f12": (111, "\u{F70F}"),
    ]
    public static func parse(_ text: String) -> KeyChord? {
        let parts: [String]
        if text == "+" { parts = ["+"] }
        else if text.hasSuffix("++") { parts = text.dropLast(2).split(separator: "+", omittingEmptySubsequences: false).map(String.init) + ["+"] }
        else { parts = text.split(separator: "+", omittingEmptySubsequences: false).map(String.init) }
        guard let keyName = parts.last, !keyName.isEmpty else { return nil }
        var mods: KeyModifiers = []
        for m in parts.dropLast() {
            switch m.lowercased() {
            case "shift": mods.insert(.shift)
            case "control", "ctrl": mods.insert(.control)
            case "alt", "option": mods.insert(.option)
            case "meta", "command", "cmd": mods.insert(.command)
            default: return nil
            }
        }
        if let (code, ch) = named[keyName.lowercased()] {
            return KeyChord(keyCode: code, characters: ch, charactersIgnoringModifiers: ch, modifiers: mods)
        }
        guard keyName.count == 1, let c = keyName.first else { return nil }
        let lower = Character(c.lowercased())
        if let code = letters[lower] {
            var m = mods
            if c.isUppercase { m.insert(.shift) }
            let shift = m.contains(.shift)
            let typed = mods.contains(.control) ? controlCharacter(lower) : (shift ? String(c).uppercased() : String(lower))
            return KeyChord(keyCode: code, characters: typed,
                            charactersIgnoringModifiers: shift ? String(c).uppercased() : String(lower), modifiers: m)
        }
        if let base = shifted[c], let code = letters[base] {
            return KeyChord(keyCode: code, characters: String(c), charactersIgnoringModifiers: String(c),
                            modifiers: mods.union(.shift))
        }
        return nil
    }
    private static func controlCharacter(_ c: Character) -> String {
        guard let a = c.asciiValue, (97...122).contains(a) else { return String(c) }
        return String(UnicodeScalar(a - 96))
    }
    public static func typeable(_ c: Character) -> KeyChord? {
        if c == "\n" { return parse("Enter") }
        if c == " " { return parse("Space") }
        guard c.isASCII, let a = c.asciiValue, (33...126).contains(a) else { return nil }
        return parse(String(c))
    }
}

public enum LinkTarget: Equatable { case loom, system, none }
public enum LinkRule {
    public static func target(command: Bool, control: Bool = false, option: Bool, swap: Bool = false) -> LinkTarget {
        guard command || control else { return .none }
        let external = option
        return (external != swap) ? .system : .loom
    }
}

public enum SafariUA {
    public static func userAgent(osMajor: Int, osMinor: Int) -> String {
        let safariMajor = osMajor >= 26 ? osMajor : osMajor + 3
        return "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/\(safariMajor).\(max(0, osMinor)) Safari/605.1.15"
    }
}

private func integer(_ value: Any?) -> Int? {
    if let s = value as? String { return Int(s) }
    return MacCapJSON.int(value)
}
private func decodeObject<T: Decodable>(_ type: T.Type, _ object: [String: Any]) -> T? {
    guard let data = try? JSONSerialization.data(withJSONObject: object) else { return nil }
    return try? JSONDecoder().decode(type, from: data)
}
