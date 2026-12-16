import Foundation
import XCTest
@testable import LoomKit

/// GW-F: the gateway closes a banned stranger at accept, so the Mac only sees
/// its TLS handshake hung up. The doctor says that this may be a ban and where
/// to lift it, instead of a plain "连不上".
final class DoctorGatewayFailureTests: XCTestCase {
    func testChecksForEachFirstStreamFailure() {
        let closed = GatewayError.handshakeClosed("TLS 握手时连接被关闭（-9806；\(GatewayHandshake.closedHint)）")
        for (error, gateway, pin, banHint) in [
            (closed, DoctorStatus.warn, DoctorStatus.unknown, true),
            (GatewayError.network("开发机拒绝连接"), .error, .unknown, false),
            (GatewayError.banned("x"), .ok, .ok, false),
            (GatewayError.fingerprintChanged, .ok, .error, false),
        ] as [(GatewayError, DoctorStatus, DoctorStatus, Bool)] {
            let checks = DoctorGatewayFailure.checks(gatewayLabel: "dev:6780", fingerprint: "fp", error: error)
            XCTAssertEqual(checks.map(\.id), ["mac.gateway", "mac.fingerprint"], "\(error)")
            XCTAssertEqual(checks.map(\.status), [gateway, pin], "\(error)")
            let text = checks[0].detail + (checks[0].remedy ?? "")
            XCTAssertEqual(text.contains("封禁") && text.contains("设置 › 网络 › 网关"), banHint, "\(error): \(text)")
        }
    }

    func testWhichCloseIsAHandshakeClose() {
        for (posix, tls, closed) in [
            (POSIXErrorCode.ECONNRESET.rawValue, nil, true),
            (POSIXErrorCode.ECONNREFUSED.rawValue, nil, false),
            (nil, -9805, true), (nil, -9806, true), (nil, -9800, false), (nil, nil, false),
        ] as [(Int32?, Int32?, Bool)] {
            XCTAssertEqual(GatewayHandshake.isClosed(posix: posix, tlsStatus: tls), closed, "posix \(String(describing: posix)) tls \(String(describing: tls))")
        }
    }

    /// The Network glue does not build on Linux: pin the two call sites.
    func testConnectorAndDoctorUseTheDecision() throws {
        let kit = URL(fileURLWithPath: #filePath).deletingLastPathComponent().deletingLastPathComponent()
            .deletingLastPathComponent().appendingPathComponent("Sources/LoomKit")
        let connection = try String(contentsOf: kit.appendingPathComponent("GatewayConnection.swift"), encoding: .utf8)
        let connector = try LoomSource.slice(connection, from: "final class StreamOpener", to: "private func readReply")
        XCTAssertTrue(connector.contains("else if error.closedInHandshake { finish(.failure(.handshakeClosed(describe(error)))) }"), connector)
        // describe keeps both the pairing sheet's unreachable texts and the ban hint.
        let describe = try LoomSource.slice(connection, from: "func describe(_ error: NWError)", to: "extension NWError")
        for text in ["PairingReachability.connectTimedOut", "PairingReachability.networkUnreachable", "（\\(GatewayHandshake.closedHint)）", "；\\(GatewayHandshake.closedHint)）"] {
            XCTAssertTrue(describe.contains(text), text)
        }
        let doctor = try String(contentsOf: kit.appendingPathComponent("DoctorGateway.swift"), encoding: .utf8)
        XCTAssertTrue(try LoomSource.slice(doctor, from: "} catch {", to: "mac.remoteReport")
            .contains("DoctorGatewayFailure.checks(gatewayLabel: host.gatewayLabel, fingerprint: host.fingerprint, error: error)"))
    }
}
