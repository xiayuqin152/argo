import Foundation
import XCTest
@testable import LoomKit

/// Pairing reachability and application signing remain independent of installation.
final class InstallMoreTests: XCTestCase {
    // MARK: IN-11

    func testPairingTimeoutPointsAtHostAndTailcat() {
        let code = Fixtures.code(host: "198.51.100.7", port: "6779")
        for error in [GatewayError.timeout("连接开发机网关 198.51.100.7:6779 超时（15 秒）"),
                      GatewayError.network(PairingReachability.connectTimedOut),
                      GatewayError.network(PairingReachability.networkUnreachable)] {
            let text = PairingReachability.message(for: error, code: code)
            XCTAssertTrue(text.hasPrefix(error.localizedDescription), text)
            XCTAssertTrue(text.contains("确认这台 Mac 能访问 198.51.100.7:6779"), text)
            XCTAssertTrue(text.contains("argo pair --host <Mac 能访问的地址>"), text)
            XCTAssertTrue(text.contains("--transport tailcat"), text)
        }
    }

    func testOtherPairingFailuresKeepTheirOwnText() {
        let code = Fixtures.code()
        for error in [GatewayError.pairingRejected(""), GatewayError.network("TLS 握手失败（-9806）"),
                      GatewayError.network("开发机拒绝连接（Argo 没在运行？）"), GatewayError.fingerprintChanged] {
            XCTAssertEqual(PairingReachability.message(for: error, code: code), error.localizedDescription)
        }
        // Tailcat pairs through a local forward: --host does not apply.
        XCTAssertEqual(PairingReachability.message(for: GatewayError.timeout("超时"), code: TailcatCode.prefix + "x"), "超时")
    }

    // MARK: IN-03

    func testAboutLineNamesTheSigningKind() {
        let adHocLine = AppUpdateSigningPolicy.aboutLine(AppUpdateCodeSignature(flags: 0x0002, certificateCount: 0))
        XCTAssertTrue(adHocLine.hasPrefix("签名：临时签名（ad-hoc）。不能应用内更新"), adHocLine)
        XCTAssertFalse(adHocLine.contains("CI 安装包"), adHocLine)
        XCTAssertEqual(AppUpdateSigningPolicy.aboutLine(AppUpdateCodeSignature(flags: 0, certificateCount: 2)),
                       "签名：正式签名，可以应用内更新。")
        XCTAssertEqual(AppUpdateSigningPolicy.aboutLine(AppUpdateCodeSignature(flags: 0, certificateCount: 0)),
                       "签名：没有证书链，不能应用内更新。")
        XCTAssertEqual(AppUpdateSigningPolicy.aboutLine(nil), "签名：无法读取，不能应用内更新。")
        XCTAssertTrue(AppUpdateSigningPolicy.adHocMessage.contains("GitHub Releases"))
        XCTAssertFalse(AppUpdateSigningPolicy.adHocMessage.contains("CI 构建的都是"))
    }

}

/// The AppKit call sites of install_more, read as text (they do not build on
/// Linux). Each pins the one line the behaviour depends on.
final class InstallMoreWiringTests: XCTestCase {

    func testPairingSheetShowsTheReachabilityHint() throws {
        let body = try LoomSource.slice(LoomSource.read("PairingView.swift"), from: "private func pair()", to: "enum PairingQR")
        XCTAssertTrue(body.contains("self.error = PairingReachability.message(for: error, code: code)"), body)
    }

    func testAboutMenuShowsTheSigningLine() throws {
        XCTAssertTrue(try LoomSource.read("Commands.swift").contains("#selector(AppDelegate.showAbout(_:))"))
        let body = try LoomSource.slice(LoomSource.read("AppDelegate.swift"), from: "@objc func showAbout", to: "\n    }\n")
        XCTAssertTrue(body.contains("AppUpdateSigningPolicy.aboutLine(AppUpdateSigning.currentSignature())"), body)
        XCTAssertTrue(body.contains(".credits: credits"), body)
    }

}

/// The remote may still run Argo 1.0.9 (program loomd): every instruction to
/// run something there names both commands.
final class RemoteHintTests: XCTestCase {
    func testNamesTheNewAndTheOldCommand() {
        XCTAssertEqual(RemoteHint.command("pair"), "argo pair（旧版远程用 loomd pair）")
        XCTAssertEqual(RemoteHint.command("serve --daemon"), "argo serve --daemon（旧版远程用 loomd serve --daemon）")
    }

    func testTheHintsThatSendTheUserToTheRemoteNameBoth() {
        let texts = [
            PairingReachability.hint(host: "192.0.2.2", port: 6779),
            HostLaunch.missingTokenReason,
            GatewayError.unauthorized("").localizedDescription,
            GatewayError.pairingRejected("").localizedDescription,
        ]
        for text in texts {
            XCTAssertTrue(text.contains("argo pair") && text.contains("loomd pair"), text)
        }
    }
}
