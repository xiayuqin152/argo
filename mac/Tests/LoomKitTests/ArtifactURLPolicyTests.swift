import Foundation
import XCTest
@testable import LoomKit

final class ArtifactURLPolicyTests: XCTestCase {
    func testAllowsArtifactImageAndChatImageURLs() {
        let valid = [
            "/api/image?path=shots/demo.png",
            "/api/artifact?path=report.pdf",
            "/api/terminals/t1a2b3c4d/chat/image?session=s1&offset=0&item=msg-1&index=0",
            "/api/terminals/hc-term_1.2/chat/image?session=s1&offset=12&path=%2Ftmp%2Fuploads%2Fpic.png",
            "/api/terminals/\(String(repeating: "a", count: 128))/chat/image?offset=0&item=i&index=0",
        ]
        for path in valid {
            let url = ArtifactURLPolicy.validatedURL(for: path, port: 34300)
            XCTAssertNotNil(url, "should allow \(path)")
            XCTAssertEqual(url?.host, "127.0.0.1")
            XCTAssertEqual(url?.port, 34300)
        }
    }

    func testRejectsTraversalSmugglingOtherEndpointsAndAuthority() {
        let invalid = [
            "",
            "/api/terminals//chat/image?offset=0",
            "/api/terminals/./chat/image?offset=0",
            "/api/terminals/../chat/image?offset=0",
            "/api/terminals/a/b/chat/image?offset=0",
            "/api/terminals/a%2Fb/chat/image?offset=0",
            "/api/terminals/a%2fb/chat/image?offset=0",
            "/api/terminals/%2e%2e/chat/image?offset=0",
            "/api/terminals/t1/chat/image/extra?offset=0",
            "/api/terminals/t1/chat?offset=0",
            "/api/terminals/t1/input",
            "/api/terminals/\(String(repeating: "a", count: 129))/chat/image?offset=0",
            "/api/image%2F..%2Fsecrets",
            "/api/image#fragment",
            "http://127.0.0.1:34300/api/image",
            "//evil.example/api/image",
            "@evil.example/api/image",
            "/api/secrets",
        ]
        for path in invalid {
            XCTAssertNil(ArtifactURLPolicy.validatedURL(for: path, port: 34300), "should reject \(path)")
        }
        XCTAssertNil(ArtifactURLPolicy.validatedURL(for: "/api/image", port: 0))
        XCTAssertNil(ArtifactURLPolicy.validatedURL(for: "/api/image", port: 70000))
    }

    func testArtifactPreviewUsesArtifactURLPolicy() throws {
        let source = try LoomSource.read("ArtifactPreview.swift")
        XCTAssertTrue(source.contains("import LoomKit"))
        let initSlice = try LoomSource.slice(source, from: "init(body: [String: Any], port: Int, token: String)", to: "func download()")
        XCTAssertTrue(initSlice.contains("ArtifactURLPolicy.validatedURL(for: path, port: port)"))
        XCTAssertFalse(initSlice.contains("[\"/api/image\", \"/api/artifact\"].contains"))
    }
}
