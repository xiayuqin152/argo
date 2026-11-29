import Foundation

/// B-06 (U065): the in-app Web Inspector. WKWebView only offers
/// `isInspectable`, which makes a page visible to Safari's Develop menu; the
/// docked inspector and the context menu's 「检查元素」 come with WebKit's
/// private developer-extras preference. The logic never touches WebKit
/// itself: it drives a `DeveloperExtrasSwitch`, checks that the preference
/// took, and otherwise keeps the Safari entry.
public protocol DeveloperExtrasSwitch {
    /// False when this WebKit has no such preference; it is never touched.
    var isAvailable: Bool { get }
    /// The preference right now; nil when unavailable.
    var isEnabled: Bool? { get }
    func setEnabled(_ enabled: Bool)
}

public enum BrowserInspectorStatus: String, Equatable {
    /// 「检查元素」 and the docked inspector are on.
    case inApp
    /// This WebKit has no preference: Safari's Develop menu only.
    case unsupported
    /// The preference exists but did not take: Safari's Develop menu only.
    case failed
}

public enum BrowserInspector {
    public static func enable<S: DeveloperExtrasSwitch>(_ prefs: S) -> BrowserInspectorStatus {
        guard prefs.isAvailable else { return .unsupported }
        prefs.setEnabled(true)
        return prefs.isEnabled == true ? .inApp : .failed
    }
}
