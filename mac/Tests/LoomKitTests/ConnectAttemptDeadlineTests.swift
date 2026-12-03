import Foundation
import XCTest
@testable import LoomKit

/// UN-L:mh_mac_s §8 (multihost design §4): one remote connection attempt has 15 s for the
/// control stream's connect and hello, the token and the health check together.
final class ConnectAttemptDeadlineTests: XCTestCase {
    func testEachStepKeepsItsOwnLimitCutToWhatTheAttemptHasLeft() throws {
        let deadline = ConnectAttemptDeadline(startedAt: 100)
        for (now, step, want) in [(100.0, 10.0, 10.0), (107, 10, 8), (114.5, 10, 0.5), (103, 20, 12)] {
            XCTAssertEqual(try deadline.checked(step, at: "读取访问口令", now: now), want, accuracy: 1e-9, "\(now) \(step)")
        }
        XCTAssertEqual(deadline.limit(10, now: 116), 0, "a spent attempt leaves nothing")
    }

    func testASpentAttemptIsOneRetryableTimeoutNamingTheStep() {
        let deadline = ConnectAttemptDeadline(startedAt: 100)
        XCTAssertThrowsError(try deadline.checked(20, at: "健康检查", now: 115)) { error in
            XCTAssertTrue(RecoveryFailure.isRetryable(error))
            guard case .timeout(let text) = error as? GatewayError else { return XCTFail("\(error)") }
            XCTAssertTrue(text.contains("15 秒") && text.contains("健康检查"), text)
        }
    }

    /// The control attempt (connect + hello) runs on the tunnel's own deadline; Linux compiles
    /// Tunnel out, so the call sites are pinned by their text.
    func testTheTunnelBoundsConnectAndHelloByTheAttempt() throws {
        let tunnel = try LoomSource.read("Tunnel.swift", target: "LoomKit")
        let connect = try LoomSource.slice(tunnel, from: "private func connectControl()", to: "private func openControl(")
        XCTAssertTrue(connect.contains("controlAttempt = ConnectAttemptDeadline()"), "every control attempt starts its own 15 s")
        let open = try LoomSource.slice(tunnel, from: "private func openControl(", to: "private func controlUp(")
        XCTAssertTrue(open.contains("timeout: controlAttempt.limit(10)"))
        let up = try LoomSource.slice(tunnel, from: "private func controlUp(", to: "conn.send(content: ControlMessage.clientHello")
        XCTAssertTrue(up.contains("let helloLimit = controlAttempt.limit(10)")
                      && up.contains("queue.asyncAfter(deadline: .now() + helloLimit, execute: helloDeadline)"))
        let token = try LoomSource.slice(tunnel, from: "public func loomdToken(", to: "public func upgrade(")
        XCTAssertTrue(token.contains("open(GatewayHeader(op: .token, credential: credential), timeout: timeout)"))
    }

    func testTailcatResetsTheControlAttemptDeadlineAfterTransportBootstrap() throws {
        let tunnel = try LoomSource.read("Tunnel.swift", target: "LoomKit")
        let connect = try LoomSource.slice(tunnel, from: "private func connectControl()", to: "private func openControl(")
        let tailcatSuccess = try LoomSource.slice(connect, from: "case .success(let r):", to: "case .failure(let error):")
        let reset = try XCTUnwrap(tailcatSuccess.range(of: "self.controlAttempt = ConnectAttemptDeadline()"))
        let open = try XCTUnwrap(tailcatSuccess.range(of: "self.openControl(self.endpoint!, g)"))
        XCTAssertLessThan(reset.lowerBound, open.lowerBound,
                          "the 15 s gateway handshake budget must start after Tailcat bootstrap succeeds")
    }

    /// The session spends what is left on the token and the health check; an upgrade (with its
    /// confirmation and re-exec) is outside the attempt and starts a new one.
    func testTheSessionSpendsTheRestOnTokenAndHealthAndAnUpgradeStartsANewOne() throws {
        let run = try LoomSource.slice(try LoomSource.read("HostSession.swift"),
                                       from: "private func runRemote(seq: Int) async {", to: "private func runLocal(seq: Int) async {")
        let hello = try XCTUnwrap(run.range(of: "var deadline = tunnel.attemptDeadline"))
        let wait = try XCTUnwrap(run.range(of: "var hello = try await tunnel.waitHello()"))
        XCTAssertTrue(wait.upperBound < hello.lowerBound, "the deadline of the attempt that said hello")
        let upgrade = try LoomSource.slice(run, from: "hello = try await upgrade(", to: "showStatus(\"正在读取访问口令…\"")
        XCTAssertTrue(upgrade.contains("deadline = ConnectAttemptDeadline()"))
        XCTAssertTrue(run.contains("tunnel.loomdToken(timeout: try deadline.checked(10, at: \"读取访问口令\"))"))
        XCTAssertTrue(run.contains("let healthLimit = try deadline.checked(20, at: \"健康检查\")")
                      && run.contains("Health.waitDetailed(port: ports.0, token: token, timeout: healthLimit"))
    }
}
