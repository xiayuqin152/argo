import Foundation
import XCTest
@testable import LoomKit

/// BG117: each host's WebKit data lives in stores of its own and goes with the host.
final class HostDataStoreTests: XCTestCase {
    func testPageAndBrowserStoresArePerHostAndDistinct() {
        let a = UUID(), b = UUID()
        XCTAssertEqual(HostDataStores.browser(a), a, "the Argo browser keeps its existing store")
        XCTAssertNotEqual(HostDataStores.page(a), HostDataStores.browser(a))
        XCTAssertNotEqual(HostDataStores.page(a), HostDataStores.page(b), "BG117-02: hosts never share the page's cookies")
        XCTAssertEqual(HostDataStores.page(a), HostDataStores.page(a), "stable across launches")
        XCTAssertEqual(Set(HostDataStores.all(a)), [a, HostDataStores.page(a)])
    }

    /// BG117-01: a removal survives a failure (store still in use, Argo quit)
    /// and is retried; done ones leave nothing behind.
    func testPurgeQueueKeepsFailedRemovalsUntilDone() throws {
        let defaults = try XCTUnwrap(UserDefaults(suiteName: "loom-purge-\(UUID().uuidString)"))
        let host = UUID()
        var queue = DataStorePurgeQueue(defaults: defaults)
        queue.add(HostDataStores.all(host))
        queue.add([host])
        XCTAssertEqual(queue.pending.count, 2, "no duplicates")
        XCTAssertEqual(DataStorePurgeQueue(defaults: defaults).pending.count, 2, "saved before any removal is tried: Argo may quit first")
        // The first try fails for the page store only.
        queue.done(HostDataStores.browser(host))
        let reread = DataStorePurgeQueue(defaults: defaults)
        XCTAssertEqual(reread.pending, [HostDataStores.page(host)], "a failed removal is kept for the next launch")
        var retry = reread
        retry.done(HostDataStores.page(host))
        XCTAssertEqual(DataStorePurgeQueue(defaults: defaults).pending, [])
        XCTAssertNil(defaults.object(forKey: DataStorePurgeQueue.key), "nothing left once all are gone")
    }

    func testCookieSettingIsRemovedWithTheHost() throws {
        let defaults = try XCTUnwrap(UserDefaults(suiteName: "loom-cookie-\(UUID().uuidString)"))
        let host = UUID()
        let settings = BrowserCookieSettings(host: host, defaults: defaults)
        settings.allowThirdParty = false
        BrowserCookieSettings.remove(host: host, defaults: defaults)
        XCTAssertEqual(BrowserCookieSettings(host: host, defaults: defaults).allowThirdParty, BrowserCookies.defaultAllowThirdParty)
        XCTAssertTrue(defaults.dictionaryRepresentation().keys.filter { $0.contains(host.uuidString.lowercased()) }.isEmpty)
    }

    /// The AppKit call sites (not runnable on Linux), pinned by source.
    func testWindowsAndRemovalUseThePerHostStores() throws {
        let window = try LoomSource.read("LoomWindow.swift")
        XCTAssertNil(window.range(of: "websiteDataStore = .default()"), "BG117-02: no shared page store")
        XCTAssertTrue(window.contains("WKWebsiteDataStore(forIdentifier: HostDataStores.page(session.hostID))"))
        XCTAssertTrue(try LoomSource.read("BrowserTabs.swift").contains("WKWebsiteDataStore(forIdentifier: HostDataStores.browser(hostID))"))
        let app = try LoomSource.read("AppDelegate.swift")
        let remove = try LoomSource.slice(app, from: "func removeHost(", to: "func pair(")
        let close = try XCTUnwrap(remove.range(of: "main?.unbind(id)"))
        let purge = try XCTUnwrap(remove.range(of: "HostDataPurge.shared.remove(host: id"))
        XCTAssertTrue(close.upperBound < purge.lowerBound, "the removed host's views detach before its stores are removed")
        let unbind = try LoomSource.slice(window, from: "func unbind(_ id: UUID)", to: "private func installCallbacks(")
        XCTAssertTrue(unbind.contains("browsers.removeValue(forKey: id)?.shutdown()"))
        XCTAssertTrue(unbind.contains("session.detach()"))
        XCTAssertTrue(remove.contains("BrowserTabsController.forgetStore(id)"))
        XCTAssertTrue(remove.contains("BrowserCookieSettings.remove(host: id)"))
        XCTAssertTrue(try LoomSource.slice(app, from: "func applicationDidFinishLaunching(", to: "HostStore.shared.ensureLocalHost()").contains("HostDataPurge.shared.retryPending()"))
        let confirmation = try LoomSource.slice(LoomSource.read("HostActions.swift"), from: "private func confirmRemove(", to: "// MARK: Sheets")
        XCTAssertTrue(confirmation.contains("浏览器 Cookie、登录态"))
        XCTAssertTrue(confirmation.contains("远程上的 Argo、终端和文件不受影响"))
        XCTAssertTrue(confirmation.contains("guard response == .alertFirstButtonReturn else { return }"), "host removal still requires confirmation")
        let purgeSource = try LoomSource.read("HostDataPurge.swift")
        XCTAssertTrue(purgeSource.contains("WKWebsiteDataStore.remove(forIdentifier:"))
        XCTAssertTrue(purgeSource.contains("queue.done("), "only a confirmed removal leaves the queue")
        XCTAssertTrue(purgeSource.contains("guard existing.contains(id) else { queue.done(id); continue }"), "a store that never existed is not created to be removed")
        XCTAssertTrue(purgeSource.contains("NSLog(") && purgeSource.contains("Notifier.post("), "a failure is shown, not swallowed")
    }

    func testHostStoreDeleteDelegatesWebKitPurgeWithoutPoisoningStorageError() throws {
        let store = try LoomSource.read("HostStore.swift")
        let deleteBody = try LoomSource.slice(store, from: "func delete(_ id: UUID, completion:", to: "/// Local ports")
        XCTAssertTrue(deleteBody.contains("persist()"))
        XCTAssertFalse(deleteBody.contains("storageError"),
                       "transient cleanup failures must not clobber or permanently poison HostStore.storageError")
        XCTAssertTrue(deleteBody.contains("completion?(reported)"))

        let tabs = try LoomSource.read("BrowserTabs.swift")
        XCTAssertFalse(tabs.contains("WKWebsiteDataStore.remove(forIdentifier:"),
                       "BrowserTabs must not race WebKit teardown with an immediate remove alongside HostDataPurge")
        let purge = try LoomSource.slice(tabs, from: "static func purgeStore(hostID: UUID, completion:", to: "private let cookieSettings:")
        XCTAssertTrue(purge.contains("stores.removeValue(forKey: hostID)"))
        XCTAssertTrue(purge.contains("DataStorePurgeQueue().pending"))
        XCTAssertTrue(purge.contains("HostDataPurge.shared.remove(host: hostID"))
        XCTAssertTrue(purge.contains("completion(error)"))
    }
}
