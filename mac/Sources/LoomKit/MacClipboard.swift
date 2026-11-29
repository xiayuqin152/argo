import Foundation

/// MAC-01: text a dev-machine program wrote with OSC 52, posted by the page as
/// `{type:"clipboardWrite", text}`. The shell only ever writes the Mac
/// clipboard for it, never reads it back, and only while the window is key.
public enum ClipboardWrite {
    /// Same bound as the page's OSC52_MAX (decoded UTF-8 bytes).
    public static let maxBytes = 1 << 20

    /// The text to write, or nil for anything that is not a non-empty string
    /// within the limit.
    public static func text(_ value: Any?) -> String? {
        guard let text = value as? String, !text.isEmpty, text.utf8.count <= maxBytes else { return nil }
        return text
    }
}

/// MAC-02: what a ⌃V in an Agent terminal pastes from the Mac clipboard.
public enum ClipboardImage {
    /// Same bound as the page's ⌘V image paste (`pasteImage`).
    public static let maxBytes = 10 << 20

    public enum Kind: Equatable { case png, tiff }
    public enum Answer: Equatable {
        case image(Data), tooLarge, none, failed, denied
    }

    /// Called only after a PNG/TIFF type was found and its read/conversion
    /// attempted. Missing or empty data is a failed read, never "no image".
    public static func result(png: Data?) -> Answer {
        guard let png, !png.isEmpty else { return .failed }
        return png.count > maxBytes ? .tooLarge : .image(png)
    }

    /// Decides from the pasteboard's type identifiers alone, so nothing is
    /// read when there is no image. A file copied in Finder carries its icon
    /// as TIFF next to the file URL; that icon is not the user's image.
    public static func pick(types: [String]) -> Kind? {
        if types.contains("public.file-url") { return nil }
        if types.contains("public.png") { return .png }
        if types.contains("public.tiff") { return .tiff }
        return nil
    }
}

/// Binds a page's clipboard image request to a real ⌃V key press in the
/// window: the shell answers with image data only within `window` seconds of a
/// press it saw itself, and one answer per press. A page cannot read the Mac
/// clipboard without the user pressing ⌃V.
public struct PasteKeyGate {
    public static let window: TimeInterval = 2
    static let maxPending = 8
    private var presses: [Date] = []

    public init() {}

    public static func isControlV(characters: String?, control: Bool, command: Bool, option: Bool, shift: Bool) -> Bool {
        control && !command && !option && !shift && characters?.lowercased() == "v"
    }

    public mutating func pressed(at now: Date) {
        expire(now)
        presses.append(now)
        if presses.count > Self.maxPending { presses.removeFirst(presses.count - Self.maxPending) }
    }

    /// True (and the press is used up) when a ⌃V press within the window is
    /// still unanswered.
    public mutating func consume(at now: Date) -> Bool {
        expire(now)
        guard !presses.isEmpty else { return false }
        presses.removeFirst()
        return true
    }

    private mutating func expire(_ now: Date) {
        presses.removeAll { now.timeIntervalSince($0) > Self.window }
    }
}

extension NativeBridge {
    /// Answer to the page's `{type:"clipboardImage", id}`: exactly one of
    /// `png` (base64), `tooLarge`, `none`, `failed` or `denied`.
    public static func clipboardImage(id: Int, _ answer: ClipboardImage.Answer) -> String {
        var fields: [String: Any] = ["type": "clipboardImage", "id": id]
        switch answer {
        case .image(let png): fields["png"] = png.base64EncodedString()
        case .tooLarge: fields["tooLarge"] = true
        case .none: fields["none"] = true
        case .failed: fields["failed"] = true
        case .denied: fields["denied"] = true
        }
        let data = (try? JSONSerialization.data(withJSONObject: fields, options: [.sortedKeys]))
            ?? Data("{\"type\":\"clipboardImage\",\"id\":\(id),\"failed\":true}".utf8)
        return script(String(decoding: data, as: UTF8.self))
    }
}
