import Foundation

/// The page's setting 「界面外观」 (设置 › 外观). The window's NSAppearance
/// follows it, so the title bar, scroll bars, menus, sheets and every other
/// native control match the page; `system` hands the choice back to macOS.
public enum AppearanceSetting: String, Equatable, Sendable, CaseIterable {
    case dark
    case light
    case system

    /// What a window shows before the page has said anything: Argo's look so far.
    public static let `default`: AppearanceSetting = .dark

    public static func requested(_ raw: Any?) -> AppearanceSetting? {
        (raw as? String).flatMap(AppearanceSetting.init(rawValue:))
    }
}

/// The look Argo has on screen right now: the setting, or macOS's when the
/// setting is `system`.
public enum Appearance: String, Equatable, Sendable {
    case dark
    case light

    /// The colors the shell paints before the page does (window background and
    /// the web view's under-page color); the page's `--background` takes over
    /// once it renders. Dark is the color Argo has always used.
    public var windowBackground: (red: Double, green: Double, blue: Double) {
        switch self {
        case .dark: return (0.075, 0.078, 0.094)
        case .light: return (0xf1 / 255.0, 0xf1 / 255.0, 0xf3 / 255.0)
        }
    }
}

/// A Mac-local copy of the page-owned setting, so the first window of the next
/// launch already has the right appearance. The page publishes the setting as
/// soon as it starts and remains the authority (import/export, settings sync).
public struct AppearanceCache {
    private let defaults: UserDefaults
    private let key: String

    public init(defaults: UserDefaults = .standard, key: String = "loom.appearance") {
        self.defaults = defaults
        self.key = key
    }

    public var setting: AppearanceSetting {
        get { AppearanceSetting.requested(defaults.string(forKey: key)) ?? .default }
        nonmutating set { defaults.set(newValue.rawValue, forKey: key) }
    }
}

/// The page's `appearance` message: `{type: 'appearance', mode, persist}`.
public struct AppearanceRequest: Equatable, Sendable {
    public var setting: AppearanceSetting
    /// False while the page could not read its own settings: the request shows
    /// but must not replace the cache with page defaults.
    public var persist: Bool

    public init?(body: [String: Any]) {
        guard let setting = AppearanceSetting.requested(body["mode"]) else { return nil }
        self.setting = setting
        persist = (body["persist"] as? Bool) ?? true
    }
}
