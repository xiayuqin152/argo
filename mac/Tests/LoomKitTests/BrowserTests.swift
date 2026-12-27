import Foundation
import XCTest
@testable import LoomKit

final class BrowserCatalogTests: XCTestCase {
    func testGroupsRoundTripThroughNativeCatalogAndPageJson() throws {
        var page = tab("t1", order: 0, title: "Page", owner: "terminal:term1")
        page.group = "b1"
        let group = BrowserGroup(id: "b1", ws: "w1", session: "w1/terminal/term1", terminal: "term1", name: "My browser", current: "t1")
        let catalog = BrowserCatalog(revision: 5, tabs: [page], groups: [group])
        let restored = try JSONDecoder().decode(BrowserCatalog.self, from: JSONEncoder().encode(catalog))
        XCTAssertEqual(restored.groups?.first?.json()["name"] as? String, "My browser")
        XCTAssertEqual(restored.groups?.first?.json()["session"] as? String, "w1/terminal/term1")
        XCTAssertEqual(restored.tabs.first?.json()["group"] as? String, "b1")
        XCTAssertTrue(page.isAgent)
        XCTAssertNil(page.run)
        page.owner = "session:42:start"
        XCTAssertTrue(page.isAgent)
        XCTAssertNil(page.run)
        page.owner = "user"
        XCTAssertFalse(page.isAgent)
    }

    private func tab(_ id: String, ws: String = "w1", order: Int, url: String = "https://a.example",
                     title: String = "A", name: String? = nil, owner: String = "user",
                     active: Bool = false, takeover: Bool = false) -> BrowserTab {
        BrowserTab(id: id, ws: ws, order: order, url: url, title: title, name: name,
                   owner: owner, active: active, takeover: takeover)
    }

    func testCatalogIsServerOrderedAndWorkspaceScoped() {
        let catalog = BrowserCatalog(revision: 43,
            tabs: [tab("t2", order: 1), tab("t1", order: 0, active: true), tab("t3", ws: "w2", order: 0)],
            active: ["w1": "t1", "w2": "t3"],
            current: ["w1/run/r1": "t2", "w1/user": "t1"])
        XCTAssertEqual(catalog.tabs(ws: "w1").map(\.id), ["t1", "t2"])
        XCTAssertEqual(catalog.tabs(ws: "w2").map(\.id), ["t3"])
        XCTAssertEqual(catalog.activeID(ws: "w1"), "t1")
        XCTAssertEqual(catalog.currentTab(ws: "w1", run: "r1"), "t2")
        XCTAssertEqual(catalog.currentTab(ws: "w1", run: nil), "t1")
        XCTAssertEqual(catalog.tab("t3")?.ws, "w2")
    }

    func testLabelPrefersUserNicknameThenPageTitleThenHost() {
        XCTAssertEqual(tab("t1", order: 0, title: "Page", name: "My tab").label, "My tab")
        XCTAssertEqual(tab("t1", order: 0, title: "Page").label, "Page")
        XCTAssertEqual(tab("t1", order: 0, url: "https://host.example/x", title: "").label, "host.example")
    }

    func testTabJsonCarriesWireFieldsAndNeverChangesIdentity() {
        let t = tab("t1", order: 2, title: "Page", name: "Nick", owner: "agent:r1", active: true, takeover: true)
        let json = t.json()
        XCTAssertEqual(json["id"] as? String, "t1")
        XCTAssertEqual(json["ws"] as? String, "w1")
        XCTAssertEqual(json["order"] as? Int, 2)
        XCTAssertEqual(json["title"] as? String, "Page")
        XCTAssertEqual(json["name"] as? String, "Nick")
        XCTAssertEqual(json["owner"] as? String, "agent:r1")
        XCTAssertEqual(json["active"] as? Bool, true)
        XCTAssertEqual(json["takeover"] as? Bool, true)
        XCTAssertEqual(t.run, "r1")
    }
}

final class BrowserWireTests: XCTestCase {
    private func command(id: String, catalogRevision: String = "1", deadlineMs: String = "1") throws -> BrowserCommand? {
        let text = #"{"type":"command","id":\#(id),"epoch":"e_1","grant":"g_1","workspace":"w1","tab":"t1","op":"open","args":{"url":"http://127.0.0.1:34300"},"catalogRevision":\#(catalogRevision),"deadlineMs":\#(deadlineMs)}"#
        return try BrowserCommand.parse(XCTUnwrap(BrowserFrames.decode(text)))
    }

    func testCommandParsesEpochGrantCallerAndPendingTabMeta() throws {
        let raw: [String: Any] = [
            "type": "command", "id": 18, "epoch": "e_1", "grant": "g_1",
            "workspace": "w1", "tab": "t43", "op": "open",
            "args": ["url": "https://example.com/"],
            "tabMeta": [
                "id": "t43", "ws": "w1", "order": 7, "url": "https://example.com/",
                "title": "", "name": "", "owner": "agent:r1", "context": "",
                "active": false, "takeover": false, "loading": true,
                "canGoBack": false, "canGoForward": false,
                "created": "2026-11-01T08:00:00Z",
            ],
            "caller": ["run": "r1", "terminal": "", "user": false],
            "catalogRevision": 43, "deadlineMs": 30000,
        ]
        let command = try XCTUnwrap(BrowserCommand.parse(raw))
        XCTAssertEqual(command.id, 18)
        XCTAssertEqual(command.epoch, "e_1")
        XCTAssertEqual(command.grant, "g_1")
        XCTAssertEqual(command.workspace, "w1")
        XCTAssertEqual(command.tab, "t43")
        XCTAssertEqual(command.op, "open")
        XCTAssertEqual(command.caller.run, "r1")
        XCTAssertEqual(command.owner, "agent:r1")
        XCTAssertEqual(command.tabMeta?.id, "t43")
        XCTAssertEqual(command.tabMeta?.ws, "w1")
        XCTAssertEqual(command.tabMeta?.order, 7)
        XCTAssertEqual(command.catalogRevision, 43)
        XCTAssertEqual(command.deadlineMs, 30000)
    }

    func testFirstDecodedCommandIDIsANumberNotABoolean() throws {
        // The Hub's first command after startup has id 1; host reconnects do
        // not reset it. JSONSerialization bridges 0/1 as NSNumber values that
        // also pass `is Bool`, so real packets must use the shared number parser.
        for (literal, expected) in [("0", 0), ("1", 1), ("2", 2), ("1.0", 1), ("1e0", 1), ("\"2\"", 2),
                                    ("\"\(Int.max)\"", Int.max), ("\"\(Int.min)\"", Int.min)] {
            let parsed = try XCTUnwrap(command(id: literal), literal)
            XCTAssertEqual(parsed.id, expected, literal)
            XCTAssertEqual(parsed.catalogRevision, 1, literal)
            XCTAssertEqual(parsed.deadlineMs, 1, literal)
            XCTAssertEqual(parsed.string("url"), "http://127.0.0.1:34300", literal)
        }
        for literal in ["true", "false", "1.5", "\"1.5\"", "1e100", "9223372036854775808",
                        "\"9223372036854775808\"", "\"-9223372036854775809\""] {
            XCTAssertNil(try command(id: literal), literal)
        }
        let boolFields = try XCTUnwrap(command(id: "2", catalogRevision: "true", deadlineMs: "false"))
        XCTAssertEqual(boolFields.catalogRevision, 0)
        XCTAssertEqual(boolFields.deadlineMs, 30_000)
        let fractionalFields = try XCTUnwrap(command(id: "2", catalogRevision: "1.5", deadlineMs: "1.5"))
        XCTAssertEqual(fractionalFields.catalogRevision, 0)
        XCTAssertEqual(fractionalFields.deadlineMs, 30_000)

        // Real malformed packets still take BrowserHost's badArgs/usage path.
        let malformed = BrowserFrames.error(1, epoch: "e_1", .badArgs("命令格式不对"))
        XCTAssertEqual(malformed["code"] as? String, "usage")
        XCTAssertEqual(malformed["error"] as? String, "命令格式不对")
    }

    func testSharedRangeAndBrowserStringCompatibility() throws {
        XCTAssertNil(MacCapJSON.int("2"))
        XCTAssertEqual(MacCapJSON.int(Int.max), Int.max)
        XCTAssertEqual(MacCapJSON.int(Int.min), Int.min)
        XCTAssertEqual(MacCapJSON.int(Double(999_999_999_999_999)), 999_999_999_999_999)
        XCTAssertNil(MacCapJSON.int(Double(1e15)))
        XCTAssertNil(MacCapJSON.int(Double(-1e15)))
        XCTAssertNil(MacCapJSON.int(Double(1.5)))
        XCTAssertNil(MacCapJSON.int(Double.infinity))
        XCTAssertNil(MacCapJSON.int(Double.nan))
    }

    func testMissingEpochOrGrantIsNotACommand() {
        XCTAssertNil(BrowserCommand.parse(["type": "command", "id": 1, "op": "goto"]))
        XCTAssertNil(BrowserCommand.parse(["type": "state", "id": 1, "op": "goto"]))
    }

    func testGrantUsesMonotonicExpiryAndWorkspace() {
        let grant = BrowserGrant(epoch: "e_1", token: "g_1", workspace: "w1",
                                 expiresAtUptime: 1_000)
        XCTAssertTrue(grant.isActive(epoch: "e_1", workspace: "w1", now: 999))
        XCTAssertFalse(grant.isActive(epoch: "e_1", workspace: "w1", now: 1_000))
        XCTAssertFalse(grant.isActive(epoch: "e_2", workspace: "w1", now: 999))
        XCTAssertFalse(grant.isActive(epoch: "e_1", workspace: "w2", now: 999))
    }

    func testRepliesAndHintsCarryEpochAndType() throws {
        let ok = try XCTUnwrap(BrowserFrames.encode(BrowserFrames.result(3, epoch: "e_1", result: ["text": "你好"])))
        let decoded = try XCTUnwrap(BrowserFrames.decode(ok))
        XCTAssertEqual(decoded["type"] as? String, "reply")
        XCTAssertEqual(decoded["id"] as? Int, 3)
        XCTAssertEqual(decoded["epoch"] as? String, "e_1")
        XCTAssertEqual(decoded["ok"] as? Bool, true)
        let err = try XCTUnwrap(BrowserFrames.decode(try XCTUnwrap(
            BrowserFrames.encode(BrowserFrames.error(3, epoch: "e_1", .takenOver)))))
        XCTAssertEqual(err["code"] as? String, "takeover")
        XCTAssertEqual(err["epoch"] as? String, "e_1")
        XCTAssertEqual(BrowserFrames.takeover(tab: "t1", active: true, ws: "w1")["ws"] as? String, "w1")
        XCTAssertEqual(BrowserFrames.activity(run: "r", tab: "t1", op: "click", at: "now", ws: "w1")["ws"] as? String, "w1")
        XCTAssertNil(BrowserFrames.encode(["x": Double.nan]))
    }

    func testTabStateJsonHasOnlyPageFieldsAndSeq() {
        let state = BrowserTabState(url: "https://x/", title: "X", loading: true,
                                    canGoBack: true, takeover: true, seq: 9)
        XCTAssertEqual(state.json["seq"] as? Int, 9)
        XCTAssertEqual(state.json["url"] as? String, "https://x/")
        XCTAssertNil(state.json["id"])
        XCTAssertNil(state.json["order"])
    }
}

final class BrowserURLTests: XCTestCase {
    func testOnlyHttpHttpsAndAboutBlank() {
        XCTAssertEqual(BrowserURL.check("https://example.com/a?b=1")?.absoluteString, "https://example.com/a?b=1")
        XCTAssertEqual(BrowserURL.check("http://localhost:8080")?.absoluteString, "http://localhost:8080")
        XCTAssertEqual(BrowserURL.check("about:blank")?.absoluteString, "about:blank")
        for bad in ["file:///etc/passwd", "javascript:alert(1)", "data:text/html,<b>x</b>", "vscode://x", "ftp://a.example",
                    "about:config", "", "   ", "https://", "http:///path", "hello world"] {
            XCTAssertNil(BrowserURL.check(bad), bad)
        }
    }
    func testBareAddressesGetAScheme() {
        XCTAssertEqual(BrowserURL.check("example.com")?.absoluteString, "https://example.com")
        XCTAssertEqual(BrowserURL.check("localhost:3000/x")?.absoluteString, "http://localhost:3000/x")
        XCTAssertEqual(BrowserURL.check("127.0.0.1:8080")?.absoluteString, "http://127.0.0.1:8080")
    }
}

final class BrowserProtocolTests: XCTestCase {
    func testNavigationTimeoutUsesMillisecondsAndKeepsDefault() {
        for op in ["open", "goto", "back", "forward", "reload"] {
            XCTAssertTrue(BrowserRequest.argKeys[op]?.contains("timeout") == true, op)
            XCTAssertEqual(BrowserRequest(id: 1, op: op).navigationTimeout, 15, op)
            for (milliseconds, seconds) in [(1, 0.001), (45_000, 45.0), (585_000, 585.0)] {
                let request = BrowserRequest(id: 1, op: op, args: ["timeout": milliseconds])
                XCTAssertEqual(request.navigationTimeout, seconds, accuracy: 0.000001, op)
            }
        }
    }

    func testArgKeysCoverEveryHostOpAndEvalUsesScript() {
        XCTAssertEqual(BrowserRequest.argKeys["eval"], ["script", "timeout"])
        for key in ["copy", "waitIdle", "clip", "dpr", "padding", "selector", "ref", "width", "height", "hideSelectors", "scrollSelector", "timeout"] {
            XCTAssertTrue(BrowserRequest.argKeys["screenshot"]?.contains(key) == true, key)
        }
        XCTAssertEqual(BrowserRequest.argKeys["pdf"], ["paper", "landscape", "timeout"])
        XCTAssertTrue(Set(BrowserRequest.argKeys.keys).isSubset(of: BrowserRequest.ops))
    }

    func testLongHeavyOpsAcceptTimeoutBudget() {
        for op in ["snapshot", "eval", "find", "type", "scroll", "screenshot", "pdf", "upload"] {
            XCTAssertTrue(BrowserRequest.argKeys[op]?.contains("timeout") == true, op)
        }
    }

    func testCallBudgetLiftsFifteenSecondCapForExplicitTimeoutOrGenerousDeadline() {
        XCTAssertEqual(BrowserCallBudget.timeout(requestedMilliseconds: nil, remainingSeconds: nil), 15)
        XCTAssertEqual(BrowserCallBudget.timeout(requestedMilliseconds: 60_000, remainingSeconds: nil), 60)
        XCTAssertEqual(BrowserCallBudget.timeout(requestedMilliseconds: 60_000, remainingSeconds: 75), 75)
        XCTAssertEqual(BrowserCallBudget.timeout(requestedMilliseconds: 60_000, remainingSeconds: 120), 120)
        XCTAssertEqual(BrowserCallBudget.timeout(requestedMilliseconds: 600_000, remainingSeconds: 600), 600)
        XCTAssertEqual(BrowserCallBudget.timeout(requestedMilliseconds: 900_000, remainingSeconds: 600), 600)
        XCTAssertEqual(BrowserCallBudget.timeout(requestedMilliseconds: 900_000, remainingSeconds: nil), 600)
        XCTAssertEqual(BrowserCallBudget.timeout(requestedMilliseconds: nil, remainingSeconds: 30), 30)
        XCTAssertEqual(BrowserCallBudget.timeout(requestedMilliseconds: nil, remainingSeconds: 10), 10)
        XCTAssertEqual(BrowserCallBudget.timeout(requestedMilliseconds: 60_000, remainingSeconds: 4), 4)
        XCTAssertEqual(BrowserCallBudget.timeout(requestedMilliseconds: nil, remainingSeconds: 0), 0)
        XCTAssertEqual(BrowserCallBudget.timeout(requestedMilliseconds: .nan, remainingSeconds: nil), 15)
        XCTAssertEqual(BrowserCallBudget.timeout(cap: 6, requestedMilliseconds: 60_000, remainingSeconds: 30), 30)
    }

    func testMutatingCommandsAreRefusedDuringTakeoverButReadsAreNot() {
        for op in ["click", "fill", "type", "press", "goto", "eval", "close"] { XCTAssertTrue(BrowserRequest.mutating.contains(op), op) }
        for op in ["tabs", "snapshot", "screenshot", "pdf", "text", "wait", "open", "use"] { XCTAssertFalse(BrowserRequest.mutating.contains(op), op) }
        XCTAssertTrue(BrowserRequest.mutating.isSubset(of: BrowserRequest.ops))
        for op in ["cookies", "headers", "cdp", "readFile", "clipboard"] { XCTAssertFalse(BrowserRequest.ops.contains(op), op) }
    }

    func testTargets() {
        XCTAssertEqual(BrowserTarget.parse("e12"), .ref("e12"))
        XCTAssertEqual(BrowserTarget.parse("@e12"), .ref("e12"))
        XCTAssertEqual(BrowserTarget.parse("ref=e12"), .ref("e12"))
        XCTAssertEqual(BrowserTarget.parse("f2e5"), .ref("f2e5"))
        XCTAssertEqual(BrowserTarget.parse("10, 20.5"), .point(10, 20.5))
        for bad in ["", "e", "12", "-1,5", "x,y", "e1;alert(1)", "@@e1", "1,2,3", "nan,1"] { XCTAssertNil(BrowserTarget.parse(bad), bad) }
        XCTAssertEqual(BrowserTarget.from(BrowserRequest(id: 1, op: "click", args: ["x": 5, "y": 6])), .point(5, 6))
        XCTAssertNil(BrowserTarget.from(BrowserRequest(id: 1, op: "click", args: ["x": true, "y": 6])))
    }
}

final class KeyChordTests: XCTestCase {
    func testNamedKeys() {
        XCTAssertEqual(KeyChord.parse("Enter"), KeyChord(keyCode: 36, characters: "\r", charactersIgnoringModifiers: "\r", modifiers: []))
        XCTAssertEqual(KeyChord.parse("Shift+Tab")?.modifiers, [.shift])
        XCTAssertEqual(KeyChord.parse("ArrowDown")?.keyCode, 125)
        XCTAssertEqual(KeyChord.parse("Escape")?.characters, "\u{1b}")
    }
    func testChords() {
        let selectAll = KeyChord.parse("Control+A")
        XCTAssertEqual(selectAll?.keyCode, 0)
        XCTAssertEqual(selectAll?.modifiers, [.control, .shift])
        XCTAssertEqual(KeyChord.parse("Control+a")?.modifiers, [.control])
        XCTAssertEqual(KeyChord.parse("Control+a")?.characters, "\u{01}")
        XCTAssertEqual(KeyChord.parse("Meta+Shift+k")?.modifiers, [.command, .shift])
        XCTAssertEqual(KeyChord.parse("Cmd+c")?.charactersIgnoringModifiers, "c")
        XCTAssertEqual(KeyChord.parse("Alt+ArrowLeft")?.modifiers, [.option])
        XCTAssertEqual(KeyChord.parse("Control++")?.keyCode, 24)
        XCTAssertEqual(KeyChord.parse("+")?.modifiers, [.shift])
    }
    func testRejects() {
        for bad in ["", "Hyper+a", "Control+", "NoSuchKey", "中"] { XCTAssertNil(KeyChord.parse(bad), bad) }
    }
    func testTypeableSplitsAsciiFromInsertText() {
        XCTAssertEqual(KeyChord.typeable("a")?.keyCode, 0)
        XCTAssertEqual(KeyChord.typeable("A")?.modifiers, [.shift])
        XCTAssertEqual(KeyChord.typeable("?")?.characters, "?")
        XCTAssertEqual(KeyChord.typeable(" ")?.keyCode, 49)
        XCTAssertEqual(KeyChord.typeable("\n")?.keyCode, 36)
        XCTAssertNil(KeyChord.typeable("中"))
        XCTAssertNil(KeyChord.typeable("😀"))
        XCTAssertNil(KeyChord.typeable("é"))
    }
}

final class BrowserMiscTests: XCTestCase {
    func testLinkRule() {
        XCTAssertEqual(LinkRule.target(command: true, option: false), .loom)
        XCTAssertEqual(LinkRule.target(command: false, control: true, option: false), .loom)
        XCTAssertEqual(LinkRule.target(command: true, option: true), .system)
        XCTAssertEqual(LinkRule.target(command: false, option: true), .none)
        XCTAssertEqual(LinkRule.target(command: true, option: false, swap: true), .system)
        XCTAssertEqual(LinkRule.target(command: true, option: true, swap: true), .loom)
    }
    func testSafariUA() {
        let ua = SafariUA.userAgent(osMajor: 15, osMinor: 2)
        XCTAssertTrue(ua.contains("Version/18.2 Safari/605.1.15"), ua)
        XCTAssertTrue(SafariUA.userAgent(osMajor: 14, osMinor: 6).contains("Version/17.6 "))
        XCTAssertTrue(SafariUA.userAgent(osMajor: 26, osMinor: 1).contains("Version/26.1 "))
        XCTAssertFalse(ua.contains("Mobile"))
    }
    func testBackoff() {
        XCTAssertEqual((0..<10).map { Backoff.delay(attempt: $0) }, [1, 2, 5, 5, 10, 10, 10, 30, 30, 30])
    }
    func testRenderRevealHoldsAreBalanced() {
        var reveal = BrowserRenderReveal()
        XCTAssertFalse(reveal.active)
        reveal.begin()
        reveal.begin()
        XCTAssertTrue(reveal.active)
        reveal.end()
        XCTAssertTrue(reveal.active, "one command still holds the page visible")
        reveal.end()
        XCTAssertFalse(reveal.active)
        reveal.end()
        XCTAssertFalse(reveal.active, "an extra release never makes the count negative")
    }
    func testOldHostsDecodeWithBrowserDefaults() throws {
        let json = #"{"id":"6F9619FF-8B86-D011-B42D-00C04FC964FF","name":"a","target":"devbox"}"#
        let host = try JSONDecoder().decode(LoomHost.self, from: Data(json.utf8))
        XCTAssertTrue(host.browserViaDevMachine)
        XCTAssertEqual(host.socksPort, 0)
        var changed = host
        changed.browserViaDevMachine = false
        changed.socksPort = 34400
        let again = try JSONDecoder().decode(LoomHost.self, from: JSONEncoder().encode(changed))
        XCTAssertEqual(again.socksPort, 34400)
        XCTAssertFalse(again.browserViaDevMachine)
    }
}
