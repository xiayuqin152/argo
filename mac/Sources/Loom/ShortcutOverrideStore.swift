import AppKit
import LoomKit

/// feat/custom-shortcuts: app-level holder of the page's shortcut overrides.
/// The page is the source of truth and re-sends its whole map on every boot
/// (`shortcutOverrides` bridge message); the store keeps a UserDefaults copy so
/// a rebuilt main menu already shows the user's keys before a page connects.
///
/// Persistence shape is a plain [String: String] plist (UserDefaults cannot
/// store NSNull): an empty string means 「this command's key was cleared」.
@MainActor
final class ShortcutOverrideStore {
    static let shared = ShortcutOverrideStore()

    private let defaultsKey = "loom.shortcutOverrides"
    private(set) var overrides: Commands.Overrides = [:]

    private init() {
        guard let saved = UserDefaults.standard.dictionary(forKey: defaultsKey) as? [String: String] else { return }
        var raw: [String: Any] = [:]
        for (id, spec) in saved { raw[id] = spec.isEmpty ? NSNull() : spec }
        overrides = ShortcutSettings.parse(raw, validIds: Self.validIds)
    }

    static var validIds: Set<String> {
        // CommandMenu.all covers file/edit/go/view/agent/tabs/panes/closeTab/
        // settings; aliases reuse ids already in there.
        Set(CommandMenu.all.map(\.id)).union(CommandMenu.aliases.map(\.id))
    }

    /// Applies one bridge message's whole map, persists it and rebuilds the
    /// main menu in place. Returns false when the body was not a dictionary.
    @discardableResult
    func apply(raw: Any?) -> Bool {
        guard let dict = raw as? [String: Any] else { return false }
        let parsed = ShortcutSettings.parse(dict, validIds: Self.validIds)
        // Persist only what the parser accepted, as a string plist.
        var plist: [String: String] = [:]
        for (id, value) in dict {
            guard parsed[id] != nil else { continue }
            if value is NSNull { plist[id] = "" }
            else if let spec = value as? String, !spec.isEmpty { plist[id] = spec }
        }
        let saved = UserDefaults.standard.dictionary(forKey: defaultsKey) as? [String: String]
        if saved != plist {
            UserDefaults.standard.set(plist, forKey: defaultsKey)
        }
        guard parsed != overrides else { return true }
        overrides = parsed
        NSApp.mainMenu = MainMenu.build(overrides: parsed)
        MacCapCenter.shared.reinstallAppMenuItemIfStarted()
        return true
    }
}
