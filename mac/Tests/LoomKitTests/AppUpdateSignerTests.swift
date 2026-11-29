import Foundation
import XCTest
@testable import LoomKit

/// BG97-02: offers and 「发布到开发机」 compare the package's signer (the
/// manifest's `signer`, the SHA-256 of the signing certificate) with this
/// Mac's own. Pending a real Mac for the Security side.
final class AppUpdateSignerTests: XCTestCase {
    private let mine = String(repeating: "a", count: 64)
    private let theirs = String(repeating: "b", count: 64)
    private let sg = UUID(uuidString: "aaaaaaaa-0000-0000-0000-000000000001")!
    private let cn = UUID(uuidString: "bbbbbbbb-0000-0000-0000-000000000002")!
    private let old = UUID(uuidString: "cccccccc-0000-0000-0000-000000000003")!

    private func offer(_ host: UUID, _ name: String, build: String, signer: String?) -> AppUpdateOffer {
        AppUpdateOffer(hostID: host, hostName: name, manifest: AppUpdateManifest(
            arch: "arm64", build: build, version: "0.1.0", size: 10, sha256: String(repeating: "c", count: 64),
            publishedAt: "2026-11-06T12:00:00Z", file: "Argo-macos-arm64-x.zip", signer: signer))
    }

    func testOffersFromAnotherSignerAreNotOffered() {
        let offers = [offer(sg, "SG", build: "130", signer: theirs), offer(cn, "CN", build: "125", signer: mine),
                      offer(old, "旧", build: "128", signer: nil)]
        let split = AppUpdateSigner.split(offers, own: mine)
        XCTAssertEqual(split.usable.map(\.hostID), [cn, old], "a manifest without signer is unknown: the install still checks it")
        XCTAssertEqual(split.foreign.map(\.hostID), [sg])
        XCTAssertEqual(AppUpdateSigner.split(offers, own: nil).usable.count, 3, "own signer unreadable: no filtering")
        XCTAssertEqual(AppUpdateSigner.foreignNote(split.foreign),
                       "「SG」发布的 build 130 由另一个证书（bbbbbbbbbbbb）签名，这台 Argo 装不了，没有作为更新提供。")
    }

    /// The seed is offered only where it could be published and installed:
    /// no package, or a package from the same signer.
    func testSeedSkipsHostsWithAnotherSignersPackage() {
        let hosts = [sg, cn, old].map { AppUpdateSeedHost(id: $0, name: "h", canPublish: true) }
        let result = AppUpdateCheckResult(answeredHosts: [sg, cn, old],
                                          offers: [offer(sg, "SG", build: "90", signer: theirs), offer(cn, "CN", build: "90", signer: mine)],
                                          publishedPackages: 2)
        XCTAssertEqual(AppUpdateSeed.targets(currentBuild: "100", hosts: hosts, result: result, ownSigner: mine).map(\.hostID), [cn, old])
    }

    func testManifestSignerIsValidated() throws {
        let json = #"{"arch":"arm64","build":"1","version":"0.1","size":1,"sha256":"\#(String(repeating: "c", count: 64))","publishedAt":"2026-11-06T12:00:00Z","file":"a.zip","signer":"\#(theirs)"}"#
        let m = try JSONDecoder().decode(AppUpdateManifest.self, from: Data(json.utf8))
        XCTAssertEqual(m.signer, theirs)
        XCTAssertNil(m.validate(arch: "arm64"))
        XCTAssertNotNil(offer(sg, "SG", build: "1", signer: "XYZ").manifest.validate(arch: "arm64"))
    }
}

final class AppUpdateSignerWiringTests: XCTestCase {
    /// The check decides on usable offers only, says why the others are
    /// missing, and the seed sees every published package with this Mac's
    /// signer.
    func testCheckFiltersBySignerBeforeDeciding() throws {
        let body = try LoomSource.slice(LoomSource.read("AppUpdateCenter.swift"), from: "private func runCheck", to: "// MARK: Publish")
        let split = try XCTUnwrap(body.range(of: "let split = AppUpdateSigner.split(result.offers, own: ownSigner)"))
        let decide = try XCTUnwrap(body.range(of: "usable.decide(currentBuild: build"))
        XCTAssertTrue(split.lowerBound < decide.lowerBound, body)
        XCTAssertTrue(body.contains("AppUpdateSeed.targets(currentBuild: build, hosts: seedHosts, result: result, ownSigner: ownSigner)"), body)
        XCTAssertTrue(body.contains("AppUpdateSigner.foreignNote(split.foreign)"), body)
        XCTAssertTrue(try LoomSource.read("AppUpdateSigning.swift").contains("static func currentSigner() -> String?"))
    }
}
