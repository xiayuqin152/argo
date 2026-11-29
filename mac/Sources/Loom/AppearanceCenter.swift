import AppKit
import LoomKit

extension Notification.Name {
    /// The window appearance changed (the page's setting, or macOS under 跟随系统);
    /// every window repaints the colors it owns.
    static let loomAppearanceChanged = Notification.Name("loom.appearance.changed")
}

/// 「界面外观」 on the Mac: the page's setting decides the NSAppearance of the
/// whole app, so the title bar, scroll bars, menus, sheets and native controls
/// match the page. `system` clears it and macOS decides. The setting is cached
/// locally for the next launch's first window (the page stays the authority).
@MainActor
final class AppearanceCenter {
    static let shared = AppearanceCenter()

    private let cache = AppearanceCache()
    private(set) var setting: AppearanceSetting
    private var observation: NSKeyValueObservation?

    private init() { setting = cache.setting }

    /// Launch: the cached setting before any window exists, and the watch that
    /// tells windows when macOS flips under 跟随系统.
    func start() {
        NSApp.appearance = Self.nsAppearance(setting)
        observation = NSApp.observe(\.effectiveAppearance) { _, _ in
            MainActor.assumeIsolated { NotificationCenter.default.post(name: .loomAppearanceChanged, object: nil) }
        }
    }

    func apply(_ request: AppearanceRequest) {
        if request.persist { cache.setting = request.setting }
        guard request.setting != setting else { return }
        setting = request.setting
        NSApp.appearance = Self.nsAppearance(request.setting)
        NotificationCenter.default.post(name: .loomAppearanceChanged, object: nil)
    }

    /// What is on screen now.
    var current: Appearance {
        NSApp.effectiveAppearance.bestMatch(from: [.darkAqua, .aqua]) == .aqua ? .light : .dark
    }

    var windowBackground: NSColor {
        let color = current.windowBackground
        return NSColor(srgbRed: color.red, green: color.green, blue: color.blue, alpha: 1)
    }

    /// nil is 跟随系统.
    static func nsAppearance(_ setting: AppearanceSetting) -> NSAppearance? {
        switch setting {
        case .dark: return NSAppearance(named: .darkAqua)
        case .light: return NSAppearance(named: .aqua)
        case .system: return nil
        }
    }
}
