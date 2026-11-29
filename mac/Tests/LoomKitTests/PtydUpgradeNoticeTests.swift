import Foundation
import XCTest
@testable import LoomKit

/// UD-02: a ptyd-protocol upgrade's confirmation names what it leaves behind.
final class PtydUpgradeNoticeTests: XCTestCase {
    func testParseCountsOnlyLiveTerminals() throws {
        let body = """
        [{"id":"a","title":"修复 | 登录","alive":true,"agent":{"run":"r1","profile":"Claude Code"}},
         {"id":"b","title":"","alive":true,"agent":{"run":"r2","profile":"Codex"}},
         {"id":"c","title":"Codex","alive":false,"agent":{"run":"r3","profile":"Codex"}},
         {"id":"d","title":"zsh","alive":true},
         {"id":"e","title":"old","alive":false}]
        """
        let live = try LiveTerminals.parse(Data(body.utf8))
        XCTAssertEqual(live, LiveTerminals(agents: ["修复 | 登录", "Codex"], shells: 1))
    }

    func testTextNamesTheAgentsAndCountsShells() {
        let text = PtydUpgradeNotice.informativeText(LiveTerminals(agents: ["A", "B"], shells: 3))
        XCTAssertTrue(text.contains("正在运行的 2 个 Agent（A、B）和 3 个终端不能再从 Argo 接回。"), text)
        XCTAssertTrue(text.hasSuffix("选「暂不升级」会继续使用远程上现有的 Argo。"), text)
        let many = PtydUpgradeNotice.informativeText(LiveTerminals(agents: ["1", "2", "3", "4", "5", "6", "7"], shells: 0), maxNames: 5)
        XCTAssertTrue(many.contains("7 个 Agent（1、2、3、4、5 等）"), many)
        XCTAssertFalse(many.contains("个终端"), many)
    }

    func testTextSaysWhenNothingRunsOrTheListIsUnknown() {
        XCTAssertTrue(PtydUpgradeNotice.informativeText(LiveTerminals(agents: [], shells: 0)).contains("没有运行中的终端或 Agent"))
        XCTAssertTrue(PtydUpgradeNotice.informativeText(nil).contains("没能读到它们的列表"))
    }

    /// The window's alert shows this text, and the session asks the running
    /// loomd before it asks the user.
    func testConfirmationIsWiredToTheLiveList() throws {
        let window = try LoomSource.read("LoomWindow.swift")
        let confirm = try LoomSource.slice(window, from: "private func confirmPtydUpgrade(", to: "private func confirmDowngrade(")
        XCTAssertTrue(confirm.contains("alert.informativeText = text"), confirm)
        XCTAssertTrue(window.contains("session.confirmUpgrade = { [weak self] live in await self?.confirmPtydUpgrade(live, host: id)"))
        XCTAssertTrue(confirm.contains("hostName(id)"), "the warning names the host whose terminals are affected")
        XCTAssertLessThan(try XCTUnwrap(confirm.range(of: "alert.addButton(withTitle: \"暂不升级\")")).lowerBound,
                          try XCTUnwrap(confirm.range(of: "alert.addButton(withTitle: \"升级\")")).lowerBound)
        XCTAssertTrue(confirm.contains("$0 == .alertSecondButtonReturn"), "only the explicit destructive choice allows the upgrade")
        let session = try LoomSource.read("HostSession.swift")
        XCTAssertTrue(session.contains("confirmUpgrade?(PtydUpgradeNotice.informativeText(await liveTerminals(tunnel)))"), "the confirmation must get the live list")
        let fetch = try LoomSource.slice(session, from: "private func liveTerminals(", to: "private func upgrade(")
        XCTAssertTrue(fetch.contains("client.liveTerminals()") && fetch.contains("tunnel.loomdToken()"), fetch)
    }
}
