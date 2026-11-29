import Foundation

/// MAC-14: the text another app hands to the 「发给 Argo Agent」 service. It
/// only ever becomes a draft in an Agent's input box, so this keeps it to
/// what a draft can hold: no NULs, trimmed, at most `limit` characters.
public enum ServiceText {
    public static let limit = 64 * 1024
    /// The Info.plist `NSMessage` and the provider's selector name.
    public static let message = "sendToAgent"

    public static func clean(_ text: String?) -> String? {
        guard let text else { return nil }
        let cleaned = text.replacingOccurrences(of: "\u{0}", with: "").trimmingCharacters(in: .whitespacesAndNewlines)
        guard !cleaned.isEmpty else { return nil }
        return String(cleaned.prefix(limit))
    }
}
