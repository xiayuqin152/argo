import Foundation
import XCTest
@testable import LoomKit

/// D64: a dev machine's loomd below this Argo's minimum page protocol is not
/// connected; the host shows only that it needs an upgrade.
final class LoomdAPITests: XCTestCase {
    private func hello(api: Int?) -> GatewayHello {
        GatewayHello(version: "0.3.0", commit: "abc", ptyd: 1, arch: "amd64", build: 10, api: api)
    }

    func testOnlyALoomdBelowTheMinimumIsRefused() {
        XCTAssertNil(LoomdAPI.refusal(hello: hello(api: LoomdAPI.minimum), hostName: "SG"))
        XCTAssertNil(LoomdAPI.refusal(hello: hello(api: LoomdAPI.minimum + 3), hostName: "SG"), "newer is fine")
        let missing = LoomdAPI.refusal(hello: hello(api: nil), hostName: "SG")
        XCTAssertNotNil(missing, "an argo from before the field is protocol 0")
        XCTAssertTrue(missing?.contains("「SG」") ?? false)
        XCTAssertTrue(missing?.contains("升级") ?? false)
        XCTAssertNotNil(LoomdAPI.refusal(hello: hello(api: LoomdAPI.minimum - 1), hostName: "SG"))
    }

    func testTheHelloCarriesTheProtocol() {
        guard case .hello(let h) = ControlMessage.parse(Data(#"{"type":"hello","version":"0.3.0","api":4}"#.utf8)) else {
            return XCTFail("hello")
        }
        XCTAssertEqual(h.api, 4)
        guard case .hello(let old) = ControlMessage.parse(Data(#"{"type":"hello","version":"0.2.0"}"#.utf8)) else {
            return XCTFail("hello")
        }
        XCTAssertNil(old.api)
    }

    @MainActor
    func testANeedsUpgradeHostIsNotConnectedAndShowsTheUpgrade() async {
        let core = HostSessionCore(hostID: UUID(), kind: .remote, name: "SG")
        core.needsUpgrade(reason: "太旧")
        XCTAssertEqual(core.state, .needsUpgrade(reason: "太旧"))
        XCTAssertNil(core.token, "nothing of that argo is used")
        XCTAssertEqual(core.attachAction(), .connect, "a window may start the upgrade pass")
        XCTAssertEqual(core.menuStatus, .failed(reason: "太旧"))
        let row = NativeHostProjection.row(id: UUID(), name: "SG", kind: .remote, address: "192.0.2.5:6779",
                                           state: core.state, detail: nil, routeFault: nil)
        XCTAssertEqual(row.state, .needsUpgrade)
        XCTAssertEqual(row.message, "太旧")
        XCTAssertEqual(NativeHostState.needsUpgrade.rawValue, "needs-upgrade")
    }
}
