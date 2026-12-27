import Foundation
import XCTest
@testable import LoomKit

final class FilePreviewNavigationTests: XCTestCase {
    private let page = "http://127.0.0.1:4413"
    private let blob = "blob:http://127.0.0.1:4413/b166a74c-8dc5-4f25-9813-f8d053ebfdc9"

    private func allows(_ url: String, source: String? = "http://127.0.0.1:4413",
                        sourceMain: Bool = true, targetMain: Bool = false,
                        download: Bool = false, pageOrigin: String = "http://127.0.0.1:4413") -> Bool {
        FilePreviewNavigation.allowsBlobFrame(url: URL(string: url)!, pageOrigin: pageOrigin,
                                             sourceOrigin: source, sourceIsMainFrame: sourceMain,
                                             targetIsMainFrame: targetMain, shouldPerformDownload: download)
    }

    func testTrustedPageMayLoadItsBlobInAChildFrame() {
        XCTAssertTrue(allows(blob))
        XCTAssertTrue(allows("blob:http://127.0.0.1:52001/id", source: "http://127.0.0.1:52001",
                             pageOrigin: "http://127.0.0.1:52001"), "use the session port, not a fixed port")
    }

    func testMainNavigationPopupsAndDownloadsAreOutsideThePreviewException() {
        XCTAssertFalse(allows(blob, targetMain: true), "missing targetFrame also maps to main in the delegate")
        XCTAssertFalse(allows(blob, download: true))
        XCTAssertFalse(allows(blob, targetMain: true, download: true))
    }

    func testOnlyTheTrustedMainPageCanInitiateThePreview() {
        XCTAssertFalse(allows(blob, sourceMain: false), "same-origin children do not inherit the exception")
        for source in [nil, "null", "https://example.invalid", "http://127.0.0.1:4414",
                       "http://localhost:4413", "blob:\(page)/id"] {
            XCTAssertFalse(allows(blob, source: source), "source: \(source ?? "nil")")
        }
    }

    func testBlobCreatorOriginMustMatchTheExactPageOrigin() {
        for url in ["blob:https://example.invalid/id", "blob:http://127.0.0.1:4414/id",
                    "blob:http://127.0.0.1:44130/id", "blob:http://127.0.0.1:4413.evil.invalid/id",
                    "blob:http://127.0.0.1:4413@evil.invalid/id", "blob:http://localhost:4413/id",
                    "blob:https://127.0.0.1:4413/id", "blob:null/id", "blob:blob:\(page)/id",
                    "https://example.invalid/", "\(page)/preview.html", "file:///tmp/preview.html",
                    "data:text/html,preview", "about:blank"] {
            XCTAssertFalse(allows(url), url)
        }
        XCTAssertFalse(allows(blob, pageOrigin: page + "/"))
    }

    func testDelegateChecksLocalNavigationAndDownloadsBeforeBlobPreview() throws {
        let source = try LoomSource.read("LoomWindow.swift")
        let policy = try LoomSource.slice(source, from: "    func webView(_ webView: WKWebView, decidePolicyFor action:",
                                         to: "    func webView(_ webView: WKWebView, navigationAction:")
        let preview = try XCTUnwrap(policy.range(of: "if FilePreviewNavigation.allowsBlobFrame("))
        for boundary in ["WorkspaceOrigin.allowsAboutFrame(", "NativeApprovalDocument.allowsNavigation(", "{ return .download }"] {
            XCTAssertLessThan(try XCTUnwrap(policy.range(of: boundary)).lowerBound, preview.lowerBound)
        }
        let call = try LoomSource.slice(policy, from: "if FilePreviewNavigation.allowsBlobFrame(", to: "if [\"http\", \"https\"]")
        for input in ["url: url", "pageOrigin: pageOrigin", "sourceOrigin: source",
                      "sourceIsMainFrame: action.sourceFrame.isMainFrame", "targetIsMainFrame: targetIsMain",
                      "shouldPerformDownload: action.shouldPerformDownload", "return .allow"] {
            XCTAssertTrue(call.contains(input), input)
        }
        XCTAssertTrue(policy.contains("let targetIsMain = action.targetFrame?.isMainFrame ?? true"))
    }
}
