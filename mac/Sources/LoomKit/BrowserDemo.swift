import Foundation

/// In-memory user recording. The page sends semantic facts, never CSS or
/// file paths; selectors use the element picker's existing formatter.
@MainActor
public final class BrowserDemo {
    public let id: String
    public let tab: String
    public let ws: String
    public let url: String
    public private(set) var steps: [[String: Any]] = []
    public private(set) var lastURL: String
    private var lastEdit: String?
    private var lastEditIndex: Int?
    private var lastClickIndex: Int?
    private var lastClick: String?
    private var fileNumber = 0
    private var stepSizes: [Int] = []
    private var bytes = 0
    /// FT127-01: the step stored last (a merged fill or dblclick replaces an
    /// earlier index) and a counter of stores, for the page's live list.
    public private(set) var lastIndex: Int?
    public private(set) var revision = 0

    private func store(_ step: [String: Any], at index: Int? = nil) throws {
        let size = try JSONSerialization.data(withJSONObject: step).count + 2
        let total = bytes - (index.map { stepSizes[$0] } ?? 0) + size
        guard total <= 2 * 1024 * 1024 - 4096 else { throw BrowserError("too_large", "演示已达 2 MiB，录制已停止") }
        if let index { steps[index] = step; stepSizes[index] = size }
        else { steps.append(step); stepSizes.append(size) }
        bytes = total
        lastIndex = index ?? steps.count - 1
        revision += 1
    }

    public init(id: String = UUID().uuidString, tab: String, ws: String, url: String) {
        self.id = id; self.tab = tab; self.ws = ws
        self.url = BrowserRedact.url(url); lastURL = self.url
    }

    public static func target(_ raw: [String: Any]) throws -> [String: Any] {
        guard let facts = raw["selectorPath"], JSONSerialization.isValidJSONObject(facts),
              let data = try? JSONSerialization.data(withJSONObject: facts),
              let path = try? JSONDecoder().decode([BrowserDesignSelectorStep].self, from: data), !path.isEmpty,
              let framePath = raw["framePath"] as? [Int], framePath.count <= 64, framePath.allSatisfy({ $0 >= 0 }) else {
            throw BrowserError.badArgs("演示元素缺少选择器或 frame 路径")
        }
        return ["role": String((raw["role"] as? String ?? "").prefix(40)),
                "name": raw["name"] as? String ?? "",
                "testId": raw["testId"] as? String ?? "",
                "css": BrowserDesignSelector.format(path), "framePath": framePath,
                "frameURL": BrowserRedact.url(raw["frameURL"] as? String ?? "")]
    }

    public func append(_ raw: [String: Any], token: String) throws {
        guard let action = raw["action"] as? String,
              ["click", "dblclick", "contextmenu", "fill", "select", "check", "press", "upload", "drag", "wait", "navigate", "popup", "command"].contains(action) else {
            throw BrowserError.badArgs("不支持的演示步骤")
        }
        var step: [String: Any] = ["action": action]
        for key in ["target", "to"] {
            if let t = raw[key] as? [String: Any] { step[key] = try Self.target(t) }
        }
        if !["navigate", "popup", "command"].contains(action), step["target"] == nil { throw BrowserError.badArgs("演示步骤缺少目标") }
        if action == "drag", step["to"] == nil, raw["by"] == nil { throw BrowserError.badArgs("没有定位到拖放终点") }
        if action == "command" {
            guard let op = raw["op"] as? String,
                  ["hover", "scroll", "back", "forward", "reload", "eval", "dialog", "ask-user"].contains(op),
                  var args = raw["args"] as? [String: Any] else { throw BrowserError.badArgs("无效的演示 command") }
            let keys = Set((BrowserRequest.argKeys[op] ?? []).filter { !["ref", "snapshot", "diff", "point"].contains($0) })
            guard Set(args.keys).isSubset(of: keys) else { throw BrowserError.badArgs("演示 command 包含未允许的参数") }
            if op == "eval" { args["script"] = "{{script}}" }
            if op == "dialog", args["text"] != nil { args["text"] = "{{dialog_text}}" }
            if op == "ask-user", let message = args["message"] as? String { args["message"] = String(BrowserRedact.text(message).prefix(200)) }
            step["op"] = op; step["args"] = args
        }
        if let by = raw["by"] as? [Double], by.count == 2 { step["by"] = by }
        if let text = raw["text"] as? String {
            guard text.utf8.count <= 100_000 else { throw BrowserError("too_large", "输入超过 100 KB，录制已停止") }
            step["text"] = text
        }
        for key in ["key", "state"] { if let v = raw[key] as? String { step[key] = String(v.prefix(200)) } }
        for key in ["checked", "optional", "observe"] { if let v = raw[key] as? Bool { step[key] = v } }
        if let offset = raw["offset"] as? [Double], offset.count == 2 { step["offset"] = offset }
        if let values = raw["values"] as? [String] { step["values"] = values }
        if let variable = raw["secret"] as? String, !variable.isEmpty {
            guard variable == "password" || variable == "otp" || variable.hasPrefix("cc_") else { throw BrowserError.badArgs("敏感字段变量无效") }
            step["secret"] = variable
            if action == "select" { step["values"] = ["{{\(variable)}}"] }
            else { step["text"] = "{{\(variable)}}" }
        }
        if let u = raw["url"] as? String { step["url"] = BrowserRedact.url(u) }
        if let files = raw["files"] as? [String] {
            step["files"] = files.map { String(URL(fileURLWithPath: $0).lastPathComponent.prefix(255)) }
            step["paths"] = files.map { _ in fileNumber += 1; return "{{file_\(fileNumber)}}" }
        }
        let edit = (raw["edit"] as? Int).map { token + "/\($0)" }
        if action == "fill", let edit, edit == lastEdit, let index = lastEditIndex {
            try store(step, at: index)
            return
        }
        if action == "dblclick", let replaces = raw["replaces"] as? String,
           lastClick == token + "/" + replaces, let index = lastClickIndex, steps[index]["action"] as? String == "click" {
            try store(step, at: index); lastClick = nil; lastEdit = nil
            return
        }
        guard steps.count < 500 else { throw BrowserError("too_large", "演示已达 500 步，录制已停止") }
        try store(step)
        if action != "wait" { lastEdit = action == "fill" ? edit : nil; lastEditIndex = lastEdit == nil ? nil : steps.count - 1 }
        if action != "wait" {
            lastClick = (raw["eventId"] as? String).map { token + "/" + $0 }
            lastClickIndex = lastClick == nil ? nil : steps.count - 1
        }
    }

    public func navigation(_ raw: String, observe: Bool = true, force: Bool = false) throws {
        let u = BrowserRedact.url(raw)
        guard (force || u != lastURL), BrowserURL.check(u) != nil else { return }
        try append(["action": "navigate", "url": u, "observe": observe], token: "native")
        lastURL = u
    }

    public var json: [String: Any] { ["version": 1, "url": url, "steps": steps] }

    /// The page's progress event: the count, and the step just stored with
    /// its index so the live list can replace a merged one in place.
    public var progress: [String: Any] {
        var event: [String: Any] = ["type": "demo", "ws": ws, "tab": tab, "active": true, "count": steps.count]
        if let i = lastIndex, i < steps.count { event["index"] = i; event["step"] = steps[i] }
        return event
    }
}
