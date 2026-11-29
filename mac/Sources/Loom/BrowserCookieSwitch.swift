import LoomKit
import WebKit

/// ITP of one `WKWebsiteDataStore` through WebKit's private
/// `-_resourceLoadStatisticsEnabled` / `-_setResourceLoadStatisticsEnabled:`
/// (WKWebsiteDataStorePrivate.h, macOS 10.12+). Not public API, so the
/// selectors are looked up by name and called only after `responds(to:)` says
/// they exist: a WebKit without them reports `isAvailable == false` and the
/// store is never touched.
///
/// The setters go through `method(for:)`, not KVC: KVC would look for a setter
/// named `set_resourceLoadStatisticsEnabled:`, fail, and raise
/// NSUnknownKeyException, which Swift cannot catch. Do not swap in
/// `_setShouldRelaxThirdPartyCookieBlocking:` either: WebKit raises
/// NSObjectNotAvailableException for every app except Safari.
struct WebKitTrackingPrevention: TrackingPreventionSwitch {
    let store: WKWebsiteDataStore

    private static let getter = NSSelectorFromString("_resourceLoadStatisticsEnabled")
    private static let setter = NSSelectorFromString("_setResourceLoadStatisticsEnabled:")
    private typealias GetFn = @convention(c) (AnyObject, Selector) -> Bool
    private typealias SetFn = @convention(c) (AnyObject, Selector, Bool) -> Void

    var isAvailable: Bool { store.responds(to: Self.getter) && store.responds(to: Self.setter) }

    var isEnabled: Bool? {
        guard isAvailable, let imp = store.method(for: Self.getter) else { return nil }
        return unsafeBitCast(imp, to: GetFn.self)(store, Self.getter)
    }

    func setEnabled(_ enabled: Bool) {
        guard isAvailable, let imp = store.method(for: Self.setter) else { return }
        unsafeBitCast(imp, to: SetFn.self)(store, Self.setter, enabled)
    }
}
