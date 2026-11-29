import Foundation
import XCTest
@testable import LoomKit

final class BrowserHistoryTests: XCTestCase {
    private func target() -> [String: Any] {
        ["role": "textbox", "name": "密码", "framePath": [1,0], "frameURL": "https://u:pw@b.test/?token=secret",
         "selectorPath": [["tag":"input","id":"password","idUnique":true,"testIdUnique":false,"classes":[],"index":1,"count":1]]]
    }
    func testAppend() async throws {
        try await MainActor.run {
            let book = BrowserHistory()
            let raw: [String: Any] = ["action":"fill","target":target(),"text":"private-value","secret":"password"]
            book.append(tab:"t1", op:"fill", args:["ref":"f2e1","text":"private-value"], raw:raw, ok:true,
                        url:"https://a.test/?token=secret",startURL:"https://a.test/",ticket:book.ticket("t1"))
            book.append(tab:"t1", op:"fill", args:["text":"private-value"], raw:raw, ok:false,error:"无法输入 private-value password=abc",
                        url:"https://a.test/",startURL:"https://a.test/",ticket:book.ticket("t1"))
            let list = book.list("t1")
            XCTAssertEqual(list.count,2)
            XCTAssertEqual(list.first?["ok"] as? Bool,false)
            XCTAssertEqual((list.last?["target"] as? [String:Any])?["ref"] as? String,"f2e1")
            let json = String(decoding: try JSONSerialization.data(withJSONObject:list),as:UTF8.self)
            for secret in ["private-value","token=secret","password=abc","u:pw"] {XCTAssertFalse(json.contains(secret),secret)}
            XCTAssertTrue(json.contains("{{password}}"))
            let demo = try book.demo("t1")
            XCTAssertEqual((demo["steps"] as? [[String:Any]])?.count,1)
            for _ in 0..<205 {
                book.append(tab:"t1",op:"reload",args:[:],raw:["action":"command","op":"reload","args":[:]],ok:true,
                            url:"https://a.test/",startURL:"https://a.test/",ticket:book.ticket("t1"))
            }
            XCTAssertEqual(book.list("t1").count,200)
            XCTAssertEqual((try book.demo("t1")["steps"] as? [[String: Any]])?.count,200)
            XCTAssertEqual(book.list("t1",limit:3).count,3)
            XCTAssertEqual(book.list("t1").first?["seq"] as? Int,207)
        }
    }
    func testClear() async throws {
        try await MainActor.run {
            let book = BrowserHistory()
            let one = book.ticket("t1"), two = book.ticket("t2")
            book.clear("t1")
            for (tab,ticket) in [("t1",one),("t2",two)] {
                book.append(tab:tab,op:"reload",args:[:],raw:["action":"command","op":"reload","args":[:]],ok:true,
                            url:"https://a.test/",startURL:"https://a.test/",ticket:ticket)
            }
            XCTAssertTrue(book.list("t1").isEmpty)
            XCTAssertEqual(book.list("t2").count,1)
            book.clear()
            book.append(tab:"t2",op:"reload",args:[:],raw:nil,ok:true,url:"https://a.test/",startURL:"https://a.test/",ticket:two)
            XCTAssertTrue(book.list("t2").isEmpty)
            XCTAssertThrowsError(try book.demo("t2"))
        }
    }
    func testDemo() async throws {
        try await MainActor.run {
            let book = BrowserHistory()
            for _ in 0..<2 {
                book.append(tab:"t1",op:"upload",args:[:],raw:["action":"upload","target":target(),"files":["/private/report.csv"]],ok:true,
                            url:"https://a.test/",startURL:"https://a.test/",ticket:book.ticket("t1"))
            }
            let steps = try XCTUnwrap(book.demo("t1")["steps"] as? [[String:Any]])
            XCTAssertNotEqual(steps[0]["paths"] as? [String],steps[1]["paths"] as? [String])
            XCTAssertEqual(steps[0]["files"] as? [String],["report.csv"])
            book.append(tab:"t1",op:"eval",args:["script":"secret-code"],raw:["action":"command","op":"eval","args":["script":"secret-code"]],ok:true,
                        url:"https://a.test/",startURL:"https://a.test/",ticket:book.ticket("t1"))
            let json=String(decoding:try JSONSerialization.data(withJSONObject:book.demo("t1")),as:UTF8.self)
            XCTAssertFalse(json.contains("secret-code"));XCTAssertTrue(json.contains("{{script}}"))
            book.append(tab:"t1",op:"click",args:[:],raw:nil,ok:true,url:"https://a.test/",startURL:"https://a.test/",ticket:book.ticket("t1"))
            XCTAssertThrowsError(try book.demo("t1"))
        }
    }
}
