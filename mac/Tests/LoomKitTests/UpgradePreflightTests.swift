import Foundation
import XCTest
@testable import LoomKit

/// D68: a gateway with `upgrade-preflight` refuses a ptyd change that would
/// strand live terminals, lists them and returns a code; the Mac asks with
/// the list and retries with exactly that code (force alone does not pass).
final class UpgradePreflightTests: XCTestCase {
    func testAPTYDRefusalWithTerminalsBecomesStrandsTerminals() throws {
        let line = Data(#"{"ok":false,"code":"ptyd_mismatch","error":"argo 3.0 接不回 2 个终端","terminals":[{"id":"t1","title":"vim","cwd":"/a"},{"id":"t2"}],"confirm":"c0de"}"#.utf8)
        let reply = try GatewayReply.parse(line)
        XCTAssertEqual(reply.failure, .strandsTerminals("argo 3.0 接不回 2 个终端", terminals: ["「vim」（/a）", "「t2」"], confirm: "c0de"))
        XCTAssertEqual(reply.failure?.errorDescription, "argo 3.0 接不回 2 个终端")
        // A refusal without a code (an older gateway) stays a plain rejection.
        let old = try GatewayReply.parse(Data(#"{"ok":false,"code":"ptyd_mismatch","error":"新版 ptyd 协议 v2"}"#.utf8))
        XCTAssertEqual(old.failure, .rejected("新版 ptyd 协议 v2"))
    }

    func testConfirmTerminalsIsOnlySentWithACode() throws {
        let credential = GatewayCredential(device: "test", token: String(repeating: "a", count: 64))
        let plain = GatewayHeader.upgrade(credential: credential, sha256: String(repeating: "b", count: 64), size: 1, force: false)
        var object = try XCTUnwrap(JSONSerialization.jsonObject(with: plain.line()) as? [String: Any])
        XCTAssertNil(object["confirmTerminals"])
        let confirmed = GatewayHeader.upgrade(credential: credential, sha256: String(repeating: "b", count: 64), size: 1,
                                              force: false, confirmTerminals: "c0de")
        object = try XCTUnwrap(JSONSerialization.jsonObject(with: confirmed.line()) as? [String: Any])
        XCTAssertEqual(object["confirmTerminals"] as? String, "c0de")
    }

    func testTheQuestionNamesTheTerminals() {
        let text = PtydUpgradeNotice.informativeText(stranded: ["「vim」（/a）", "「t2」"])
        XCTAssertTrue(text.contains("• 「vim」（/a）\n• 「t2」"))
        let many = PtydUpgradeNotice.informativeText(stranded: (1...10).map { "「t\($0)」" })
        XCTAssertTrue(many.contains("…另有 2 个"))
        XCTAssertFalse(many.contains("「t9」"))
    }

    func testHostSessionRetriesWithTheCodeAfterAskingWithTheList() throws {
        let text = try LoomSource.read("HostSession.swift")
        let upgrade = try LoomSource.slice(text, from: "private func upgrade(", to: "private func refreshLoomdSkew(")
        XCTAssertTrue(upgrade.contains("let preflight = hello.has(\"upgrade-preflight\")"))
        XCTAssertTrue(upgrade.contains("force: plan.ptydConflict && !preflight"), "a preflight gateway never gets force")
        XCTAssertTrue(upgrade.contains("confirmTerminals: confirmTerminals)"))
        let retry = try LoomSource.slice(upgrade, from: "catch GatewayError.strandsTerminals(", to: "} catch let error as GatewayError where error.isFatal")
        let ask = try XCTUnwrap(retry.range(of: "confirmUpgrade?(PtydUpgradeNotice.informativeText(stranded: terminals))"))
        let set = try XCTUnwrap(retry.range(of: "confirmTerminals = code"))
        XCTAssertTrue(ask.lowerBound < set.lowerBound, "the code is only sent after the user saw the list")
        let window = try LoomSource.read("LoomWindow.swift")
        let dialog = try LoomSource.slice(window, from: "private func confirmPtydUpgrade(", to: "private func confirmDowngrade(")
        XCTAssertTrue(dialog.contains("alert.informativeText = text"))
        XCTAssertTrue(dialog.contains("$0 == .alertSecondButtonReturn"), "Return keeps the terminals (K-3/U154)")
    }
}
