import AppKit
import LoomKit
import WebKit

/// Opens a Web Inspector for the user's 「检查网页」 action: the in-app one
/// when WebKit's developer extras are on (B-06), else Safari, whose Develop
/// menu reaches every `isInspectable` view. Safari is only launched; this
/// helper never claims the inspector itself was opened there and never
/// touches the clipboard, cookies or page data.
@MainActor
enum BrowserInspection {
    enum Safari: String {
        case opened
        case unavailable
        case failed
    }

    /// Launches Safari or brings it to the front, without opening any URL.
    static func openSafari(completion: @escaping (Safari) -> Void) {
        guard let url = NSWorkspace.shared.urlForApplication(withBundleIdentifier: "com.apple.Safari") else {
            completion(.unavailable)
            return
        }
        let configuration = NSWorkspace.OpenConfiguration()
        configuration.activates = true
        NSWorkspace.shared.openApplication(at: url, configuration: configuration) { _, error in
            DispatchQueue.main.async {
                completion(error == nil ? .opened : .failed)
            }
        }
    }

    private static let inspectorGetter = NSSelectorFromString("_inspector")
    private static let show = NSSelectorFromString("show")
    private typealias GetFn = @convention(c) (AnyObject, Selector) -> AnyObject?
    private typealias ShowFn = @convention(c) (AnyObject, Selector) -> Void

    /// Shows the docked inspector of `view` through WebKit's private
    /// `-[WKWebView _inspector]` and `-[_WKInspector show]`, each called only
    /// after `responds(to:)`. false when either is missing.
    static func showInApp(_ view: WKWebView) -> Bool {
        guard view.responds(to: inspectorGetter), let imp = view.method(for: inspectorGetter),
              let inspector = unsafeBitCast(imp, to: GetFn.self)(view, inspectorGetter) as? NSObject,
              inspector.responds(to: show), let showImp = inspector.method(for: show) else { return false }
        unsafeBitCast(showImp, to: ShowFn.self)(inspector, show)
        return true
    }
}

/// WebKit's private developer-extras preference of one `WKPreferences`
/// (`-_developerExtrasEnabled` / `-_setDeveloperExtrasEnabled:`,
/// WKPreferencesPrivate.h). Not public API: the selectors are looked up by
/// name and called only after `responds(to:)` says they exist, through
/// `method(for:)` like `WebKitTrackingPrevention` (KVC would raise
/// NSUnknownKeyException on a WebKit without them, which Swift cannot catch).
struct WebKitDeveloperExtras: DeveloperExtrasSwitch {
    let preferences: WKPreferences

    private static let getter = NSSelectorFromString("_developerExtrasEnabled")
    private static let setter = NSSelectorFromString("_setDeveloperExtrasEnabled:")
    private typealias GetFn = @convention(c) (AnyObject, Selector) -> Bool
    private typealias SetFn = @convention(c) (AnyObject, Selector, Bool) -> Void

    var isAvailable: Bool { preferences.responds(to: Self.getter) && preferences.responds(to: Self.setter) }

    var isEnabled: Bool? {
        guard isAvailable, let imp = preferences.method(for: Self.getter) else { return nil }
        return unsafeBitCast(imp, to: GetFn.self)(preferences, Self.getter)
    }

    func setEnabled(_ enabled: Bool) {
        guard isAvailable, let imp = preferences.method(for: Self.setter) else { return }
        unsafeBitCast(imp, to: SetFn.self)(preferences, Self.setter, enabled)
    }
}
