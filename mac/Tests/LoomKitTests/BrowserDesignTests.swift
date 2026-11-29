import Foundation
import XCTest
@testable import LoomKit

final class BrowserDesignSelectorTests: XCTestCase {
    private func step(_ tag: String, id: String? = nil, testId: String? = nil,
                      idUnique: Bool = false, testIdUnique: Bool = false,
                      classes: [String] = [], index: Int = 1, count: Int = 1) -> BrowserDesignSelectorStep {
        BrowserDesignSelectorStep(tag: tag, id: id, testId: testId, idUnique: idUnique,
                                  testIdUnique: testIdUnique, classes: classes, index: index, count: count)
    }

    func testUniqueIDWins() {
        let steps = [step("body"), step("div", id: "app", idUnique: true), step("button", id: "save", idUnique: true, classes: ["save"])]
        XCTAssertEqual(BrowserDesignSelector.format(steps), "#save")
    }

    func testUniqueTestIDWinsOverClasses() {
        let steps = [step("body"), step("button", testId: "save-button", testIdUnique: true, classes: ["btn", "primary"])]
        XCTAssertEqual(BrowserDesignSelector.format(steps), "[data-testid=\"save-button\"]")
    }

    func testShortNthOfTypePathWhenNoStableAnchor() {
        let steps = [step("body"), step("div", index: 2, count: 2), step("button", classes: ["btn", "primary"])]
        XCTAssertEqual(BrowserDesignSelector.format(steps), "body > div:nth-of-type(2) > button.btn.primary")
    }

    func testPathStopsAtNearestUniqueAncestor() {
        let steps = [step("body"), step("div", id: "app", idUnique: true), step("ul"), step("li", index: 3, count: 5)]
        XCTAssertEqual(BrowserDesignSelector.format(steps), "#app > ul > li:nth-of-type(3)")
    }

    func testDuplicateIDIsNotUsedAlone() {
        let steps = [step("body"), step("div", id: "dup", idUnique: false, index: 2, count: 3)]
        XCTAssertEqual(BrowserDesignSelector.format(steps), "body > div:nth-of-type(2)")
    }

    func testEscapesIdentifiersAndAttributes() {
        XCTAssertEqual(BrowserDesignSelector.escapeIdentifier("a:b c"), "a\\3a b\\20 c")
        XCTAssertEqual(BrowserDesignSelector.escapeIdentifier("1abc"), "\\31 abc")
        XCTAssertEqual(BrowserDesignSelector.escapeAttribute("a\"b"), "a\\\"b")
        XCTAssertEqual(BrowserDesignSelector.format([step("x-card:bad", classes: ["ok", "2no", "a b"])]), "*.ok")
    }

    func testPathIsBounded() {
        let steps = (0..<60).map { step("div", index: $0 + 1, count: 60) }
        let out = BrowserDesignSelector.format(steps, maxLength: 80)
        XCTAssertLessThanOrEqual(out.utf8.count, 80)
        XCTAssertFalse(out.isEmpty)
    }
}

final class BrowserDesignHTMLTests: XCTestCase {
    func testLongTokensAreMasked() {
        let token = String(repeating: "a", count: 40)
        let masked = BrowserDesignHTML.maskLongTokens("<div data-token=\"\(token)\" class=\"ok\">x</div>")
        XCTAssertTrue(masked.contains("aaaaaa…aaaa"), masked)
        XCTAssertFalse(masked.contains(token), masked)
        XCTAssertTrue(masked.contains("class=\"ok\""), "ordinary values stay intact")
    }

    func testPasswordAndHiddenValuesAreRemoved() {
        let html = "<input type=\"password\" value=\"hunter2\" id=\"p\"><INPUT TYPE=hidden name=csrf value=tok123>" +
            "<input type=\"text\" value=\"ok\">"
        let out = BrowserDesignHTML.scrubInputValues(html)
        XCTAssertFalse(out.contains("hunter2"), out)
        XCTAssertFalse(out.contains("tok123"), out)
        XCTAssertTrue(out.contains("type=\"text\" value=\"ok\""), out)
        XCTAssertTrue(out.contains("id=\"p\""), out)
    }

    func testURLCredentialsAndSecretParametersAreRedacted() {
        let html = "<a href=\"https://u:pw@a.test/x?token=abc&page=2\">x</a><img src=\"/i.png?sig=zz&w=10\">"
        let out = BrowserDesignHTML.sanitize(html)
        XCTAssertFalse(out.contains("pw@"), out)
        XCTAssertFalse(out.contains("abc"), out)
        XCTAssertFalse(out.contains("sig=zz"), out)
        XCTAssertTrue(out.contains("page=2") && out.contains("w=10"), out)
    }

    func testTruncationIsUTF8SafeAndMarked() {
        let out = BrowserDesignHTML.truncateUTF8(String(repeating: "中", count: 200), maxBytes: 31)
        XCTAssertLessThanOrEqual(out.utf8.count, 31)
        XCTAssertTrue(out.hasSuffix("…"))
        XCTAssertTrue(out.dropLast().allSatisfy { $0 == "中" })
    }

    func testSanitizeAppliesAllRules() {
        let token = String(repeating: "Z", count: 64)
        let html = "<input type=\"PASSWORD\" value=\"secret\"><span data-x=\"\(token)\">" + String(repeating: "x", count: 5000) + "</span>"
        let out = BrowserDesignHTML.sanitize(html, maxBytes: 4096)
        XCTAssertFalse(out.contains("secret"))
        XCTAssertFalse(out.contains(token))
        XCTAssertLessThanOrEqual(out.utf8.count, 4096)
    }
}

final class BrowserDesignReferenceTests: XCTestCase {
    func testCompactReferenceUsesHostAndPath() {
        XCTAssertEqual(BrowserDesignReference.compact(url: "https://example.com/a/b?x=1#frag", selector: "button.btn"),
                       "@page:example.com/a/b#button.btn")
        XCTAssertEqual(BrowserDesignReference.compact(url: "http://localhost:3000", selector: "#save"), "@page:localhost:3000/##save")
    }

    func testInvalidOrNonHTTPURLsAreRejected() {
        XCTAssertNil(BrowserDesignReference.compact(url: "", selector: "#a"))
        XCTAssertNil(BrowserDesignReference.compact(url: "about:blank", selector: "#a"))
        XCTAssertNil(BrowserDesignReference.compact(url: "javascript:alert(1)", selector: "#a"))
        XCTAssertNil(BrowserDesignReference.compact(url: "https:///nohost", selector: "#a"))
    }

    func testSelectorControlCharactersAreDropped() {
        XCTAssertEqual(BrowserDesignReference.compact(url: "https://a.test/x", selector: "a\nb\u{0}c"), "@page:a.test/x#abc")
    }
}

final class BrowserDesignSelectionTests: XCTestCase {
    /// pickInfo's payload as WebKit hands it over (numbers as NSNumber, null ids).
    private func payload(_ extra: [String: Any] = [:]) -> [String: Any] {
        var p: [String: Any] = [
            "url": "https://u:pw@example.com/p?token=abc&q=1", "title": "设置",
            "ref": "e123456",
            "selectorPath": [
                ["tag": "body", "id": NSNull(), "testId": NSNull(), "idUnique": false, "testIdUnique": false, "classes": [String](), "index": 1, "count": 1],
                ["tag": "button", "id": "save", "testId": NSNull(), "idUnique": true, "testIdUnique": false, "classes": ["btn"], "index": 1, "count": 2],
            ],
            "shadow": false,
            "html": "<button id=\"save\" data-k=\"\(String(repeating: "k", count: 40))\">保存</button>",
            "styles": [["display", "inline-block"], ["color", "rgb(1, 2, 3)"]],
            "rect": ["x": 10.04, "y": 20, "width": 80, "height": 30],
            "tag": "button", "classes": ["btn"], "role": "button", "name": "保存", "label": "button#save 80×30",
            "password": false, "dpr": 2,
        ]
        for (k, v) in extra { p[k] = v }
        return p
    }

    func testSelectionFromPickInfo() throws {
        let raw = try XCTUnwrap(BrowserDesignPickRaw.decode(payload()))
        let sel = try XCTUnwrap(BrowserDesignSelection(raw: raw, tab: "t3"))
        XCTAssertEqual(sel.selector, "#save")
        XCTAssertEqual(sel.pageRef, "@page:example.com/p##save")
        XCTAssertEqual(sel.url, "https://example.com/p?token=***&q=1")
        XCTAssertEqual(sel.ref, "e123456")
        XCTAssertEqual(sel.html, "<button id=\"save\" data-k=\"kkkkkk…kkkk\">保存</button>")
        let json = sel.json()
        XCTAssertEqual(json["tab"] as? String, "t3")
        XCTAssertEqual(json["rect"] as? [Double], [10, 20, 80, 30])
        XCTAssertEqual(json["styles"] as? [[String]], [["display", "inline-block"], ["color", "rgb(1, 2, 3)"]])
        XCTAssertNil(json["png"])
        XCTAssertTrue(JSONSerialization.isValidJSONObject(json))
    }

    func testPasswordFieldsAndBadRefs() throws {
        let raw = try XCTUnwrap(BrowserDesignPickRaw.decode(payload(["password": true, "name": "我的密码", "ref": "e1; x",
                                                                    "html": "<input type=password value=hunter2>"])))
        let sel = try XCTUnwrap(BrowserDesignSelection(raw: raw, tab: "t1"))
        XCTAssertEqual(sel.name, "")
        XCTAssertEqual(sel.ref, "")
        XCTAssertFalse(sel.html.contains("hunter2"))
        XCTAssertNil(sel.json()["ref"])
    }

    func testNonWebPagesAndMalformedPayloads() throws {
        let blank = try XCTUnwrap(BrowserDesignPickRaw.decode(payload(["url": "about:blank"])))
        XCTAssertNil(BrowserDesignSelection(raw: blank, tab: "t1"))
        XCTAssertNil(BrowserDesignPickRaw.decode(nil))
        XCTAssertNil(BrowserDesignPickRaw.decode(["url": "https://a.test/"]))
    }
}
