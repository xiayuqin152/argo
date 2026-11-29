import Foundation
import XCTest
@testable import LoomKit

/// D50 Q2/Q6 for the one-window line: which hosts may offer Argo updates, and
/// names that tell hosts apart.
final class HostNamesTests: XCTestCase {
    private func remote(_ name: String, _ address: String = "192.0.2.1", port: Int = 6779) -> LoomHost {
        LoomHost(name: name, address: address, gatewayPort: port, fingerprint: "", deviceID: "")
    }

    func testTwoHostsCannotShowTheSameName() {
        let a = remote("SG 开发机"), b = remote("sg 开发机 ", "192.0.2.2")
        XCTAssertEqual(HostNames.clash(b, in: [a])?.id, a.id, "case and surrounding space are ignored")
        XCTAssertNil(HostNames.clash(a, in: [a]), "a host never clashes with itself")
        XCTAssertNil(HostNames.clash(remote("美西"), in: [a]))
        // An unnamed host shows its address; that is what is compared.
        XCTAssertEqual(HostNames.clash(remote("", "192.0.2.1"), in: [remote("192.0.2.1", "198.51.100.9")])?.name, "192.0.2.1")
        XCTAssertTrue(HostNames.clashMessage("SG").contains("「SG」"))
    }

    func testDecisionPointsShowNameAndGateway() {
        XCTAssertEqual(remote("SG", "192.0.2.1", port: 7000).labeledName, "SG（192.0.2.1:7000）")
        XCTAssertEqual(LoomHost.local().labeledName, "本地")
    }

    func testOnlyAnAllowedRemoteHostOffersUpdates() throws {
        var host = remote("SG")
        XCTAssertFalse(host.offersAppUpdates, "off by default")
        host.providesAppUpdates = true
        XCTAssertTrue(host.offersAppUpdates)
        var local = LoomHost.local()
        local.providesAppUpdates = true
        XCTAssertFalse(local.offersAppUpdates, "this Mac's own argo never offers a package")

        // A host saved before the switch existed decodes with it off; the value round-trips.
        let old = #"{"id":"AAAAAAAA-0000-4000-8000-000000000001","name":"SG","address":"192.0.2.1"}"#
        XCTAssertFalse(try JSONDecoder().decode(LoomHost.self, from: Data(old.utf8)).providesAppUpdates)
        let again = try JSONDecoder().decode(LoomHost.self, from: JSONEncoder().encode(host))
        XCTAssertTrue(again.providesAppUpdates)
    }
}
