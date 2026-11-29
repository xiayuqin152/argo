import XCTest
@testable import LoomKit

final class BrowserAddressSuggestTests: XCTestCase {
    private func tab(_ url: String, _ title: String) -> BrowserAddressSuggest.Item {
        .init(url: url, title: title, source: .tab)
    }
    private func visit(_ url: String, _ title: String, _ visits: Int, _ last: Double) -> BrowserAddressSuggest.Item {
        .init(url: url, title: title, source: .history, visits: visits, lastVisited: last)
    }

    func testNormalizeDropsTheSchemeAndWWW() {
        XCTAssertEqual(BrowserAddressSuggest.normalize("  HTTPS://WWW.Console.Example.com/A  "), "console.example.com/a")
        XCTAssertEqual(BrowserAddressSuggest.normalize("http://console.example.com"), "console.example.com")
        XCTAssertEqual(BrowserAddressSuggest.normalize("www.Console.Example.com"), "console.example.com")
    }

    func testPrefixBeatsAContainsMatchEvenWithMoreVisits() {
        let got = BrowserAddressSuggest.candidates(
            query: "prefix",
            tabs: [],
            history: [visit("https://prefix.example.com/alpha", "前缀", 1, 1),
                      visit("https://other.example.com/x-prefix", "包含", 999, 9999)])
        XCTAssertEqual(got.map(\.url), ["https://prefix.example.com/alpha",
                                        "https://other.example.com/x-prefix"])
    }

    func testOpenTabsPrecedeHistoryInsideTheSameClass() {
        let got = BrowserAddressSuggest.candidates(
            query: "console",
            tabs: [tab("https://console.example.com/open", "打开着")],
            history: [visit("https://console.example.com/visited", "访问过", 99, 200)])
        XCTAssertEqual(got.map { ($0.url, $0.source) }.map { "\($0.0)|\($0.1.rawValue)" }, [
            "https://console.example.com/open|tab",
            "https://console.example.com/visited|history",
        ])
    }

    func testHistoryIsVisitsThenRecencyAndOneRowPerURL() {
        let got = BrowserAddressSuggest.candidates(
            query: "example",
            tabs: [tab("https://example.com/tab", "标签")],
            history: [
                visit("https://example.com/tab", "标签", 1000, 3000),
                visit("https://example.com/less", "较少", 2, 9000),
                visit("https://example.com/more", "较多", 7, 1000),
                visit("https://example.com/newer", "同次数更新", 2, 9999),
            ])
        XCTAssertEqual(got.map(\.url), [
            "https://example.com/tab",
            "https://example.com/more",
            "https://example.com/newer",
            "https://example.com/less",
        ])
    }

    func testAtMostEightRowsAndEmptyQuery() {
        let history = (0..<20).map { visit("https://console.example.com/\($0)", "页 \($0)", 1, Double($0)) }
        let got = BrowserAddressSuggest.candidates(query: "console", tabs: [], history: history)
        XCTAssertEqual(got.count, BrowserAddressSuggest.maxCandidates)
        XCTAssertTrue(BrowserAddressSuggest.candidates(query: "   ", tabs: [], history: history).isEmpty)
        XCTAssertTrue(BrowserAddressSuggest.candidates(query: "file",
                                                       tabs: [tab("file:///tmp/a", "a")],
                                                       history: [visit("about:blank", "b", 1, 1)]).isEmpty)
    }

    func testTitlePrefixAlsoCountsAsAPrefix() {
        let got = BrowserAddressSuggest.candidates(
            query: "控制台",
            tabs: [tab("https://other.example.com/x", "控制台 X")],
            history: [visit("https://console.example.com/", "登录", 50, 50)])
        XCTAssertEqual(got.map(\.url), ["https://other.example.com/x"])
    }
}
