import Foundation
import XCTest
@testable import LoomKit

/// err_proto: loomd answers {error: 中文摘要, detail: 原文, code}. The shell's
/// three readers (file transfer, attention replies, app update) keep showing
/// the original text that the former single `error` string carried.
final class LoomErrorResponseTests: XCTestCase {
    func testSummaryAndDetailBothReachTheMessage() {
        let body = Data(#"{"error":"上传失败：没有权限访问 /w/a","detail":"open /w/a: permission denied","code":"permission_denied"}"#.utf8)
        XCTAssertEqual(LoomError.responseMessage(body, fallback: "x"), "上传失败：没有权限访问 /w/a\nopen /w/a: permission denied")
        XCTAssertEqual(AppUpdateClient.errorMessage(body, fallback: "x"), "上传失败：没有权限访问 /w/a\nopen /w/a: permission denied")
    }

    func testSummaryOnlyAndFallback() {
        XCTAssertEqual(LoomError.responseMessage(Data(#"{"error":"终端不存在"}"#.utf8), fallback: "x"), "终端不存在")
        XCTAssertEqual(LoomError.responseMessage(Data(#"{"error":"同一句","detail":"同一句"}"#.utf8), fallback: "x"), "同一句")
        XCTAssertEqual(LoomError.responseMessage(Data("not json".utf8), fallback: "文件传输失败：HTTP 500"), "文件传输失败：HTTP 500")
        XCTAssertEqual(LoomError.responseMessage(Data(#"{"error":""}"#.utf8), fallback: "兜底"), "兜底")
    }
}
