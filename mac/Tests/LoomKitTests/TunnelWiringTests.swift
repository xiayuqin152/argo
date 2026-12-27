import Foundation
import XCTest
@testable import LoomKit

/// Wiring guards for Tunnel.swift. The parts that need Network.framework run
/// only on macOS; these read the source so the two invariants that cannot be
/// expressed as a pure unit stay covered on Linux too:
///
/// - every local stream except the warm pool's reserved opens goes through
///   the one gate, and
/// - a new control hello closes the streams of older generations.
final class TunnelWiringTests: XCTestCase {
    private var source: String { read("Tunnel.swift") }

    private func read(_ name: String) -> String { read(relative: "Sources/LoomKit/\(name)") }

    private func read(relative path: String) -> String {
        let mac = URL(fileURLWithPath: #filePath)
            .deletingLastPathComponent() // LoomKitTests
            .deletingLastPathComponent() // Tests
            .deletingLastPathComponent() // mac
        return (try? String(contentsOf: mac.appendingPathComponent(path), encoding: .utf8)) ?? ""
    }

    func testEveryLocalStreamButTheWarmPoolOpensThroughTheGate() {
        let calls = source.split(separator: "\n").map(String.init).filter {
            $0.contains("openStream(") && !$0.contains("private func openStream")
        }
        XCTAssertEqual(calls.count, 2,
                       "only the shared gate and the warm pool may open a stream; found:\n\(calls.joined(separator: "\n"))")
        XCTAssertTrue(calls.contains { $0.contains("log: .warm") },
                      "the warm pool's reserved opens are the one ungated path")
        XCTAssertTrue(calls.contains { $0.contains("log: kind") },
                      "every other open must come from openGated")
    }

    /// Queued local connections must hand their gate ticket to a close watcher
    /// so a disconnected client leaves the waiting queue at once instead of
    /// holding waiting capacity until a slot frees. Only tickets that are
    /// actually waiting get a state handler installed.
    func testQueuedLocalConnectionsCancelTheirGateTicketWhenTheClientCloses() {
        XCTAssertTrue(source.contains("self.openGate = OpenGate(limit: Tunnel.maxDirectOpens,"))
        XCTAssertTrue(source.contains("queue: controlQueue)"))
        XCTAssertTrue(source.contains("openGate.submit(priority: priority, stillWanted: stillWanted,"))
        XCTAssertTrue(source.contains("Self.watchLocalClose(local, cancelling: ticket)"))
        XCTAssertTrue(source.contains("local.stateUpdateHandler = { state in"))
        XCTAssertTrue(source.contains("if let local, ticket.isWaiting {"),
                      "state handler must only be installed for a waiting ticket")
        let watchingSites = source.components(separatedBy: "watching: local").count - 1
        XCTAssertEqual(watchingSites, 3,
                       "HTTP, SOCKS and port-forward opens must all watch their local connection")
    }

    /// Channel flows must pass their liveness to the gate and cancel their
    /// queued ticket when the flow closes or the tunnel disconnects.
    func testChannelStreamsCancelTheirQueuedGateTicketWhenTheFlowCloses() throws {
        XCTAssertTrue(source.contains("self.openGated(.auxiliary, header, stillWanted: stillWanted) { done($0) }"),
                      "channelStreams must pass stillWanted into openGated")
        XCTAssertTrue(source.contains("open: { [weak self] op, stream, port, stillWanted, done in"),
                      "TunnelChannels.Open must receive stillWanted and return the ticket")

        let channels = read("TunnelChannels.swift")
        XCTAssertTrue(channels.contains("typealias Open = (GatewayOp, String?, Int?, @escaping () -> Bool,"))
        XCTAssertTrue(channels.contains("@escaping (Result<OpenedStream, GatewayError>) -> Void) -> OpenGateTicket?"))
        XCTAssertTrue(channels.contains("var openTicket: OpenGateTicket?"))
        XCTAssertTrue(channels.contains("func isLive() -> Bool {"))
        XCTAssertTrue(channels.contains("func setOpenTicket(_ ticket: OpenGateTicket?) {"))

        let close = try LoomSource.slice(channels, from: "func close() {", to: "func join(")
        let markClosed = try XCTUnwrap(close.range(of: "closed = true")).lowerBound
        let cancelTicket = try XCTUnwrap(close.range(of: "openTicket?.cancel()")).lowerBound
        let cancelLocal = try XCTUnwrap(close.range(of: "local.cancel()")).lowerBound
        XCTAssertLessThan(markClosed, cancelTicket, "the flow is marked closed before the ticket is cancelled")
        XCTAssertLessThan(cancelTicket, cancelLocal, "cancel the queued gate job before tearing down the sockets")

        let setTicket = try LoomSource.slice(channels, from: "func setOpenTicket(", to: "func close()")
        XCTAssertTrue(setTicket.contains("guard let ticket, ticket.isWaiting else { return }"))
        XCTAssertTrue(setTicket.contains("if closed {"))
        XCTAssertTrue(setTicket.contains("ticket.cancel()"))

        XCTAssertEqual(channels.components(separatedBy: "flow?.isLive() ?? false").count - 1, 2,
                       "both channel open sites pass a stillWanted closure")
        XCTAssertEqual(channels.components(separatedBy: "flow.setOpenTicket(ticket)").count - 1, 2,
                       "both channel open sites arm the flow with its ticket")
        XCTAssertTrue(channels.contains("local.stateUpdateHandler = { [weak self, weak flow] state in"))
    }

    func testANewControlHelloClosesTheStreamsOfOlderGenerations() {
        let lines = source.split(separator: "\n").map(String.init)
        guard let start = lines.firstIndex(where: { $0.contains("case .hello(let h)") }) else {
            return XCTFail("Tunnel no longer handles hello")
        }
        guard let end = lines[(start + 1)...].firstIndex(where: { $0.trimmingCharacters(in: .whitespaces).hasPrefix("case .") }) else {
            return XCTFail("cannot find the end of the hello case")
        }
        let body = lines[start..<end]
            .filter { !$0.trimmingCharacters(in: .whitespaces).hasPrefix("//") }
            .joined(separator: "\n")
        XCTAssertTrue(body.contains("splices.closeSuspect()"),
                      "a successful hello closes the streams that were suspect at the drop")
        XCTAssertFalse(body.contains("generation"),
                       "the close must not compare control generations: streams opened after the drop are new")
        XCTAssertFalse(body.contains("transport"),
                       "the close must not be limited to the tailcat transport")
    }

    /// listen(), listenForward() and the to-mac channel listener must all use
    /// the one noDelay helper; a bare NWParameters.tcp there turns Nagle back on.
    func testEveryLoopbackListenerUsesTheNoDelayParameters() {
        let channels = read("TunnelChannels.swift")
        for (name, text) in [("Tunnel.swift", source), ("TunnelChannels.swift", channels)] {
            XCTAssertFalse(text.contains("NWParameters.tcp"),
                           "\(name) must build loopback listeners through LoopbackListener")
        }
        let tunnelUses = source.components(separatedBy: "LoopbackListener.parameters(port:").count - 1
        let channelUses = channels.components(separatedBy: "LoopbackListener.parameters(port:").count - 1
        XCTAssertEqual(tunnelUses, 2, "the HTTP/SOCKS listener and the port-forward listener")
        XCTAssertEqual(channelUses, 1, "the to-mac channel listener")
    }

    /// Wake and a network that comes back start a new round; a foreground
    /// probe and a path that stayed satisfied only probe.
    func testWakeAndNetworkRecoveryAreTheOnlyNewRoundTriggers() {
        let lines = source.split(separator: "\n").map(String.init)
        guard let start = lines.firstIndex(where: { $0.contains("private func watchNetwork()") }),
              let end = lines[(start + 1)...].firstIndex(where: { $0 == "    }" }) else {
            return XCTFail("cannot find watchNetwork")
        }
        let watch = lines[start..<end].joined(separator: "\n")
        XCTAssertTrue(watch.contains("didWakeNotification"), "a wake must be observed")
        XCTAssertTrue(watch.contains("lastPathSatisfied == false"), "a wake before the network is back is deferred")
        XCTAssertTrue(watch.contains("probeNow(external: false)"),
                      "the tunnel wake only probes; the app monitor owns the round")
        XCTAssertTrue(watch.contains("probeNow(external: previous == false)"),
                      "satisfied → satisfied still probes; only false → true starts a round")

        guard let probeStart = lines.firstIndex(where: { $0.contains("public func probe()") }),
              let probeEnd = lines[(probeStart + 1)...].firstIndex(where: { $0 == "    }" }) else {
            return XCTFail("cannot find probe()")
        }
        let probe = lines[probeStart..<probeEnd].joined(separator: "\n")
        XCTAssertTrue(probe.contains("probeNow(external: false)"),
                      "the window foreground probe must not reset the budget")
    }

    /// The 30 s gate must count sleep, and a refused event must be redeemed
    /// once when it matures.
    func testTheExternalGateUsesAContinuousClockAndRedeemsBlockedEvents() {
        let cycle = read("ReconnectCycle.swift")
        XCTAssertTrue(cycle.contains("MonotonicClock.now()"),
                      "the external gate must use a clock that includes sleep")
        XCTAssertTrue(cycle.contains("ContinuousClock"))
        let code = cycle.split(separator: "\n")
            .filter { !$0.trimmingCharacters(in: .whitespaces).hasPrefix("//") }
            .joined(separator: "\n")
        XCTAssertFalse(code.contains("systemUptime"),
                       "systemUptime stops during sleep; a pre-sleep round would block the wake")
        XCTAssertTrue(cycle.contains("onOwedExternalRound"))
        let lines = cycle.split(separator: "\n").map(String.init)
        guard let start = lines.firstIndex(where: { $0.contains("public func restartAfterExternalEvent") }) else {
            return XCTFail("cannot find restartAfterExternalEvent")
        }
        let body = lines[start..<min(start + 16, lines.count)].joined(separator: "\n")
        XCTAssertTrue(body.contains("oweExternalRound"))
    }

    /// The control hello is the other recovery boundary: the notification and
    /// Mac capability streams must get a new round even if no wake happened.
    func testANewControlHelloRestartsTheDependentStreams() {
        let host = read(relative: "Sources/Loom/HostSession.swift")
        let lines = host.split(separator: "\n").map(String.init)
        guard let start = lines.firstIndex(where: { $0.contains("tunnel.onHello = {") }),
              let end = lines[(start + 1)...].firstIndex(where: { $0 == "        }" }) else {
            return XCTFail("cannot find the tunnel.onHello block")
        }
        let body = lines[start..<end].joined(separator: "\n")
        XCTAssertTrue(body.contains("restartStreamsAfterExternalEvent(linkRecovered: true)"),
                      "a new control hello must start a round for the stopped streams (D53)")
        XCTAssertTrue(body.contains("onLinkRecovered?()"),
                      "the app-level registration channel must hear about the new hello")
    }

    /// Wake/network events must reach the registration channel and every
    /// session, including hosts whose tunnel was torn down after exhaustion.
    func testWakeAndNetworkEventsReachRegistrationAndEverySession() {
        let center = read(relative: "Sources/Loom/HostSessionCenter.swift")
        XCTAssertTrue(center.contains("ExternalRecoveryMonitor("),
                      "the app must keep observing wake/network after a Tunnel is gone")
        let lines = center.split(separator: "\n").map(String.init)
        guard let start = lines.firstIndex(where: { $0.contains("private func externalRecoveryEvent()") }),
              let end = lines[(start + 1)...].firstIndex(where: { $0 == "    }" }) else {
            return XCTFail("cannot find HostSessionCenter.externalRecoveryEvent")
        }
        let body = lines[start..<end].joined(separator: "\n")
        XCTAssertTrue(body.contains("registration.externalRecoveryEvent()"))
        XCTAssertTrue(body.contains("session.externalRecoveryEvent()"))
    }

    /// The notification stream must not spend its budget while the tunnel link
    /// is still down (G3); the Mac capability bridge already had this guard.
    func testTheAttentionStreamHasTheSameLinkGuardAsMacCap() {
        let attention = read(relative: "Sources/Loom/AttentionHost.swift")
        XCTAssertTrue(attention.contains("private var linkAvailable = true"))
        XCTAssertTrue(attention.contains("func link(_ live: Bool)"))
        XCTAssertTrue(attention.contains("guard linkAvailable"), "no external restart while the link is down")
        XCTAssertTrue(attention.contains("recovery.needsRound"))
        let center = read(relative: "Sources/Loom/AttentionCenter.swift")
        XCTAssertTrue(center.contains("hosts[host]?.link(live)"))

        let bridge = read(relative: "Sources/Loom/MacCap/MacCapHostBridge.swift")
        XCTAssertTrue(bridge.contains("recovery.needsRound"))
    }

    /// A stopped AttentionHost must never resurrect on its invalidated
    /// URLSession or poison the host's shared HostStreamRecovery budget when
    /// probeLocal restarts streams between unbind and rebind, or when a
    /// wake/network event arrives while listen(_:) unwinds.
    func testStoppedAttentionHostCannotResurrectOrPoisonRecoveryBudget() throws {
        let attention = read(relative: "Sources/Loom/AttentionHost.swift")
        XCTAssertTrue(attention.contains("private var stopped = false"))

        let initBody = try LoomSource.slice(attention, from: "init(host: LoomHost", to: "private func restartAfterExternalEvent()")
        XCTAssertTrue(initBody.contains("return !self.stopped && self.linkAvailable && self.stream == nil"))

        let external = try LoomSource.slice(attention, from: "private func restartAfterExternalEvent()", to: "func link(_ live: Bool)")
        let stoppedGuard = try XCTUnwrap(external.range(of: "guard !stopped else { return }")).lowerBound
        let linkGuard = try XCTUnwrap(external.range(of: "guard linkAvailable")).lowerBound
        XCTAssertLessThan(stoppedGuard, linkGuard)

        let link = try LoomSource.slice(attention, from: "func link(_ live: Bool)", to: "func start()")
        XCTAssertTrue(link.contains("guard !stopped else { return }"))

        let start = try LoomSource.slice(attention, from: "    func start() {", to: "    func pause() {")
        XCTAssertTrue(start.contains("guard !stopped else { return }"))
        XCTAssertTrue(start.contains("guard linkAvailable, stream == nil else { return }"))

        let stop = try LoomSource.slice(attention, from: "    func stop() {", to: "    func refreshSnapshot()")
        for line in ["guard !stopped else { return }", "stopped = true", "linkAvailable = false",
                     "onChange = nil", "onSnapshot = nil",
                     "recovery.onExternalRestart = nil", "recovery.needsRound = { false }",
                     "pause()", "client.close()"] {
            XCTAssertTrue(stop.contains(line), line)
        }

        let refresh = try LoomSource.slice(attention, from: "func refreshSnapshot()", to: "private func startRefresh(")
        XCTAssertTrue(refresh.contains("guard !stopped, supported, stream != nil else { return }"))

        let startRefresh = try LoomSource.slice(attention, from: "private func startRefresh(", to: "private func listen(")
        XCTAssertTrue(startRefresh.contains("guard let self, !self.stopped, gen == self.generation else { return }"))
        XCTAssertTrue(startRefresh.contains("guard !self.stopped, gen == self.generation else { return }"))

        let listen = try LoomSource.slice(attention, from: "private func listen(_ gen: Int)", to: "private func reload(_ gen: Int)")
        XCTAssertTrue(listen.contains("guard !Task.isCancelled, !stopped, gen == generation else { return }"))
        XCTAssertTrue(listen.contains("guard let self, !self.stopped, gen == self.generation else { return }"))
        XCTAssertTrue(listen.contains("while !Task.isCancelled, !stopped, gen == generation"))
        XCTAssertTrue(listen.contains("guard !stopped, gen == generation else { return }"))
        let listenCatch = try LoomSource.slice(listen, from: "} catch {", to: "    }\n")
        XCTAssertTrue(listenCatch.contains("guard !Task.isCancelled, !stopped, gen == generation else { return }"))
        XCTAssertTrue(listenCatch.contains("guard let self, !self.stopped else { return }"))

        let reload = try LoomSource.slice(attention, from: "private func reload(_ gen: Int)", to: "private func changed()")
        XCTAssertEqual(reload.components(separatedBy: "guard !stopped, gen == generation else { throw CancellationError() }").count - 1, 2)

        let changedRange = try XCTUnwrap(attention.range(of: "private func changed()"))
        let changed = String(attention[changedRange.lowerBound...])
        XCTAssertTrue(changed.contains("guard !stopped else { return }"))
        XCTAssertTrue(changed.contains("guard let self, !self.stopped, gen == self.generation else { return }"))
        XCTAssertTrue(changed.contains("while !self.stopped, gen == self.generation, self.dirty"))
        XCTAssertTrue(changed.contains("if !Task.isCancelled, !self.stopped, gen == self.generation"))

        let session = read(relative: "Sources/Loom/HostSession.swift")
        let unbind = try LoomSource.slice(session, from: "private func unbindDependents(", to: "// MARK: Local monitor")
        XCTAssertTrue(unbind.contains("AttentionCenter.shared.disconnect(hostID)"))
        XCTAssertTrue(unbind.contains("MacCapCenter.shared.disconnect(hostID, forTermination: forTermination)"))
        XCTAssertFalse(unbind.contains("AttentionCenter.shared.link(hostID, live: false)"))
        XCTAssertFalse(unbind.contains("MacCapCenter.shared.link(hostID, live: false)"))
    }

    /// Mirrors AttentionHost's recovery handoff on @MainActor against the real
    /// HostStreamRecovery: (1) probeLocal's unbind -> restartStreams(linkRecovered: true)
    /// -> rebind sequence and any already-queued external restart never resurrect
    /// the stopped monitor or burn the replacement monitor's budget, and (2) an
    /// external wake/network event after stopTunnel does not consume the 30 s gate.
    @MainActor
    func testStoppedAttentionRecoveryDetachesBeforeExternalRestartAndPreservesGate() async {
        @MainActor
        final class FakeMonitor {
            let recovery: HostStreamRecovery
            private var stopped = false
            private var linkAvailable = true
            private var stream: Task<Void, Never>?
            private var generation = 0
            private var gate: CheckedContinuation<Void, Never>?
            private var suspended: CheckedContinuation<Void, Never>?
            var externalTasks: [Task<Void, Never>] = []
            var listenTasks: [Task<Void, Never>] = []
            var startCount = 0
            var snapshotCalls = 0
            var failedCalls = 0

            init(recovery: HostStreamRecovery) {
                self.recovery = recovery
                recovery.onExternalRestart = { [weak self] in
                    let task: Task<Void, Never> = Task { @MainActor in self?.restartAfterExternalEvent() }
                    self?.externalTasks.append(task)
                }
                recovery.needsRound = { [weak self] in
                    guard let self else { return false }
                    return !self.stopped && self.linkAvailable && self.stream == nil
                }
            }

            func restartAfterExternalEvent() {
                guard !stopped else { return }
                guard linkAvailable, stream == nil, !recovery.isExhausted else { return }
                start()
            }

            func start() {
                guard !stopped else { return }
                guard linkAvailable, stream == nil, !recovery.isExhausted else { return }
                startCount += 1
                recovery.pause()
                generation += 1
                let gen = generation
                let task: Task<Void, Never> = Task { [weak self] in await self?.listen(gen) }
                stream = task
                listenTasks.append(task)
            }

            func stop() {
                guard !stopped else { return }
                stopped = true
                linkAvailable = false
                recovery.onExternalRestart = nil
                recovery.needsRound = { false }
                generation += 1
                recovery.pause()
                stream?.cancel(); stream = nil
            }

            func waitUntilSuspended() async {
                if gate != nil { return }
                await withCheckedContinuation { (cont: CheckedContinuation<Void, Never>) in
                    suspended = cont
                }
            }

            func releaseUnwind() {
                gate?.resume()
                gate = nil
            }

            func drain() async {
                for task in externalTasks { await task.value }
                for task in listenTasks { await task.value }
            }

            private func listen(_ gen: Int) async {
                guard !Task.isCancelled, !stopped, gen == generation else { return }
                snapshotCalls += 1
                await withCheckedContinuation { (cont: CheckedContinuation<Void, Never>) in
                    gate = cont
                    suspended?.resume()
                    suspended = nil
                }
                guard !Task.isCancelled, !stopped, gen == generation else { return }
                failedCalls += 1
                _ = recovery.failed()
            }
        }

        // Scenario 1: probeLocal unbind -> restartStreams(linkRecovered: true) -> rebind
        let recovery = HostStreamRecovery()
        let old = FakeMonitor(recovery: recovery)
        old.start()
        // Wait until old's listen(_:) is suspended, retaining `old` strongly.
        await old.waitUntilSuspended()

        // Queue a pre-stop external restart task to verify the `!stopped` guard
        // even if a Task was already scheduled before stop() detached the hook.
        recovery.onExternalRestart?()
        old.stop()
        XCTAssertTrue(recovery.restartAfterExternalEvent(now: 100, linkRecovered: true))

        let replacement = FakeMonitor(recovery: recovery)
        replacement.start()
        // Idempotent second stop on the old monitor must not clobber replacement.
        old.stop()

        await replacement.waitUntilSuspended()
        old.releaseUnwind()
        await old.drain()

        XCTAssertEqual(old.startCount, 1, "stopped monitor must never resurrect")
        XCTAssertEqual(old.snapshotCalls, 1, "stopped monitor must never hit invalidated URLSession")
        XCTAssertEqual(old.failedCalls, 0, "unwinding stopped monitor must not call recovery.failed()")
        XCTAssertEqual(replacement.startCount, 1)
        XCTAssertFalse(recovery.isExhausted)
        XCTAssertEqual(recovery.failed().count, 1, "replacement keeps its full 3/3 failure budget")
        replacement.stop()
        replacement.releaseUnwind()
        await replacement.drain()

        // Scenario 2: stopTunnel -> wake/network recovery must not consume the 30 s gate
        let recovery2 = HostStreamRecovery()
        let old2 = FakeMonitor(recovery: recovery2)
        old2.start()
        await old2.waitUntilSuspended()
        old2.stop()

        XCTAssertFalse(recovery2.needsRound())
        XCTAssertFalse(recovery2.restartAfterExternalEvent(now: 200, linkRecovered: false))
        old2.releaseUnwind()
        await old2.drain()
        XCTAssertEqual(old2.startCount, 1)
        XCTAssertEqual(old2.failedCalls, 0)

        let replacement2 = FakeMonitor(recovery: recovery2)
        XCTAssertTrue(recovery2.needsRound())
        XCTAssertTrue(recovery2.restartAfterExternalEvent(now: 201, linkRecovered: false),
                      "stopped monitor must not have consumed the 30 s external-round gate")
        await replacement2.waitUntilSuspended()
        XCTAssertEqual(replacement2.startCount, 1)
        replacement2.stop()
        replacement2.releaseUnwind()
        await replacement2.drain()
    }

    /// The app-level monitor must use the shared policy: a wake without a
    /// network waits for the path, and a path that stayed satisfied probes.
    func testTheMonitorUsesTheExternalEventPolicy() {
        let monitor = read("ExternalRecoveryMonitor.swift")
        XCTAssertTrue(monitor.contains("ExternalEventPolicy"))
        XCTAssertTrue(monitor.contains("onPathChanged"))
        let center = read(relative: "Sources/Loom/HostSessionCenter.swift")
        XCTAssertTrue(center.contains("onPathChanged:"))
        XCTAssertTrue(center.contains("pathChangedEvent()"))
    }
}

// MARK: Round 6: H1/H2 wiring and diagnostics

extension TunnelWiringTests {
    private func body(_ source: String, from start: String, end: String) -> String? {
        let lines = source.split(separator: "\n").map(String.init)
        guard let first = lines.firstIndex(where: { $0.contains(start) }),
              let last = lines[(first + 1)...].firstIndex(where: { $0 == end }) else { return nil }
        return lines[first..<last].joined(separator: "\n")
    }

    /// H1: the probe failure must keep `upSince`, so a control that was healthy
    /// for more than 30 s still resets the budget like a heartbeat timeout.
    func testProbeFailureKeepsTheStableLinkEvidence() {
        guard let probe = body(source, from: "private func probeNow(external: Bool)", end: "    }") else {
            return XCTFail("cannot find probeNow")
        }
        XCTAssertTrue(probe.contains("externalArm.arm()"), "a wake while the control looks alive arms the event")
        XCTAssertFalse(probe.contains("upSince = nil"), "H1: a probe timeout must not erase the 30 s stable evidence")
    }

    /// H1/H2: the claim happens in controlDown, before recordFailure.
    func testAFailedProbeOrAttemptClaimsTheArmedEvent() {
        guard let down = body(source, from: "private func controlDown(_ error: GatewayError,", end: "    }") else {
            return XCTFail("cannot find controlDown")
        }
        let claim = down.range(of: "externalArm.claim(reconnectCycle)")?.lowerBound
        let record = down.range(of: "reconnectCycle.recordFailure()")?.lowerBound
        XCTAssertNotNil(claim, "the armed event must be claimed")
        XCTAssertNotNil(record)
        if let claim, let record { XCTAssertLessThan(claim, record, "claim before recordFailure") }
    }

    /// The hello and pong branches are Mac-only dispatch; their shared
    /// semantics live in `ExternalEventArm.healthy()` and are behavior-tested
    /// on Linux. These two checks make deleting either branch red.
    func testHelloAndPongEachClearTheArm() {
        guard let hello = body(source, from: "case .hello(let h):", end: "        case .ping(let id):"),
              let pong = body(source, from: "case .pong(let id):", end: "        case .open(let stream, let channel):") else {
            return XCTFail("cannot find the hello/pong cases")
        }
        XCTAssertTrue(hello.contains("externalArm.healthy()"), "hello must clear the arm")
        XCTAssertTrue(pong.contains("externalArm.healthy()"), "pong must clear the arm")
    }

    /// The AppKit session must forward the cycle's owed callback, use the
    /// LoomKit decisions and classify `.failed` before starting a round.
    func testTheAppSessionUsesTheLoomKitDecisions() {
        let host = read(relative: "Sources/Loom/HostSession.swift")
        XCTAssertTrue(host.contains("core.onOwedExternalRound ="),
                      "deleting this line would make the whole owed mechanism a no-op")
        XCTAssertTrue(host.contains("retryable: RecoveryFailure.isRetryable(error)"),
                      "only network/timeout failures may get an external round")
        XCTAssertTrue(host.contains("core.claimsPendingRound(pendingExternalRound)"),
                      "the pending event must be claimed by the failed pass")
        XCTAssertTrue(host.contains("core.externalRoundDecision(hasTunnel:"),
                      "the tunnel/in-flight decision lives in HostSessionCore")
        guard let forward = body(host, from: "private func forwardExternalRound()", end: "    }"),
              let claim = body(host, from: "private func claimPendingExternalRound()", end: "    }") else {
            return XCTFail("cannot find the session recovery methods")
        }
        XCTAssertTrue(forward.contains("decision.recordPending"), "R2: remember the event while a pass is in flight")
        XCTAssertTrue(forward.contains("case .forwardToTunnel"), "R2: still forward to a live tunnel")
        XCTAssertTrue(claim.contains("connectTask = nil"), "the old pass must end before the new round starts")
        guard let failure = body(host, from: "} catch is CancellationError {", end: "    }") else {
            return XCTFail("cannot find the runRemote failure path")
        }
        XCTAssertTrue(failure.contains("claimPendingExternalRound()"),
                      "the failed pass must claim the pending external event")
    }

    /// H4: at grace expiry the policy decides from the live path status; the
    /// behavior is tested on Linux, the monitor only forwards the status.
    func testTheWakeGraceForwardsTheLivePathToThePolicy() {
        let monitor = read("ExternalRecoveryMonitor.swift")
        XCTAssertTrue(monitor.contains("wakeGraceExpired"),
                      "the expiry path must ask the policy with the live currentPath")
        XCTAssertTrue(monitor.contains("currentPath.status == .satisfied"))
        XCTAssertTrue(monitor.contains("didWake"), "the real-machine checklist needs a didWake line")
    }

    /// Diagnostics: every recovery decision the real-machine checklist reads
    /// has a timestamped, cycle-labelled line and no per-second emission.
    func testRecoveryDiagnosticsAreTimestampedAndLabelled() {
        let cycle = read("ReconnectCycle.swift")
        XCTAssertTrue(cycle.contains("Argo 恢复[%@]: 门限拒绝"))
        XCTAssertTrue(cycle.contains("Argo 恢复[%@]: owed 兑现"))
        XCTAssertTrue(cycle.contains("MonotonicClock.now()"))
        XCTAssertTrue(cycle.contains("label: \"registration\"") == false, "the label is passed by the caller")
        let monitor = read("ExternalRecoveryMonitor.swift")
        XCTAssertTrue(monitor.contains("Argo 恢复: didWake"))
        XCTAssertTrue(monitor.contains("Argo 恢复: path="))
        XCTAssertTrue(monitor.contains("lastLoggedSatisfied"), "path updates must be deduplicated")
        XCTAssertTrue(source.contains("Argo 恢复[%@]: armed 认领"))
    }

    /// MAC-TUNNEL-02: data-plane splices and stream opens run on `dataQueue`,
    /// `StreamOpener` hops results back onto `callbackQueue`, `Splice` uses
    /// 256 KiB / 512 KiB pipelining for unfiltered streams only, and
    /// `TunnelChannels` decouples data I/O with lock-guarded counters/consent.
    func testDataPlaneDecouplingAndPipelinedSpliceWiring() {
        XCTAssertTrue(source.contains("private let dataQueue = DispatchQueue(label: \"loom.tunnel.data\""))
        XCTAssertTrue(source.contains("private let splices = SpliceRegistry()"))
        XCTAssertTrue(source.contains("StreamOpener.open(endpoint, header: header, queue: dataQueue, callbackQueue: queue)"))
        XCTAssertTrue(source.contains("Splice(local, remote, queue: dataQueue)"))
        XCTAssertTrue(source.contains("self.splices.activeSuspectGeneration"))
        XCTAssertTrue(source.contains("guard let removed = splice"))
        XCTAssertTrue(source.contains("TunnelChannels(queue: queue, dataQueue: dataQueue"))

        let conn = read("GatewayConnection.swift")
        XCTAssertTrue(conn.contains("callbackQueue: DispatchQueue? = nil"))
        XCTAssertTrue(conn.contains("queue.async { opener.start(timeout: timeout) }"))
        XCTAssertTrue(conn.contains("private static let chunkSize = 256 * 1024"))
        XCTAssertTrue(conn.contains("private static let maxInFlight = 512 * 1024"))
        XCTAssertTrue(conn.contains("if filterAtoB == nil && filterBtoA == nil"))

        let channels = read("TunnelChannels.swift")
        XCTAssertTrue(channels.contains("OSAllocatedUnfairLock"))
        XCTAssertTrue(channels.contains("consentLock"))
        XCTAssertTrue(channels.contains("local.start(queue: self.dataQueue)") && channels.contains("local.start(queue: dataQueue)"))
        XCTAssertTrue(channels.contains("let hadSplice = flow.splice != nil"))
    }

    func testControlQueueQoSMonotonicHeartbeatViabilityAndSocksTimeoutCleanup() throws {
        let hostSession = read("HostSession.swift")
        XCTAssertTrue(hostSession.contains("DispatchQueue(label: \"loom.host-session.\\(hostID.uuidString.lowercased())\", qos: .userInitiated)"))
        XCTAssertTrue(source.contains("DispatchQueue(label: \"loom.tunnel\", qos: .userInitiated)"))

        XCTAssertFalse(source.contains("public func upgrade("))
        XCTAssertTrue(source.contains("private var upSince: TimeInterval?"))
        XCTAssertTrue(source.contains("private var lastInbound: TimeInterval = MonotonicClock.now()"))
        let beat = try LoomSource.slice(source, from: "private func beat(_ g: Int)", to: "/// Closes the control stream")
        XCTAssertTrue(beat.contains("if MonotonicClock.now() - lastInbound > Self.deadAfter"))
        XCTAssertFalse(beat.contains("Date()"), "heartbeat timeout must use monotonic clock, not wall-clock Date")
        let down = try LoomSource.slice(source, from: "private func controlDown(", to: "private var needsExternalRound")
        XCTAssertTrue(down.contains("if let wasUp, MonotonicClock.now() - wasUp > 30"))
        XCTAssertFalse(down.contains("Date()"), "stable-link reset must use monotonic clock")

        let controlUp = try LoomSource.slice(source, from: "private func controlUp(", to: "private func readControl(")
        XCTAssertTrue(controlUp.contains("conn.viabilityUpdateHandler = { [weak self] viable in"))
        XCTAssertTrue(controlUp.contains("guard let self, !viable, g == self.generation, !self.stopped, self.control != nil else { return }"))
        XCTAssertTrue(controlUp.contains("self.probeNow(external: false)"))
        XCTAssertTrue(controlUp.contains("guard let self, let error, g == self.generation, !self.stopped, self.control != nil else { return }"))

        let send = try LoomSource.slice(source, from: "private func send(_ line: Data)", to: "private func sendPing()")
        XCTAssertTrue(send.contains("guard let self, let error, g == self.generation, !self.stopped, self.control != nil else { return }"))
        XCTAssertTrue(send.contains("self.controlDown(.network(describeEstablished(error)), cause: .networkError)"))

        let socks = try LoomSource.slice(source, from: "final class SocksHandshake:", to: "\n#endif")
        XCTAssertTrue(socks.contains("private var timeoutWork: DispatchWorkItem?"))
        XCTAssertTrue(socks.contains("DispatchWorkItem { [weak self] in self?.fail(Data()) }"))
        let doneCase = try LoomSource.slice(socks, from: "case .done(let request, let consumed):", to: "private func fail(")
        XCTAssertTrue(doneCase.contains("cancelTimeout()"))
        let failFn = try LoomSource.slice(socks, from: "private func fail(_ answer: Data)", to: "\n}")
        XCTAssertTrue(failFn.contains("cancelTimeout()"))
    }

    func testSpliceFinishDirectionWaitsForFinalMessageContentProcessed() throws {
        let conn = read("GatewayConnection.swift")
        let finish = try LoomSource.slice(conn, from: "private func finishDirection(", to: "func close()")
        let entryGuard = try XCTUnwrap(finish.range(of: "guard !closed else { return }")).lowerBound
        let sendCall = try XCTUnwrap(finish.range(of: "to.send(content: nil, contentContext: .finalMessage")).lowerBound
        let contentProcessed = try XCTUnwrap(finish.range(of: "completion: .contentProcessed { [self] error in")).lowerBound
        let decrement = try XCTUnwrap(finish.range(of: "open -= 1")).lowerBound
        let closeCall = try XCTUnwrap(finish.range(of: "if open == 0 { closeOnQueue() }")).lowerBound
        XCTAssertLessThan(entryGuard, sendCall)
        XCTAssertLessThan(sendCall, contentProcessed)
        XCTAssertLessThan(contentProcessed, decrement, "open decrement must wait for .finalMessage .contentProcessed")
        XCTAssertLessThan(decrement, closeCall)
        let callbackBody = String(finish[contentProcessed...])
        XCTAssertTrue(callbackBody.contains("guard !closed else { return }"))
    }

    func testWarmPoolFollowsPerformanceModeAndSupportsLiveUpdate() throws {
        let warmCfg = try LoomSource.slice(source, from: "private func warmPoolConfig(for mode: PerformanceMode)", to: "private var control:")
        XCTAssertTrue(source.contains("public static let warmStreams = 8"))
        XCTAssertTrue(warmCfg.contains("config.target = Self.warmStreams"))
        XCTAssertTrue(warmCfg.contains("config.maxAge = mode.warmPoolMaxAge"))
        XCTAssertTrue(warmCfg.contains("config.idleTarget = mode.warmPoolIdleTarget"))
        XCTAssertTrue(warmCfg.contains("config.idleAfter = mode.warmPoolIdleAfter"))
        XCTAssertTrue(source.contains("public func setPerformanceMode(_ mode: PerformanceMode)"))
        XCTAssertTrue(source.contains("self.forwardTable.idleTimeout = mode.portForwardIdleTimeout"))
        XCTAssertTrue(source.contains("self.warmPool.updateConfig(self.warmPoolConfig(for: mode))"))
    }

    func testEveryJoinCallForwardsOpenedRestBytes() throws {
        let forward = try LoomSource.slice(source, from: "private func acceptForward(", to: "private func closeForward(")
        XCTAssertTrue(forward.contains("self.join(local, opened.connection, toLocal: opened.rest,"),
                      "acceptForward must pass opened.rest so initial remote server bytes are never lost")
        let joinCalls = source.split(separator: "\n").map(String.init).filter { line in
            let trimmed = line.trimmingCharacters(in: .whitespaces)
            return !trimmed.hasPrefix("//") && trimmed.contains(".join(") && !trimmed.contains("private func join(")
        }
        XCTAssertEqual(joinCalls.count, 4, "expected 4 stream join sites in Tunnel.swift")
        for call in joinCalls {
            XCTAssertTrue(call.contains("toLocal:"), "every Tunnel.join call must forward toLocal bytes: \(call)")
        }
    }

    /// Transient control drops during `Tunnel.open` (e.g. `loomdToken`) must
    /// cancel tracked `pendingOpeners` immediately and report a retryable
    /// `GatewayError.network`, reserving `CancellationError` for caller task
    /// cancellation or an explicitly stopped/deallocated tunnel.
    func testTunnelOpenDistinguishesControlDropsFromCancellationAndCancelsInDropControl() throws {
        XCTAssertTrue(source.contains("private var pendingOpeners: [UUID: StreamOpener] = [:]"))

        let drop = try LoomSource.slice(source, from: "private func dropControl()", to: "/// `cause` is this side's name")
        let bumpGen = try XCTUnwrap(drop.range(of: "generation += 1")).lowerBound
        let drainOpeners = try XCTUnwrap(drop.range(of: "let openers = pendingOpeners")).lowerBound
        let clearOpeners = try XCTUnwrap(drop.range(of: "pendingOpeners = [:]")).lowerBound
        let cancelOpeners = try XCTUnwrap(drop.range(of: "for opener in openers.values { opener.cancel() }")).lowerBound
        XCTAssertLessThan(bumpGen, drainOpeners, "generation must advance before pendingOpeners are cancelled")
        XCTAssertLessThan(drainOpeners, clearOpeners)
        XCTAssertLessThan(clearOpeners, cancelOpeners)

        let openFn = try LoomSource.slice(source, from: "private func open(_ header: GatewayHeader", to: "private func openStream(")
        XCTAssertTrue(openFn.contains("var isCancelled: Bool"))
        XCTAssertTrue(openFn.contains("func clear()"))

        let preOpen = try LoomSource.slice(openFn, from: "queue.async {", to: "let opener = StreamOpener.open(")
        let preCancel = try XCTUnwrap(preOpen.range(of: "if box.isCancelled || Task.isCancelled")).lowerBound
        let preHalt = try XCTUnwrap(preOpen.range(of: "if let e = self.haltError")).lowerBound
        let preStopped = try XCTUnwrap(preOpen.range(of: "if self.stopped")).lowerBound
        let preTailcat = try XCTUnwrap(preOpen.range(of: "guard self.host.transport != .tailcat || self.control != nil, let endpoint = self.endpoint else")).lowerBound
        XCTAssertLessThan(preCancel, preHalt)
        XCTAssertLessThan(preHalt, preStopped)
        XCTAssertLessThan(preStopped, preTailcat)
        let tailcatGuard = String(preOpen[preTailcat...])
        XCTAssertTrue(tailcatGuard.contains("GatewayError.network("),
                      "Tailcat control == nil while !stopped must throw retryable GatewayError.network")
        XCTAssertFalse(tailcatGuard.contains("CancellationError()"),
                       "Tailcat control == nil must not throw CancellationError")

        let completion = try LoomSource.slice(openFn, from: "let opener = StreamOpener.open(", to: "if let opener {")
        let clearBox = try XCTUnwrap(completion.range(of: "box.clear()")).lowerBound
        let removePending = try XCTUnwrap(completion.range(of: "self?.pendingOpeners.removeValue(forKey: openID)")).lowerBound
        let checkBoxCancel = try XCTUnwrap(completion.range(of: "if box.isCancelled")).lowerBound
        let checkSelf = try XCTUnwrap(completion.range(of: "guard let self else")).lowerBound
        let checkHalt = try XCTUnwrap(completion.range(of: "if let e = self.haltError")).lowerBound
        let checkStopped = try XCTUnwrap(completion.range(of: "if self.stopped")).lowerBound
        let checkGen = try XCTUnwrap(completion.range(of: "guard g == self.generation else")).lowerBound
        let checkFatal = try XCTUnwrap(completion.range(of: "if case .failure(let e) = result, e.isFatal")).lowerBound
        XCTAssertLessThan(clearBox, checkBoxCancel)
        XCTAssertLessThan(removePending, checkBoxCancel)
        XCTAssertLessThan(checkBoxCancel, checkSelf)
        XCTAssertLessThan(checkSelf, checkHalt)
        XCTAssertLessThan(checkHalt, checkStopped)
        XCTAssertLessThan(checkStopped, checkGen)
        XCTAssertLessThan(checkGen, checkFatal)

        let genBranch = try LoomSource.slice(completion, from: "guard g == self.generation else", to: "if case .failure(let e) = result, e.isFatal")
        XCTAssertTrue(genBranch.contains("opened.connection.cancel()"))
        XCTAssertTrue(genBranch.contains("GatewayError.network("),
                      "generation mismatch while !stopped must throw retryable GatewayError.network")
        XCTAssertFalse(genBranch.contains("CancellationError()"),
                       "generation mismatch must not throw CancellationError")

        let register = try LoomSource.slice(openFn, from: "if let opener {", to: "} onCancel:")
        XCTAssertTrue(register.contains("self.pendingOpeners[openID] = opener"))
        XCTAssertTrue(register.contains("box.set(opener)"))
    }

    /// `HostSession.runRemote` may only swallow `CancellationError` when the
    /// session is stopped, superseded by a newer connect pass, or its task was
    /// actually cancelled; any unexpected `CancellationError` on an active pass
    /// must tear down the tunnel and transition `HostSessionCore` out of
    /// `.reconnecting`.
    func testRunRemoteOnlySwallowsCancellationWhenPassIsStoppedSupersededOrCancelled() throws {
        let host = read(relative: "Sources/Loom/HostSession.swift")
        let remote = try LoomSource.slice(host, from: "private func runRemote(seq: Int) async {", to: "private func runLocal(seq: Int) async {")
        let cancelCatch = try LoomSource.slice(remote, from: "} catch is CancellationError {", to: "} catch {")
        let activeGuard = try XCTUnwrap(cancelCatch.range(of: "guard !stopped, connectSeq == seq, !Task.isCancelled else { return }")).lowerBound
        let stopCall = try XCTUnwrap(cancelCatch.range(of: "stopTunnel()")).lowerBound
        XCTAssertLessThan(activeGuard, stopCall)
        XCTAssertTrue(cancelCatch.contains("GatewayError.network("))
        XCTAssertTrue(cancelCatch.contains("core.connectFailed("))
        XCTAssertTrue(cancelCatch.contains("retryable: RecoveryFailure.isRetryable(error)"))
        XCTAssertTrue(cancelCatch.contains("pushConnection()"))
        XCTAssertTrue(cancelCatch.contains("onStatus?("))
        XCTAssertTrue(cancelCatch.contains("claimPendingExternalRound()"))
    }

    /// Drives `HostSessionCore` through a control drop during `loomdToken()`:
    /// transitioning via `connectFailed(..., retryable: true)` moves the host
    /// out of `.reconnecting` so menu-bar actions and external wake/network
    /// recovery can start a fresh connect pass instead of stranding a zombie.
    @MainActor
    func testControlDropDuringTokenOpenTransitionsCoreOutOfReconnectingAndEnablesRecovery() {
        let id = UUID()
        let core = HostSessionCore(hostID: id, kind: .remote, name: "dev-box")

        XCTAssertTrue(core.beginConnect(manual: false))
        core.transportStarting(attempt: 1, max: 3)
        core.markLinkUp()
        XCTAssertNil(core.token)

        // Control stream drops while `loomdToken` is in flight (attempt 1/3).
        core.transportQueue.sync { _ = core.transportBudget.recordFailure() }
        core.transportExited(message: "网关关闭了控制连接", attempt: 1, max: 3)
        XCTAssertEqual(core.state, .reconnecting(attempt: 1, max: 3))

        // If `runRemote` left the tunnel alive, a later `hello` with `token == nil`
        // only flips `link = .live` while keeping `.reconnecting` and blocking new rounds.
        XCTAssertEqual(core.externalRoundDecision(hasTunnel: true, connectInFlight: false),
                       .init(recordPending: false, action: .forwardToTunnel))

        // With the fix, `Tunnel.open` throws retryable `GatewayError.network`
        // and `runRemote` tears down the tunnel and records `connectFailed`.
        let dropError = GatewayError.network("控制连接已断开，请重试")
        XCTAssertFalse(dropError is CancellationError)
        XCTAssertTrue(RecoveryFailure.isRetryable(dropError))

        core.connectFailed(reason: dropError.localizedDescription, pairingRequired: false,
                           retryable: RecoveryFailure.isRetryable(dropError))
        XCTAssertEqual(core.state, .failed(reason: dropError.localizedDescription))
        XCTAssertEqual(core.menuStatus, .failed(reason: dropError.localizedDescription))
        XCTAssertTrue(core.failedRetryable)
        XCTAssertTrue(core.canStartExternalRound)
        XCTAssertTrue(core.claimsPendingRound(true))
        XCTAssertEqual(core.externalRoundDecision(hasTunnel: false, connectInFlight: false),
                       .init(recordPending: false, action: .startRound))

        // If that control drop also exhausted the 3/3 automatic budget before
        // `onState(.exhausted)` arrived on @MainActor, `connectFailed` preserves
        // `.reconnectStopped` while still allowing an external recovery round.
        core.transportQueue.sync {
            _ = core.transportBudget.recordFailure()
            _ = core.transportBudget.recordFailure()
        }
        core.connectFailed(reason: dropError.localizedDescription, pairingRequired: false,
                           retryable: RecoveryFailure.isRetryable(dropError))
        XCTAssertEqual(core.state, .reconnectStopped(attempt: 3, max: 3))
        XCTAssertTrue(core.canStartExternalRound)
        XCTAssertEqual(core.externalRoundDecision(hasTunnel: false, connectInFlight: false),
                       .init(recordPending: false, action: .startRound))
    }

    /// Bug #3: listen(_:) failure must bump generation and cancel tracked
    /// snapshotRefresh so an in-flight refreshSnapshot() completion can never
    /// resurrect a dead or 3/3-exhausted AttentionHost as online = true.
    func testAttentionHostListenFailureBumpsGenerationCancelsRefreshAndGuardsReload() throws {
        let attention = read(relative: "Sources/Loom/AttentionHost.swift")
        XCTAssertTrue(attention.contains("private var snapshotRefresh: Task<Void, Never>?"))
        XCTAssertFalse(attention.contains("refreshing"))

        let pause = try LoomSource.slice(attention, from: "    func pause() {", to: "    func stop()")
        XCTAssertTrue(pause.contains("snapshotRefresh?.cancel(); snapshotRefresh = nil"), pause)

        let startRefresh = try LoomSource.slice(attention, from: "private func startRefresh(", to: "private func listen(")
        let storeIdx = try XCTUnwrap(startRefresh.range(of: "snapshotRefresh = Task")).lowerBound
        let secondGuardIdx = try XCTUnwrap(startRefresh.range(of: "guard !self.stopped, gen == self.generation else { return }")).lowerBound
        let clearIdx = try XCTUnwrap(startRefresh.range(of: "self.snapshotRefresh = nil")).lowerBound
        let recurseIdx = try XCTUnwrap(startRefresh.range(of: "if self.plan.refreshFinished() { self.startRefresh(gen) }")).lowerBound
        XCTAssertLessThan(storeIdx, secondGuardIdx)
        XCTAssertLessThan(secondGuardIdx, clearIdx, "stale generation must not clobber a newer generation's snapshotRefresh")
        XCTAssertLessThan(clearIdx, recurseIdx)

        let listen = try LoomSource.slice(attention, from: "private func listen(_ gen: Int)", to: "private func reload(_ gen: Int)")
        let pingBody = try LoomSource.slice(listen, from: "current.sendPing", to: "do {")
        XCTAssertTrue(pingBody.contains("guard self.socket === current, self.stream != nil else { return }"), pingBody)

        let listenCatch = try LoomSource.slice(listen, from: "} catch {", to: "    }\n")
        let genBumpIdx = try XCTUnwrap(listenCatch.range(of: "generation += 1")).lowerBound
        let cancelRefreshIdx = try XCTUnwrap(listenCatch.range(of: "snapshotRefresh?.cancel(); snapshotRefresh = nil")).lowerBound
        let failedIdx = try XCTUnwrap(listenCatch.range(of: "let failure = recovery.failed()")).lowerBound
        XCTAssertLessThan(genBumpIdx, failedIdx, "listen catch must increment generation before reporting failure")
        XCTAssertLessThan(cancelRefreshIdx, failedIdx, "listen catch must cancel snapshotRefresh before reporting failure")

        let reload = try LoomSource.slice(attention, from: "private func reload(_ gen: Int)", to: "private func changed()")
        XCTAssertEqual(reload.components(separatedBy: "guard stream != nil else { throw CancellationError() }").count - 1, 2,
                       "reload must verify stream != nil both before and after awaiting client.snapshot()")
        XCTAssertFalse(reload.contains("socket != nil"), "reload must not reject valid pre-listen refreshes before socket assignment")

        let changedRange = try XCTUnwrap(attention.range(of: "private func changed()"))
        let changed = String(attention[changedRange.lowerBound...])
        XCTAssertFalse(changed.contains("generation += 1"),
                       "changed() catch cancels socket to drive listen() catch; bumping generation there would strand retry")
    }

    @MainActor
    func testInFlightSnapshotAfterExhaustedFailureCannotResurrectOnline() async {
        @MainActor
        final class SimulatedAttentionHost {
            let recovery = HostStreamRecovery(queue: .main)
            var generation = 0
            var streamActive = false
            var online = false
            var status = "正在连接"
            var validatedCalls = 0
            private var snapshotRefresh: Task<Void, Never>?
            private var snapshotGate: CheckedContinuation<Void, Never>?
            private var snapshotEntered: CheckedContinuation<Void, Never>?

            func start() {
                generation += 1
                streamActive = true
            }

            func startRefresh() {
                let gen = generation
                snapshotRefresh?.cancel()
                snapshotRefresh = Task { [weak self] in
                    guard let self, gen == self.generation, self.streamActive else { return }
                    await withCheckedContinuation { (cont: CheckedContinuation<Void, Never>) in
                        self.snapshotGate = cont
                        self.snapshotEntered?.resume()
                        self.snapshotEntered = nil
                    }
                    guard !Task.isCancelled, gen == self.generation, self.streamActive else { return }
                    self.validatedCalls += 1
                    self.recovery.validated()
                    self.online = true
                    self.status = "已连接"
                    self.snapshotRefresh = nil
                }
            }

            func waitForSnapshotFlight() async {
                if snapshotGate != nil { return }
                await withCheckedContinuation { (cont: CheckedContinuation<Void, Never>) in
                    snapshotEntered = cont
                }
            }

            func failStream() {
                generation += 1
                streamActive = false
                snapshotRefresh?.cancel(); snapshotRefresh = nil
                let failure = recovery.failed()
                online = false
                status = failure.exhausted ? "已停止（3/3）" : "中断（\(failure.count)/3）"
            }

            func finishInFlightSnapshot() async {
                snapshotGate?.resume()
                snapshotGate = nil
                await Task.yield()
                await Task.yield()
            }
        }

        let host = SimulatedAttentionHost()
        // Burn failures 1 and 2, then start generation 3 with an in-flight snapshot.
        host.start(); host.failStream()
        host.start(); host.failStream()
        host.start()
        host.startRefresh()
        await host.waitForSnapshotFlight()

        // 3rd consecutive failure exhausts recovery and bumps generation.
        host.failStream()
        XCTAssertTrue(host.recovery.isExhausted)
        XCTAssertFalse(host.online)

        // When the in-flight snapshot finally resolves, it must not resurrect online or validate recovery.
        await host.finishInFlightSnapshot()
        XCTAssertFalse(host.online)
        XCTAssertEqual(host.validatedCalls, 0)
        XCTAssertEqual(host.status, "已停止（3/3）")
        XCTAssertTrue(host.recovery.isExhausted)
    }

    func testOnHelloGuardsInitialConnectAndRefreshesDaemonTokenBeforeOnline() throws {
        let host = read(relative: "Sources/Loom/HostSession.swift")
        let hello = try LoomSource.slice(host, from: "tunnel.onHello = {", to: "tunnel.onRTT = {")
        let lastHello = try XCTUnwrap(hello.range(of: "self.lastHello = hello")).lowerBound
        let linkUpProgress = try XCTUnwrap(hello.range(of: "self.progress.linkUp()")).lowerBound
        let tokenGuard = try XCTUnwrap(hello.range(of: "guard let token = self.core.token else { return }")).lowerBound
        let markLinkUp = try XCTUnwrap(hello.range(of: "self.core.markLinkUp()")).lowerBound
        let restartStreams = try XCTUnwrap(hello.range(of: "self.core.restartStreamsAfterExternalEvent(linkRecovered: true)")).lowerBound
        let onLinkRec = try XCTUnwrap(hello.range(of: "self.onLinkRecovered?()")).lowerBound
        let startBrowser = try XCTUnwrap(hello.range(of: "self.startBrowserHost()")).lowerBound
        let onHelloCb = try XCTUnwrap(hello.range(of: "self.onHello?(hello)")).lowerBound

        XCTAssertLessThan(lastHello, tokenGuard)
        XCTAssertLessThan(linkUpProgress, tokenGuard)
        XCTAssertLessThan(tokenGuard, markLinkUp, "initial connect without core.token must return before markLinkUp")
        XCTAssertLessThan(tokenGuard, restartStreams, "initial connect must not burn the 30 s stream recovery gate")
        XCTAssertLessThan(tokenGuard, onLinkRec)
        XCTAssertLessThan(tokenGuard, startBrowser)
        XCTAssertLessThan(tokenGuard, onHelloCb)

        let daemonBranch = try LoomSource.slice(hello, from: "if daemonChanged {", to: "} else {")
        let fetchToken = try XCTUnwrap(daemonBranch.range(of: "let fetchedToken = (try? await tunnel.loomdToken(timeout: 10)) ?? \"\"")).lowerBound
        let healthWait = try XCTUnwrap(daemonBranch.range(of: "let refreshed = fetchedToken.isEmpty ? nil : await Health.wait(port: port, token: fetchedToken, timeout: 10)")).lowerBound
        let healthGuard = try XCTUnwrap(daemonBranch.range(of: "guard let health = refreshed else {")).lowerBound
        let onlineCall = try XCTUnwrap(daemonBranch.range(of: "self.core.transportOnline(port: port, token: activeToken,")).lowerBound
        let bindDeps = try XCTUnwrap(daemonBranch.range(of: "self.bindRemoteDependents(port: port, token: activeToken, health: health, tunnel: tunnel)")).lowerBound

        XCTAssertLessThan(fetchToken, healthWait)
        XCTAssertLessThan(healthWait, healthGuard)
        XCTAssertLessThan(healthGuard, onlineCall)
        XCTAssertLessThan(onlineCall, bindDeps)
        XCTAssertEqual(
            daemonBranch.components(separatedBy: "self.tunnelEventSeq == eventSeq, self.core.token == token").count - 1,
            2,
            "daemonChanged must re-check eventSeq and token after both loomdToken and Health.wait"
        )

        let failedBranch = try LoomSource.slice(daemonBranch, from: "guard let health = refreshed else {", to: "activeToken = fetchedToken")
        XCTAssertTrue(failedBranch.contains("self.stopTunnel()"))
        XCTAssertTrue(failedBranch.contains("self.core.connectFailed(reason: reason, pairingRequired: false, retryable: true)"))
        XCTAssertTrue(failedBranch.contains("self.pushConnection()"))
        XCTAssertTrue(failedBranch.contains("self.onStatus?(reason, false, true)"))
        XCTAssertFalse(failedBranch.contains("transportOnline"))
        XCTAssertFalse(failedBranch.contains("markLinkUp"))

        XCTAssertTrue(hello.contains("self.domainCleanupConsumer().drain(port: self.localPort, token: activeToken)"))

        let remote = try LoomSource.slice(host, from: "private func runRemote(seq: Int) async {", to: "private func runLocal(seq: Int) async {")
        let remoteOnline = try XCTUnwrap(remote.range(of: "core.transportOnline(port: ports.0, token: token,")).lowerBound
        let remoteReset = try XCTUnwrap(remote.range(of: "if core.macRecovery.isExhausted || core.attentionRecovery.isExhausted { core.restartStreamsAfterExternalEvent(linkRecovered: true) }")).lowerBound
        let remoteLinkRec = try XCTUnwrap(remote.range(of: "onLinkRecovered?()")).lowerBound
        let remoteBind = try XCTUnwrap(remote.range(of: "bindRemoteDependents(port: ports.0, token: token, health: health, tunnel: tunnel)")).lowerBound
        XCTAssertLessThan(remoteOnline, remoteReset)
        XCTAssertLessThan(remoteReset, remoteBind)
        XCTAssertLessThan(remoteOnline, remoteLinkRec)
    }

    @MainActor
    func testInitialConnectPreservesStreamGateWhileExhaustedRecoveryResetsAndHealthFailureFailsCore() {
        let core = HostSessionCore(hostID: UUID(), kind: .remote, name: "remote-box")
        XCTAssertTrue(core.beginConnect(manual: false))
        XCTAssertNil(core.token, "initial connect starts with nil token")

        // When neither stream is exhausted on clean initial connect, skipping
        // restartStreamsAfterExternalEvent preserves the 30 s external-recovery gate.
        XCTAssertFalse(core.macRecovery.isExhausted)
        XCTAssertFalse(core.attentionRecovery.isExhausted)
        core.transportOnline(port: 18080, token: "tok-1", capabilities: ["agents.attention"])
        XCTAssertEqual(core.state, .online)
        XCTAssertEqual(core.token, "tok-1")

        // Exhaust macRecovery, then simulate a subsequent non-manual connect pass succeeding.
        for _ in 0..<3 { _ = core.macRecovery.failed() }
        XCTAssertTrue(core.macRecovery.isExhausted)
        XCTAssertTrue(core.beginConnect(manual: false))
        core.transportOnline(port: 18080, token: "tok-2", capabilities: ["agents.attention"])
        if core.macRecovery.isExhausted || core.attentionRecovery.isExhausted {
            core.restartStreamsAfterExternalEvent(linkRecovered: true)
        }
        XCTAssertFalse(core.macRecovery.isExhausted, "exhausted stream must recover on successful connect")

        // Simulate daemonChanged reconnect where refreshed Health.wait returns nil:
        // connectFailed transitions out of online and allows external recovery.
        core.transportExited(message: "eof", attempt: 1, max: 3)
        XCTAssertEqual(core.token, "tok-2")
        core.connectFailed(reason: "远程守护进程重启后健康检查未通过，请稍后重连", pairingRequired: false, retryable: true)
        XCTAssertEqual(core.state, .failed(reason: "远程守护进程重启后健康检查未通过，请稍后重连"))
        XCTAssertNil(core.token)
        XCTAssertTrue(core.canStartExternalRound)
    }
}
