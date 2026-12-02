import Foundation
import XCTest
@testable import LoomKit

final class BrowserRedactTests: XCTestCase {
    func testURLParametersFragmentsAndUserinfo() {
        XCTAssertEqual(BrowserRedact.url("https://u:p@a.test/cb?code=xyz&state=1&Access_Token=t#id_token=j&x=1"),
                       "https://a.test/cb?code=***&state=1&Access_Token=***#id_token=***&x=1")
        XCTAssertEqual(BrowserRedact.url("https://a.test/s?X-Amz-Signature=abc&X-Amz-Credential=c&page=2"),
                       "https://a.test/s?X-Amz-Signature=***&X-Amz-Credential=***&page=2")
        XCTAssertEqual(BrowserRedact.url("https://a.test/?next=eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxIn0.c2ln"), "https://a.test/?next=***")
        XCTAssertEqual(BrowserRedact.url("https://a.test/?blob=AbCdEfGhIjKlMnOpQrStUvWxYz0123456789"), "https://a.test/?blob=***")
        // Hex hashes, UUIDs and plain words stay readable.
        let hash = "0123456789abcdef0123456789abcdef01234567"
        XCTAssertEqual(BrowserRedact.url("https://a.test/c?sha=\(hash)&id=6f1c2a9e-1b2c-4d5e-8f90-123456789abc"),
                       "https://a.test/c?sha=\(hash)&id=6f1c2a9e-1b2c-4d5e-8f90-123456789abc")
        XCTAssertEqual(BrowserRedact.url("https://a.test/#/route"), "https://a.test/#/route")
        XCTAssertEqual(BrowserRedact.url(String(repeating: "a", count: 5000)).count, 2000)
    }

    func testConsoleText() {
        XCTAssertEqual(BrowserRedact.text("请求失败 Authorization: Bearer abc.def-ghi 重试"), "请求失败 Authorization: Bearer *** 重试")
        XCTAssertEqual(BrowserRedact.text("跳转 https://a.test/cb?token=t1&ok=1 完成"), "跳转 https://a.test/cb?token=***&ok=1 完成")
        XCTAssertEqual(BrowserRedact.text("login password=hunter2 user=bob"), "login password=*** user=bob")
        XCTAssertEqual(BrowserRedact.text(#"{"user":"bob","apiKey":"k-123","session_id":"s"}"#), #"{"user":"bob","apiKey":"***","session_id":"***"}"#)
        XCTAssertEqual(BrowserRedact.text("key sk-AbCdEfGhIjKlMnOpQrStUvWxYz0123456789 used"), "key *** used")
        XCTAssertEqual(BrowserRedact.text("commit 0123456789abcdef0123456789abcdef01234567 ok"), "commit 0123456789abcdef0123456789abcdef01234567 ok")
    }

    func testCombiningMarksDoNotBypassRedaction() {
        // `=` + U+0301 fuses into a single Swift Character; raw UTF-8 pre-checks and splits must still redact.
        XCTAssertEqual(BrowserRedact.text("login password=\u{0301}secret user=bob"), "login password=*** user=bob")
        XCTAssertEqual(BrowserRedact.url("https://u:p@\u{0301}a.test/cb?token=\u{0301}abc&ok=1#secret=\u{0301}xyz"),
                       "https://\u{0301}a.test/cb?token=***&ok=1#secret=***")
        XCTAssertEqual(BrowserRedact.text("see https://u:p@\u{0301}a.test/?code=\u{0301}123"),
                       "see https://\u{0301}a.test/?code=***")
        XCTAssertEqual(BrowserRedact.text(#"{"password":"\#u{0301}secret"}"#), #"{"password":"***"}"#)
        XCTAssertEqual(BrowserRedact.text("BASIC dXNlcjpwYXNz"), "BASIC ***")
    }
}

final class BrowserObserveBufferTests: XCTestCase {
    func batch(_ entries: [Any]) -> [Any] { entries }

    func testRedirectIsRedactedAndFailuresSinceAMarkAreCounted() {
        var b = BrowserObserveBuffer()
        b.ingest(batch([
            ["kind": "network", "type": "fetch", "method": "GET", "url": "https://a.test/api", "status": 200, "ok": true,
             "redirect": "https://sso.test/login?next=%2Fapi&token=abc"],
            ["kind": "network", "type": "fetch", "method": "GET", "url": "https://a.test/plain", "status": 200, "ok": true, "redirect": ""],
        ]))
        let mark = b.networkSeq
        b.ingest(batch([
            ["kind": "network", "type": "xhr", "method": "POST", "url": "https://a.test/save?token=t", "status": 500, "ok": false],
            ["kind": "network", "type": "fetch", "method": "GET", "url": "https://a.test/ok", "status": 200, "ok": true],
            ["kind": "network", "type": "fetch", "method": "GET", "url": "https://c.test/a.js", "status": 0, "ok": false, "error": "TypeError"],
            ["kind": "network", "type": "fetch", "method": "GET", "url": "https://c.test/b.js", "status": 404, "ok": false],
            ["kind": "network", "type": "fetch", "method": "GET", "url": "https://c.test/c.js", "status": 403, "ok": false],
        ]))
        let listed = b.networkResult(failedOnly: false, filter: nil, since: nil, limit: 10)["entries"] as? [[String: Any]]
        XCTAssertEqual(listed?[0]["redirect"] as? String, "https://sso.test/login?next=%2Fapi&token=***")
        XCTAssertNil(listed?[1]["redirect"], "an empty redirect is no redirect")
        let failed = b.failures(since: mark)
        XCTAssertEqual(failed.count, 4)
        XCTAssertEqual(failed.newest.count, 3, "only the newest few are listed")
        XCTAssertEqual(failed.newest.first?["url"] as? String, "https://c.test/a.js")
        XCTAssertEqual(failed.newest.first?["error"] as? String, "TypeError")
        XCTAssertEqual(failed.newest.last?["status"] as? Int, 403)
        XCTAssertEqual(b.failures(since: b.networkSeq).count, 0)
        XCTAssertEqual(b.failures(since: 0).newest.map { $0["url"] as? String }.first, "https://c.test/a.js")
    }

    func testIngestValidatesRedactsAndNumbers() {
        var b = BrowserObserveBuffer()
        let t = Date(timeIntervalSince1970: 1_800_000_000)
        b.ingest(batch([
            ["kind": "console", "level": "log", "text": "hello", "at": 1],
            ["kind": "console", "level": "error", "text": "token=abc 失败", "uncaught": true],
            ["kind": "console", "level": "trace", "text": "unknown level"],
            ["kind": "console", "level": "warn"],
            ["kind": "network", "type": "fetch", "method": "GET", "url": "https://a.test/x?token=t", "status": 200, "ok": true,
             "duration": 12, "size": 34, "contentType": "application/json"],
            ["kind": "network", "type": "xhr", "method": "post; drop", "url": "https://a.test/"],
            ["kind": "network", "type": "other", "method": "POST", "url": "https://a.test/y", "status": 0, "ok": false, "error": "TypeError"],
            ["kind": "bogus"],
            "not an object",
        ]), now: t)
        XCTAssertEqual(b.console.map(\.text), ["hello", "token=*** 失败"])
        XCTAssertEqual(b.console.map(\.seq), [1, 2])
        XCTAssertEqual(b.console[1].uncaught, true)
        XCTAssertEqual(b.network.map(\.url), ["https://a.test/x?token=***", "https://a.test/y"])
        XCTAssertEqual(b.network[1].type, "fetch")
        XCTAssertEqual(b.network[1].error, "TypeError")
        XCTAssertEqual(b.errors(since: 0), 1)
        XCTAssertEqual(b.errors(since: 2), 0)
        b.ingest("garbage")
        XCTAssertEqual(b.consoleSeq, 2)

        // v1.42: records from an iframe carry its name and redacted URL.
        b.ingest(batch([["kind": "console", "level": "error", "text": "框内出错"],
                        ["kind": "network", "method": "GET", "url": "https://sso.test/api", "status": 401, "ok": false]]),
                 source: BrowserObserveSource(frame: "f2", url: "https://sso.test/login?ticket=abc"))
        b.ingest(batch([["kind": "console", "level": "log", "text": "无名框"]]), source: BrowserObserveSource(frame: nil, url: "https://x.test/"))
        let c = b.consoleResult(errorsOnly: false, since: 2, limit: 10)["entries"] as? [[String: Any]] ?? []
        XCTAssertEqual(c.map { $0["frame"] as? String }, ["f2", nil])
        XCTAssertEqual(c.map { $0["frameURL"] as? String }, ["https://sso.test/login?ticket=***", "https://x.test/"])
        let n = b.networkResult(failedOnly: true, filter: nil, since: nil, limit: 10)["entries"] as? [[String: Any]] ?? []
        XCTAssertEqual(n.last?["frame"] as? String, "f2")
        XCTAssertNil((b.consoleResult(errorsOnly: false, since: nil, limit: 10)["entries"] as? [[String: Any]])?.first?["frameURL"], "main frame records have no frame")
    }

    func testResultsFilterSinceLimitAndDropped() {
        var b = BrowserObserveBuffer()
        b.ingest(batch((0..<520).map { ["kind": "console", "level": $0 % 10 == 0 ? "error" : "log", "text": "#\($0)"] }))
        // One batch adds at most 250 records.
        XCTAssertEqual(b.consoleSeq, 250)
        b.ingest(batch((0..<300).map { ["kind": "console", "level": "log", "text": "b\($0)"] }))
        XCTAssertEqual(b.consoleSeq, 500)
        XCTAssertEqual(b.consoleDropped, 0)
        b.ingest(batch((0..<50).map { ["kind": "console", "level": "log", "text": "c\($0)"] }))
        XCTAssertEqual(b.console.count, BrowserObserveBuffer.capacity)
        XCTAssertEqual(b.consoleDropped, 50)
        b.ingest(batch([["kind": "dropped", "count": 7]]))
        let all = b.consoleResult(errorsOnly: false, since: nil, limit: 3)
        XCTAssertEqual((all["entries"] as? [[String: Any]])?.map { $0["text"] as? String }, ["c47", "c48", "c49"])
        XCTAssertEqual(all["total"] as? Int, 500)
        XCTAssertEqual(all["last"] as? Int, 550)
        XCTAssertEqual(all["dropped"] as? Int, 57)
        // seq 1...50 were evicted; errors are every tenth record of the first batch.
        let errors = b.consoleResult(errorsOnly: true, since: 100, limit: 50)
        XCTAssertEqual((errors["entries"] as? [[String: Any]])?.compactMap { $0["seq"] as? Int }, Array(stride(from: 101, through: 241, by: 10)))
        XCTAssertEqual(b.errors(since: 0), 20)

        var n = BrowserObserveBuffer()
        n.ingest(batch([
            ["kind": "network", "method": "GET", "url": "https://a.test/api/list", "status": 200, "ok": true],
            ["kind": "network", "method": "POST", "url": "https://a.test/api/save", "status": 500, "ok": false],
            ["kind": "network", "method": "GET", "url": "https://cdn.test/app.js", "status": 0, "ok": false, "error": "TypeError"],
        ]))
        XCTAssertEqual(n.networkResult(failedOnly: true, filter: nil, since: nil, limit: 50)["total"] as? Int, 2)
        XCTAssertEqual(n.networkResult(failedOnly: false, filter: "/API/", since: nil, limit: 50)["total"] as? Int, 2)
        XCTAssertEqual(n.networkResult(failedOnly: false, filter: "post", since: nil, limit: 50)["total"] as? Int, 1)
        let since = n.networkResult(failedOnly: false, filter: nil, since: 2, limit: 50)
        let entry = (since["entries"] as? [[String: Any]])?.first
        XCTAssertEqual(entry?["seq"] as? Int, 3)
        XCTAssertEqual(entry?["error"] as? String, "TypeError")
        XCTAssertNil(entry?["size"])
    }

    // FT119-01: the toolbar counts this document's errors and failed requests;
    // its list is the newest 20 in time order, redacted, stacks included.
    func testProblemsAreTheCurrentDocumentsNewest() {
        var b = BrowserObserveBuffer()
        let t0 = Date(timeIntervalSince1970: 1_800_000_000)
        b.ingest(batch([["kind": "console", "level": "error", "text": "旧页面"]]), now: t0)
        b.pageStarted()
        XCTAssertTrue(b.problemCounts == (0, 0), "a new document starts at zero")
        b.ingest(batch([
            ["kind": "console", "level": "warn", "text": "只是警告"],
            ["kind": "console", "level": "error", "text": "TypeError: x", "stack": "f@https://a.test/app.js?token=abc:1:2\n" + (1...30).map { "g\($0)" }.joined(separator: "\n")],
            ["kind": "network", "method": "GET", "url": "https://a.test/ok", "status": 200, "ok": true],
        ]), now: t0.addingTimeInterval(1))
        b.ingest(batch([["kind": "network", "method": "POST", "url": "https://a.test/save?sid=1", "status": 500, "ok": false, "duration": 120]]),
                 now: t0.addingTimeInterval(0.5))
        XCTAssertTrue(b.problemCounts == (1, 1))
        let list = b.problems()
        XCTAssertEqual(list.map { $0["kind"] as? String }, ["network", "console"], "time order across kinds")
        XCTAssertEqual(list[0]["url"] as? String, "https://a.test/save?sid=***")
        let stack = list[1]["stack"] as? String ?? ""
        XCTAssertEqual(stack.split(separator: "\n").count, 20)
        XCTAssertTrue(stack.hasPrefix("f@https://a.test/app.js?token=***"), stack)
        XCTAssertEqual((b.consoleResult(errorsOnly: true, since: 1, limit: 5)["entries"] as? [[String: Any]])?.first?["stack"] as? String, stack, "the Agent's console sees it too")

        b.ingest(batch((0..<30).map { ["kind": "console", "level": "error", "text": "e\($0)"] }), now: t0.addingTimeInterval(2))
        XCTAssertEqual(b.problems().count, 20)
        XCTAssertEqual(b.problems().last?["text"] as? String, "e29")
        let state = BrowserProblems.state(tab: "t1", ws: "w", buffer: b)
        XCTAssertEqual(state["errors"] as? Int, 31)
        XCTAssertEqual(state["recording"] as? Bool, true)
        XCTAssertEqual(BrowserProblems.state(tab: "t1", ws: "w", buffer: nil)["recording"] as? Bool, false)
        XCTAssertTrue(ShellCapability.all.contains(ShellCapability.browserProblems), "a page asks this shell, not an old one")
        XCTAssertEqual(BrowserProblems.list(tab: "t1", ws: "w", url: "https://u:p@a.test/?token=1", title: "标题", buffer: b)["url"] as? String, "https://a.test/?token=***")
    }

    // FT119-02: a failed text response keeps the head of its body only on
    // local and project hosts, redacted and cut at 2 KB on a character.
    func testFailedBodiesOnlyFromLocalAndProjectHosts() {
        let rule = BrowserObserveBodyRule(projectHosts: ["Dev-1.Corp.Example", "[fd00::1]"])
        let long = String(repeating: "错", count: 1000)
        var b = BrowserObserveBuffer()
        let rows: [(url: String, status: Int, type: String, keep: Bool)] = [
            ("http://localhost:3000/api/save", 500, "application/json", true),
            ("http://127.0.0.2:8080/x", 404, "text/plain", true),
            ("http://[::1]:8080/x", 400, "text/html", true),
            ("http://app.localhost/x", 409, "application/problem+json", true),
            ("https://dev-1.corp.example/api", 500, "text/plain", true),
            ("http://[fd00::1]:9000/api", 500, "text/plain", true),
            ("https://sso.corp.example/login", 500, "application/json", false),
            ("https://localhost.evil.test/x", 500, "text/plain", false),
            ("http://localhost:3000/ok", 200, "application/json", false),
            ("http://localhost:3000/img", 500, "image/png", false),
        ]
        b.ingest(rows.map { ["kind": "network", "method": "GET", "url": $0.url, "status": $0.status, "ok": $0.status < 400,
                             "contentType": $0.type, "body": "{\"error\":\"坏了\",\"token\":\"abc\"}"] } as [Any], bodies: rule)
        for (row, e) in zip(rows, b.network) {
            XCTAssertEqual(e.body != nil, row.keep, row.url)
        }
        XCTAssertEqual(b.network[0].body, "{\"error\":\"坏了\",\"token\":\"***\"}", "redacted like console text")
        b.ingest([["kind": "network", "method": "POST", "url": "http://localhost/x", "status": 500, "ok": false, "contentType": "text/plain", "body": "a" + long]] as [Any], bodies: rule)
        let cut = b.network.last?.body ?? ""
        XCTAssertLessThanOrEqual(cut.utf8.count, 2048)
        XCTAssertTrue(cut.hasPrefix("a错") && cut.unicodeScalars.allSatisfy { $0 == "a" || $0 == "错" }, "cut on a character")
        b.ingest([["kind": "network", "method": "GET", "url": "http://localhost/y", "status": 500, "ok": false, "contentType": "text/plain", "body": "x"]] as [Any])
        XCTAssertNil(b.network.last?.body, "no rule: no body")
        let listed = b.networkResult(failedOnly: true, filter: "/api/save", since: nil, limit: 5)["entries"] as? [[String: Any]]
        XCTAssertEqual(listed?.first?["body"] as? String, b.network[0].body)
        XCTAssertNotNil(b.problems().first { ($0["url"] as? String)?.hasSuffix("/api/save") == true }?["body"])
    }

    func testMethodValidationRejectsTrailingNewlineAndInvalidLengths() {
        var b = BrowserObserveBuffer()
        let maxOK = String(repeating: "A", count: 20)
        let tooLong = String(repeating: "A", count: 21)
        b.ingest(batch([
            ["kind": "network", "method": "GET\n", "url": "https://a.test/nl", "status": 200, "ok": true],
            ["kind": "network", "method": "", "url": "https://a.test/empty", "status": 200, "ok": true],
            ["kind": "network", "method": "get", "url": "https://a.test/lower", "status": 200, "ok": true],
            ["kind": "network", "method": tooLong, "url": "https://a.test/long", "status": 200, "ok": true],
            ["kind": "network", "method": "GET", "url": "https://a.test/ok", "status": 200, "ok": true],
            ["kind": "network", "method": maxOK, "url": "https://a.test/max", "status": 200, "ok": true],
        ]))
        XCTAssertEqual(b.network.map(\.method), ["GET", maxOK])
        XCTAssertEqual(b.network.map(\.url), ["https://a.test/ok", "https://a.test/max"])
    }

    func testSteadyStateBatchEvictionMatchesPerItemCapacity() {
        var b = BrowserObserveBuffer()
        // Fill both rings to exact capacity (500) using two 250-item batches each.
        for round in 0..<2 {
            b.ingest(batch((0..<250).map { ["kind": "console", "level": "log", "text": "c\(round * 250 + $0)"] }))
            b.ingest(batch((0..<250).map { ["kind": "network", "method": "GET", "url": "https://a.test/n\(round * 250 + $0)", "status": 200, "ok": true] }))
        }
        XCTAssertEqual(b.console.count, BrowserObserveBuffer.capacity)
        XCTAssertEqual(b.network.count, BrowserObserveBuffer.capacity)
        XCTAssertEqual(b.consoleDropped, 0)
        XCTAssertEqual(b.networkDropped, 0)

        // Steady-state full batches evict 250 items per batch in one trim.
        b.ingest(batch((0..<250).map { ["kind": "console", "level": "log", "text": "c\(500 + $0)"] }))
        b.ingest(batch((0..<250).map { ["kind": "network", "method": "POST", "url": "https://a.test/n\(500 + $0)", "status": 200, "ok": true] }))
        XCTAssertEqual(b.console.count, BrowserObserveBuffer.capacity)
        XCTAssertEqual(b.consoleDropped, 250)
        XCTAssertEqual(b.console.first?.seq, 251)
        XCTAssertEqual(b.console.last?.seq, 750)
        XCTAssertEqual(b.network.count, BrowserObserveBuffer.capacity)
        XCTAssertEqual(b.networkDropped, 250)
        XCTAssertEqual(b.network.first?.seq, 251)
        XCTAssertEqual(b.network.last?.seq, 750)
    }

    func testBodyRuleClipFastPathAndUTF8Boundaries() {
        XCTAssertEqual(BrowserObserveBodyRule.clip("token=secret"), "token=***")
        // BrowserRedact.text caps at 2000 characters; 2000 ASCII bytes fit in 2048 without clipping.
        let ascii2000 = String(repeating: "x", count: 2000)
        XCTAssertEqual(BrowserObserveBodyRule.clip(ascii2000), ascii2000)
        // 4-byte emoji characters: floor(2048 / 4) = 512 emojis fit exactly in 2048 bytes.
        let emojis = String(repeating: "😀", count: 600)
        let clippedEmoji = BrowserObserveBodyRule.clip(emojis)
        XCTAssertEqual(clippedEmoji.utf8.count, 2048)
        XCTAssertEqual(clippedEmoji.count, 512)
        // 1 ASCII byte + 3-byte CJK chars: 1 + 682 * 3 = 2047 <= 2048, next 3-byte char would be 2050.
        let mixed = "a" + String(repeating: "错", count: 800)
        let clippedMixed = BrowserObserveBodyRule.clip(mixed)
        XCTAssertEqual(clippedMixed.utf8.count, 2047)
        XCTAssertEqual(clippedMixed.count, 683)
    }
}
