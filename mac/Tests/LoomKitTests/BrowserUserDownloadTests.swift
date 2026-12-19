import Foundation
import XCTest
@testable import LoomKit

/// B-07/B-08: the user's downloads go to ~/Downloads without a panel and can
/// be handed to the dev machine.
final class BrowserUserDownloadTests: XCTestCase {
    func testSettingsDefaultToNoPanelAndPersist() throws {
        let suite = "BrowserUserDownloadTests.\(UUID().uuidString)"
        let defaults = try XCTUnwrap(UserDefaults(suiteName: suite))
        defer { defaults.removePersistentDomain(forName: suite) }
        XCTAssertFalse(BrowserDownloadSettings(defaults: defaults).askLocation)
        BrowserDownloadSettings(defaults: defaults).askLocation = true
        XCTAssertTrue(BrowserDownloadSettings(defaults: defaults).askLocation)
        XCTAssertTrue(NativeBridge.browserDownloads(askLocation: true).contains(#""askLocation":true"#))
        XCTAssertTrue(ShellCapability.all.contains(ShellCapability.browserDownloads), "the page enables the row actions")
    }

    func testFinishedListIsBoundedAndForgets() {
        var list = BrowserFinishedDownloads()
        for i in 1...(BrowserFinishedDownloads.limit + 2) { list.add("d\(i)", URL(fileURLWithPath: "/tmp/\(i)")) }
        XCTAssertNil(list.file("d1"))
        XCTAssertNil(list.file("d2"))
        XCTAssertEqual(list.file("d3")?.path, "/tmp/3")
        list.remove("d3")
        XCTAssertNil(list.file("d3"))
        XCTAssertEqual(BrowserDownloadSend.refusal(size: FileTransferRelay.maxFileBytes), nil)
        XCTAssertNotNil(BrowserDownloadSend.refusal(size: FileTransferRelay.maxFileBytes + 1))
    }

    func testAbortedFinishDispositionAndUploadCancellationError() throws {
        // Normal finishes proceed without an aborted disposition.
        XCTAssertNil(BrowserAgentDownload.abortedFinishDisposition(isAgent: true, cancelled: false, failure: nil))
        XCTAssertNil(BrowserAgentDownload.abortedFinishDisposition(isAgent: false, cancelled: false, failure: nil))

        // Agent download cancelled by user before downloadDidFinish arrives.
        let agentCancelled = try XCTUnwrap(BrowserAgentDownload.abortedFinishDisposition(isAgent: true, cancelled: true, failure: nil))
        XCTAssertEqual(agentCancelled.state, "failed")
        XCTAssertEqual(agentCancelled.error, BrowserAgentDownload.cancelled)

        // Agent download revoked or over-limit before downloadDidFinish arrives (failure wins over cancelled).
        let agentRevoked = try XCTUnwrap(BrowserAgentDownload.abortedFinishDisposition(isAgent: true, cancelled: false, failure: BrowserAgentDownload.revoked))
        XCTAssertEqual(agentRevoked.state, "failed")
        XCTAssertEqual(agentRevoked.error, BrowserAgentDownload.revoked)

        let agentRevokedAndCancelled = try XCTUnwrap(BrowserAgentDownload.abortedFinishDisposition(isAgent: true, cancelled: true, failure: BrowserAgentDownload.revoked))
        XCTAssertEqual(agentRevokedAndCancelled.state, "failed")
        XCTAssertEqual(agentRevokedAndCancelled.error, BrowserAgentDownload.revoked)

        let agentOverLimit = try XCTUnwrap(BrowserAgentDownload.abortedFinishDisposition(isAgent: true, cancelled: false, failure: "超过 200 MiB"))
        XCTAssertEqual(agentOverLimit.state, "failed")
        XCTAssertEqual(agentOverLimit.error, "超过 200 MiB")

        // User download cancelled by user before downloadDidFinish arrives.
        let userCancelled = try XCTUnwrap(BrowserAgentDownload.abortedFinishDisposition(isAgent: false, cancelled: true, failure: nil))
        XCTAssertEqual(userCancelled.state, "canceled")
        XCTAssertNil(userCancelled.error)

        // User download failed (e.g. quarantine mark failure) before downloadDidFinish arrives.
        let userFailed = try XCTUnwrap(BrowserAgentDownload.abortedFinishDisposition(isAgent: false, cancelled: false, failure: "无法把文件标记为下载文件"))
        XCTAssertEqual(userFailed.state, "failed")
        XCTAssertEqual(userFailed.error, "无法把文件标记为下载文件")

        let userFailedAndCancelled = try XCTUnwrap(BrowserAgentDownload.abortedFinishDisposition(isAgent: false, cancelled: true, failure: "无法把文件标记为下载文件"))
        XCTAssertEqual(userFailedAndCancelled.state, "failed")
        XCTAssertEqual(userFailedAndCancelled.error, "无法把文件标记为下载文件")

        // In-flight Agent upload cancellation distinguishes user cancel from grant revoke.
        XCTAssertEqual(BrowserAgentDownload.uploadCancellationError(userCancelled: true), BrowserAgentDownload.cancelled)
        XCTAssertEqual(BrowserAgentDownload.uploadCancellationError(userCancelled: false), BrowserAgentDownload.revoked)
    }

    func testClosedTabAgentDownloadEventForwardingAndWorkspaceResolution() {
        // Live tabs forward every download state for both Agent and user downloads.
        for agent in [false, true] {
            for state in ["inProgress", "completed", "failed", "canceled"] {
                XCTAssertTrue(BrowserAgentDownload.shouldForwardEvent(agent: agent, state: state, tabExists: true),
                              "live tab must forward agent=\(agent) state=\(state)")
            }
        }

        // Closed tabs forward ONLY terminal Agent failed/canceled notices (matching loomd handleEvent).
        XCTAssertTrue(BrowserAgentDownload.shouldForwardEvent(agent: true, state: "failed", tabExists: false))
        XCTAssertTrue(BrowserAgentDownload.shouldForwardEvent(agent: true, state: "canceled", tabExists: false))
        XCTAssertFalse(BrowserAgentDownload.shouldForwardEvent(agent: true, state: "inProgress", tabExists: false))
        XCTAssertFalse(BrowserAgentDownload.shouldForwardEvent(agent: true, state: "completed", tabExists: false))
        for state in ["inProgress", "completed", "failed", "canceled"] {
            XCTAssertFalse(BrowserAgentDownload.shouldForwardEvent(agent: false, state: state, tabExists: false),
                           "closed non-Agent tab must never forward state=\(state)")
        }

        // Upload workspace prefers live tab workspace and falls back to captured workspace when tab closed.
        XCTAssertEqual(BrowserAgentDownload.uploadWorkspace(tabWorkspace: "ws1", capturedWorkspace: "ws1"), "ws1")
        XCTAssertEqual(BrowserAgentDownload.uploadWorkspace(tabWorkspace: nil, capturedWorkspace: "ws1"), "ws1")
        XCTAssertEqual(BrowserAgentDownload.uploadWorkspace(tabWorkspace: "", capturedWorkspace: "ws1"), "ws1")
        XCTAssertNil(BrowserAgentDownload.uploadWorkspace(tabWorkspace: nil, capturedWorkspace: ""))
        XCTAssertNil(BrowserAgentDownload.uploadWorkspace(tabWorkspace: "", capturedWorkspace: ""))
    }
}

/// FT46-02: the web tabs the user closed, per workspace, newest first.
final class BrowserClosedTabsTests: XCTestCase {
    func testRingPerWorkspaceTakeNewestOrNamed() throws {
        var c = BrowserClosedTabs()
        c.add(ws: "w1", url: "about:blank", title: "")
        c.add(ws: "w1", url: "file:///etc/passwd", title: "")
        XCTAssertEqual(c.list("w1"), [], "only web pages are worth reopening")
        for i in 1...(BrowserClosedTabs.limit + 2) { c.add(ws: "w1", url: "https://argos.example/?psm=a&t=\(i)", title: "告警 \(i)") }
        c.add(ws: "w2", url: "https://b.example/", title: "B")
        XCTAssertEqual(c.list("w1").count, BrowserClosedTabs.limit)
        XCTAssertEqual(c.list("w1").first?.url, "https://argos.example/?psm=a&t=12", "the full URL, newest first")
        XCTAssertEqual(c.list("w1").last?.title, "告警 3")
        let named = try XCTUnwrap(c.list("w1").dropFirst(2).first)
        XCTAssertEqual(c.take(ws: "w1", key: named.key), named)
        XCTAssertNil(c.take(ws: "w1", key: named.key), "reopened once")
        XCTAssertEqual(c.take(ws: "w1")?.title, "告警 12")
        XCTAssertEqual(c.list("w2").map(\.title), ["B"])
        XCTAssertNil(c.take(ws: "w3"))
        XCTAssertTrue(ShellCapability.all.contains(ShellCapability.browserReopen))
    }
}

/// FT42-03: the picked table's TSV is redacted and capped on a character boundary.
final class BrowserDesignTableTests: XCTestCase {
    func testRedactsAndCapsOnACharacterBoundary() {
        let t = BrowserDesignTable(tsv: "URL\tTOKEN\nhttps://u:p@a.example/x?token=abc\tAuthorization: Bearer eyJabc.def.ghi", header: true, rows: 1, kept: 1).sanitized()
        XCTAssertFalse(t.tsv.contains("u:p@"))
        XCTAssertFalse(t.tsv.contains("token=abc"))
        XCTAssertFalse(t.tsv.contains("eyJabc.def.ghi"))
        // 3-byte characters straddle the 512 KiB limit: no broken character, whole lines only.
        let line = String(repeating: "中", count: 1000)
        let rows = Array(repeating: line, count: 200)
        let big = BrowserDesignTable(tsv: rows.joined(separator: "\n"), header: false, rows: 200, kept: 200).sanitized()
        XCTAssertLessThanOrEqual(big.tsv.utf8.count, BrowserDesignTable.maxBytes)
        XCTAssertTrue(big.tsv.split(separator: "\n").allSatisfy { $0 == Substring(line) }, "only whole rows survive")
        XCTAssertEqual(big.kept, big.tsv.split(separator: "\n").count)
        XCTAssertEqual(big.rows, 200)
    }
}

/// B-12: the page's dev-machine pick is checked like `upload` files.
final class BrowserRemotePickTests: XCTestCase {
    func testPickIsCheckedLikeUploadFiles() {
        let ok = BrowserRemotePick.files([["path": "/w/a*b?[c].csv", "size": 5]])
        XCTAssertEqual(ok?.map(\.name), ["a*b?[c].csv"])
        XCTAssertNil(BrowserRemotePick.files(nil), "cancel")
        XCTAssertNil(BrowserRemotePick.files([[String: Any]]()))
        XCTAssertNil(BrowserRemotePick.files([["path": "rel.txt", "size": 1]]))
        XCTAssertNil(BrowserRemotePick.files([["path": "/w/big", "size": BrowserUploadFile.maxFileBytes + 1]]))
        XCTAssertNil(BrowserRemotePick.files(Array(repeating: ["path": "/w/x", "size": 1] as [String: Any], count: 11)))
    }
}

/// BG75-01: browser downloads use the shared executable rule (agent-output's
/// MacFileDownload.kind) and name the web page in their question.
final class BrowserDownloadSafetyTests: XCTestCase {
    func testExecutablesFollowTheSharedRule() {
        for name in ["run.command", "Setup.APP", "a.pkg", "x.sh", "img.dmg", "t.terminal", "s.scpt", "w.workflow", "a*b?[c].command", "tool.app.zip", "x.command. "] {
            XCTAssertTrue(BrowserDownloadSafety.needsConfirmation(name), name)
            XCTAssertEqual(BrowserDownloadSafety.needsConfirmation(name), MacFileDownload.kind(of: name) == .executable, "one rule for both Mac saves")
        }
        for name in ["报表.csv", "a.pdf", "README", "archive.tar.gz", "command", ".sh"] {
            XCTAssertFalse(BrowserDownloadSafety.needsConfirmation(name), name)
        }
        XCTAssertTrue(BrowserDownloadSafety.confirmation("run.command", source: "网页 a.example").detail.contains("网页 a.example"))
    }

    // BG109-01: the question is about the name the file gets on disk, after
    // the control characters go and a long name is cut, not the page's.
    func testConfirmationJudgesTheNameOnDisk() {
        let long = String(repeating: "a", count: 192) + ".command.txt"
        let wide = String(repeating: "报", count: 100) + ".command"
        let cases: [(page: String, disk: String, ask: Bool)] = [
            ("x.comm\u{7}and", "x.command", true),
            ("setup.command ", "setup.command", true),
            ("../run.command", "run.command", true),
            (long, long, false),
            (String(repeating: "b", count: 300) + ".txt", String(repeating: "b", count: 236) + ".txt", false),
            (wide, String(repeating: "报", count: 77) + ".command", true),
        ]
        for c in cases {
            let disk = BrowserAgentDownload.fileName(c.page)
            XCTAssertEqual(disk, c.disk, c.page)
            XCTAssertLessThanOrEqual(disk.utf8.count, BrowserUploadFile.maxNameBytes, "APFS takes 255 bytes, Finder adds 「 2」")
            XCTAssertEqual(BrowserDownloadSafety.needsConfirmation(c.page), c.ask, c.page)
        }
    }
}
