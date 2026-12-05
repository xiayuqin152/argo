import Foundation

/// Native memory only. Generation tickets prevent a late command from
/// repopulating records after a tab closes or its grant/workspace changes.
@MainActor
public final class BrowserHistory {
    public private(set) var generation = 0
    private var sequence = 0
    private var tabGenerations: [String: Int] = [:]
    public func ticket(_ tab: String) -> String { "\(generation)/\(tabGenerations[tab] ?? 0)" }
    private var entries: [String: [[String: Any]]] = [:]
    public init() {}
    public func clear(_ tab: String? = nil) {
        if let tab { entries[tab] = nil; tabGenerations[tab, default: 0] += 1 }
        else { generation += 1; entries.removeAll(); tabGenerations.removeAll() }
    }
    public func hasEntries(_ tab: String) -> Bool {
        !(entries[tab]?.isEmpty ?? true)
    }
    public func list(_ tab: String, limit: Int = 200) -> [[String: Any]] {
        Array((entries[tab] ?? []).suffix(max(1, min(200, limit))).reversed())
    }
    /// Slim UI projection for the toolbar popover: omits the up-to-32 KiB `step`
    /// replay blob that only native `demo(_:)` consumes.
    public func uiList(_ tab: String, limit: Int = 200) -> [[String: Any]] {
        guard let list = entries[tab], !list.isEmpty else { return [] }
        return list.suffix(max(1, min(200, limit))).reversed().map { entry in
            guard entry["step"] != nil else { return entry }
            var slim = entry
            slim.removeValue(forKey: "step")
            return slim
        }
    }
    public func append(tab: String, op: String, args: [String: Any], raw: [String: Any]?,
                       ok: Bool, error: String = "", url: String, startURL: String, ticket: String) {
        guard ticket == self.ticket(tab) else { return }
        sequence += 1
        let ref = args["ref"] as? String ?? raw?["ref"] as? String ?? ""
        var entry: [String: Any] = ["seq": sequence, "at": BrowserFrames.isoNow(), "op": op,
            "command": "argo browser --tab \(tab) \(op)\(ref.isEmpty ? "" : " @\(ref)")",
            "ok": ok, "url": BrowserRedact.url(url), "startURL": BrowserRedact.url(startURL)]
        var reason = error
        // Error strings can quote the attempted input. Remove the actual
        // values before applying the usual URL/credential redactor.
        for key in ["text", "value", "values", "script"] {
            let values = (args[key] as? [String]) ?? (args[key] as? String).map { [$0] } ?? []
            for value in values.sorted(by: { $0.count > $1.count }) where !value.isEmpty {
                reason = reason.replacingOccurrences(of: value, with: "{{value}}")
            }
        }
        if !ok { entry["error"] = BrowserRedact.text(reason) }
        if let raw {
            do {
                let demo = BrowserDemo(tab: tab, ws: "", url: startURL)
                try demo.append(raw, token: "history")
                if var step = demo.steps.first {
                    if let text = step["text"] as? String, text.utf8.count > 4000 { step["text"] = "{{text_\(sequence)}}" }
                    if let values = step["values"] as? [String] {
                        step["values"] = values.enumerated().map { i, value in value.utf8.count > 4000 ? "{{value_\(sequence)_\(i+1)}}" : value }
                    }
                    // 200 entries, each including a duplicate target, must fit
                    // the host's existing 16 MiB message ceiling.
                    guard try JSONSerialization.data(withJSONObject: step).count <= 32 * 1024 else {
                        throw BrowserError("too_large", "语义目标超过操作记录大小限制")
                    }
                    if let files = step["files"] as? [String] {
                        step["paths"] = files.indices.map { "{{file_\(sequence)_\($0 + 1)}}" }
                    }
                    entry["step"] = step
                    if var target = step["target"] as? [String: Any] {
                        target["ref"] = ref
                        entry["target"] = target
                    }
                }
            } catch let e as BrowserError { entry["exportError"] = e.message }
            catch { entry["exportError"] = "无法规范化演示步骤" }
        } else if ok { entry["exportError"] = "此操作没有可回放的语义目标" }
        if entry["target"] == nil { entry["target"] = ["ref": ref] }
        var all = entries[tab] ?? []
        all.append(entry)
        if all.count > 200 { all.removeFirst(all.count - 200) }
        entries[tab] = all
    }
    public func demo(_ tab: String) throws -> [String: Any] {
        let successful = (entries[tab] ?? []).filter { $0["ok"] as? Bool == true }
        guard let first = successful.first else { throw BrowserError("failed", "没有成功的 Agent 步骤") }
        var steps: [[String: Any]] = []
        for entry in successful {
            guard let step = entry["step"] as? [String: Any] else {
                throw BrowserError("failed", "第 \(entry["seq"] ?? "?") 条操作无法存为演示：\(entry["exportError"] ?? "缺少目标")")
            }
            steps.append(step)
        }
        let demo: [String: Any] = ["version": 1, "url": first["startURL"] ?? "about:blank", "steps": steps]
        guard try JSONSerialization.data(withJSONObject: demo).count <= 2 * 1024 * 1024 else {
            throw BrowserError("too_large", "成功步骤合计超过演示的 2 MiB 限制")
        }
        return demo
    }
}
