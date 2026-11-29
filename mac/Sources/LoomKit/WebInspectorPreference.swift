import Foundation

/// FT27-02: 体检's 「打开网页检查器」 switch for the main Argo windows. Read when a window is
/// built, so a change takes effect in windows opened after it. With it on, a window's page
/// is `isInspectable` (Safari's Develop menu) and gets WebKit's developer extras like the
/// browser tabs (B-06, `BrowserInspector`): 「检查元素」 in the context menu and the docked
/// inspector.
public enum WebInspectorPreference {
    /// The same default `defaults write dev.loom.Loom loom.inspectable -bool true` sets.
    public static let key = "loom.inspectable"

    public static func isOn(_ defaults: UserDefaults = .standard) -> Bool { defaults.bool(forKey: key) }
}
