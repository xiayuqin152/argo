import Foundation

/// feat/custom-shortcuts: the page's user shortcut overrides, parsed into
/// AppKit-ready key equivalents. The page owns the source of truth (its
/// settings storage); the Mac shell only follows its `shortcutOverrides`
/// bridge message, rebuilds the one NSApp.mainMenu from the result and keeps
/// a copy in UserDefaults so a rebuilt menu survives relaunches.
///
/// An override maps a page command id to either a spec string ("Mod+Shift+P",
/// same syntax as the page's command registry) or NSNull ("clear this
/// command's shortcut"). Ids the shell does not know and specs it cannot
/// parse are dropped, never applied.
public enum ShortcutSettings {
    public struct Equivalent: Equatable, Sendable {
        public let key: String
        public let modifiers: WebCommandSpec.Modifiers
        public init(key: String, modifiers: WebCommandSpec.Modifiers) {
            self.key = key
            self.modifiers = modifiers
        }
    }

    /// Canonical macOS specs the native menus own (Commands.swift). The page
    /// blocks the same list; the shell refuses them too, so a page bug can
    /// never steal ⌘Q, copy/paste, full screen and friends.
    public static let reservedSpecs: Set<String> = [
        "mod+q", "mod+h", "mod+alt+h", "mod+m", "mod+shift+w", "mod+ctrl+f",
        "mod+z", "mod+shift+z", "mod+x", "mod+c", "mod+v", "mod+a",
    ]

    private static let namedKeys: [String: String] = [
        "arrowup": CommandMenu.ArrowKey.up, "arrowdown": CommandMenu.ArrowKey.down,
        "arrowleft": CommandMenu.ArrowKey.left, "arrowright": CommandMenu.ArrowKey.right,
        "tab": "\t", "space": " ", "enter": "\r", "escape": "\u{1B}",
        // NSBackspaceCharacter and the AppKit navigation/function keys.
        "backspace": "\u{8}", "delete": "\u{F728}", "home": "\u{F729}",
        "end": "\u{F72B}", "pageup": "\u{F72C}", "pagedown": "\u{F72D}",
        // KeyboardEvent.code aliases accepted by shortcuts-model.js.
        "backslash": "\\", "bracketleft": "[", "bracketright": "]", "backquote": "`",
        "comma": ",", "period": ".", "slash": "/", "equal": "=", "minus": "-",
        "semicolon": ";", "quote": "'",
    ]

    /// "Mod+Shift+P" → an AppKit equivalent, or nil when the syntax is
    /// unknown, the key is unsupported, or no command/control/option modifier
    /// is present (a bare key or Shift-only must not become a menu shortcut).
    public static func parseSpec(_ spec: String) -> Equivalent? {
        let parts = spec.split(separator: "+", omittingEmptySubsequences: false).map(String.init)
        guard parts.count >= 2, let last = parts.last?.lowercased(), !last.isEmpty else { return nil }
        var modifiers: WebCommandSpec.Modifiers = []
        for raw in parts.dropLast() {
            switch raw.lowercased() {
            case "mod", "command": modifiers.insert(.command)
            case "shift": modifiers.insert(.shift)
            case "alt", "option": modifiers.insert(.option)
            case "ctrl", "control": modifiers.insert(.control)
            default: return nil
            }
        }
        guard modifiers.contains(.command) || modifiers.contains(.control) || modifiers.contains(.option) else { return nil }
        guard let key = menuKey(last) else { return nil }
        let equivalent = Equivalent(key: key, modifiers: modifiers)
        if reservedSpecs.contains(canonical(equivalent)) { return nil }
        return equivalent
    }

    /// The AppKit keyEquivalent string for a spec's main key.
    private static func menuKey(_ name: String) -> String? {
        if let key = namedKeys[name] { return key }
        if name.count == 1 { return name }
        // NSF1FunctionKey…NSF12FunctionKey are single Unicode characters,
        // not the multi-character labels "f1"…"f12".
        if name.range(of: #"^f([1-9]|1[0-2])$"#, options: .regularExpression) != nil,
           let number = Int(name.dropFirst()), let scalar = UnicodeScalar(0xF703 + number) {
            return String(scalar)
        }
        return nil
    }

    /// The same canonical ordering the page and shortcut-conflicts tests use.
    public static func canonical(_ equivalent: Equivalent) -> String {
        var parts: [String] = []
        if equivalent.modifiers.contains(.command) { parts.append("mod") }
        if equivalent.modifiers.contains(.control) { parts.append("ctrl") }
        if equivalent.modifiers.contains(.option) { parts.append("alt") }
        if equivalent.modifiers.contains(.shift) { parts.append("shift") }
        parts.append(equivalent.key.lowercased())
        return parts.joined(separator: "+")
    }

    /// Parses the bridge body's `overrides` object: id → spec string or NSNull
    /// (cleared). Unknown ids and unparseable specs are omitted.
    public static func parse(_ raw: Any?, validIds: Set<String>) -> [String: Equivalent?] {
        guard let dict = raw as? [String: Any] else { return [:] }
        var out: [String: Equivalent?] = [:]
        for (id, value) in dict {
            guard validIds.contains(id) else { continue }
            if value is NSNull {
                out[id] = .some(nil)
            } else if let spec = value as? String, let equivalent = parseSpec(spec) {
                out[id] = equivalent
            }
        }
        return out
    }
}
