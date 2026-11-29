import Foundation
import XCTest
@testable import LoomKit

/// F3: the menu-bar host row, a notification and 「管理开发机…」 can arrive
/// while the window is still being created. They wait here until the page
/// booted; the later request of each kind wins.
final class PendingShellNavigationTests: XCTestCase {
    private let alpha = UUID(uuidString: "11111111-1111-1111-1111-111111111111")!
    private let beta = UUID(uuidString: "22222222-2222-2222-2222-222222222222")!

    func testFocusIsKeptUntilThePageTakesIt() {
        var pending = PendingShellNavigation()
        XCTAssertTrue(pending.isEmpty)
        pending.focusHost(alpha, ws: "ws-1")
        XCTAssertFalse(pending.isEmpty)
        XCTAssertEqual(pending.focus, .init(hostID: alpha, ws: "ws-1"))

        let taken = pending.take()
        XCTAssertEqual(taken.focus, .init(hostID: alpha, ws: "ws-1"))
        XCTAssertNil(taken.settings)
        XCTAssertTrue(pending.isEmpty)
        XCTAssertNil(pending.take().focus, "a request is delivered once")
    }

    func testTheNewestFocusWins() {
        var pending = PendingShellNavigation()
        pending.focusHost(alpha)
        pending.focusHost(beta, ws: "ws-2")
        XCTAssertEqual(pending.take().focus, .init(hostID: beta, ws: "ws-2"))
    }

    func testFocusAndSettingsKeepTheirOrder() {
        var pending = PendingShellNavigation()
        pending.openSettings("hosts")
        pending.focusHost(beta)
        let taken = pending.take()
        XCTAssertEqual(taken.focus, .init(hostID: beta, ws: nil))
        XCTAssertEqual(taken.settings, "hosts")
        XCTAssertTrue(pending.isEmpty)
    }

    func testTheNewestSettingsWins() {
        var pending = PendingShellNavigation()
        pending.openSettings("hosts")
        pending.openSettings("network")
        XCTAssertEqual(pending.take().settings, "network")
    }

    /// N5: a delivery the page discarded (it navigated before its boot) is put
    /// back and retried at the next didFinish.
    func testAFailedDeliveryIsRestoredForTheNextPage() {
        var pending = PendingShellNavigation()
        pending.focusHost(beta, ws: "ws-2")
        pending.openSettings("hosts")
        let taken = pending.take()
        pending.restoreFocus(taken.focus!)
        pending.restoreSettings(taken.settings!)
        let retried = pending.take()
        XCTAssertEqual(retried.focus, .init(hostID: beta, ws: "ws-2"))
        XCTAssertEqual(retried.settings, "hosts")
    }

    /// A newer click must win over a stale failed delivery.
    func testARestoreDoesNotReplaceANewerRequest() {
        var pending = PendingShellNavigation()
        let stale = PendingShellNavigation.Focus(hostID: alpha, ws: nil)
        pending.focusHost(beta, ws: "ws-3")
        pending.restoreFocus(stale)
        XCTAssertEqual(pending.take().focus, .init(hostID: beta, ws: "ws-3"))

        pending.openSettings("network")
        pending.restoreSettings("hosts")
        XCTAssertEqual(pending.take().settings, "network")
    }
}
