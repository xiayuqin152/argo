import Foundation
import XCTest
@testable import LoomKit

final class BrowserAddressHistoryTests: XCTestCase {
    func testRecordCountsVisitsAndKeepsOneEntryPerURL() {
        var prefs = BrowserVisitPrefs()
        prefs.record(url: "https://console.example.com/a", title: "控制台", at: 100)
        prefs.record(url: "https://console.example.com/a", title: "控制台 A", at: 200)
        XCTAssertEqual(prefs.entries.count, 1)
        XCTAssertEqual(prefs.entries[0].visits, 2)
        XCTAssertEqual(prefs.entries[0].lastVisited, 200)
        XCTAssertEqual(prefs.entries[0].title, "控制台 A", "a later title wins")
    }

    func testRankingIsVisitsThenRecency() {
        var prefs = BrowserVisitPrefs()
        prefs.record(url: "https://a.example.com/", title: "A", at: 10)
        prefs.record(url: "https://b.example.com/", title: "B", at: 20)
        prefs.record(url: "https://b.example.com/", title: "B", at: 30)
        prefs.record(url: "https://c.example.com/", title: "C", at: 40)
        prefs.record(url: "https://b.example.com/", title: "B", at: 50)
        XCTAssertEqual(prefs.ranked().map(\.url), [
            "https://b.example.com/",   // 3 visits
            "https://c.example.com/",   // 1 visit, newer than A
            "https://a.example.com/",
        ])
    }

    func testTheLimitDropsTheOldestVisit() {
        var prefs = BrowserVisitPrefs()
        for i in 0..<(BrowserVisitPrefs.maxEntries + 5) {
            prefs.record(url: "https://example.com/\(i)", title: "页 \(i)", at: Double(i))
        }
        XCTAssertEqual(prefs.entries.count, BrowserVisitPrefs.maxEntries)
        XCTAssertNil(prefs.entries.first { $0.url == "https://example.com/0" }, "the oldest URLs are evicted")
        XCTAssertNil(prefs.entries.first { $0.url == "https://example.com/4" })
        XCTAssertNotNil(prefs.entries.first { $0.url == "https://example.com/5" })
        XCTAssertNotNil(prefs.entries.first { $0.url == "https://example.com/\(BrowserVisitPrefs.maxEntries + 4)" })
    }

    func testClearEmptiesTheStore() {
        var prefs = BrowserVisitPrefs(entries: [BrowserVisit(url: "https://example.com/", title: "E", visits: 1, lastVisited: 1)])
        XCTAssertEqual(prefs.entries.count, 1)
        prefs.clear()
        XCTAssertEqual(prefs, BrowserVisitPrefs())
    }

    func testOnlyHttpPagesWithAHostAreKept() {
        var prefs = BrowserVisitPrefs()
        for url in ["file:///tmp/x", "about:blank", "javascript:alert(1)", "https://", "http:///nohost", "not a url"] {
            prefs.record(url: url, title: "x", at: 1)
        }
        XCTAssertTrue(prefs.entries.isEmpty)
        XCTAssertTrue(BrowserVisitPrefs.accepts(url: "https://console.example.com/a"))
        XCTAssertTrue(BrowserVisitPrefs.accepts(url: "http://127.0.0.1:3430/"))
        XCTAssertFalse(BrowserVisitPrefs.accepts(url: "ftp://console.example.com/a"))
        XCTAssertFalse(BrowserVisitPrefs.accepts(url: ""))
    }

    func testTitleUpdatesDoNotCountAnotherVisit() {
        var prefs = BrowserVisitPrefs()
        prefs.record(url: "https://console.example.com/a", title: "", at: 100)
        XCTAssertTrue(prefs.updateTitle(url: "https://console.example.com/a", title: "控制台"))
        XCTAssertEqual(prefs.entries[0].title, "控制台")
        XCTAssertEqual(prefs.entries[0].visits, 1)
        XCTAssertFalse(prefs.updateTitle(url: "https://console.example.com/a", title: "控制台"), "same title: nothing to persist")
        XCTAssertFalse(prefs.updateTitle(url: "https://console.example.com/missing", title: "x"), "no entry, no new visit")
        XCTAssertEqual(prefs.entries.count, 1)
    }

    func testDecodingSanitizesADamagedValue() throws {
        let entries = [
            BrowserVisit(url: "https://a.example.com/", title: "A", visits: 2, lastVisited: 10),
            BrowserVisit(url: "https://a.example.com/", title: "A2", visits: 3, lastVisited: 20),
            BrowserVisit(url: "file:///tmp/x", title: "bad", visits: 1, lastVisited: 1),
            BrowserVisit(url: "https://b.example.com/", title: "B", visits: 0, lastVisited: 1),
        ]
        let data = try JSONEncoder().encode(["entries": entries])
        let prefs = try JSONDecoder().decode(BrowserVisitPrefs.self, from: data)
        XCTAssertEqual(prefs.entries.map(\.url), ["https://a.example.com/"])
        XCTAssertEqual(prefs.entries[0].visits, 3)
        XCTAssertEqual(prefs.entries[0].title, "A2")
    }

    func testStoredURLsDropUserinfoFragmentAndSecretQueries() {
        var prefs = BrowserVisitPrefs()
        prefs.record(url: "https://user:pw@console.example.com/cb?code=abc&state=1#access_token=xyz", title: "回调", at: 1)
        prefs.record(url: "https://console.example.com/doc?page=2#section", title: "文档", at: 2)
        prefs.record(url: "https://console.example.com/plain#frag", title: "纯路径", at: 3)
        prefs.record(url: "https://console.example.com/token?x=Abcdefghijklmnopqrstuvwxyz0123456789", title: "令牌", at: 4)
        XCTAssertEqual(prefs.entries.map(\.url), [
            "https://console.example.com/cb?state=1",      // only `code` is removed; the rest of the query survives
            "https://console.example.com/doc?page=2",      // an ordinary query stays
            "https://console.example.com/plain",           // the fragment is always dropped
            "https://console.example.com/token",           // the only parameter is a token: no query left
        ])
    }

    func testQueryParametersAreFilteredOneByOne() {
        // A `+`-joined search term is a space, not a token-looking value.
        XCTAssertEqual(BrowserRedact.historyURL("https://www.google.com/search?q=How+to+configure+Kubernetes+Ingress+2024"),
                       "https://www.google.com/search?q=How+to+configure+Kubernetes+Ingress+2024")
        // Only the token-looking parameter goes; q and source stay.
        XCTAssertEqual(BrowserRedact.historyURL("https://www.google.com/search?q=foo&source=hp&iflsig=AL9hbdgAAAAAabcdefghijklmnopqrstu0123456789"),
                       "https://www.google.com/search?q=foo&source=hp")
        // A secret-named parameter goes; the other stays.
        XCTAssertEqual(BrowserRedact.historyURL("https://console.example.com/view?id=42&key=abc"),
                       "https://console.example.com/view?id=42")
        // The OAuth implicit token lives in the fragment: the whole fragment goes.
        XCTAssertEqual(BrowserRedact.historyURL("https://app.example.com/cb?id=42#access_token=secret"),
                       "https://app.example.com/cb?id=42")
        // If every parameter is removed, the query is gone.
        XCTAssertEqual(BrowserRedact.historyURL("https://console.example.com/view?key=abc&token=def"),
                       "https://console.example.com/view")
    }

    func testTitleAndURLLimits() {
        var prefs = BrowserVisitPrefs()
        prefs.record(url: "https://console.example.com/a", title: String(repeating: "标", count: 400), at: 1)
        XCTAssertEqual(prefs.entries[0].title.count, BrowserVisitPrefs.maxTitleLength)
        prefs.record(url: "https://console.example.com/" + String(repeating: "x", count: BrowserVisitPrefs.maxURLLength), title: "太长", at: 2)
        XCTAssertEqual(prefs.entries.count, 1, "a URL over 1024 characters is not stored")
    }

    func testRemovingTheHostRemovesItsHistory() {
        let suite = "loom.browser.history.remove." + UUID().uuidString
        let defaults = UserDefaults(suiteName: suite)!
        defer { defaults.removePersistentDomain(forName: suite) }
        let host = UUID()
        var prefs = BrowserVisitPrefs()
        prefs.record(url: "https://console.example.com/", title: "A", at: 1)
        BrowserHistorySettings(host: host, defaults: defaults).visits = prefs
        BrowserHistorySettings(host: host, defaults: defaults).removeAll()
        XCTAssertEqual(BrowserHistorySettings(host: host, defaults: defaults).visits, BrowserVisitPrefs())
    }

    func testTitleWriteThrottleIsOncePerTenSeconds() {
        var throttle = BrowserTitleWriteThrottle()
        XCTAssertTrue(throttle.due(url: "u", now: 100))
        throttle.wrote(url: "u", now: 100)
        XCTAssertFalse(throttle.due(url: "u", now: 101))
        XCTAssertEqual(throttle.wait(url: "u", now: 101), 9, accuracy: 0.001)
        XCTAssertTrue(throttle.due(url: "u", now: 110))
        XCTAssertTrue(throttle.due(url: "other", now: 101), "each URL has its own interval")
    }

    func testVisitPolicySkipsReloadsAndRestoredTabs() {
        let policy = BrowserVisitPolicy()
        XCTAssertTrue(policy.counts(reload: false, restored: false))
        XCTAssertFalse(policy.counts(reload: true, restored: false))
        XCTAssertFalse(policy.counts(reload: false, restored: true))
        XCTAssertFalse(policy.counts(reload: true, restored: true))
    }

    func testEachLoomHostHasItsOwnHistory() {
        let suite = "loom.browser.history.tests." + UUID().uuidString
        let defaults = UserDefaults(suiteName: suite)!
        defer { defaults.removePersistentDomain(forName: suite) }
        let a = UUID(), b = UUID()
        let store = BrowserHistorySettings(host: a, defaults: defaults)
        var prefs = BrowserVisitPrefs()
        prefs.record(url: "https://console.example.com/", title: "A", at: 1)
        store.visits = prefs
        XCTAssertEqual(BrowserHistorySettings(host: a, defaults: defaults).visits.entries.count, 1)
        XCTAssertEqual(BrowserHistorySettings(host: b, defaults: defaults).visits, BrowserVisitPrefs(),
                       "another Argo host must not see this history")
        BrowserHistorySettings(host: a, defaults: defaults).visits.clear()
        XCTAssertTrue(BrowserHistorySettings(host: a, defaults: defaults).visits.entries.isEmpty)
    }

    /// D50 Q3 / S12: a confirmed domain cleanup also drops the visits to the
    /// purged domains (the host or a subdomain), and only those.
    func testRemovingDomainsDropsOnlyThoseHostsVisits() {
        var prefs = BrowserVisitPrefs()
        prefs.record(url: "https://corp.example/a", title: "A", at: 1)
        prefs.record(url: "https://cloud.corp.example/b", title: "B", at: 2)
        prefs.record(url: "https://notcorp.example/c", title: "C", at: 3)
        prefs.record(url: "https://example.com/d", title: "D", at: 4)
        let result = prefs.removing(domains: ["corp.example"])
        XCTAssertEqual(result.removed, 2)
        XCTAssertEqual(Set(result.prefs.entries.map(\.url)), ["https://notcorp.example/c", "https://example.com/d"])
        XCTAssertEqual(prefs.removing(domains: ["nothing.example"]).removed, 0)
    }

    func testHistoryCacheSuggestsIdenticallyWithoutRepeatedDecodesAndInvalidatesOnExternalChange() {
        let suite = "loom.browser.history.cache." + UUID().uuidString
        let defaults = UserDefaults(suiteName: suite)!
        defer { defaults.removePersistentDomain(forName: suite) }
        let host = UUID()
        var seeded = BrowserVisitPrefs()
        for i in 0..<BrowserVisitPrefs.maxEntries {
            seeded.record(url: "https://app-\(i).example.com/path/\(i)", title: "Service \(i)", at: Double(i + 1))
        }
        seeded.record(url: "https://www.console.example.com/dash", title: "Console Home", at: 2000)
        seeded.record(url: "https://www.console.example.com/dash", title: "Console Home", at: 2001)
        let settings = BrowserHistorySettings(host: host, defaults: defaults)
        settings.visits = seeded

        let cache = BrowserHistoryCache(host: host, defaults: defaults, writeDelay: 0.05)
        let tabs = [BrowserAddressSuggest.Item(url: "https://console.example.com/live", title: "Live Tab", source: .tab)]
        let rawHistory = seeded.entries.map {
            BrowserAddressSuggest.Item(url: $0.url, title: $0.title, source: .history, visits: $0.visits, lastVisited: $0.lastVisited)
        }

        // Multiple queries reuse the single in-memory decode and match BrowserAddressSuggest.candidates identically.
        for q in ["console", "app-99", "service 500", "example.com"] {
            let expected = BrowserAddressSuggest.candidates(query: q, tabs: tabs, history: rawHistory)
            let actual = cache.suggest(query: q, tabs: tabs)
            XCTAssertEqual(actual, expected, "query \(q)")
        }
        XCTAssertEqual(cache.decodeCount, 1, "repeated queries must perform zero additional JSON decodes")

        // record and updateTitle update in-memory state immediately and flush to UserDefaults.
        cache.record(url: "https://fresh.example.com/run", title: "", at: 3000)
        XCTAssertTrue(cache.updateTitle(url: "https://fresh.example.com/run", title: "Fresh Page"))
        XCTAssertEqual(cache.suggest(query: "fresh", tabs: []).first?.title, "Fresh Page")
        cache.flushSync()
        XCTAssertTrue(settings.visits.entries.contains { $0.url == "https://fresh.example.com/run" && $0.title == "Fresh Page" })

        // External DomainCleanup mutation invalidates the cache immediately.
        let filtered = settings.visits.removing(domains: ["fresh.example.com"])
        settings.visits = filtered.prefs
        XCTAssertTrue(cache.suggest(query: "fresh", tabs: []).isEmpty, "external purge must invalidate cached history")
        XCTAssertEqual(cache.decodeCount, 2)

        // External removeAll invalidates the cache too.
        settings.removeAll()
        XCTAssertTrue(cache.suggest(query: "console", tabs: []).isEmpty)
        XCTAssertEqual(cache.decodeCount, 3)
    }
}
