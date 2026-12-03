import Foundation
import XCTest
@testable import LoomKit

@MainActor
final class HostSessionTests: XCTestCase {
    private let localID = UUID(uuidString: "11111111-1111-1111-1111-111111111111")!
    private let remoteID = UUID(uuidString: "22222222-2222-2222-2222-222222222222")!
    private let otherID = UUID(uuidString: "33333333-3333-3333-3333-333333333333")!
    private let tokenA = String(repeating: "a", count: 64)
    private let tokenB = String(repeating: "b", count: 64)

    private func core(_ id: UUID, kind: HostSessionKind = .remote, name: String = "SG 开发机") -> HostSessionCore {
        HostSessionCore(hostID: id, kind: kind, name: name)
    }

    // MARK: U049 ownership

    /// A window rebuild asks the session what to do; none of the answers may
    /// reset the budget, and an exhausted host must not be retried by it.
    func testReattachingAWindowNeverResetsTheBudget() async {
        let session = core(remoteID)
        XCTAssertEqual(session.attachAction(), .connect, "first window starts the connection")

        XCTAssertTrue(session.beginConnect(manual: false))
        XCTAssertEqual(session.attachAction(), .follow, "a window opened mid-connect only follows it")

        _ = session.transportBudget.recordFailure()
        session.transportExited(message: "断线", attempt: 1, max: 3)
        XCTAssertEqual(session.attachAction(), .follow, "automatic recovery is already running")
        _ = session.transportBudget.recordFailure()
        session.transportExited(message: "断线", attempt: 2, max: 3)
        XCTAssertEqual(session.attachAction(), .follow)
        XCTAssertEqual(session.transportBudget.failureCount, 2, "window rebuilds do not touch the budget")

        _ = session.transportBudget.recordFailure()
        session.transportExhausted(message: "断线", attempt: 3, max: 3)
        XCTAssertEqual(session.attachAction(), .unavailable, "an exhausted host is not retried by a new window")
        XCTAssertFalse(session.beginConnect(manual: false))
        XCTAssertEqual(session.transportBudget.failureCount, 3)
        XCTAssertEqual(session.state, .reconnectStopped(attempt: 3, max: 3))

        XCTAssertTrue(session.beginConnect(manual: true))
        XCTAssertEqual(session.attachAction(), .follow)
    }

    func testAttachActionPerState() async {
        let session = core(remoteID)
        session.transportOnline(port: 51002, token: tokenB, capabilities: [])
        XCTAssertEqual(session.attachAction(), .loadPage)

        session.connectFailed(reason: "网络中断", pairingRequired: false)
        XCTAssertEqual(session.attachAction(), .connect, "a one-off failure is retried when a window opens")
        session.connectFailed(reason: "证书变化", pairingRequired: true)
        XCTAssertEqual(session.attachAction(), .connect, "pairing may have been fixed since")
        XCTAssertEqual(session.transportBudget.failureCount, 0, "neither retry consumed or reset budget")

        session.removed()
        XCTAssertEqual(session.attachAction(), .connect)
        XCTAssertEqual(session.transportQueue.qos, .userInitiated)
    }

    func testPortAndTokenChangeDoesNotResetTheBudget() async {
        let session = core(remoteID)
        XCTAssertTrue(session.beginConnect(manual: false))
        _ = session.transportBudget.recordFailure()
        _ = session.transportBudget.recordFailure()

        session.transportOnline(port: 51001, token: tokenA, capabilities: ["projects"])
        XCTAssertEqual(session.transportBudget.failureCount, 2)
        session.transportOnline(port: 51002, token: tokenB, capabilities: ["projects"])
        XCTAssertEqual(session.transportBudget.failureCount, 2)
        XCTAssertEqual(session.registration?.endpoint, "127.0.0.1:51002")
        XCTAssertEqual(session.registration?.bearer, tokenB)

        // A third failure in the same cycle is terminal, proving the two
        // successful registrations did not silently start a new cycle.
        let failure = session.transportBudget.recordFailure()
        XCTAssertTrue(failure.exhausted)
        XCTAssertEqual(failure.count, 3)
    }

    func testManualReconnectIsTheOnlyResetOutsideAStableLink() async {
        let session = core(remoteID)
        _ = session.transportBudget.recordFailure()
        _ = session.transportBudget.recordFailure()
        _ = session.transportBudget.recordFailure()
        XCTAssertTrue(session.isExhausted)
        XCTAssertFalse(session.beginConnect(manual: false))
        XCTAssertTrue(session.isExhausted)

        XCTAssertTrue(session.beginConnect(manual: true))
        XCTAssertFalse(session.isExhausted)
        XCTAssertEqual(session.transportBudget.failureCount, 0)
        XCTAssertEqual(session.state, .connecting(attempt: 1, max: 3))
    }

    func testStableLinkResetIsTheThirtySecondRule() async {
        let session = core(remoteID)
        _ = session.transportBudget.recordFailure()
        _ = session.transportBudget.recordFailure()
        // Tunnel calls this after a control stream stayed up for 30 seconds.
        session.transportBudget.resetAfterStableLink()
        XCTAssertEqual(session.transportBudget.failureCount, 0)
        XCTAssertFalse(session.isExhausted)
    }

    func testExhaustedSessionStopsRetryingUntilManualReconnect() async {
        let session = core(remoteID)
        for _ in 0..<3 { _ = session.transportBudget.recordFailure() }
        session.transportExhausted(message: "网络中断", attempt: 3, max: 3)
        XCTAssertEqual(session.state, .reconnectStopped(attempt: 3, max: 3))
        XCTAssertEqual(session.menuStatus, .reconnectStopped(attempt: 3, max: 3))
        XCTAssertNil(session.registration)
        XCTAssertFalse(session.beginConnect(manual: false))

        session.beginConnect(manual: true)
        XCTAssertEqual(session.state, .connecting(attempt: 1, max: 3))
    }

    func testConnectFailureKeepsTheExhaustedMenuState() async {
        let session = core(remoteID)
        for _ in 0..<3 { _ = session.transportBudget.recordFailure() }
        session.connectFailed(reason: "网络中断", pairingRequired: false)
        XCTAssertEqual(session.state, .reconnectStopped(attempt: 3, max: 3))
        XCTAssertEqual(session.menuStatus, .reconnectStopped(attempt: 3, max: 3))

        session.beginConnect(manual: true)
        session.connectFailed(reason: "网络中断", pairingRequired: false)
        XCTAssertEqual(session.state, .failed(reason: "网络中断"))
    }

    // MARK: Independent hosts

    func testOneExhaustedHostDoesNotAffectAnother() async {
        let a = core(remoteID)
        let b = core(otherID, name: "SP 看板机")
        _ = a.transportBudget.recordFailure()
        _ = a.transportBudget.recordFailure()
        _ = a.transportBudget.recordFailure()
        XCTAssertTrue(a.isExhausted)
        XCTAssertFalse(b.isExhausted)
        XCTAssertEqual(b.transportBudget.failureCount, 0)

        // B keeps working while A is stopped.
        b.transportOnline(port: 51003, token: tokenB, capabilities: ["projects"])
        XCTAssertEqual(b.state, .online)
        XCTAssertEqual(a.state, .idle)

        // Reconnecting A does not touch B's live registration.
        a.beginConnect(manual: true)
        XCTAssertEqual(b.state, .online)
        XCTAssertEqual(b.registration?.endpoint, "127.0.0.1:51003")
    }

    // MARK: Launch (U136)

    /// Two hosts start in the same launch pass. One never gets through and
    /// spends its own three attempts; the other connects normally and stays up.
    func testTwoHostsStartTogetherOneStuckTheOtherConnects() async {
        let stuck = core(remoteID, name: "卡住的机器")
        let fine = core(otherID, name: "正常的机器")
        XCTAssertTrue(stuck.launch(.connect))
        XCTAssertTrue(fine.launch(.connect))
        XCTAssertTrue(stuck.beginConnect(manual: false))
        XCTAssertTrue(fine.beginConnect(manual: false))
        XCTAssertEqual(stuck.state, .connecting(attempt: 1, max: 3))
        XCTAssertEqual(fine.state, .connecting(attempt: 1, max: 3))

        var registered: [UUID] = []
        fine.onRegistration = { if case .online(let r) = $0 { registered.append(r.hostID) } }

        for attempt in 1...3 {
            _ = stuck.transportBudget.recordFailure()
            if attempt < 3 {
                stuck.transportExited(message: "超时", attempt: attempt, max: 3)
            } else {
                stuck.transportExhausted(message: "超时", attempt: attempt, max: 3)
            }
        }
        fine.transportOnline(port: 51003, token: tokenB, capabilities: ["projects"])

        XCTAssertEqual(stuck.state, .reconnectStopped(attempt: 3, max: 3))
        XCTAssertTrue(stuck.isExhausted)
        XCTAssertEqual(fine.state, .online)
        XCTAssertEqual(registered, [otherID], "the healthy host registers on its own")
        XCTAssertFalse(fine.isExhausted)
        XCTAssertEqual(fine.transportBudget.failureCount, 0, "the stuck host's failures are not shared")
        XCTAssertFalse(stuck.beginConnect(manual: false), "the stuck host waits for a manual reconnect")
    }

    func testLaunchOutcomesNeverStartAPassForAHostThatNeedsTheUser() async {
        let locked = core(remoteID)
        XCTAssertFalse(locked.launch(.deferred(reason: "钥匙串已锁定")))
        XCTAssertEqual(locked.state, .deferred(reason: "钥匙串已锁定"))
        XCTAssertEqual(locked.menuStatus, .deferred)
        XCTAssertEqual(locked.transportBudget.failureCount, 0, "a host that was not tried has no failure")
        XCTAssertEqual(locked.attachAction(), .connect, "the first window is the one interactive attempt")
        XCTAssertTrue(locked.beginConnect(manual: false))
        XCTAssertEqual(locked.transportBudget.failureCount, 0)

        let unpaired = core(otherID)
        XCTAssertFalse(unpaired.launch(.needsPairing(reason: "未配对")))
        XCTAssertEqual(unpaired.state, .needsPairing(reason: "未配对"))
        XCTAssertEqual(unpaired.menuStatus, .needsPairing)
        XCTAssertEqual(unpaired.transportBudget.failureCount, 0)
    }

    func testBackgroundPassThatSkippedTheUpgradeReconnectsOnceWhenAWindowOpens() async {
        let session = core(remoteID)
        session.beginConnect(manual: false)
        session.transportOnline(port: 51002, token: tokenB, capabilities: [])
        XCTAssertEqual(session.attachAction(), .loadPage)

        session.deferUpgrade()
        XCTAssertEqual(session.attachAction(), .connect, "the window's pass is the one that may upgrade")
        session.beginConnect(manual: false)
        session.transportOnline(port: 51002, token: tokenB, capabilities: [])
        XCTAssertEqual(session.attachAction(), .loadPage, "and only once")
        XCTAssertEqual(session.transportBudget.failureCount, 0, "it is not a failure")
    }

    func testFeatureRecoveriesArePerHost() async {
        let a = core(remoteID)
        let b = core(otherID)
        for _ in 0..<3 { _ = a.browserRecovery.transportClosed(code: nil) }
        XCTAssertTrue(a.browserRecovery.isExhausted)
        XCTAssertFalse(b.browserRecovery.isExhausted)

        // A manual reconnect for one host resets only its own feature budgets.
        a.beginConnect(manual: true)
        XCTAssertFalse(a.browserRecovery.isExhausted)
        XCTAssertFalse(b.browserRecovery.isExhausted)
    }

    // MARK: Registration events

    func testRegistrationEventSequenceFollowsTheTransport() async {
        let session = core(remoteID)
        var events: [DesktopRegistrationEvent] = []
        session.onRegistration = { events.append($0) }

        session.transportOnline(port: 51002, token: tokenB, capabilities: ["projects", "terminals.flow"])
        guard case .online(let registration)? = events.first else {
            return XCTFail("online must register the host")
        }
        XCTAssertEqual(registration.hostID, remoteID)
        XCTAssertEqual(registration.kind, .remote)
        XCTAssertEqual(registration.endpoint, "127.0.0.1:51002")
        XCTAssertEqual(registration.bearer, tokenB)
        XCTAssertEqual(registration.capabilities, ["projects", "terminals.flow"])

        session.transportExited(message: "断线", attempt: 1, max: 3)
        XCTAssertEqual(events.last, .offline(remoteID))
        XCTAssertEqual(session.token, tokenB, "the daemon HTTP token survives a gateway reconnect")

        session.transportOnline(port: 51002, token: tokenB, capabilities: ["projects"])
        guard case .online? = events.last else { return XCTFail("reconnect must register again") }

        session.removed()
        XCTAssertEqual(events.last, .unregister(remoteID))
    }

    func testRouterFailuresShowOnTheAffectedHostOnly() async {
        let local = core(localID, kind: .local, name: "本机")
        let remote = core(remoteID)
        local.localOnline(port: 51001, token: tokenA, capabilities: [])
        remote.transportOnline(port: 51002, token: tokenB, capabilities: [])
        XCTAssertEqual(local.routedMenuStatus(registrationStopped: nil, rejection: nil), .connected)
        XCTAssertEqual(remote.routedMenuStatus(registrationStopped: nil, rejection: nil), .connected)

        // The registration connection gave up: the local host carries the
        // reason and the reconnect action that repairs it.
        XCTAssertEqual(local.routedMenuStatus(registrationStopped: "登记连接已停止", rejection: nil),
                       .failed(reason: "登记连接已停止"))
        XCTAssertEqual(remote.routedMenuStatus(registrationStopped: "登记连接已停止", rejection: nil),
                       .connected, "a remote's own state stays its own")

        // The router refused one host's registration: only that host reads failed.
        XCTAssertEqual(remote.routedMenuStatus(registrationStopped: nil, rejection: "endpoint 无效"),
                       .failed(reason: "登记到本地路由失败：endpoint 无效"))
        XCTAssertEqual(local.routedMenuStatus(registrationStopped: nil, rejection: nil), .connected)

        // A host that is not online keeps its own, more specific state.
        remote.connectFailed(reason: "网络中断", pairingRequired: false)
        XCTAssertEqual(remote.routedMenuStatus(registrationStopped: nil, rejection: "endpoint 无效"),
                       .failed(reason: "网络中断"))
    }

    /// UN-L:mh_mac_s §8: only a failed local start means Argo runs no loomd for the host; the
    /// router's failure, a lost local probe and any remote failure do not.
    func testOnlyAFailedLocalStartMeansNoRuntime() async {
        let local = core(localID, kind: .local, name: "本机")
        let remote = core(remoteID)
        for session in [local, remote] {
            XCTAssertTrue(session.beginConnect(manual: false))
            session.connectFailed(reason: "失败", pairingRequired: false)
        }
        XCTAssertTrue(local.notRunning)
        XCTAssertFalse(remote.notRunning)
        XCTAssertTrue(local.beginConnect(manual: true))
        XCTAssertFalse(local.notRunning, "a new start is running")
        local.localOnline(port: 51001, token: tokenA, capabilities: [])
        XCTAssertEqual(local.routedMenuStatus(registrationStopped: "登记连接已停止", rejection: nil),
                       .failed(reason: "登记连接已停止"))
        XCTAssertFalse(local.notRunning, "argo is up; only the route failed")
        _ = local.localProbeFailed("探活失败")
        XCTAssertFalse(local.notRunning, "a lost probe may hide a running Argo")
    }

    /// Overview hands the flag to the Dock's row.
    func testOverviewPassesTheLocalRuntimeFlagToTheDock() async throws {
        let sync = try LoomSource.slice(try LoomSource.read("Overview.swift"), from: "func sync(sessions:", to: "guard next != state")
        XCTAssertTrue(sync.contains("notRunning: session.core.notRunning"))
    }

    func testLocalDeclarationDoesNotClearRegisteredRemotes() async {
        let registrar = DesktopRegistrar()
        let remote = DesktopHostRegistration(
            hostID: remoteID, kind: .remote, name: "SG 开发机",
            endpoint: "127.0.0.1:51002", bearer: tokenB, capabilities: ["projects"])
        let local = DesktopHostRegistration(
            hostID: localID, kind: .local, name: "本机",
            endpoint: "127.0.0.1:51001", bearer: tokenA, capabilities: ["serve.local"])

        XCTAssertEqual(registrar.apply(.online(remote)), [], "no remote before the local declaration")
        XCTAssertEqual(registrar.apply(.online(local)), [.register(local), .register(remote)])
        // Re-declaring the same local UUID (for example after a tunnel port
        // changed) must keep the remote in the replay set.
        XCTAssertEqual(registrar.connectionOpened(), [.register(local), .register(remote)])
        XCTAssertEqual(registrar.apply(.offline(localID)), [.offline(localID)])
        XCTAssertEqual(registrar.apply(.online(local)), [.register(local), .register(remote)])
    }
}

// MARK: Round 6: H1/H2 owner wiring and `.failed` recovery

@MainActor
extension HostSessionTests {
    /// The cycle's owed callback must reach the session owner exactly once.
    /// This is the end-to-end wiring G1 depends on; only the final assignment
    /// in the AppKit HostSession is outside LoomKit.
    func testOwedExternalRoundReachesTheOwnerExactlyOnce() async throws {
        var scheduled: [(delay: TimeInterval, work: DispatchWorkItem)] = []
        let session = HostSessionCore(hostID: remoteID, kind: .remote, name: "SG",
                                      cycleScheduler: { delay, work in scheduled.append((delay, work)) })
        var calls = 0
        session.onOwedExternalRound = { calls += 1 }

        for _ in 0..<3 { _ = session.transportBudget.recordFailure() }
        XCTAssertTrue(session.restartTransportAfterExternalEvent(now: 0))
        for _ in 0..<3 { _ = session.transportBudget.recordFailure() }
        XCTAssertFalse(session.restartTransportAfterExternalEvent(now: 5),
                       "the event is blocked and remembered")
        XCTAssertEqual(scheduled.count, 1)

        scheduled[0].work.perform()
        let deadline = Date().addingTimeInterval(2)
        while calls == 0 && Date() < deadline {
            try await Task.sleep(nanoseconds: 20_000_000)
        }
        scheduled[0].work.perform() // a late duplicate cannot fire twice
        try await Task.sleep(nanoseconds: 50_000_000)
        XCTAssertEqual(calls, 1)
    }

    /// A wake/network event may start a round after an automatic stop, or
    /// after a `.failed` pass only when that failure was network/timeout-like.
    func testExternalRoundOnlyRetriesRecoverableFailedStates() async {
        let session = core(remoteID)
        session.connectFailed(reason: "连接超时", pairingRequired: false, retryable: true)
        guard case .failed = session.state else { return XCTFail("expected .failed") }
        XCTAssertTrue(session.canStartExternalRound)

        session.connectFailed(reason: "本地端口被占", pairingRequired: false, retryable: false)
        guard case .failed = session.state else { return XCTFail("expected .failed") }
        XCTAssertFalse(session.canStartExternalRound, "a local port problem needs the user")

        session.connectFailed(reason: "需要配对", pairingRequired: true, retryable: true)
        guard case .needsPairing = session.state else { return XCTFail("expected .needsPairing") }
        XCTAssertFalse(session.canStartExternalRound)

        for _ in 0..<3 { _ = session.transportBudget.recordFailure() }
        session.connectFailed(reason: "超时", pairingRequired: false, retryable: false)
        guard case .reconnectStopped = session.state else { return XCTFail("expected .reconnectStopped") }
        XCTAssertTrue(session.canStartExternalRound, "an exhausted budget always gets the external round")
    }

    func testRecoveryFailureClassification() async {
        XCTAssertTrue(RecoveryFailure.isRetryable(GatewayError.network("x")))
        XCTAssertTrue(RecoveryFailure.isRetryable(GatewayError.handshakeClosed("x")))
        XCTAssertTrue(RecoveryFailure.isRetryable(GatewayError.timeout("x")))
        XCTAssertTrue(RecoveryFailure.isRetryable(GatewayError.unreachable("x")))
        XCTAssertFalse(RecoveryFailure.isRetryable(GatewayError.unauthorized("x")))
        XCTAssertFalse(RecoveryFailure.isRetryable(GatewayError.fingerprintChanged))
        XCTAssertFalse(RecoveryFailure.isRetryable(GatewayError.rejected("x")))
        XCTAssertFalse(RecoveryFailure.isRetryable(LoomError.message("x")))
    }
}

// MARK: Round 7: R2 and the external-round decisions

@MainActor
extension HostSessionTests {
    /// R2: while a connect pass is in flight the event is remembered even when
    /// the tunnel already exists, and it is still forwarded to the tunnel.
    func testAnInFlightPassRemembersTheEventEvenWithALiveTunnel() async {
        let session = core(remoteID)
        let decision = session.externalRoundDecision(hasTunnel: true, connectInFlight: true)
        XCTAssertTrue(decision.recordPending)
        XCTAssertEqual(decision.action, .forwardToTunnel)

        let noPass = session.externalRoundDecision(hasTunnel: true, connectInFlight: false)
        XCTAssertFalse(noPass.recordPending)
        XCTAssertEqual(noPass.action, .forwardToTunnel)

        let pendingOnly = session.externalRoundDecision(hasTunnel: false, connectInFlight: true)
        XCTAssertTrue(pendingOnly.recordPending)
        XCTAssertEqual(pendingOnly.action, .none)
    }

    func testTheExternalDecisionStartsOnlyInARetryableState() async {
        let session = core(remoteID)
        session.connectFailed(reason: "连接超时", pairingRequired: false, retryable: true)
        let retryable = session.externalRoundDecision(hasTunnel: false, connectInFlight: false)
        XCTAssertFalse(retryable.recordPending)
        XCTAssertEqual(retryable.action, .startRound)

        session.connectFailed(reason: "需要配对", pairingRequired: true, retryable: true)
        let pairing = session.externalRoundDecision(hasTunnel: false, connectInFlight: false)
        XCTAssertEqual(pairing.action, .none)
    }

    func testClaimsPendingRoundOnlyWhenTheStateCanRecover() async {
        let session = core(remoteID)
        XCTAssertFalse(session.claimsPendingRound(false), "nothing was pending")

        session.connectFailed(reason: "连接超时", pairingRequired: false, retryable: true)
        XCTAssertTrue(session.claimsPendingRound(true))

        session.connectFailed(reason: "本地端口被占", pairingRequired: false, retryable: false)
        XCTAssertFalse(session.claimsPendingRound(true), "needs the user")

        session.connectFailed(reason: "需要配对", pairingRequired: true, retryable: true)
        XCTAssertFalse(session.claimsPendingRound(true))

        for _ in 0..<3 { _ = session.transportBudget.recordFailure() }
        session.connectFailed(reason: "超时", pairingRequired: false, retryable: false)
        XCTAssertTrue(session.claimsPendingRound(true), "an exhausted budget always claims")
    }

    func testTheTransportCycleCarriesAHostScopedRecoveryLabel() async {
        let session = core(remoteID)
        XCTAssertTrue(session.transportCycleLabel.hasPrefix("transport-"))
        XCTAssertTrue(session.transportCycleLabel.contains(remoteID.uuidString.prefix(8).lowercased()))
    }

    func testLocalProbeSucceededDoesNotEmitOnChangeWhenAlreadySteadyOnline() async {
        let local = HostSessionCore(hostID: localID, kind: .local, name: "本机")
        _ = local.beginLocalWatch()
        local.localOnline(port: 51001, token: tokenA, capabilities: ["serve.local"])
        local.localProbeSucceeded()

        var changes = 0
        local.onChange = { changes += 1 }

        // Steady-state probe when already online, live, and 0 failures must emit zero onChange notifications.
        local.localProbeSucceeded()
        XCTAssertEqual(changes, 0)

        // Recovering from a failure must emit onChange once.
        _ = local.localProbeFailed("探活失败")
        let afterFail = changes
        local.localProbeSucceeded()
        XCTAssertEqual(changes, afterFail + 1)

        // Next steady-state probe again emits nothing.
        local.localProbeSucceeded()
        XCTAssertEqual(changes, afterFail + 1)
    }
}
