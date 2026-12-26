import Foundation
import XCTest
@testable import LoomKit

@MainActor
private final class FakeRegistrationTransport: DesktopRegistrationTransport {
    var onOpen: (() -> Void)?
    var onClose: ((String?) -> Void)?
    var onMessage: ((String) -> Void)?
    private(set) var sent: [String] = []
    private(set) var started = false
    private(set) var stopped = false
    var closeOnStop = false

    func start() { started = true }
    func send(_ text: String) { sent.append(text) }
    func stop() {
        stopped = true
        if closeOnStop { onClose?("stopped") }
    }
    func open() { onOpen?() }
    func close(_ message: String? = nil) { onClose?(message) }
    func receive(_ text: String) { onMessage?(text) }
}

@MainActor
final class DesktopRegistrationCoordinatorTests: XCTestCase {
    private let localID = UUID(uuidString: "11111111-1111-1111-1111-111111111111")!
    private let remoteID = UUID(uuidString: "22222222-2222-2222-2222-222222222222")!
    private let tokenA = String(repeating: "a", count: 64)
    private let tokenB = String(repeating: "b", count: 64)

    private func local() -> DesktopHostRegistration {
        DesktopHostRegistration(hostID: localID, kind: .local, name: "本机",
                                endpoint: "127.0.0.1:51001", bearer: tokenA,
                                capabilities: ["serve.local"])
    }

    private func remote() -> DesktopHostRegistration {
        DesktopHostRegistration(hostID: remoteID, kind: .remote, name: "SG 开发机",
                                endpoint: "127.0.0.1:51002", bearer: tokenB,
                                capabilities: ["projects"])
    }

    private func ops(_ transports: [FakeRegistrationTransport], _ index: Int) -> [String] {
        transports[index].sent.compactMap { text in
            guard let data = text.data(using: .utf8),
                  let object = try? JSONSerialization.jsonObject(with: data) as? [String: Any] else { return nil }
            return object["op"] as? String
        }
    }

    private func requestID(_ transport: FakeRegistrationTransport, at index: Int) -> String? {
        guard index < transport.sent.count,
              let data = transport.sent[index].data(using: .utf8),
              let object = try? JSONSerialization.jsonObject(with: data) as? [String: Any] else { return nil }
        return object["requestID"] as? String
    }

    func testLocalDeclarationOpensTheConnectionAndIsSentFirst() async {
        var made: [FakeRegistrationTransport] = []
        let coordinator = DesktopRegistrationCoordinator { _, _ in
            let t = FakeRegistrationTransport()
            made.append(t)
            return t
        }
        coordinator.handle(.online(local()))
        XCTAssertEqual(made.count, 1)
        XCTAssertTrue(made[0].started)
        XCTAssertEqual(made[0].sent, [], "nothing may be sent before the handshake opens")
        made[0].open()
        XCTAssertEqual(ops(made, 0), ["register"])
        guard made[0].sent.count == 1 else { return XCTFail("the local declaration must be sent on open") }
        let first = try? JSONSerialization.jsonObject(
            with: Data(made[0].sent[0].utf8)) as? [String: Any]
        XCTAssertEqual(first?["kind"] as? String, "local")
        XCTAssertEqual(first?["endpoint"] as? String, "127.0.0.1:51001")
        XCTAssertEqual(first?["bearer"] as? String, tokenA)
    }

    func testRemoteLifecycleUsesTheLiveConnection() async {
        var made: [FakeRegistrationTransport] = []
        let coordinator = DesktopRegistrationCoordinator { _, _ in
            let t = FakeRegistrationTransport(); made.append(t); return t
        }
        coordinator.handle(.online(local()))
        made[0].open()
        coordinator.handle(.online(remote()))
        coordinator.handle(.offline(remoteID))
        coordinator.handle(.online(remote()))
        coordinator.handle(.unregister(remoteID))
        XCTAssertEqual(ops(made, 0), ["register", "register", "offline", "register", "unregister"])
        XCTAssertEqual(made.count, 1, "remote changes never reopen the local connection")
    }

    func testReconnectReplaysLocalAndEveryOnlineRemoteInOrder() async {
        var made: [FakeRegistrationTransport] = []
        var retries: [@MainActor () -> Void] = []
        let coordinator = DesktopRegistrationCoordinator(schedule: { _, action in
            retries.append(action)
        }) { _, _ in
            let t = FakeRegistrationTransport(); made.append(t); return t
        }
        coordinator.handle(.online(local()))
        made[0].open()
        coordinator.handle(.online(remote()))
        made[0].close("network lost")
        XCTAssertEqual(made.count, 1)
        XCTAssertEqual(retries.count, 1)

        retries[0]()
        XCTAssertEqual(made.count, 2)
        made[1].open()
        XCTAssertEqual(ops(made, 1), ["register", "register"])
        guard made[1].sent.count == 2 else { return XCTFail("reconnect must replay local and the online remote") }
        let second = try? JSONSerialization.jsonObject(
            with: Data(made[1].sent[1].utf8)) as? [String: Any]
        XCTAssertEqual(second?["kind"] as? String, "remote")
        XCTAssertEqual(second?["hostID"] as? String, remoteID.uuidString.lowercased())
    }

    func testThreeRegistrationFailuresStopUntilManualReconnect() async {
        var made: [FakeRegistrationTransport] = []
        var retries: [@MainActor () -> Void] = []
        var stopped: String?
        let coordinator = DesktopRegistrationCoordinator(schedule: { _, action in
            retries.append(action)
        }) { _, _ in
            let t = FakeRegistrationTransport(); made.append(t); return t
        }
        coordinator.onStopped = { stopped = $0 }
        coordinator.handle(.online(local()))
        made[0].close("first")
        retries[0]()
        made[1].close("second")
        retries[1]()
        made[2].close("third")
        XCTAssertEqual(made.count, 3)
        XCTAssertEqual(retries.count, 2, "the third failure schedules no attempt")
        XCTAssertNotNil(stopped)
        XCTAssertTrue(coordinator.isExhausted)

        coordinator.handle(.online(remote()))
        XCTAssertEqual(made.count, 3, "an exhausted registration connection stays stopped")

        coordinator.manualReconnect()
        XCTAssertFalse(coordinator.isExhausted)
        XCTAssertEqual(made.count, 4)
    }

    func testManualReconnectLeavesAHealthyConnectionAlone() async {
        var made: [FakeRegistrationTransport] = []
        let coordinator = DesktopRegistrationCoordinator { _, _ in
            let t = FakeRegistrationTransport(); made.append(t); return t
        }
        coordinator.handle(.online(local()))
        made[0].open()
        coordinator.handle(.online(remote()))
        // One host's reconnect must not close the connection every other host
        // is routed through.
        coordinator.manualReconnect()
        XCTAssertEqual(made.count, 1)
        XCTAssertFalse(made[0].stopped)
        XCTAssertEqual(ops(made, 0), ["register", "register"])
    }

    func testLocalOfflineStopsTheConnectionAndDoesNotReconnect() async {
        var made: [FakeRegistrationTransport] = []
        var retries: [@MainActor () -> Void] = []
        let coordinator = DesktopRegistrationCoordinator(schedule: { _, action in
            retries.append(action)
        }) { _, _ in
            let t = FakeRegistrationTransport(); made.append(t); return t
        }
        coordinator.handle(.online(local()))
        made[0].open()
        coordinator.handle(.offline(localID))
        XCTAssertTrue(made[0].stopped)
        made[0].close("closed by local outage")
        XCTAssertEqual(retries.count, 0, "local outage is not a remote registration retry")
        XCTAssertEqual(made.count, 1)
    }

    func testStableThirtySecondsStartsANewRegistrationCycle() async {
        var clock = Date(timeIntervalSince1970: 1_000)
        let recovery = RegistrationRecovery(now: { clock }, clock: { clock.timeIntervalSince1970 })
        XCTAssertEqual(recovery.failed().count, 1)
        XCTAssertEqual(recovery.failed().count, 2)
        recovery.connected()
        clock = clock.addingTimeInterval(31)
        let afterStable = recovery.failed()
        XCTAssertEqual(afterStable.count, 1, "a 30-second stable link resets the cycle")
        XCTAssertFalse(afterStable.exhausted)

        recovery.connected()
        clock = clock.addingTimeInterval(10)
        XCTAssertEqual(recovery.failed().count, 2)
        recovery.connected()
        clock = clock.addingTimeInterval(10)
        XCTAssertTrue(recovery.failed().exhausted)
    }

    func testAWakeOrControlHelloRevivesAnExhaustedRegistrationChannel() async {
        var clock = Date(timeIntervalSince1970: 1_000)
        let recovery = RegistrationRecovery(now: { clock }, clock: { clock.timeIntervalSince1970 })
        var made: [FakeRegistrationTransport] = []
        var retries: [@MainActor () -> Void] = []
        let coordinator = DesktopRegistrationCoordinator(recovery: recovery, schedule: { _, action in
            retries.append(action)
        }) { _, _ in
            let t = FakeRegistrationTransport(); made.append(t); return t
        }
        coordinator.handle(.online(local()))
        made[0].close("first"); retries[0]()
        made[1].close("second"); retries[1]()
        made[2].close("third")
        XCTAssertTrue(coordinator.isExhausted)
        XCTAssertEqual(made.count, 3)

        coordinator.externalRecoveryEvent()
        XCTAssertFalse(coordinator.isExhausted)
        XCTAssertEqual(made.count, 4, "a wake or control hello starts a new registration attempt")

        made[3].close("fourth")
        coordinator.externalRecoveryEvent()
        XCTAssertEqual(made.count, 4, "an event in the same 30 s window does not start another attempt")
        XCTAssertFalse(coordinator.isExhausted)

        clock = clock.addingTimeInterval(31)
        coordinator.externalRecoveryEvent()
        XCTAssertEqual(made.count, 5, "after 30 s a new event starts another round")
    }

    func testRepliesSurfaceOkAndMessage() async {
        var made: [FakeRegistrationTransport] = []
        let coordinator = DesktopRegistrationCoordinator { _, _ in
            let t = FakeRegistrationTransport(); made.append(t); return t
        }
        var reply: (UUID?, Bool, String?)?
        coordinator.onReply = { reply = ($0, $1, $2) }
        coordinator.handle(.online(local()))
        made[0].open()
        made[0].receive(#"{"type":"result","hostID":"11111111-1111-1111-1111-111111111111","ok":false,"message":"失败"}"#)
        XCTAssertEqual(reply?.0, localID)
        XCTAssertEqual(reply?.1, false)
        XCTAssertEqual(reply?.2, "失败")
    }

    func testLocalOnlineRecoversExhaustedRegistrationWithSameEndpoint() async {
        var made: [FakeRegistrationTransport] = []
        var retries: [@MainActor () -> Void] = []
        let coordinator = DesktopRegistrationCoordinator(schedule: { _, action in
            retries.append(action)
        }) { _, _ in
            let t = FakeRegistrationTransport(); made.append(t); return t
        }
        coordinator.handle(.online(local()))
        made[0].open()
        coordinator.handle(.online(remote()))

        // Local argo serve restarts and registration exhausts 3/3 before probeLocal succeeds.
        made[0].close("local restart 1")
        retries[0]()
        made[1].close("local restart 2")
        retries[1]()
        made[2].close("local restart 3")
        XCTAssertTrue(coordinator.isExhausted)
        XCTAssertEqual(made.count, 3)

        // Local daemon comes back on the same port and token: .online(local) must reset and reconnect.
        coordinator.handle(.online(local()))
        XCTAssertFalse(coordinator.isExhausted)
        XCTAssertEqual(made.count, 4)
        made[3].open()
        XCTAssertTrue(coordinator.isConnected)
        XCTAssertEqual(ops(made, 3), ["register", "register"], "replays local and online remote after recovery")
    }

    func testLocalOnlineRecoversExhaustedRegistrationWithNewEndpoint() async {
        var made: [(port: Int, token: String, transport: FakeRegistrationTransport)] = []
        var retries: [@MainActor () -> Void] = []
        let coordinator = DesktopRegistrationCoordinator(schedule: { _, action in
            retries.append(action)
        }) { port, token in
            let t = FakeRegistrationTransport()
            made.append((port, token, t))
            return t
        }
        coordinator.handle(.online(local()))
        made[0].transport.close("first")
        retries[0]()
        made[1].transport.close("second")
        retries[1]()
        made[2].transport.close("third")
        XCTAssertTrue(coordinator.isExhausted)

        let restarted = DesktopHostRegistration(hostID: localID, kind: .local, name: "本地",
                                                endpoint: "127.0.0.1:52001", bearer: tokenB,
                                                capabilities: ["serve.local"])
        coordinator.handle(.online(restarted))
        XCTAssertFalse(coordinator.isExhausted)
        XCTAssertEqual(made.count, 4)
        XCTAssertEqual(made[3].port, 52001)
        XCTAssertEqual(made[3].token, tokenB)
        made[3].transport.open()
        XCTAssertTrue(coordinator.isConnected)
    }

    func testLocalOnlineCancelsPendingBackoffAndConnectsImmediately() async {
        var made: [FakeRegistrationTransport] = []
        var retries: [@MainActor () -> Void] = []
        let coordinator = DesktopRegistrationCoordinator(schedule: { _, action in
            retries.append(action)
        }) { _, _ in
            let t = FakeRegistrationTransport(); made.append(t); return t
        }
        coordinator.handle(.online(local()))
        made[0].close("transient drop")
        XCTAssertEqual(made.count, 1)
        XCTAssertEqual(retries.count, 1)

        // Verified local recovery arrives while waiting on backoff: connect at once and ignore stale timer.
        coordinator.handle(.online(local()))
        XCTAssertEqual(made.count, 2)
        retries[0]()
        XCTAssertEqual(made.count, 2, "stale scheduled retry must not create a duplicate transport")
        made[1].open()
        XCTAssertTrue(coordinator.isConnected)
    }

    func testLocalOnlineOnUnchangedEndpointKeepsHealthyOrConnectingTransport() async {
        var made: [FakeRegistrationTransport] = []
        let coordinator = DesktopRegistrationCoordinator { _, _ in
            let t = FakeRegistrationTransport(); made.append(t); return t
        }
        coordinator.handle(.online(local()))
        XCTAssertEqual(made.count, 1)

        // Still connecting (in-flight handshake): unchanged .online(local) must not tear it down.
        coordinator.handle(.online(local()))
        XCTAssertEqual(made.count, 1)
        XCTAssertFalse(made[0].stopped)

        // Already open: unchanged .online(local) reuses the live connection and sends updates.
        made[0].open()
        XCTAssertEqual(ops(made, 0), ["register"])
        let updated = DesktopHostRegistration(hostID: localID, kind: .local, name: "本地",
                                              endpoint: "127.0.0.1:51001", bearer: tokenA,
                                              capabilities: ["serve.local", "extra"])
        coordinator.handle(.online(updated))
        XCTAssertEqual(made.count, 1)
        XCTAssertFalse(made[0].stopped)
        XCTAssertEqual(ops(made, 0), ["register", "register"])
    }

    func testHostSessionLocalProbePulsesUnknownBeforeLiveOnRestartWithoutExtraPageReload() throws {
        let session = try LoomSource.read("HostSession.swift")
        let probe = try LoomSource.slice(session, from: "private func probeLocal(generation: Int)", to: "private func refreshBanner()")
        XCTAssertTrue(probe.contains("if changed && wasLive {"), probe)
        XCTAssertTrue(probe.contains("onEvaluate?(NativeBridge.connection(.unknown, hostID: hostID))"), probe)
        let pulse = try XCTUnwrap(probe.range(of: "onEvaluate?(NativeBridge.connection(.unknown, hostID: hostID))"))
        let push = try XCTUnwrap(probe.range(of: "pushConnection()", range: pulse.upperBound..<probe.endIndex))
        XCTAssertLessThan(pulse.lowerBound, push.lowerBound)
        XCTAssertEqual(session.components(separatedBy: "onLocalEndpoint?(endpoint)").count - 1, 2)
    }

    func testLocalRegistrationRejectionTearsDownSchedulesRetryAndReplaysOnRecovery() async throws {
        var made: [FakeRegistrationTransport] = []
        var retries: [@MainActor () -> Void] = []
        var replies: [(UUID?, Bool, String?)] = []
        let coordinator = DesktopRegistrationCoordinator(schedule: { _, action in
            retries.append(action)
        }) { _, _ in
            let t = FakeRegistrationTransport(); made.append(t); return t
        }
        coordinator.onReply = { replies.append(($0, $1, $2)) }

        coordinator.handle(.online(local()))
        coordinator.handle(.online(remote()))
        made[0].open()
        XCTAssertEqual(ops(made, 0), ["register", "register"])
        let localReq = try XCTUnwrap(requestID(made[0], at: 0))
        let remoteReq = try XCTUnwrap(requestID(made[0], at: 1))

        made[0].receive(#"{"type":"result","requestID":"\#(localReq)","hostID":"\#(localID.uuidString.lowercased())","ok":false,"message":"宿主已由另一个原生会话登记"}"#)
        XCTAssertEqual(replies.count, 1)
        XCTAssertEqual(replies[0].0, localID)
        XCTAssertEqual(replies[0].1, false)
        XCTAssertEqual(replies[0].2, "宿主已由另一个原生会话登记")
        XCTAssertFalse(coordinator.isConnected, "local rejection must not leave coordinator wedged with opened == true")
        XCTAssertTrue(made[0].stopped, "rejected registration transport must be stopped")
        XCTAssertEqual(retries.count, 1, "local rejection must schedule U049 backoff retry")

        // Trailing rejection from the already-closed transport must be dropped.
        made[0].receive(#"{"type":"result","requestID":"\#(remoteReq)","hostID":"\#(remoteID.uuidString.lowercased())","ok":false,"message":"宿主已由另一个原生会话登记"}"#)
        XCTAssertEqual(replies.count, 1)
        XCTAssertEqual(retries.count, 1)

        retries[0]()
        XCTAssertEqual(made.count, 2)
        made[1].open()
        XCTAssertEqual(ops(made, 1), ["register", "register"], "retry must replay local then remote")
        let retryLocalReq = try XCTUnwrap(requestID(made[1], at: 0))
        let retryRemoteReq = try XCTUnwrap(requestID(made[1], at: 1))
        made[1].receive(#"{"type":"result","requestID":"\#(retryLocalReq)","hostID":"\#(localID.uuidString.lowercased())","ok":true}"#)
        made[1].receive(#"{"type":"result","requestID":"\#(retryRemoteReq)","hostID":"\#(remoteID.uuidString.lowercased())","ok":true}"#)
        XCTAssertTrue(coordinator.isConnected)
        XCTAssertFalse(made[1].stopped)
        XCTAssertEqual(replies.count, 3)
        XCTAssertEqual(replies[1].0, localID)
        XCTAssertEqual(replies[1].1, true)
        XCTAssertEqual(replies[2].0, remoteID)
        XCTAssertEqual(replies[2].1, true)
    }

    func testLocalRegistrationRejectionUnblocksManualReconnectAndExternalRecovery() async throws {
        // Manual reconnect path after rejection with requestID.
        do {
            var made: [FakeRegistrationTransport] = []
            var retries: [@MainActor () -> Void] = []
            let coordinator = DesktopRegistrationCoordinator(schedule: { _, action in
                retries.append(action)
            }) { _, _ in
                let t = FakeRegistrationTransport(); made.append(t); return t
            }
            coordinator.handle(.online(local()))
            made[0].open()
            let localReq = try XCTUnwrap(requestID(made[0], at: 0))
            made[0].receive(#"{"type":"result","requestID":"\#(localReq)","hostID":"\#(localID.uuidString.lowercased())","ok":false,"message":"宿主已由另一个原生会话登记"}"#)
            XCTAssertFalse(coordinator.isConnected)
            XCTAssertTrue(made[0].stopped)
            XCTAssertEqual(retries.count, 1)

            coordinator.manualReconnect()
            XCTAssertEqual(made.count, 2, "manualReconnect must dial a fresh transport after local rejection")
            retries[0]()
            XCTAssertEqual(made.count, 2, "stale backoff timer must not create a duplicate transport")
        }

        // External recovery path after rejection without requestID (optional in wire contract).
        do {
            var made: [FakeRegistrationTransport] = []
            var retries: [@MainActor () -> Void] = []
            let coordinator = DesktopRegistrationCoordinator(schedule: { _, action in
                retries.append(action)
            }) { _, _ in
                let t = FakeRegistrationTransport(); made.append(t); return t
            }
            coordinator.handle(.online(local()))
            made[0].open()
            made[0].receive(#"{"type":"result","hostID":"\#(localID.uuidString.lowercased())","ok":false,"message":"宿主已由另一个原生会话登记"}"#)
            XCTAssertFalse(coordinator.isConnected)
            XCTAssertTrue(made[0].stopped)
            XCTAssertEqual(retries.count, 1)

            coordinator.externalRecoveryEvent()
            XCTAssertEqual(made.count, 2, "externalRecoveryEvent must dial a fresh transport after local rejection")
            retries[0]()
            XCTAssertEqual(made.count, 2, "stale backoff timer must not create a duplicate transport")
        }
    }

    func testLocalRejectionDoesNotResetStableLinkTimerAndUpdatesPreserveOriginalConnectedAt() async throws {
        var clock = Date(timeIntervalSince1970: 1_000)
        let recovery = RegistrationRecovery(now: { clock }, clock: { clock.timeIntervalSince1970 })
        var made: [FakeRegistrationTransport] = []
        var retries: [@MainActor () -> Void] = []
        var stopped: String?
        let coordinator = DesktopRegistrationCoordinator(recovery: recovery, schedule: { _, action in
            retries.append(action)
        }) { _, _ in
            let t = FakeRegistrationTransport(); made.append(t); return t
        }
        coordinator.onStopped = { stopped = $0 }

        coordinator.handle(.online(local()))
        for attempt in 0..<3 {
            made[attempt].open()
            // Waiting >30 s before local acceptance must NOT reset the U049 cycle.
            clock = clock.addingTimeInterval(35)
            let req = try XCTUnwrap(requestID(made[attempt], at: 0))
            made[attempt].receive(#"{"type":"result","requestID":"\#(req)","hostID":"\#(localID.uuidString.lowercased())","ok":false,"message":"宿主已由另一个原生会话登记"}"#)
            XCTAssertTrue(made[attempt].stopped)
            XCTAssertFalse(coordinator.isConnected)
            if attempt < 2 {
                XCTAssertFalse(coordinator.isExhausted)
                retries[attempt]()
            }
        }
        XCTAssertTrue(coordinator.isExhausted, "three rejected local declarations must exhaust U049 budget")
        XCTAssertNotNil(stopped)
        XCTAssertEqual(retries.count, 2)

        // Manual reconnect succeeds: only the initial local ok == true starts the 30 s timer.
        coordinator.manualReconnect()
        XCTAssertEqual(made.count, 4)
        made[3].open()
        let okReq = try XCTUnwrap(requestID(made[3], at: 0))
        made[3].receive(#"{"type":"result","requestID":"\#(okReq)","hostID":"\#(localID.uuidString.lowercased())","ok":true}"#)

        // A later local metadata update after 25 s must NOT overwrite connectedAt.
        clock = clock.addingTimeInterval(25)
        let updated = DesktopHostRegistration(hostID: localID, kind: .local, name: "本地",
                                              endpoint: "127.0.0.1:51001", bearer: tokenA,
                                              capabilities: ["serve.local", "extra"])
        coordinator.handle(.online(updated))
        let updateReq = try XCTUnwrap(requestID(made[3], at: 1))
        made[3].receive(#"{"type":"result","requestID":"\#(updateReq)","hostID":"\#(localID.uuidString.lowercased())","ok":true}"#)

        // 10 s later (35 s since initial local ok == true), drop must count as failure 1/3 (stable reset).
        clock = clock.addingTimeInterval(10)
        made[3].close("drop after stable link")
        XCTAssertEqual(recovery.failureCount, 1)
        XCTAssertFalse(coordinator.isExhausted)

        // A short (<30 s) accepted connection does not reset on drop.
        retries[2]()
        made[4].open()
        let shortReq = try XCTUnwrap(requestID(made[4], at: 0))
        made[4].receive(#"{"type":"result","requestID":"\#(shortReq)","hostID":"\#(localID.uuidString.lowercased())","ok":true}"#)
        clock = clock.addingTimeInterval(10)
        made[4].close("drop before 30 s")
        XCTAssertEqual(recovery.failureCount, 2)
    }

    func testRemoteRejectionAndPostDeclarationLocalUpdateRejectionLeaveConnectionOpen() async throws {
        var made: [FakeRegistrationTransport] = []
        var retries: [@MainActor () -> Void] = []
        var replies: [(UUID?, Bool, String?)] = []
        let coordinator = DesktopRegistrationCoordinator(schedule: { _, action in
            retries.append(action)
        }) { _, _ in
            let t = FakeRegistrationTransport(); made.append(t); return t
        }
        coordinator.onReply = { replies.append(($0, $1, $2)) }

        coordinator.handle(.online(local()))
        coordinator.handle(.online(remote()))
        made[0].open()
        let localReq = try XCTUnwrap(requestID(made[0], at: 0))
        let remoteReq = try XCTUnwrap(requestID(made[0], at: 1))

        // Remote rejection (both with and without requestID) must never tear down the registration channel.
        made[0].receive(#"{"type":"result","requestID":"\#(remoteReq)","hostID":"\#(remoteID.uuidString.lowercased())","ok":false,"message":"远程宿主配置无效"}"#)
        made[0].receive(#"{"type":"result","hostID":"\#(remoteID.uuidString.lowercased())","ok":false,"message":"远程宿主配置无效"}"#)
        XCTAssertTrue(coordinator.isConnected)
        XCTAssertFalse(made[0].stopped)
        XCTAssertEqual(retries.count, 0)
        XCTAssertEqual(replies.count, 2)

        // Local declaration succeeds.
        made[0].receive(#"{"type":"result","requestID":"\#(localReq)","hostID":"\#(localID.uuidString.lowercased())","ok":true}"#)
        XCTAssertTrue(coordinator.isConnected)

        // A later local metadata update failure after localDeclared == true keeps existing routes live.
        let badUpdate = DesktopHostRegistration(hostID: localID, kind: .local, name: "本地",
                                                endpoint: "127.0.0.1:51001", bearer: tokenA,
                                                capabilities: [""])
        coordinator.handle(.online(badUpdate))
        let updateReq = try XCTUnwrap(requestID(made[0], at: 2))
        made[0].receive(#"{"type":"result","requestID":"\#(updateReq)","hostID":"\#(localID.uuidString.lowercased())","ok":false,"message":"宿主能力名称无效"}"#)
        XCTAssertTrue(coordinator.isConnected, "post-declaration local update rejection must not revoke live routes")
        XCTAssertFalse(made[0].stopped)
        XCTAssertEqual(retries.count, 0)
        XCTAssertEqual(replies.last?.0, localID)
        XCTAssertEqual(replies.last?.1, false)
        XCTAssertEqual(replies.last?.2, "宿主能力名称无效")
    }

    func testReEntrantStopOnLocalRejectionDoesNotDoubleCountFailure() async throws {
        let recovery = RegistrationRecovery()
        var made: [FakeRegistrationTransport] = []
        var retries: [@MainActor () -> Void] = []
        let coordinator = DesktopRegistrationCoordinator(recovery: recovery, schedule: { _, action in
            retries.append(action)
        }) { _, _ in
            let t = FakeRegistrationTransport()
            t.closeOnStop = true
            made.append(t)
            return t
        }

        coordinator.handle(.online(local()))
        made[0].open()
        let localReq = try XCTUnwrap(requestID(made[0], at: 0))
        made[0].receive(#"{"type":"result","requestID":"\#(localReq)","hostID":"\#(localID.uuidString.lowercased())","ok":false,"message":"宿主已由另一个原生会话登记"}"#)

        XCTAssertTrue(made[0].stopped)
        XCTAssertFalse(coordinator.isConnected)
        XCTAssertEqual(recovery.failureCount, 1, "synchronous onClose from stop() must not double-count a U049 failure")
        XCTAssertEqual(retries.count, 1)
    }

    func testStaleGenerationMessagesAreIgnored() async throws {
        var made: [FakeRegistrationTransport] = []
        var retries: [@MainActor () -> Void] = []
        var replies: [(UUID?, Bool, String?)] = []
        let coordinator = DesktopRegistrationCoordinator(schedule: { _, action in
            retries.append(action)
        }) { _, _ in
            let t = FakeRegistrationTransport(); made.append(t); return t
        }
        coordinator.onReply = { replies.append(($0, $1, $2)) }

        coordinator.handle(.online(local()))
        made[0].open()
        let staleReq = try XCTUnwrap(requestID(made[0], at: 0))

        let restarted = DesktopHostRegistration(hostID: localID, kind: .local, name: "本地",
                                                endpoint: "127.0.0.1:52001", bearer: tokenB,
                                                capabilities: ["serve.local"])
        coordinator.handle(.online(restarted))
        XCTAssertEqual(made.count, 2)
        made[1].open()

        // Late rejection from previous generation must be ignored completely.
        made[0].receive(#"{"type":"result","requestID":"\#(staleReq)","hostID":"\#(localID.uuidString.lowercased())","ok":false,"message":"宿主已由另一个原生会话登记"}"#)
        made[0].receive(#"{"type":"result","hostID":"\#(localID.uuidString.lowercased())","ok":false,"message":"宿主已由另一个原生会话登记"}"#)
        XCTAssertTrue(replies.isEmpty)
        XCTAssertTrue(coordinator.isConnected)
        XCTAssertFalse(made[1].stopped)
        XCTAssertEqual(retries.count, 0)
    }
}
