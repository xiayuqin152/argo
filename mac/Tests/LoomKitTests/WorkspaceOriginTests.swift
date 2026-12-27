import Foundation
import XCTest
@testable import LoomKit

final class WorkspaceOriginTests: XCTestCase {
    private let origin = "http://127.0.0.1:52002"

    func testSecurityOriginParsingRejectsOpaqueAndNonLoopbackTuples() {
        XCTAssertEqual(WorkspaceOrigin.origin(protocol: "http", host: "127.0.0.1", port: 52002), origin)
        XCTAssertNil(WorkspaceOrigin.origin(protocol: "", host: "", port: 0), "opaque sandboxed origin must stay nil")
        XCTAssertNil(WorkspaceOrigin.origin(protocol: "https", host: "127.0.0.1", port: 52002))
        XCTAssertNil(WorkspaceOrigin.origin(protocol: "http", host: "localhost", port: 52002))
        XCTAssertNil(WorkspaceOrigin.origin(protocol: "http", host: "127.0.0.1", port: 0))
        XCTAssertNil(WorkspaceOrigin.origin(protocol: "http", host: "127.0.0.1", port: 65536))
    }

    func testTargetsLocalPortBlocksAllLoopbackAliases() {
        for blocked in [
            "http://127.0.0.1:4413/api/health",
            "http://localhost:4413/",
            "http://[::1]:4413/api/sessions",
            "http://0x7f.0.0.1:4413/",
            "https://localhost:4413/",
        ] {
            XCTAssertTrue(WorkspaceOrigin.targetsLocalPort(URL(string: blocked)!, port: 4413), blocked)
        }
        XCTAssertTrue(WorkspaceOrigin.targetsLocalPort(URL(string: "http://localhost/")!, port: 80))
        XCTAssertTrue(WorkspaceOrigin.targetsLocalPort(URL(string: "https://127.0.0.1/")!, port: 443))
        for allowed in [
            "http://localhost:4414/",
            "http://127.0.0.1:8080/",
            "https://example.com:4413/",
            "file:///tmp/x",
        ] {
            XCTAssertFalse(WorkspaceOrigin.targetsLocalPort(URL(string: allowed)!, port: 4413), allowed)
        }
        XCTAssertFalse(WorkspaceOrigin.targetsLocalPort(URL(string: "http://127.0.0.1:4413/")!, port: 0))
    }

    func testCommittedLocalOriginExtractionCoversWorkspaceAndReconnectURLs() {
        XCTAssertEqual(WorkspaceOrigin.origin(of: URL(string: "http://127.0.0.1:4413/")!), "http://127.0.0.1:4413")
        XCTAssertEqual(WorkspaceOrigin.origin(of: URL(string: "http://127.0.0.1:4413/?t=bootstrap-token")!), "http://127.0.0.1:4413")
        XCTAssertEqual(WorkspaceOrigin.origin(of: URL(string: "http://127.0.0.1:4414/#loom-key=deadbeef")!), "http://127.0.0.1:4414")
        XCTAssertNil(WorkspaceOrigin.origin(of: URL(string: "http://localhost:4413/")!))
        XCTAssertNil(WorkspaceOrigin.origin(of: URL(string: "https://127.0.0.1:4413/")!))
        XCTAssertNil(WorkspaceOrigin.origin(of: URL(string: "about:blank")!))
        XCTAssertNil(WorkspaceOrigin.origin(of: URL(string: "blob:http://127.0.0.1:4413/preview")!))
    }

    func testOnlyTheAuthenticatedWorkspaceMainFrameMayUseNativeUI() {
        XCTAssertTrue(WorkspaceOrigin.trustedMainFrame(isMainFrame: true, sourceOrigin: origin, pageOrigin: origin))
        XCTAssertFalse(WorkspaceOrigin.trustedMainFrame(isMainFrame: false, sourceOrigin: origin, pageOrigin: origin))
        for source in [nil, "", "http://127.0.0.1:52003", "https://127.0.0.1:52002"] {
            XCTAssertFalse(WorkspaceOrigin.trustedMainFrame(isMainFrame: true, sourceOrigin: source, pageOrigin: origin))
        }
        for page in ["http://localhost:80", "http://127.0.0.1:0", origin + "/page", origin + "?query"] {
            XCTAssertFalse(WorkspaceOrigin.trustedMainFrame(isMainFrame: true, sourceOrigin: page, pageOrigin: page))
        }
    }

    func testAboutNavigationRequiresMainPageToChildFrame() {
        func allows(_ url: String, main: Bool = true, child: Bool = true, source: String?) -> Bool {
            WorkspaceOrigin.allowsAboutFrame(url: URL(string: url)!, targetIsMainFrame: !child,
                                              sourceIsMainFrame: main, sourceOrigin: source, pageOrigin: origin)
        }
        for url in ["about:blank", "about:srcdoc"] {
            XCTAssertTrue(allows(url, source: origin))
            XCTAssertFalse(allows(url, child: false, source: origin))
            XCTAssertFalse(allows(url, main: false, source: origin))
            XCTAssertFalse(allows(url, source: nil))
            XCTAssertFalse(allows(url, source: "http://127.0.0.1:51001"))
        }
        XCTAssertFalse(allows("about:blank?x", source: origin))
        XCTAssertFalse(allows("about:config", source: origin))
    }
}
