import Foundation
import XCTest
@testable import LoomKit

final class BrowserClientTests: XCTestCase {
    func testLinkModifiersKeepServerAndExternalRouting() {
        XCTAssertEqual(LinkRule.target(command: true, option: false), .loom)
        XCTAssertEqual(LinkRule.target(command: true, option: true), .system)
        XCTAssertEqual(LinkRule.target(command: true, option: true, swap: true), .loom)
        XCTAssertEqual(LinkRule.target(command: false, option: false), .none)
    }
    func testInternalCopyIsExcludedFromPublicMacOperations() throws {
        XCTAssertNil(MacCapOp.named(BrowserScreenshotCopy.op))
        XCTAssertTrue(MacCapOp.hostNames.contains(BrowserScreenshotCopy.op))
        let frame: [String: Any] = ["id": 7, "op": BrowserScreenshotCopy.op, "caller": ["run": "r1", "terminal": "term1"], "args": ["png": "", "bytes": 0]]
        guard case .failure = MacCapRequest.parse(frame) else { return XCTFail("public parser accepted internal adapter") }
        let request = try MacCapRequest.parse(frame, allowBrowserCopy: true).get()
        XCTAssertEqual(request.run, "r1")
        XCTAssertEqual(request.terminal, "term1")
        XCTAssertEqual(request.op.capability, .clipboard)
    }
    func testScreenshotCopyRequiresClipboardSwitchAndGrant() {
        XCTAssertThrowsError(try BrowserScreenshotCopy.authorize(.init(enabled: false))) { error in
            XCTAssertEqual((error as? MacCapError)?.code, .clipboardOff)
        }
        XCTAssertThrowsError(try BrowserScreenshotCopy.authorize(.init(enabled: true, grants: ["clipboard": .ask])))
        XCTAssertNoThrow(try BrowserScreenshotCopy.authorize(.init(enabled: true, grants: ["clipboard": .session])))
        XCTAssertNoThrow(try BrowserScreenshotCopy.authorize(.init(enabled: true)))
    }
    func testScreenshotCopyValidatesPNGAndExactSize() throws {
        let data = Data(base64Encoded: "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8/x8AAwMCAO+a0x8AAAAASUVORK5CYII=")!
        let args: [String: Any] = ["png": data.base64EncodedString(), "bytes": data.count]
        XCTAssertEqual(try BrowserScreenshotCopy.png(args), data)
        XCTAssertThrowsError(try BrowserScreenshotCopy.png(["png": data.base64EncodedString(), "bytes": data.count + 1]))
        XCTAssertThrowsError(try BrowserScreenshotCopy.png(["png": data.base64EncodedString(), "bytes": true]))
        XCTAssertThrowsError(try BrowserScreenshotCopy.png(["png": "not png", "bytes": 7]))
        XCTAssertThrowsError(try BrowserScreenshotCopy.png(["png": data.base64EncodedString(), "bytes": data.count, "path": "/tmp/arbitrary"]))
        var enormous = data
        enormous.replaceSubrange(16..<24, with: [255,255,255,255,255,255,255,255])
        XCTAssertThrowsError(try BrowserScreenshotCopy.png(["png": enormous.base64EncodedString(), "bytes": enormous.count]))
    }
}
