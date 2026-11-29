import Foundation
import XCTest
@testable import LoomKit

private func listenerSpec(_ extras: [String: Any] = [:]) throws -> MacCapChannelSpec {
    var args: [String: Any] = ["name": "review", "kind": "to-mac", "port": 3000]
    args.merge(extras, uniquingKeysWith: { _, value in value })
    return try MacCapChannelSpec(MacCapRequest.parse(["id": 1, "op": "channel.open", "args": args]).get())
}

final class ChannelListenerPolicyTests: XCTestCase {
    func testAutomaticExplicitLegacyPortsAndGatewayHost() throws {
        let automatic = try ChannelListenerPlan(listenerSpec(["localPort": -1, "target": "internal.dev:3000"]))
        XCTAssertEqual(automatic.requestedPort, 0)
        XCTAssertEqual(automatic.targetHost, "internal.dev")
        XCTAssertEqual(automatic.address, "Mac 自动分配端口")
        XCTAssertFalse(automatic.address.contains("-1"))
        XCTAssertEqual(try automatic.resolved(boundPort: 43000).localPort, 43000)
        XCTAssertThrowsError(try automatic.resolved(boundPort: 0))
        XCTAssertThrowsError(try automatic.resolved(boundPort: 80))
        let explicit = try ChannelListenerPlan(listenerSpec(["localPort": 9000]))
        XCTAssertEqual(explicit.requestedPort, 9000)
        XCTAssertEqual(explicit.targetHost, "127.0.0.1")
        XCTAssertEqual(try explicit.resolved(boundPort: 9000).listenPort, 9000)
        XCTAssertThrowsError(try explicit.resolved(boundPort: 9001))
        let legacy = try ChannelListenerPlan(listenerSpec(["port": 80]))
        XCTAssertEqual(legacy.requestedPort, 80)
        XCTAssertNil(try legacy.resolved(boundPort: 80).localPort)
        XCTAssertEqual(try ChannelListenerPlan(listenerSpec(["target": "[::1]:3000"])).targetHost, "::1")
    }

    func testRebindRetriesOnlyRecentlyClosedPortOfSameChannel() throws {
        var retry = ChannelListenerRetry()
        XCTAssertNil(retry.delay(name: "review", port: 9000, addressInUse: true, now: 0))
        retry.didClose(name: "review", port: 9000, now: 100)
        for now in [100.0, 101.0, 134.0] {
            XCTAssertEqual(retry.delay(name: "review", port: 9000, addressInUse: true, now: now), 1)
        }
        XCTAssertNil(retry.delay(name: "review", port: 9000, addressInUse: true, now: 135))
        XCTAssertNil(retry.delay(name: "review", port: 9000, addressInUse: false, now: 101))
        XCTAssertNil(retry.delay(name: "other", port: 9000, addressInUse: true, now: 101))
        XCTAssertNil(retry.delay(name: "review", port: 9001, addressInUse: true, now: 101))
        XCTAssertNil(retry.delay(name: "review", port: 9000, addressInUse: true, now: 99))
        retry.didBind(port: 9000)
        XCTAssertNil(retry.delay(name: "review", port: 9000, addressInUse: true, now: 102))
        retry.didClose(name: "review", port: 9000, now: 200)
        XCTAssertEqual(retry.delay(name: "review", port: 9000, addressInUse: true, now: 201), 1)
    }

    func testRestoreRetriesTransientFailuresWithinBudgetAndNeverPermissionFailures() {
        for code: MacCapCode in [.failed, .timeout, .unavailable] {
            XCTAssertEqual(ChannelListenerRetry.restoreDelay(error: MacCapError(code, "transient"), elapsed: 0), 1)
            XCTAssertEqual(ChannelListenerRetry.restoreDelay(error: MacCapError(code, "transient"), elapsed: 34), 1)
            XCTAssertNil(ChannelListenerRetry.restoreDelay(error: MacCapError(code, "transient"), elapsed: 35))
        }
        for code: MacCapCode in [.denied, .disabled, .aborted, .usage] {
            XCTAssertNil(ChannelListenerRetry.restoreDelay(error: MacCapError(code, "permission"), elapsed: 0))
        }
    }

    func testLabelsDoNotChangeConsentButMappingDoes() throws {
        let original = try listenerSpec(["label": "old", "localPort": 9000])
        XCTAssertEqual(original, try listenerSpec(["label": "new", "localPort": 9000]))
        for change: [String: Any] in [["name": "other"], ["port": 3001], ["target": "internal.dev:3000"], ["localPort": 9001]] {
            var args: [String: Any] = ["label": "old", "localPort": 9000]
            args.merge(change, uniquingKeysWith: { _, value in value })
            XCTAssertNotEqual(original, try listenerSpec(args))
        }
    }

    func testCanonicalReversePortsMatchGoValidation() throws {
        for host in ["127.0.0.1", "localhost", "[::1]"] {
            for port in ["05037", "+5037", "08710", "+8710", "00080"] {
                XCTAssertThrowsError(try listenerSpec(["kind": "from-mac", "port": 0, "target": "\(host):\(port)"]))
            }
            XCTAssertEqual(try listenerSpec(["kind": "from-mac", "port": 0, "target": "\(host):5037"]).reverseTarget?.port, 5037)
        }
    }

    func testCompletedAuditUsesActualAllocatedPort() throws {
        let automatic = try listenerSpec(["localPort": -1, "target": "internal.dev:3000"])
        let target = try automatic.completedAuditTarget(["localPort": 45000])
        XCTAssertTrue(target.contains("45000"))
        XCTAssertTrue(target.contains("internal.dev:3000"))
        XCTAssertFalse(target.contains("自动分配"))
        XCTAssertThrowsError(try automatic.completedAuditTarget([:]))
        XCTAssertThrowsError(try automatic.completedAuditTarget(["localPort": 0]))
        XCTAssertEqual(try listenerSpec(["port": 80]).completedAuditTarget(["localPort": 80]), "review → 127.0.0.1:80（Mac TCP 80）")
    }

    func testNetworkAndAppPathsUsePortablePolicyAndCompletedAudit() throws {
        let tunnel = try LoomSource.read("../LoomKit/TunnelChannels.swift")
        XCTAssertTrue(tunnel.contains("params.allowLocalEndpointReuse = false"))
        XCTAssertTrue(tunnel.contains("listenerRetry.delay(") && tunnel.contains("listenerRetry.didClose("))
        XCTAssertTrue(tunnel.contains("ChannelListenerPlan(spec)") && tunnel.contains("plan.targetHost"))
        let channels = try LoomSource.read("MacCap/MacCapChannels.swift")
        XCTAssertTrue(channels.contains("ChannelListenerRetry.restoreDelay(") && channels.contains("pendingRestore = retry"))
        let bridge = try LoomSource.read("MacCap/MacCapHostBridge.swift")
        XCTAssertTrue(bridge.contains("completedAuditTarget(result)"))
        XCTAssertTrue(bridge.contains("target: completedTarget, effect: effect"))
    }
}

private final class ReviewChannelPeer: MacCapChannelTransport, @unchecked Sendable {
    var closed: [String] = []
    func openChannel(_ spec: MacCapChannelSpec) async throws -> MacCapChannelSpec { spec }
    func closeChannel(_ name: String) { closed.append(name) }
    func closeChannels() {}
    func setPairRecordAuthorizer(_ authorize: @escaping @Sendable (String) async throws -> Void) {}
}

final class ChannelLabelReconcileTests: XCTestCase {
    @MainActor func testDaemonLabelUpdateDoesNotCloseMacSavedIntent() async throws {
        let suite = "channel-label-review-\(UUID().uuidString)"
        let defaults = try XCTUnwrap(UserDefaults(suiteName: suite))
        defer { defaults.removePersistentDomain(forName: suite) }
        let peer = ReviewChannelPeer()
        let service = MacCapChannelService(host: UUID(), transport: peer, defaults: defaults, ports: ArgoLocalPorts())
        try await service.open(listenerSpec(["label": "old"]))
        let candidates = try service.reconcile([listenerSpec(["label": "new"])])
        XCTAssertEqual(candidates.count, 1)
        XCTAssertEqual(peer.closed, [])
        XCTAssertEqual(try service.saved().first?.label, "old")
    }
}
