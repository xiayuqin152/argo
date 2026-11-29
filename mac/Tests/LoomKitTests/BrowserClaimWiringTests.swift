import Foundation
import XCTest

/// The `loomd ui url` claim token, pinned by the AppKit sources that carry it:
/// loomd gives the page a one-time token, the page puts it on the native
/// `open`, the shell on its `adopt` message, and loomd claims only that
/// adoption. A page the user opens by hand has none.
final class BrowserClaimWiringTests: XCTestCase {
    func testClaimTokenTravelsFromTheOpenRequestToTheAdoptMessage() throws {
        let tabs = try LoomSource.read("BrowserTabs.swift")
        let request = try LoomSource.slice(tabs, from: "struct BrowserAdoptRequest {", to: "struct BrowserUIRequest {")
        XCTAssertTrue(request.contains("var claim: String?"))
        let open = try LoomSource.slice(tabs, from: "case \"open\":", to: "case \"close\":")
        XCTAssertTrue(open.contains("if let claim = body[\"claim\"] as? String, !claim.isEmpty { request.claim = claim }"),
                      "the page's open request carries the token onto the adopt request")
        let host = try LoomSource.read("BrowserHost.swift")
        let adopt = try LoomSource.slice(host, from: "private func sendAdopt(", to: "private func sendUI(")
        XCTAssertTrue(adopt.contains("if let claim = request.claim { message[\"claim\"] = claim }"))
    }

    /// Only a tab opened by the page's open request can carry a token: popups,
    /// links and reopened tabs are adopted without one, so loomd never gives
    /// them to an Agent.
    func testOnlyThePageOpenRequestCarriesAToken() throws {
        let tabs = try LoomSource.read("BrowserTabs.swift")
        XCTAssertEqual(tabs.components(separatedBy: "request.claim = ").count - 1, 1)
        XCTAssertEqual(tabs.components(separatedBy: "body[\"claim\"]").count - 1, 1)
    }

    /// Both ready messages tell loomd this shell sends tokens, which is what
    /// stops loomd matching an adoption without one by URL.
    func testBothReadyMessagesAnnounceClaims() throws {
        let host = try LoomSource.read("BrowserHost.swift")
        let ready = host.components(separatedBy: "send([\"type\": \"ready\"")
        XCTAssertEqual(ready.count - 1, 2)
        for part in ready.dropFirst() {
            let message = try LoomSource.slice("send([\"type\": \"ready\"" + part, from: "send(", to: "])")
            XCTAssertTrue(message.contains("\"claims\": true"), message)
        }
    }
}
