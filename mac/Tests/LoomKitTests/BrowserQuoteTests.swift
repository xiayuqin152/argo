import Foundation
import XCTest
@testable import LoomKit

/// B-05: the browser pane's 「引用给 Agent」/「引用此页」 decisions, plus the AppKit
/// call sites (which `swift test` on Linux cannot build) pinned by reading them.
final class BrowserQuoteTests: XCTestCase {
    func testSelectionEntryOnlyWhenWebKitOffersCopy() {
        XCTAssertEqual(BrowserQuote.entries(identifiers: ["WKMenuItemIdentifierReload"], actions: ["reload:"]).map(\.kind), [.page])
        XCTAssertEqual(BrowserQuote.entries(identifiers: ["WKMenuItemIdentifierCopy", "WKMenuItemIdentifierLookUp"], actions: []).map(\.kind), [.selection, .page])
        XCTAssertEqual(BrowserQuote.entries(identifiers: [], actions: ["copy:"]).map(\.title), ["引用给 Agent", "引用此页"])
    }

    func testFirstSelectionAsksTheMainFrameFirst() {
        XCTAssertNil(BrowserQuote.firstSelection([nil, "  \n", ""]))
        XCTAssertEqual(BrowserQuote.firstSelection(["", nil, "iframe 里的字", "later"]), "iframe 里的字")
        XCTAssertEqual(BrowserQuote.firstSelection(["主页面", "iframe"]), "主页面")
    }

    func testEventCarriesTheSelectionOrSaysWhyNot() {
        let ok = BrowserQuote.event(ws: "w1", tab: "t3", kind: .selection, text: "选中的\n文字", title: "文档", url: "https://example.test/a")
        XCTAssertEqual(ok["type"] as? String, "quote")
        XCTAssertEqual(ok["kind"] as? String, "selection")
        XCTAssertEqual(ok["text"] as? String, "选中的\n文字")
        XCTAssertEqual(ok["tab"] as? String, "t3")
        XCTAssertNil(ok["error"])
        let none = BrowserQuote.event(ws: "w1", tab: "t3", kind: .selection, text: nil, title: "", url: "")
        XCTAssertEqual(none["error"] as? String, "网页里没有选中文字")
        let big = BrowserQuote.event(ws: "w1", tab: "t3", kind: .selection, text: String(repeating: "中", count: BrowserQuote.maxText / 3 + 1), title: "", url: "")
        XCTAssertEqual(big["error"] as? String, "选中内容超过 64 KiB，请缩小选区")
        XCTAssertNil(big["text"], "an oversized selection never crosses the bridge")
        let page = BrowserQuote.event(ws: "w1", tab: "t3", kind: .page, text: "ignored", title: "文档", url: "https://example.test/a")
        XCTAssertEqual(page["kind"] as? String, "page")
        XCTAssertNil(page["text"])
        XCTAssertEqual(page["url"] as? String, "https://example.test/a")
    }

    /// FT42-02: the page's command quotes the selection, or the page when none.
    func testCommandQuotesTheSelectionOrElseThePage() {
        let sel = BrowserQuote.commandEvent(ws: "w1", tab: "t3", text: "跳过时长默认 5 s", title: "PRD", url: "https://example.test/prd")
        XCTAssertEqual(sel["kind"] as? String, "selection")
        XCTAssertEqual(sel["text"] as? String, "跳过时长默认 5 s")
        for none in [nil, " \n"] as [String?] {
            let page = BrowserQuote.commandEvent(ws: "w1", tab: "t3", text: none, title: "PRD", url: "https://example.test/prd")
            XCTAssertEqual(page["kind"] as? String, "page")
            XCTAssertNil(page["error"])
            XCTAssertEqual(page["title"] as? String, "PRD")
        }
        let big = BrowserQuote.commandEvent(ws: "w1", tab: "t3", text: String(repeating: "a", count: BrowserQuote.maxText + 1), title: "", url: "")
        XCTAssertEqual(big["error"] as? String, "选中内容超过 64 KiB，请缩小选区", "an oversized selection is refused, not quoted as the page")
        XCTAssertTrue(ShellCapability.all.contains(ShellCapability.browserQuote))
        XCTAssertTrue(CommandMenu.all.contains { $0.id == "quoteSelection" && $0.key == "l" && $0.modifiers == [.command, .shift] }, "⇧⌘L reaches the page from the native view")
    }

    func testTheBrowserViewAddsTheEntriesAndTheControllerReadsTheSelectionInTheAgentWorld() throws {
        let src = try LoomSource.read("BrowserTabs.swift")
        let menu = try LoomSource.slice(src, from: "override func willOpenMenu(_ menu: NSMenu, with event: NSEvent)", to: "@objc private func quoteFromMenu")
        XCTAssertTrue(menu.contains("super.willOpenMenu(menu, with: event)"), "WebKit's own items stay")
        XCTAssertTrue(menu.contains("BrowserQuote.entries("), "the entries come from BrowserQuote")
        XCTAssertTrue(menu.contains("menu.insertItem("))
        let make = try LoomSource.slice(src, from: "private func makeView(tabID: String", to: "func webView(for id: String")
        XCTAssertTrue(make.contains("view.quote = {"), "every tab's view is wired")
        let quote = try LoomSource.slice(src, from: "private func quote(_ view: LoomBrowserView, _ kind: BrowserQuote.Kind", to: "// MARK: Element pick")
        XCTAssertTrue(quote.contains("contentWorld: Self.agentWorld"), "the page's own scripts cannot see or fake the read")
        XCTAssertTrue(quote.contains("BrowserQuote.selectionScript"))
        XCTAssertTrue(quote.contains("for frame in view.frameInfos.values where !frame.isMainFrame"), "a selection inside an iframe is found")
        XCTAssertEqual(quote.components(separatedBy: "BrowserQuote.event(").count - 1, 2, "both kinds go out as one quote event")
        XCTAssertTrue(quote.contains("orPage ? BrowserQuote.commandEvent("), "the page's command falls back to the page")
        let command = try LoomSource.slice(src, from: "case \"quote\":", to: "case \"pick\":")
        XCTAssertTrue(command.contains("catalog.tab(tab)?.ws == ws") && command.contains("quote(view, .selection, orPage: true)"), "op quote reads only that workspace's tab")
    }
}
