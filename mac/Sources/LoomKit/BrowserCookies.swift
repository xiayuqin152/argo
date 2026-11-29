import Foundation

/// U142: third-party cookies in the Argo browser.
///
/// WKWebView turns Intelligent Tracking Prevention (ITP) on for an app like
/// Argo, and with ITP on WebKit refuses every cross-site cookie that has no
/// Storage Access grant. Chrome and Orca (Chromium) accept them, so sites that
/// write a cookie from another site and read it back (the BMQ console does,
/// with a credentialed `fetch`) report 「第三方 Cookie 被阻止」. The default here
/// is Chrome's: allow. The only switch WebKit has for it is the private
/// `_resourceLoadStatisticsEnabled` of the browser's own data store, so the
/// logic below never touches WebKit directly: it drives a
/// `TrackingPreventionSwitch`, checks that the store took the value, and says
/// plainly when it could not.
public protocol TrackingPreventionSwitch {
    /// False when this WebKit has no such switch; the store is never touched.
    var isAvailable: Bool { get }
    /// Whether ITP is on for the store right now; nil when unavailable.
    var isEnabled: Bool? { get }
    func setEnabled(_ enabled: Bool)
}

public enum BrowserCookieStatus: String, Equatable {
    /// The store now behaves as the policy says.
    case applied
    /// This WebKit has no switch: third-party cookies stay blocked.
    case unsupported
    /// The switch exists but the store did not take the value.
    case failed
}

public struct BrowserCookieState: Equatable {
    public let allowThirdParty: Bool
    public let status: BrowserCookieStatus

    /// The user wants third-party cookies and the store cannot deliver them.
    public var degraded: Bool { allowThirdParty && status != .applied }
}

public enum BrowserCookies {
    /// Chrome's default.
    public static let defaultAllowThirdParty = true

    /// Brings one data store in line with the policy and reports what happened.
    /// Allow = ITP off for this store; block = ITP on, which is also what
    /// WebKit does by itself, so a WebKit without the switch already blocks.
    public static func apply<S: TrackingPreventionSwitch>(allowThirdParty: Bool, to store: S) -> BrowserCookieState {
        guard store.isAvailable else {
            return BrowserCookieState(allowThirdParty: allowThirdParty, status: allowThirdParty ? .unsupported : .applied)
        }
        store.setEnabled(!allowThirdParty)
        let took = store.isEnabled == !allowThirdParty
        return BrowserCookieState(allowThirdParty: allowThirdParty, status: took ? .applied : .failed)
    }

    /// The page's `{type:"browserCookies", allowThirdParty}`: the policy it
    /// asks for, nil when the message is not exactly that.
    public static func requested(_ body: [String: Any]) -> Bool? {
        body["allowThirdParty"] as? Bool
    }

    /// Shown once when the user's choice (allow) cannot be delivered.
    public static func degradedNotice(_ state: BrowserCookieState) -> String {
        switch state.status {
        case .applied:
            return ""
        case .unsupported:
            return "这个 macOS 版本的 WebKit 没有提供放开第三方 Cookie 的开关，Argo 浏览器会像 Safari 一样阻止第三方 Cookie。个别网站（例如部分内部控制台）会提示「第三方 Cookie 被阻止」，可以改用系统浏览器打开。"
        case .failed:
            return "已经请求 WebKit 放开第三方 Cookie，但它没有生效，Argo 浏览器仍会阻止第三方 Cookie。个别网站（例如部分内部控制台）会提示「第三方 Cookie 被阻止」，可以改用系统浏览器打开。"
        }
    }
}

/// The saved policy of one host's browser data store (each host has its own).
/// Missing or malformed means Chrome's default.
public struct BrowserCookieSettings {
    private let defaults: UserDefaults
    private let key: String

    public init(host: UUID, defaults: UserDefaults = .standard) {
        self.defaults = defaults
        key = "loom.browser.thirdPartyCookies." + host.uuidString.lowercased()
    }

    public var allowThirdParty: Bool {
        get { defaults.object(forKey: key) as? Bool ?? BrowserCookies.defaultAllowThirdParty }
        nonmutating set { defaults.set(newValue, forKey: key) }
    }

    /// The host was removed: forget its policy with it.
    public func remove() {
        defaults.removeObject(forKey: key)
    }
    /// The host was removed: its cookie choice goes too (BG117-01).
    public static func remove(host: UUID, defaults: UserDefaults = .standard) {
        defaults.removeObject(forKey: BrowserCookieSettings(host: host, defaults: defaults).key)
    }
}

extension NativeBridge {
    /// The switch state of one host's browser store for Settings › 浏览器
    /// (`window.loomNative.browserCookies[hostID]`). One window shows every
    /// host's browser, each with its own store and policy, so the message names
    /// its host. Built from a UUID, a boolean and an enum raw value, so it is a
    /// valid expression.
    public static func browserCookies(_ state: BrowserCookieState, hostID: UUID) -> String {
        script(#"{"type":"browserCookies","hostID":"\#(hostID.uuidString.lowercased())","allowThirdParty":\#(state.allowThirdParty),"status":"\#(state.status.rawValue)"}"#)
    }
}
