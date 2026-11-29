import Foundation
import XCTest
@testable import LoomKit

final class BrowserDemoTests: XCTestCase {
    private func target(_ frame: [Int] = []) -> [String: Any] {
        ["role": "textbox", "name": "密码", "testId": "pw", "framePath": frame,
         "frameURL": "https://u:secret@b.test/login?token=abc&page=2",
         "selectorPath": [["tag": "input", "id": "password", "idUnique": true, "testIdUnique": false, "classes": [], "index": 1, "count": 1]]]
    }

    func testAppend() async throws {
        try await MainActor.run {
            let d = BrowserDemo(tab: "t1", ws: "w1", url: "https://u:secret@a.test/?token=abc")
            for value in ["a", "ab", "abc"] {
                try d.append(["action": "fill", "target": target(), "text": value, "edit": 1], token: "doc1")
            }
            XCTAssertEqual(d.steps.count, 1)
            XCTAssertEqual(d.steps[0]["text"] as? String, "abc")
            try d.append(["action": "wait", "target": target(), "state": "visible", "optional": true], token: "doc1")
            try d.append(["action": "fill", "target": target(), "text": "final", "edit": 1], token: "doc1")
            XCTAssertEqual(d.steps.count, 2)
            XCTAssertEqual(d.steps[0]["text"] as? String, "final")
            for variable in ["password", "otp", "cc_number", "cc_csc"] {
                try d.append(["action": "fill", "target": target(), "text": "do-not-store-123", "secret": variable, "edit": 2], token: variable)
                XCTAssertEqual(d.steps.last?["text"] as? String, "{{\(variable)}}")
            }
            try d.append(["action": "select", "target": target(), "secret": "cc_exp_month", "values": ["private-card-month"]], token: "doc1")
            XCTAssertEqual(d.steps.last?["values"] as? [String], ["{{cc_exp_month}}"])
            let json = String(data: try JSONSerialization.data(withJSONObject: d.json), encoding: .utf8)!
            XCTAssertFalse(json.contains("private-card-month")); XCTAssertFalse(json.contains("do-not-store")); XCTAssertFalse(json.contains("secret@")); XCTAssertFalse(json.contains("token=abc"))
            try d.append(["action": "click", "target": target(), "eventId": "c1"], token: "doc1")
            let count = d.steps.count
            try d.append(["action": "dblclick", "target": target(), "replaces": "c1"], token: "doc1")
            XCTAssertEqual(d.steps.count, count); XCTAssertEqual(d.steps.last?["action"] as? String, "dblclick")
            try d.append(["action": "drag", "target": target([0]), "to": target([0, 1]), "offset": [12.0, 8.0]], token: "doc2")
            XCTAssertEqual((d.steps.last?["target"] as? [String: Any])?["framePath"] as? [Int], [0])
            XCTAssertEqual((d.steps.last?["to"] as? [String: Any])?["css"] as? String, "#password")
            XCTAssertEqual(d.steps.last?["offset"] as? [Double], [12,8])
            try d.append(["action": "upload", "target": target(), "files": ["/Users/name/report.csv"]], token: "doc2")
            XCTAssertEqual(d.steps.last?["files"] as? [String], ["report.csv"])
            XCTAssertEqual(d.steps.last?["paths"] as? [String], ["{{file_1}}"])
            XCTAssertThrowsError(try d.append(["action": "fill", "secret": "arbitrary"], token: "doc2"))
            XCTAssertThrowsError(try d.append(["action": "unknown"], token: "doc2"))
            let bounded = BrowserDemo(tab: "t1", ws: "w1", url: "https://a.test/")
            for i in 0..<20 { try bounded.append(["action": "fill", "target": target(), "text": String(repeating: "a", count: 100_000)], token: "d\(i)") }
            XCTAssertThrowsError(try bounded.append(["action": "fill", "target": target(), "text": String(repeating: "b", count: 100_000)], token: "overflow"))
            XCTAssertLessThan(try JSONSerialization.data(withJSONObject: bounded.json).count, 2 * 1024 * 1024)
        }
    }
    func testTarget() async throws {
        try await MainActor.run {
            let t = try BrowserDemo.target(target([2, 0]))
            XCTAssertEqual(t["css"] as? String, "#password")
            XCTAssertEqual(t["framePath"] as? [Int], [2, 0])
            XCTAssertEqual(t["frameURL"] as? String, "https://b.test/login?token=***&page=2")
            XCTAssertThrowsError(try BrowserDemo.target([:]))
            XCTAssertThrowsError(try BrowserDemo.target(target([-1])))
        }
    }
    func testNavigation() async throws {
        try await MainActor.run {
            let d = BrowserDemo(tab: "t1", ws: "w1", url: "https://a.test/")
            try d.navigation("https://u:pw@a.test/next?token=abc&page=2#code=otp")
            try d.navigation("https://u:pw@a.test/next?token=def&page=2#code=other")
            XCTAssertEqual(d.steps.count, 1)
            XCTAssertEqual(d.steps[0]["url"] as? String, "https://a.test/next?token=***&page=2#code=***")
            XCTAssertEqual(d.steps[0]["observe"] as? Bool, true)
            try d.navigation("https://a.test/manual", observe: false)
            XCTAssertEqual(d.steps[1]["observe"] as? Bool, false)
        }
    }
    // FT127-01: the page's live list gets the step just stored, at its own
    // index: a merged fill replaces the earlier row instead of adding one.
    func testProgressNamesTheStoredIndex() async throws {
        try await MainActor.run {
            let d = BrowserDemo(tab: "t1", ws: "w1", url: "https://a.test/")
            XCTAssertNil(d.progress["index"])
            try d.append(["action": "click", "target": target(), "eventId": "c1"], token: "doc1")
            try d.append(["action": "wait", "target": target(), "state": "visible", "optional": true], token: "doc1")
            XCTAssertEqual(d.progress["index"] as? Int, 1)
            let before = d.revision
            // The dblclick replaces the click at 0, not the newest row.
            try d.append(["action": "dblclick", "target": target(), "replaces": "c1"], token: "doc1")
            XCTAssertEqual(d.progress["index"] as? Int, 0)
            XCTAssertEqual((d.progress["step"] as? [String: Any])?["action"] as? String, "dblclick")
            XCTAssertEqual(d.progress["count"] as? Int, 2)
            XCTAssertEqual(d.revision, before + 1)
            try d.navigation("https://a.test/")
            XCTAssertEqual(d.revision, before + 1, "nothing stored, nothing new to push")
        }
    }
}
