import Foundation
import XCTest
@testable import LoomKit

final class UpgradePreflightTests: XCTestCase {
    func testLocalPreflightRetainsTheTerminalLabels() throws {
        let data = Data(#"{"id":"t1","title":"editor","cwd":"/workspace"}"#.utf8)
        let terminal = try JSONDecoder().decode(GatewayReply.StrandedTerminal.self, from: data)
        XCTAssertEqual(terminal.label, "「editor」（/workspace）")
        XCTAssertEqual(GatewayReply.StrandedTerminal(id: "t2").label, "「t2」")
    }
}
