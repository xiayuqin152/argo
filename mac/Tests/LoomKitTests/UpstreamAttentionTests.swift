import XCTest
@testable import LoomKit

final class UpstreamAttentionTests: XCTestCase {
    func testSnapshotDecodesOptionalUpstreamBurst() throws {
        let json = #"{"waiting":[],"errors":0,"upstream":{"text":"近 10 分钟 3 个会话遇到上游 503（6 次）"}}"#
        let snapshot = try JSONDecoder().decode(AttentionSnapshot.self, from: Data(json.utf8))
        XCTAssertEqual(snapshot.upstream?.text, "近 10 分钟 3 个会话遇到上游 503（6 次）")

        let old = try JSONDecoder().decode(AttentionSnapshot.self, from: Data(#"{"waiting":[],"errors":0}"#.utf8))
        XCTAssertNil(old.upstream)
    }

    func testUpstreamHintsKeepHostIdentityWhenTextMatches() throws {
        let a = AttentionUpstreamHint(hostID: try XCTUnwrap(UUID(uuidString: "11111111-1111-1111-1111-111111111111")), hostName: "host-a", text: "same burst")
        let b = AttentionUpstreamHint(hostID: try XCTUnwrap(UUID(uuidString: "22222222-2222-2222-2222-222222222222")), hostName: "host-b", text: "same burst")
        XCTAssertNotEqual(a.id, b.id)
        XCTAssertEqual(a.text, b.text)
        XCTAssertEqual(a.hostName, "host-a")
        XCTAssertEqual(b.hostName, "host-b")
    }
}
