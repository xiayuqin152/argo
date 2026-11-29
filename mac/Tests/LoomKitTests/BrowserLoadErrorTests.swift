import Foundation
import XCTest
@testable import LoomKit

final class BrowserLoadErrorTests: XCTestCase {
    private let local = URL(string: "http://localhost:5173/app")!

    private func message(_ code: Int, _ domain: String = BrowserLoadError.nsURLDomain,
                         _ url: URL? = nil) -> String? {
        BrowserLoadError.message(domain: domain, code: code, url: url ?? local)
    }

    func testCancelledAndDownloadAreNotFailures() {
        XCTAssertNil(message(-999))
        XCTAssertNil(BrowserLoadError.message(domain: BrowserLoadError.cfNetworkDomain, code: -999, url: local))
        XCTAssertNil(message(102, BrowserLoadError.webKitDomain))
        XCTAssertNil(message(204, BrowserLoadError.webKitDomain))
    }

    func testConnectionFailuresNameTheHostAndPort() throws {
        XCTAssertEqual(try XCTUnwrap(message(-1004)), "连不上 localhost:5173")
        XCTAssertEqual(try XCTUnwrap(message(-1003)), "找不到主机 localhost")
        XCTAssertEqual(try XCTUnwrap(message(-1006)), "找不到主机 localhost")
        XCTAssertEqual(try XCTUnwrap(message(-1001)), "连接 localhost:5173 超时")
    }

    func testCertificateAndNetworkFailures() throws {
        XCTAssertEqual(try XCTUnwrap(message(-1200)), "localhost 的证书不受信任")
        XCTAssertEqual(try XCTUnwrap(message(-1202)), "localhost 的证书不受信任")
        XCTAssertEqual(try XCTUnwrap(message(-1009)), "没有网络，打不开 localhost:5173")
        XCTAssertEqual(try XCTUnwrap(message(-1005)), "与 localhost:5173 的连接中断了")
    }

    func testWebKitAndUnknownCodesStayReadable() throws {
        XCTAssertEqual(try XCTUnwrap(message(103, BrowserLoadError.webKitDomain)),
                       "浏览器不允许访问 localhost:5173 的端口")
        XCTAssertEqual(try XCTUnwrap(message(102, BrowserLoadError.wkErrorDomain)),
                       "页面渲染进程意外退出，请重试")
        XCTAssertEqual(try XCTUnwrap(message(-4242)), "打不开 localhost:5173（错误码 -4242）")
    }

    func testMissingURLStillProducesASentence() throws {
        XCTAssertEqual(try XCTUnwrap(BrowserLoadError.message(domain: BrowserLoadError.nsURLDomain,
                                                             code: -1004, url: nil)),
                       "连不上这个网页")
        XCTAssertEqual(try XCTUnwrap(BrowserLoadError.message(domain: BrowserLoadError.nsURLDomain,
                                                             code: -1200, url: nil)),
                       "这个网站的证书不受信任")
    }
}
