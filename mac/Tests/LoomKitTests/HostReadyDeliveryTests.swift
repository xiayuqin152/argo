import Foundation
import XCTest
@testable import LoomKit

/// F1: a dev machine must not need the window's page to load *after* it to get
/// its browser channel, cleanup drain or upgrade notes. The page can have
/// finished loading long before the tunnel, the upgrade and the health check.
final class HostReadyDeliveryTests: XCTestCase {
    private func note(_ text: String = "升级失败") -> [String] { [text] }

    func testRemoteThatConnectsAfterThePageLoadedStartsBrowserAndShowsNotes() {
        var delivery = HostReadyDelivery()
        delivery.pageDidLoad(hasToken: false, hasBrowserTabs: true, browserHostLive: false)
        delivery.beginConnect()
        delivery.setNotes(note())

        let actions = delivery.connected(hasToken: true, hasBrowserTabs: true, browserHostLive: false)
        XCTAssertTrue(actions.startBrowserHost)
        XCTAssertTrue(actions.drainDomainCleanup)
        XCTAssertEqual(actions.notes, ["升级失败"], "the page is already there to show it")
        XCTAssertTrue(delivery.pendingNotes.isEmpty)

        let again = delivery.connected(hasToken: true, hasBrowserTabs: true, browserHostLive: true)
        XCTAssertFalse(again.startBrowserHost)
        XCTAssertTrue(again.notes.isEmpty, "a note is shown once")
    }

    func testNotesWaitForAPageThatHasNotFinishedLoading() {
        var delivery = HostReadyDelivery()
        delivery.beginConnect()
        delivery.setNotes(note("已按你的选择暂不升级"))

        let connected = delivery.connected(hasToken: true, hasBrowserTabs: true, browserHostLive: false)
        XCTAssertTrue(connected.startBrowserHost, "the browser channel does not wait for the page either")
        XCTAssertTrue(connected.drainDomainCleanup)
        XCTAssertTrue(connected.notes.isEmpty)
        XCTAssertEqual(delivery.pendingNotes, ["已按你的选择暂不升级"])

        let loaded = delivery.pageDidLoad(hasToken: true, hasBrowserTabs: true, browserHostLive: true)
        XCTAssertEqual(loaded.notes, ["已按你的选择暂不升级"])
        XCTAssertFalse(loaded.startBrowserHost, "it is already running")
        XCTAssertTrue(delivery.pendingNotes.isEmpty)
    }

    func testManualReconnectRebuildsTheBrowserChannel() {
        var delivery = HostReadyDelivery()
        delivery.pageDidLoad(hasToken: true, hasBrowserTabs: true, browserHostLive: false)
        _ = delivery.connected(hasToken: true, hasBrowserTabs: true, browserHostLive: false)

        // manualReconnect -> connect(): the old browser host is stopped.
        delivery.beginConnect()
        let actions = delivery.connected(hasToken: true, hasBrowserTabs: true, browserHostLive: false)
        XCTAssertTrue(actions.startBrowserHost, "a manual reconnect rebuilds it")
    }

    func testNewlyPairedHostAfterThePageLoaded() {
        // bind() tells a newly created session the page is already there.
        var delivery = HostReadyDelivery()
        let bound = delivery.pageDidLoad(hasToken: false, hasBrowserTabs: true, browserHostLive: false)
        XCTAssertFalse(bound.startBrowserHost, "no token yet")
        XCTAssertFalse(bound.drainDomainCleanup)

        delivery.beginConnect()
        delivery.setNotes(note("没有自带 Argo，不能自动升级"))
        let actions = delivery.connected(hasToken: true, hasBrowserTabs: true, browserHostLive: false)
        XCTAssertTrue(actions.startBrowserHost)
        XCTAssertTrue(actions.drainDomainCleanup)
        XCTAssertEqual(actions.notes, ["没有自带 Argo，不能自动升级"])
    }

    func testDetachedWindowWaitsForTheNextPage() {
        var delivery = HostReadyDelivery()
        delivery.pageDidLoad(hasToken: false, hasBrowserTabs: true, browserHostLive: false)
        delivery.detach()
        delivery.beginConnect()
        delivery.setNotes(note())

        let connected = delivery.connected(hasToken: true, hasBrowserTabs: true, browserHostLive: false)
        XCTAssertTrue(connected.notes.isEmpty, "the window is closed")
        XCTAssertEqual(delivery.pendingNotes, ["升级失败"], "the note survives for the next window")
    }

    func testWithoutTabsOrTokenNothingPageDependentStarts() {
        var delivery = HostReadyDelivery()
        delivery.pageDidLoad(hasToken: false, hasBrowserTabs: false, browserHostLive: false)
        let noTabs = delivery.connected(hasToken: true, hasBrowserTabs: false, browserHostLive: false)
        XCTAssertFalse(noTabs.startBrowserHost)
        XCTAssertTrue(noTabs.drainDomainCleanup, "the daemon drain needs only the token")

        let noToken = delivery.connected(hasToken: false, hasBrowserTabs: true, browserHostLive: false)
        XCTAssertFalse(noToken.startBrowserHost)
        XCTAssertFalse(noToken.drainDomainCleanup)
    }
}
