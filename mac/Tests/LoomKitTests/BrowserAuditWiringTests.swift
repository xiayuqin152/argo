import Foundation
import XCTest

final class BrowserAuditWiringTests: XCTestCase {
    func testReadyBindsHostIdentityAndCatalogReceiptFollowsApplication() throws {
        let source = try LoomSource.read("BrowserHost.swift")
        let ready = source.components(separatedBy: "send([\"type\": \"ready\"")
        XCTAssertEqual(ready.count - 1, 2)
        for part in ready.dropFirst() {
            let message = try LoomSource.slice("send([\"type\": \"ready\"" + part, from: "send(", to: "])")
            XCTAssertTrue(message.contains("\"hostID\": tabs.hostID.uuidString.lowercased()"))
        }
        let apply = try LoomSource.slice(source, from: "private func apply(_ catalog:", to: "private func pruneOpenTabs()")
        let applied = try LoomSource.slice(apply, from: "if applied {", to: "pruneOpenTabs()")
        XCTAssertTrue(applied.contains("\"type\": \"catalogApplied\""))
        XCTAssertTrue(applied.contains("\"epoch\": epoch"))
        XCTAssertTrue(applied.contains("\"hostID\": tabs.hostID.uuidString.lowercased()"))
        XCTAssertTrue(applied.contains("\"revision\": catalog.revision"))
        for field in ["\"url\"", "\"title\"", "\"run\"", "\"action\"", "\"cookie\""] {
            XCTAssertFalse(applied.contains(field), "catalog receipt must not accept event content: \(field)")
        }
    }
}
