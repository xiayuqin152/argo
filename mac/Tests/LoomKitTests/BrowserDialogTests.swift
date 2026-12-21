import Foundation
import XCTest
@testable import LoomKit

final class BrowserDialogTests: XCTestCase {
    private let s: UInt64 = 1_000_000_000

    /// BG5-01: a dialog, chooser or download goes to the Agent only when the
    /// Agent caused it; anything the user starts in the tab stays the user's.
    func testRouteFollowsWhoCausedIt() {
        let t0: UInt64 = 100 * s
        func actors(_ steps: [(String, UInt64)]) -> BrowserTabActors {
            var a = BrowserTabActors()
            for (what, at) in steps {
                switch what {
                case "begin": a.agentBegan("t1", now: at)
                case "end": a.agentEnded("t1", now: at)
                default: a.userUsed("t1", now: at)
                }
            }
            return a
        }
        let rows: [(name: String, agentTab: Bool, steps: [(String, UInt64)], now: UInt64, want: Bool)] = [
            // The bug: the Agent read the page 3 s ago, then the user clicked 「删除」.
            ("user click after an Agent read", false, [("begin", t0), ("end", t0 + s / 10), ("user", t0 + 3 * s)], t0 + 3 * s + 1, false),
            ("user tab, Agent click running", false, [("begin", t0)], t0 + 5 * s, true),
            ("user tab, just after the Agent's click", false, [("begin", t0), ("end", t0 + s)], t0 + 2 * s, true),
            ("user tab, past the grace", false, [("begin", t0), ("end", t0 + s)], t0 + 3 * s + 1, false),
            ("user tab, nobody acted", false, [], t0, false),
            ("user clicks while an Agent command runs", false, [("begin", t0), ("user", t0 + s)], t0 + s + 1, false),
            ("Agent starts again after the user's click", false, [("user", t0), ("begin", t0 + s)], t0 + s + 1, true),
            ("Agent tab, page's own dialog", true, [], t0, true),
            ("Agent tab, user clicked in it", true, [("user", t0)], t0 + 1, false),
            ("Agent tab, Agent acts after the user", true, [("user", t0), ("begin", t0 + s)], t0 + s + 1, true),
        ]
        for r in rows {
            XCTAssertEqual(BrowserDialogRoute.toAgent(granted: true, takeover: false, agentTab: r.agentTab,
                                                      actors: actors(r.steps), tab: "t1", now: r.now), r.want, r.name)
        }
        let running = actors([("begin", t0)])
        XCTAssertFalse(BrowserDialogRoute.toAgent(granted: false, takeover: false, agentTab: true, actors: running, tab: "t1", now: t0))
        XCTAssertFalse(BrowserDialogRoute.toAgent(granted: true, takeover: true, agentTab: true, actors: running, tab: "t1", now: t0))
        XCTAssertFalse(BrowserDialogRoute.toAgent(granted: true, takeover: false, agentTab: false, actors: running, tab: "t2", now: t0),
                       "another tab's Agent command does not reach this tab")
    }

    /// Two overlapping commands on one tab: it stays Agent-run until both end;
    /// a stray end (no begin) is ignored; forget clears a closed tab.
    func testActorsCountOverlappingCommands() {
        var a = BrowserTabActors()
        a.agentEnded("t1", now: 1)
        XCTAssertFalse(a.agentRecent("t1", now: 1 + s / 2), "an end without a begin records nothing")
        a.agentBegan("t1", now: 10); a.agentBegan("t1", now: 11); a.agentEnded("t1", now: 12)
        XCTAssertTrue(a.agentRecent("t1", now: 12 + 10 * s), "one command still runs")
        a.agentEnded("t1", now: 13)
        XCTAssertFalse(a.agentRecent("t1", now: 13 + 3 * s))
        a.userUsed("t1", now: 14)
        a.forget("t1")
        XCTAssertFalse(a.userLast("t1"))
    }

    func testStateMachine() throws {
        var book = BrowserDialogBook()
        let d = try XCTUnwrap(book.open(tab: "t1", kind: "confirm", message: "确定删除？", defaultPrompt: nil, origin: "a.test"))
        XCTAssertNil(book.open(tab: "t1", kind: "alert", message: "第二个", defaultPrompt: nil, origin: "a.test"), "one per tab")
        XCTAssertEqual(book.pending("t1"), d)
        XCTAssertTrue(d.blocksScript)
        XCTAssertEqual(d.pendingError.code, "dialog_pending")
        XCTAssertEqual(d.pendingError.message, "页面有待处理的 confirm 对话框「确定删除？」；先用 argo browser dialog accept|dismiss 处理")
        XCTAssertThrowsError(try book.answer(tab: "t1", action: "accept", text: "x")) { XCTAssertEqual(($0 as? BrowserError)?.code, "usage") }
        XCTAssertThrowsError(try book.answer(tab: "t1", action: "ok", text: nil))
        XCTAssertNotNil(book.pending("t1"), "a rejected answer leaves the dialog pending")
        let (answered, answer) = try book.answer(tab: "t1", action: "accept", text: nil)
        XCTAssertEqual(answered.id, d.id)
        XCTAssertEqual(answer, .accept(nil))
        XCTAssertNil(book.pending("t1"))
        XCTAssertThrowsError(try book.answer(tab: "t1", action: "dismiss", text: nil)) { XCTAssertEqual(($0 as? BrowserError)?.code, "not_found") }

        let p = try XCTUnwrap(book.open(tab: "t2", kind: "prompt", message: "名字", defaultPrompt: "默认", origin: "a.test"))
        XCTAssertEqual(p.json["defaultPrompt"] as? String, "默认")
        XCTAssertEqual(try book.answer(tab: "t2", action: "accept", text: nil).1, .accept("默认"))
        _ = book.open(tab: "t2", kind: "prompt", message: "名字", defaultPrompt: nil, origin: "a.test")
        XCTAssertEqual(try book.answer(tab: "t2", action: "accept", text: "张三").1, .accept("张三"))
        _ = book.open(tab: "t2", kind: "prompt", message: "名字", defaultPrompt: nil, origin: "a.test")
        XCTAssertThrowsError(try book.answer(tab: "t2", action: "dismiss", text: "x"))
        XCTAssertEqual(try book.answer(tab: "t2", action: "dismiss", text: nil).1, .dismiss)

        let f = try XCTUnwrap(book.open(tab: "t3", kind: "file", message: "", defaultPrompt: nil, origin: "a.test", multiple: true,
                                        frameURL: "https://a.test/upload?token=secret"))
        XCTAssertFalse(f.blocksScript)
        XCTAssertEqual(f.json["multiple"] as? Bool, true)
        XCTAssertEqual(f.json["frameURL"] as? String, "https://a.test/upload?token=***", "an iframe's dialog says which frame")
        XCTAssertNil(p.json["frameURL"])
        XCTAssertThrowsError(try book.answer(tab: "t3", action: "accept", text: nil))
        XCTAssertNil(book.open(tab: "t4", kind: "beforeunload", message: "", defaultPrompt: nil, origin: ""))
        _ = book.open(tab: "t5", kind: "alert", message: "hi", defaultPrompt: nil, origin: "b.test")
        // Takeover/revoke: every Agent dialog of the workspace falls back to native.
        XCTAssertEqual(book.takeAll { $0.origin == "a.test" }.map(\.tab), ["t3"])
        XCTAssertEqual(book.take("t5")?.message, "hi")
        XCTAssertTrue(book.byTab.isEmpty)
    }

    func testUploadFiles() throws {
        let files = try BrowserUploadFile.parse([
            ["path": "/w/a.png", "name": "a.png", "size": 10, "terminal": "t9"],
            ["path": "/w/sub/b c.txt", "size": 0],
        ])
        XCTAssertEqual(files.map(\.name), ["a.png", "b c.txt"])
        XCTAssertEqual(files[0].terminal, "t9")
        XCTAssertNil(files[1].terminal)
        XCTAssertThrowsError(try BrowserUploadFile.parse([]))
        XCTAssertThrowsError(try BrowserUploadFile.parse([["path": "rel", "size": 1]]))
        XCTAssertThrowsError(try BrowserUploadFile.parse([["path": "/a", "size": BrowserUploadFile.maxFileBytes + 1]]))
        XCTAssertThrowsError(try BrowserUploadFile.parse(Array(repeating: ["path": "/a", "size": 30 * 1024 * 1024], count: 4)))
        XCTAssertThrowsError(try BrowserUploadFile.parse(Array(repeating: ["path": "/a", "size": 1], count: 11)))
        XCTAssertEqual(BrowserUploadFile.cleanName("../x/y:\u{7}z"), "..xyz")
        XCTAssertEqual(BrowserUploadFile.cleanName(".."), "file")
    }

    func testUploadReservationsEnforcePerTabExclusivityAndTokenRelease() throws {
        var reservations = BrowserUploadReservations()
        XCTAssertFalse(reservations.isReserved("t1"))

        let tokenA = try reservations.reserve("t1")
        XCTAssertTrue(reservations.isReserved("t1"))
        XCTAssertEqual(reservations.tabs, ["t1"])

        // Concurrent same-tab upload fails fast with canonical failed code + busy message.
        XCTAssertThrowsError(try reservations.reserve("t1")) { error in
            let browserError = error as? BrowserError
            XCTAssertEqual(browserError?.code, "failed")
            XCTAssertEqual(browserError?.message, BrowserUploadReservations.busyMessage)
        }

        // Different tab can upload concurrently without contention.
        let tokenB = try reservations.reserve("t2")
        XCTAssertEqual(reservations.tabs, ["t1", "t2"])

        // Wrong token cannot release another upload's reservation.
        XCTAssertFalse(reservations.release("t1", token: UUID()))
        XCTAssertTrue(reservations.isReserved("t1"))

        // Matching token releases t1 and allows a subsequent upload on t1.
        XCTAssertTrue(reservations.release("t1", token: tokenA))
        XCTAssertFalse(reservations.isReserved("t1"))
        let tokenC = try reservations.reserve("t1")
        XCTAssertNotEqual(tokenC, tokenA)

        // Tab teardown forgets t2; a stale deferred release from tokenB cannot disturb a newer owner.
        XCTAssertTrue(reservations.forget("t2"))
        XCTAssertFalse(reservations.isReserved("t2"))
        let tokenD = try reservations.reserve("t2")
        XCTAssertFalse(reservations.release("t2", token: tokenB))
        XCTAssertTrue(reservations.isReserved("t2"))
        XCTAssertTrue(reservations.release("t2", token: tokenD))

        reservations.clearAll()
        XCTAssertTrue(reservations.tabs.isEmpty)
        XCTAssertFalse(reservations.isReserved("t1"))
    }

    func testDialogOriginTitleAndNativeDialogWiring() throws {
        // Standard hosts and default ports omit the port.
        XCTAssertEqual(BrowserDialogOrigin.title(host: "example.com", port: 0, scheme: "https", isMainFrame: true, pageURL: nil), "example.com")
        XCTAssertEqual(BrowserDialogOrigin.title(host: "example.com", port: 443, scheme: "https", isMainFrame: true, pageURL: nil), "example.com")
        XCTAssertEqual(BrowserDialogOrigin.title(host: "example.com", port: 80, scheme: "http", isMainFrame: true, pageURL: nil), "example.com")

        // Non-default ports are appended, including cross-scheme 80/443.
        XCTAssertEqual(BrowserDialogOrigin.title(host: "example.com", port: 8443, scheme: "https", isMainFrame: true, pageURL: nil), "example.com:8443")
        XCTAssertEqual(BrowserDialogOrigin.title(host: "example.com", port: 8080, scheme: "http", isMainFrame: true, pageURL: nil), "example.com:8080")
        XCTAssertEqual(BrowserDialogOrigin.title(host: "example.com", port: 80, scheme: "https", isMainFrame: true, pageURL: nil), "example.com:80")
        XCTAssertEqual(BrowserDialogOrigin.title(host: "example.com", port: 443, scheme: "http", isMainFrame: true, pageURL: nil), "example.com:443")

        // IPv6 literals are bracketed when appending non-default ports.
        XCTAssertEqual(BrowserDialogOrigin.title(host: "::1", port: 8080, scheme: "http", isMainFrame: true, pageURL: nil), "[::1]:8080")
        XCTAssertEqual(BrowserDialogOrigin.title(host: "[::1]", port: 8080, scheme: "http", isMainFrame: true, pageURL: nil), "[::1]:8080")
        XCTAssertEqual(BrowserDialogOrigin.title(host: "::1", port: 80, scheme: "http", isMainFrame: true, pageURL: nil), "::1")

        // Cross-origin subframe displays its own origin, never the parent page host.
        let parent = URL(string: "https://bank.example/dashboard")
        XCTAssertEqual(BrowserDialogOrigin.title(host: "widget.other", port: 0, scheme: "https", isMainFrame: false, pageURL: parent), "widget.other")
        // Opaque / sandboxed subframe never falls back to parent pageURL.
        XCTAssertEqual(BrowserDialogOrigin.title(host: "", port: 0, scheme: "", isMainFrame: false, pageURL: parent), "网页")
        // Main frame may fall back to pageURL host when securityOrigin host is empty.
        XCTAssertEqual(BrowserDialogOrigin.title(host: "", port: 0, scheme: "", isMainFrame: true, pageURL: parent), "bank.example")
        XCTAssertEqual(BrowserDialogOrigin.title(host: "", port: 0, scheme: "", isMainFrame: true, pageURL: URL(string: "https://bank.example:8443/x")), "bank.example:8443")
        XCTAssertEqual(BrowserDialogOrigin.title(host: "", port: 0, scheme: "", isMainFrame: true, pageURL: URL(string: "file:///tmp/index.html")), "网页")

        // Wiring check in BrowserTabs.swift.
        let tabs = try LoomSource.read("BrowserTabs.swift")
        let uiDelegate = try LoomSource.slice(tabs, from: "// MARK: WKUIDelegate", to: "private func presentNativeAlert(")
        XCTAssertFalse(uiDelegate.contains("page.url?.host"), "nativeDialog must never spoof Argo's shell WebView host")
        XCTAssertTrue(uiDelegate.contains("BrowserDialogOrigin.title("))
        let promptFn = try LoomSource.slice(uiDelegate, from: "runJavaScriptTextInputPanelWithPrompt", to: "private func dialogOriginTitle(")
        XCTAssertTrue(promptFn.contains("alert.messageText = dialogOriginTitle(frame: frame, webView: webView)"))
        let promptClosedGuard = try XCTUnwrap(promptFn.range(of: "guard !closed, let window = page.window else {\n            finishDialog(id, webView: webView, accepted: false)")).lowerBound
        let promptOwnership = try XCTUnwrap(promptFn.range(of: "views[view.tabID] !== view, provisional[view.tabID] !== view")).lowerBound
        let promptAlert = try XCTUnwrap(promptFn.range(of: "let alert = NSAlert()")).lowerBound
        XCTAssertLessThan(promptClosedGuard, promptOwnership)
        XCTAssertLessThan(promptOwnership, promptAlert)
        let nativeFn = try LoomSource.slice(uiDelegate, from: "private func nativeDialog(", to: "return response")
        XCTAssertTrue(nativeFn.contains("alert.messageText = dialogOriginTitle(frame: frame, webView: webView)"))
        let nativeClosedGuard = try XCTUnwrap(nativeFn.range(of: "guard !closed, let window = page.window else {\n            finishDialog(notice, webView: webView, accepted: false)")).lowerBound
        let nativeOwnership = try XCTUnwrap(nativeFn.range(of: "views[view.tabID] !== view, provisional[view.tabID] !== view")).lowerBound
        let nativeAlert = try XCTUnwrap(nativeFn.range(of: "let alert = NSAlert()")).lowerBound
        XCTAssertLessThan(nativeClosedGuard, nativeOwnership)
        XCTAssertLessThan(nativeOwnership, nativeAlert)
    }
}

final class BrowserGrantPromptTests: XCTestCase {
    func testParseAndText() throws {
        let p = try XCTUnwrap(BrowserGrantPrompt.parse([
            "type": "grantRequest", "id": "q1", "workspace": "w1", "workspaceName": "loom",
            "agents": [["run": "r1", "label": "Claude · 修复登录"], ["label": "Codex · 写测试"]], "current": "w2",
        ]))
        // D66 修订: the card says the answer covers every host.
        XCTAssertEqual(p.title, "Agent 请求使用 Argo 浏览器（「loom」）")
        XCTAssertEqual(p.detail, "请求方（2 个）：Claude · 修复登录、Codex · 写测试\n允许你所有主机上的 Agent 使用 Argo 浏览器（带你的登录状态）。\n" + BrowserGrantPrompt.globalDetail)
        let one = try XCTUnwrap(BrowserGrantPrompt.parse(["type": "grantRequest", "id": "q2", "workspace": "w1", "agents": [["label": "终端 t3"]]]))
        XCTAssertEqual(one.workspaceName, "w1")
        XCTAssertTrue(one.detail.hasPrefix("请求方：终端 t3\n允许你所有主机上的 Agent 使用 Argo 浏览器（带你的登录状态）。"))
        XCTAssertNil(BrowserGrantPrompt.parse(["type": "grantRequest", "workspace": "w1"]))
        XCTAssertNil(BrowserGrantPrompt.parse(["type": "grant", "id": "q1", "workspace": "w1"]))
    }

    func testPromptsMergeByIDAndWorkspace() {
        var prompts = BrowserGrantPrompts()
        let a = BrowserGrantPrompt(id: "q1", workspace: "w1", workspaceName: "w1", agents: ["A"], current: "")
        XCTAssertTrue(prompts.upsert(a))
        XCTAssertFalse(prompts.upsert(BrowserGrantPrompt(id: "q1", workspace: "w1", workspaceName: "w1", agents: ["A", "B"], current: "")))
        XCTAssertEqual(prompts.items.map(\.agents), [["A", "B"]])
        XCTAssertTrue(prompts.upsert(BrowserGrantPrompt(id: "q2", workspace: "w2", workspaceName: "w2", agents: ["C"], current: "")))
        // A new id for an open workspace replaces the stale one.
        XCTAssertTrue(prompts.upsert(BrowserGrantPrompt(id: "q3", workspace: "w1", workspaceName: "w1", agents: ["D"], current: "")))
        XCTAssertEqual(prompts.items.map(\.id), ["q2", "q3"])
        XCTAssertEqual(prompts.remove(id: "q2")?.workspace, "w2")
        XCTAssertNil(prompts.remove(id: "q2"))
        prompts.remove(workspace: "w1")
        XCTAssertTrue(prompts.items.isEmpty)
        prompts.upsert(a)
        XCTAssertEqual(prompts.removeAll().map(\.id), ["q1"])
        XCTAssertTrue(prompts.items.isEmpty)
    }
}
