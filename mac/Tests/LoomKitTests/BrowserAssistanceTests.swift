import XCTest
@testable import LoomKit

final class BrowserAssistanceTests: XCTestCase {
    func testRequestLifecycle() async throws {
        try await MainActor.run {
            let book = BrowserAssistance()
            let r = try book.begin(tab: "t1", ws: "w1", message: "请登录 password=private https://u:secret@a.test/?token=abc")
            XCTAssertFalse(r.message.contains("private"))
            XCTAssertFalse(r.message.contains("secret"))
            XCTAssertFalse(r.message.contains("abc"))
            XCTAssertThrowsError(try book.begin(tab: "t1", ws: "w1", message: "重复"))
            XCTAssertThrowsError(try book.begin(tab: "t2", ws: "w1", message: String(repeating: "中", count: 201)))
            XCTAssertFalse(book.answer(tab: "t1", id: "stale", completed: true, reason: ""))
            XCTAssertTrue(book.answer(tab: "t1", id: r.id, completed: false, reason: "没有手机 token=secret"))
            XCTAssertEqual(book.request("t1")?.completed, false)
            XCTAssertEqual(book.request("t1")?.reason, "没有手机 token=***")
            XCTAssertFalse(book.answer(tab: "t1", id: r.id, completed: true, reason: ""))
            book.remove("t1", id: "stale")
            XCTAssertNotNil(book.request("t1"))
            book.remove("t1", id: r.id)
            XCTAssertNil(book.request("t1"))
        }
    }

    /// `ask-user --point`: what the pane shows for the control travels with the
    /// request to the Argo page; a request without `point` carries nothing.
    func testPointStateTravelsWithTheRequest() async throws {
        try await MainActor.run {
            let book = BrowserAssistance()
            let r = try book.begin(tab: "t1", ws: "w1", message: "请改责任人")
            XCTAssertNil(book.request("t1")?.json["point"])
            book.setPoint("t1", id: "stale", .shown)
            XCTAssertNil(book.request("t1")?.json["point"], "another request's outline is not this one's")
            book.setPoint("t2", id: r.id, .shown)
            book.setPoint("t1", id: r.id, .offscreen)
            XCTAssertEqual(book.request("t1")?.json["point"] as? String, "offscreen")
            book.setPoint("t1", id: r.id, .shown)
            XCTAssertEqual(book.request("t1")?.json["point"] as? String, "shown")
            XCTAssertEqual(book.request("t1")?.json["message"] as? String, "请改责任人")
            book.remove("t1", id: r.id)
            book.setPoint("t1", id: r.id, .gone)
            XCTAssertNil(book.request("t1"), "an ended request is not brought back")
        }
    }
}
