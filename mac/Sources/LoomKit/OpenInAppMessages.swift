import Foundation

/// The bridge messages the shell evaluates for this feature (see
/// docs/api.md). Kept next to the model so the page's key names have one home.
public enum OpenInAppMessage {
    public static func catalog(id: Int, apps: [OpenInApp], error: String? = nil) -> String {
        var fields: [String: Any] = ["type": "openInApps", "id": id, "apps": apps.map(\.json)]
        if let error, !error.isEmpty { fields["error"] = error }
        return NativeBridge.script(json(fields))
    }

    public static func result(id: Int, ok: Bool, message: String? = nil) -> String {
        var fields: [String: Any] = ["type": "openInAppResult", "id": id, "ok": ok]
        if let message, !message.isEmpty { fields["message"] = message }
        return NativeBridge.script(json(fields))
    }

    private static func json(_ value: [String: Any]) -> String {
        guard JSONSerialization.isValidJSONObject(value),
              let data = try? JSONSerialization.data(withJSONObject: value, options: [.sortedKeys]) else { return "null" }
        return String(decoding: data, as: UTF8.self)
    }
}
