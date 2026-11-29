import Foundation
import XCTest
@testable import LoomKit

final class DoctorTests: XCTestCase {
    private let body = #"{"schema":1,"version":"v1.26","commit":"abc123","host":"devbox","platform":"linux/amd64","generatedAt":"2026-10-31T00:00:00Z","checks":[{"id":"rg","label":"ripgrep","status":"ok","detail":"/home/test/.local/bin/rg"},{"id":"codex.queue","label":"Codex 排队","status":"warn","detail":"未发现 queue","remedy":"升级 CLI 后重检"}]}"#

    private func response(_ text: String, status: Int = 200, length: Int? = nil) -> Data {
        Data("HTTP/1.1 \(status) OK\r\nContent-Length: \(length ?? text.utf8.count)\r\nContent-Type: application/json\r\n\r\n\(text)".utf8)
    }

    func testDecodeAndCopyReport() throws {
        let report = try DoctorHTTP.decode(response(body))
        XCTAssertEqual(report.host, "devbox")
        XCTAssertEqual(report.checks.count, 2)
        XCTAssertTrue(report.text.contains("Argo v1.26 (abc123)"))
        XCTAssertTrue(report.text.contains("[ok] ripgrep"))
        XCTAssertTrue(report.text.contains("建议：升级 CLI 后重检"))
        XCTAssertEqual(DoctorStatus.unknown.label, "未检测")
    }

    // FT155-02: loomd's freeze row carries the list the Mac row folds; it is copied with the report.
    func testDecodesLoomdFoldedList() throws {
        let text = #"{"schema":1,"version":"v1","commit":"c","host":"devbox","platform":"linux/amd64","generatedAt":"t","checks":[{"id":"freezes","label":"最近 7 天界面卡顿","status":"warn","detail":"页面无响应 1 次","more":"11-06 15:04:05 页面无响应\n  /s/loom/diag/perf-1.json"}]}"#
        let check = try XCTUnwrap(DoctorHTTP.decode(response(text)).checks.first)
        XCTAssertEqual(check.more, "11-06 15:04:05 页面无响应\n  /s/loom/diag/perf-1.json")
        XCTAssertTrue(check.text.hasSuffix("\n  11-06 15:04:05 页面无响应\n    /s/loom/diag/perf-1.json"))
    }

    func testRejectsTruncationErrorsAndInvalidReports() {
        XCTAssertThrowsError(try DoctorHTTP.decode(response(body, length: body.utf8.count + 1)))
        XCTAssertThrowsError(try DoctorHTTP.decode(response(body, status: 401)))
        XCTAssertThrowsError(try DoctorHTTP.decode(response(body, status: 404)))
        XCTAssertThrowsError(try DoctorHTTP.decode(response("{}")))
        XCTAssertThrowsError(try DoctorHTTP.decode(Data("not HTTP".utf8)))
        XCTAssertThrowsError(try DoctorHTTP.decode(Data(repeating: 0, count: DoctorHTTP.maxBytes + 1)))
        let chunked = "HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\nContent-Length: \(body.utf8.count)\r\n\r\n\(body)"
        XCTAssertThrowsError(try DoctorHTTP.decode(Data(chunked.utf8)))
    }
}
