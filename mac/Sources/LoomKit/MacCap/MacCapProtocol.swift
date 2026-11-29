import Foundation

// The Mac host protocol (api.md v1.13, carried by the v1.14 gateway's http
// stream to loomd's local port):
//
//   ws://127.0.0.1:<local port>/api/mac/host
//   Authorization: Bearer <token>, Origin: http://127.0.0.1:<local port>
//
// The contract is internal/mac/PROTOCOL.md (loomd side).
// loomd → shell, one request per text frame:
//   {"id": 7, "op": "click", "args": {...}, "caller": {"run": "r1", "terminal": "t2"}}
//   {"type": "cancel", "id": 7} — the caller gave up; abort the call.
//   {"type": "replaced"} — another Mac took over; do not reconnect.
// shell → loomd, one reply per request:
//   {"id": 7, "result": {...}, "effect": "L1"}
//   {"id": 7, "error": "<中文>", "code": "<code>", "effect"?: "L2", "escalation"?: "L3"}
//   effect/escalation are level names only (loomd refuses anything but
//   ≤ 32 of [A-Za-z0-9:._-]); `via`, `note` and the escalation's reason
//   stay in the audit log and the error text.
// shell → loomd events (no id), forwarded to the pages:
//   {"type": "status", "state": State, "ops"?: [...]}          on connect and every change
//   {"type": "macActivity", "run", "terminal", "op", "target", "at"} each call
//   State      = {"enabled", "grants": {cap: grant}, "fileRoots", "activity": "idle"|"working"|"foreground",
//                 "permissions": {"accessibility", "screenRecording"}}

/// Error codes in replies. loomd maps `usage` to exit status 2, everything else to 1.
public enum MacCapCode: String, Sendable, CaseIterable {
    case usage           // bad arguments or unknown op
    case unavailable     // a channel is opening/restoring (exit status 3)
    case disabled = "off" // the master switch is off for this host (exit status 3)
    case denied          // the user refused, the card timed out, or a forced exclusion
    case escalation      // needs the foreground (L3); retry with allowForeground
    case secureInput     = "secure_input" // a password field has focus; never typed into
    case permission      // macOS Accessibility / Screen Recording not granted
    case notFound        = "not_found"
    case tooLarge        = "too_large"
    case aborted         // the user moved the mouse or typed during L3, or switched it all off
    case timeout
    case failed
    case clipboardOff = "clipboard_off" // internal browser screenshot copy adapter
}

public struct MacCapError: Error, Equatable, Sendable {
    public let code: MacCapCode
    public let message: String
    public var escalation: MacCapEscalation?

    public init(_ code: MacCapCode, _ message: String, escalation: MacCapEscalation? = nil) {
        self.code = code
        self.message = message
        self.escalation = escalation
    }

    public static func usage(_ message: String) -> MacCapError { MacCapError(.usage, message) }
}

/// The non-disturbing execution levels of api.md v1.13.
public enum MacCapLevel: String, Sendable, Comparable {
    case l0 = "L0", l1 = "L1", l2 = "L2", l3 = "L3"

    public static func < (a: MacCapLevel, b: MacCapLevel) -> Bool { a.rawValue < b.rawValue }
}

public struct MacCapEffect: Equatable, Sendable {
    public var level: MacCapLevel
    public var via: String
    public var note: String?

    public init(_ level: MacCapLevel, _ via: String, note: String? = nil) {
        self.level = level
        self.via = via
        self.note = note
    }

    public var json: [String: Any] {
        var out: [String: Any] = ["level": level.rawValue, "via": via]
        if let note { out["note"] = note }
        return out
    }
}

public struct MacCapEscalation: Equatable, Sendable {
    public var reason: String
    public var seconds: Int

    public init(reason: String, seconds: Int) {
        self.reason = reason
        self.seconds = seconds
    }

    public var json: [String: Any] { ["level": MacCapLevel.l3.rawValue, "reason": reason, "seconds": seconds] }
}

/// One op the shell accepts. Anything else is refused with `usage`.
public struct MacCapOp: Sendable {
    public let name: String
    /// nil for `status`, which answers even while the switch is off.
    public let capability: MacCapability?

    public static let all: [MacCapOp] = [
        MacCapOp(name: "status", capability: nil),
        MacCapOp(name: "device.status", capability: .phone),
        MacCapOp(name: "run", capability: .tools),
        MacCapOp(name: "device.pair-record", capability: .phone),
        MacCapOp(name: "apps", capability: .control),
        MacCapOp(name: "windows", capability: .control),
        MacCapOp(name: "tree", capability: .control),
        MacCapOp(name: "screenshot", capability: .control),
        MacCapOp(name: "click", capability: .control),
        MacCapOp(name: "press", capability: .control),
        MacCapOp(name: "setvalue", capability: .control),
        MacCapOp(name: "type", capability: .control),
        MacCapOp(name: "key", capability: .control),
        // open's capability depends on what is opened (url/app/path); see MacCapOpen.
        MacCapOp(name: "open", capability: .browser),
        MacCapOp(name: "fs.ls", capability: .files),
        MacCapOp(name: "fs.stat", capability: .files),
        MacCapOp(name: "fs.read", capability: .files),
        MacCapOp(name: "fs.write", capability: .files),
        MacCapOp(name: "fs.find", capability: .files),
        MacCapOp(name: "clip.get", capability: .clipboard),
        MacCapOp(name: "clip.set", capability: .clipboard),
        MacCapOp(name: "notify", capability: .notify),
        MacCapOp(name: "phone.doctor", capability: .phone),
        MacCapOp(name: "phone.start", capability: .phone),
        MacCapOp(name: "simulator.devices", capability: .phone),
        MacCapOp(name: "simulator.status", capability: .phone),
        MacCapOp(name: "simulator.connect", capability: .phone),
        MacCapOp(name: "simulator.disconnect", capability: .phone),
        MacCapOp(name: "simulator.screenshot", capability: .phone),
        MacCapOp(name: "simulator.input", capability: .phone),
        MacCapOp(name: "simulator.install", capability: .phone),
        MacCapOp(name: "simulator.launch", capability: .phone),
        MacCapOp(name: "channel.open", capability: .channels),
        MacCapOp(name: "channel.close", capability: .channels),
    ]

    public static func named(_ name: String) -> MacCapOp? { all.first { $0.name == name } }
    /// Host advertisement includes one internal browser adapter. Public CLI
    /// lookup (`named`/`all`) deliberately excludes it.
    public static var hostNames: [String] { all.map(\.name) + [BrowserScreenshotCopy.op] }
    static let browserCopy = MacCapOp(name: BrowserScreenshotCopy.op, capability: .clipboard)
}

public struct MacCapParseError: Error {
    /// The request id when one could be read, so the reply can be addressed.
    public let id: Int?
    public let error: MacCapError
}

/// A request from loomd, already shape-checked.
public struct MacCapRequest: @unchecked Sendable {
    public let id: Int
    public let op: MacCapOp
    /// `agent:<run>` callers have a run; a CLI typed in a plain shell has none.
    public let run: String?
    public let terminal: String?
    public let args: [String: Any]

    public init(id: Int, op: MacCapOp, run: String?, terminal: String?, args: [String: Any]) {
        self.id = id
        self.op = op
        self.run = run
        self.terminal = terminal
        self.args = args
    }

    public var caller: String { run.map { "agent:\($0)" } ?? "cli" }

    /// Who a card's 「本次会话允许」 is for (SEC-L2): the run, else the
    /// terminal, else a plain CLI call.
    public var grantee: String {
        if let run, !run.isEmpty { return "run:" + run }
        if let terminal, !terminal.isEmpty { return "terminal:" + terminal }
        return "cli"
    }

    /// Parses a request frame. Returns the id (when one could be read) with
    /// the error so the reply can still be addressed.
    public static func parse(_ object: [String: Any], allowBrowserCopy: Bool = false) -> Result<MacCapRequest, MacCapParseError> {
        guard let id = MacCapJSON.int(object["id"]) else { return .failure(MacCapParseError(id: nil, error: .usage("请求缺少整数 id"))) }
        guard let name = object["op"] as? String else { return .failure(MacCapParseError(id: id, error: .usage("请求缺少操作类型"))) }
        guard let op = MacCapOp.named(name) ?? (allowBrowserCopy && name == BrowserScreenshotCopy.op ? MacCapOp.browserCopy : nil) else { return .failure(MacCapParseError(id: id, error: .usage("不支持的 Mac 命令：\(name)"))) }
        let args: [String: Any]
        switch object["args"] {
        case nil, is NSNull: args = [:]
        case let dict as [String: Any]: args = dict
        default: return .failure(MacCapParseError(id: id, error: .usage("args 必须是对象")))
        }
        // loomd sends {caller: {run, terminal}}; top-level keys are accepted too.
        let caller = object["caller"] as? [String: Any] ?? object
        let run = (caller["run"] as? String).flatMap { $0.isEmpty ? nil : String($0.prefix(128)) }
        let terminal = (caller["terminal"] as? String).flatMap { $0.isEmpty ? nil : String($0.prefix(128)) }
        return .success(MacCapRequest(id: id, op: op, run: run, terminal: terminal, args: args))
    }

    // MARK: Typed argument access

    public func string(_ key: String) -> String? { args[key] as? String }

    public func requiredString(_ key: String) throws -> String {
        guard let value = string(key), !value.isEmpty else { throw MacCapError.usage("缺少参数 \(key)") }
        return value
    }

    public func bool(_ key: String) -> Bool { MacCapJSON.bool(args[key]) ?? false }

    public func int(_ key: String) -> Int? { MacCapJSON.int(args[key]) }

    public func double(_ key: String) -> Double? { MacCapJSON.double(args[key]) }
}

/// Encoding and number handling that behave the same on Darwin and Linux Foundation.
public enum MacCapJSON {
    public static func decode(_ text: String) -> [String: Any]? {
        guard let data = text.data(using: .utf8), data.count <= MacCapLimits.maxFrame,
              let object = try? JSONSerialization.jsonObject(with: data) as? [String: Any] else { return nil }
        return object
    }

    public static func encode(_ object: [String: Any]) -> String? {
        guard JSONSerialization.isValidJSONObject(object),
              let data = try? JSONSerialization.data(withJSONObject: object, options: [.sortedKeys]) else { return nil }
        return String(decoding: data, as: UTF8.self)
    }

    public static func int(_ value: Any?) -> Int? {
        guard let value, !isBoolean(value) else { return nil }
        if let v = value as? Int { return v }
        if let v = value as? Double, v.rounded() == v, abs(v) < 1e15 { return Int(v) }
        return nil
    }

    public static func double(_ value: Any?) -> Double? {
        guard let value, !isBoolean(value) else { return nil }
        if let v = value as? Double, v.isFinite { return v }
        if let v = int(value) { return Double(v) }
        return nil
    }

    /// Only a JSON true/false; 0 and 1 are not booleans.
    public static func bool(_ value: Any?) -> Bool? {
        guard let value, isBoolean(value) else { return nil }
        return value as? Bool
    }

    /// JSON booleans arrive as __NSCFBoolean on both Darwin and Linux
    /// Foundation, and NSNumber(1) also casts to Bool, so check the type.
    static func isBoolean(_ value: Any) -> Bool {
        if type(of: value) == Bool.self { return true }
        guard let number = value as? NSNumber else { return false }
        #if canImport(Darwin)
        return CFGetTypeID(number) == CFBooleanGetTypeID()
        #else
        return String(describing: type(of: number)) == "__NSCFBoolean"
        #endif
    }

    public static func result(_ id: Int, _ value: [String: Any], effect: MacCapEffect) -> [String: Any] {
        ["id": id, "result": value, "effect": effect.level.rawValue]
    }

    public static func error(_ id: Int?, _ error: MacCapError, effect: MacCapEffect? = nil) -> [String: Any] {
        var message = error.message
        if let escalation = error.escalation, !escalation.reason.isEmpty, !message.contains(escalation.reason) {
            message += "（\(escalation.reason)）"
        }
        var out: [String: Any] = ["error": message, "code": error.code.rawValue]
        if let id { out["id"] = id }
        if let effect { out["effect"] = effect.level.rawValue }
        if error.escalation != nil { out["escalation"] = MacCapLevel.l3.rawValue }
        return out
    }
}

public enum MacCapLimits {
    /// One WebSocket frame either way (an 8 MiB file or PNG as base64 fits).
    public static let maxFrame = 16 << 20
    public static let maxFileRead = 8 << 20
    /// Whole-file and per-request write bounds match loomd's public contract.
    public static let maxFileWrite = 32 << 20
    public static let maxFileChunk = 4 << 20
    /// A connection keeps a bounded number of partial uploads; abandoned ones
    /// are removed by a later chunk/upload or by disconnect.
    public static let maxUploads = 4
    public static let uploadIdleTimeout: TimeInterval = 120
    public static let maxPNG = 8 << 20
    public static let maxClipboard = 1 << 20
    public static let maxText = 4096
    public static let maxListEntries = 2000
    public static let maxFindResults = 1000
    public static let maxFindDepth = 12
    public static let maxFindVisited = 50_000
    /// An ask card that gets no answer is a refusal.
    public static let askTimeout: TimeInterval = 60
    /// The longest foreground job the card offers to wait for.
    public static let maxForegroundSeconds = 60
}
