import Foundation
import XCTest
@testable import LoomKit

/// What the single window's page is told about each saved host, and which host a
/// page message is answered for.
final class NativeHostsTests: XCTestCase {
    private let remote = UUID(uuidString: "BBBBBBBB-0000-4000-8000-000000000002")!
    private let local = UUID(uuidString: "AAAAAAAA-0000-4000-8000-000000000001")!

    private func row(_ state: HostSessionState, kind: HostSessionKind = .remote, detail: String? = nil,
                     routeFault: String? = nil, browserViaDevMachine: Bool = false) -> NativeHostRow {
        NativeHostProjection.row(id: kind == .local ? local : remote, name: "SG", kind: kind, address: "192.0.2.5:6779",
                                 state: state, detail: detail, routeFault: routeFault,
                                 browserViaDevMachine: browserViaDevMachine)
    }

    func testEverySessionStateHasOneStateThePageCanActOn() {
        XCTAssertEqual(row(.online).state, .online)
        XCTAssertEqual(row(.idle).state, .connecting, "a host whose pass has not started yet is connecting")
        XCTAssertEqual(row(.connecting(attempt: 1, max: 3), detail: "正在读取访问口令…").state, .connecting)
        XCTAssertEqual(row(.connecting(attempt: 1, max: 3), detail: "正在读取访问口令…").message, "正在读取访问口令…")
        XCTAssertEqual(row(.deferred(reason: "钥匙串暂时不能免交互读取")).state, .deferred)
        XCTAssertEqual(row(.needsPairing(reason: "证书变了")).state, .needsPairing)
        XCTAssertEqual(row(.needsPairing(reason: "证书变了")).message, "证书变了")
        XCTAssertEqual(row(.stopped).state, .offline)
    }

    func testRecoveryStatesCarryTheirAttemptAndTheStoppedOneSaysSo() {
        let dropped = row(.reconnecting(attempt: 2, max: 3), detail: "gateway down")
        XCTAssertEqual(dropped.state, .offline)
        XCTAssertEqual(dropped.attempt, 2)
        XCTAssertEqual(dropped.max, 3)
        XCTAssertEqual(dropped.message, "gateway down")
        let stopped = row(.reconnectStopped(attempt: 3, max: 3), detail: "gateway down")
        XCTAssertEqual(stopped.state, .stopped, "U049: after three failures only a click reconnects")
        XCTAssertEqual(stopped.attempt, 3)
        let failed = row(.failed(reason: "连接超时"))
        XCTAssertEqual(failed.state, .offline)
        XCTAssertEqual(failed.attempt, 0)
        XCTAssertEqual(failed.message, "连接超时")
    }

    func testAnOnlineRemoteTheRouterCannotReachIsNotShownAsUsable() {
        let refused = row(.online, routeFault: "宿主 id 冲突")
        XCTAssertEqual(refused.state, .offline)
        XCTAssertTrue(refused.message.contains("宿主 id 冲突"))
        XCTAssertEqual(row(.online, routeFault: "").state, .online, "an empty fault is no fault")
        // The local host is the page's own daemon: no route is needed to show it.
        XCTAssertEqual(row(.online, kind: .local, routeFault: "x").state, .online)
    }

    func testRowJSONUsesTheWordsThePageReads() {
        let data = row(.needsPairing(reason: "r")).json
        XCTAssertEqual(data["state"] as? String, "needs-pairing")
        XCTAssertEqual(data["id"] as? String, remote.uuidString.lowercased())
        XCTAssertEqual(data["kind"] as? String, "remote")
        XCTAssertEqual(data["address"] as? String, "192.0.2.5:6779")
        XCTAssertEqual(NativeHostRow(id: local, name: "本机", kind: .local, state: .online, attempt: -3, max: 0).attempt, 0)
        XCTAssertEqual(NativeHostRow(id: local, name: "本机", kind: .local, state: .online, attempt: -3, max: 0).max, 1)
    }

    func testTheRowCarriesTheActuallyAppliedBrowserEgress() {
        let on = row(.online, browserViaDevMachine: true).json
        XCTAssertEqual(on["browserViaDevMachine"] as? Bool, true)
        let off = row(.online, browserViaDevMachine: false).json
        XCTAssertEqual(off["browserViaDevMachine"] as? Bool, false)
        // Absence must be distinguishable from a confirmed false only by the
        // key being present at all: the page treats a missing key as unknown.
        XCTAssertNotNil(on["browserViaDevMachine"], "the key is always sent, never omitted")
        XCTAssertEqual(NativeHostRow(id: local, name: "本机", kind: .local, state: .online).browserViaDevMachine, false,
                       "the local host defaults to direct")
    }

    func testLinksJSONIsKeyedByLowercaseHostID() throws {
        let json = NativeBridge.linksJSON([
            NativeLinkSnapshot(hostID: remote, state: .unknown, attempt: 2, exhausted: false, message: "down", rtt: 31),
            NativeLinkSnapshot(hostID: local, state: .live),
        ])
        let object = try XCTUnwrap(try JSONSerialization.jsonObject(with: Data(json.utf8)) as? [String: [String: Any]])
        XCTAssertEqual(object[remote.uuidString.lowercased()]?["connection"] as? String, "unknown")
        XCTAssertEqual(object[remote.uuidString.lowercased()]?["attempt"] as? Int, 2)
        XCTAssertEqual(object[remote.uuidString.lowercased()]?["rtt"] as? Int, 31)
        XCTAssertNil(object[local.uuidString.lowercased()]?["rtt"])
    }

    func testAPageMessageIsAnsweredForItsOwnHostOnly() {
        let known: Set<UUID> = [local, remote]
        XCTAssertEqual(HostRoute.target(remote.uuidString.lowercased(), known: known), remote)
        XCTAssertEqual(HostRoute.target(remote.uuidString, known: known), remote, "case does not matter")
        XCTAssertNil(HostRoute.target(UUID().uuidString, known: known), "an unknown host is not the local one")
        XCTAssertNil(HostRoute.target(nil, known: known), "no host tag means no host, never the local one")
        XCTAssertNil(HostRoute.target(42, known: known))
        XCTAssertNil(HostRoute.target("not-a-uuid", known: known))
    }
}
