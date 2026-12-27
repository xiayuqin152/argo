import Dispatch
import Foundation
#if canImport(FoundationNetworking)
import FoundationNetworking
#endif
#if canImport(Darwin)
import Darwin
#elseif canImport(Glibc)
import Glibc
#endif
import XCTest
@testable import LoomKit

final class Stage51LoomKitMemoryTests: XCTestCase {

    // MARK: - 1. Connection.swift (LoopbackCancelBox / Health.fetchLoopback)

    func testLoopbackCancelBoxFinishBreaksRetainCycleAndCancelsTimeout() {
        weak var weakBox: LoopbackCancelBox?
        var timeoutItem: DispatchWorkItem?

        do {
            let box = LoopbackCancelBox()
            weakBox = box
            let request = URLRequest(url: URL(string: "http://127.0.0.1:1/api/health")!)
            let task = Health.session.dataTask(with: request) { _, _, _ in }
            let work = DispatchWorkItem { [weak box] in
                box?.cancelTask()
            }
            timeoutItem = work
            box.install(task: task, timeout: work)
            box.finish()
            XCTAssertTrue(work.isCancelled, "finish() must cancel the armed timeout work item")
        }

        // `timeoutItem` remains alive (simulating GCD's asyncAfter timer queue),
        // yet `LoopbackCancelBox` must have deallocated immediately.
        XCTAssertNotNil(timeoutItem)
        XCTAssertNil(weakBox, "LoopbackCancelBox must not be retained by timeoutWork after finish()")
    }

    func testLoopbackCancelBoxInstallAfterFinishCancelsTimeoutImmediately() {
        weak var weakBox: LoopbackCancelBox?
        let work = DispatchWorkItem {}
        do {
            let box = LoopbackCancelBox()
            weakBox = box
            box.finish()
            let request = URLRequest(url: URL(string: "http://127.0.0.1:1/api/health")!)
            let task = Health.session.dataTask(with: request) { _, _, _ in }
            box.install(task: task, timeout: work)
            XCTAssertTrue(work.isCancelled, "installing after finish() must cancel the timeout work item")
        }
        XCTAssertNil(weakBox)
    }

    func testHealthFetchLoopbackUsesWeakCancelBoxAndCallsFinish() async throws {
        let src = try LoomSource.read("Connection.swift", target: "LoomKit")
        let fn = try LoomSource.slice(src, from: "static func fetchLoopback", to: "private static func describe")
        XCTAssertTrue(fn.contains("DispatchWorkItem { [weak cancelBox] in"), fn)
        XCTAssertTrue(fn.contains("cancelBox?.cancelTask()"), fn)
        XCTAssertTrue(fn.contains("cancelBox.finish()"), fn)

        // Probe a port with no listener and a long 30s timeout; must fail fast without waiting for timeout.
        let unusedPort = Ports.pick(excluding: [])
        let request = URLRequest(url: URL(string: "http://127.0.0.1:\(unusedPort)/api/health")!)
        let started = Date()
        let result = await Health.fetchLoopback(
            request: request,
            timeout: 30,
            timeoutFailure: Health.Failure(reason: "timeout"),
            mapError: { Health.Failure(reason: $0?.localizedDescription ?? "err") }
        )
        let elapsed = Date().timeIntervalSince(started)
        if case .success = result {
            XCTFail("expected connection failure on unused loopback port \(unusedPort)")
        }
        XCTAssertLessThan(elapsed, 5.0, "fetchLoopback should complete promptly on refusal without waiting for 30s timeout")
    }

    // MARK: - 2. DoctorGateway.swift

    func testDoctorGatewayClearsBoxesAndReaderRetainsOnCompletion() throws {
        let src = try LoomSource.read("DoctorGateway.swift", target: "LoomKit")

        let getFn = try LoomSource.slice(src, from: "private static func get(", to: "private static func burst(")
        XCTAssertTrue(getFn.contains("func clear()"), "ReaderBox must define clear()")
        XCTAssertTrue(getFn.contains("reader = nil"), getFn)
        XCTAssertTrue(getFn.contains("box.clear()"), "get() must call box.clear() on completion")

        let burstFn = try LoomSource.slice(src, from: "private static func burst(", to: "private static func open(")
        XCTAssertTrue(burstFn.contains("func clear()"), "BurstBox must define clear()")
        XCTAssertTrue(burstFn.contains("openers = []"), burstFn)
        let pendingZero = try XCTUnwrap(burstFn.range(of: "if pending == 0 {")).lowerBound
        let burstClear = try XCTUnwrap(burstFn.range(of: "box.clear()")).lowerBound
        XCTAssertLessThan(pendingZero, burstClear, "BurstBox must call box.clear() when pending reaches 0")

        let openFn = try LoomSource.slice(src, from: "private static func open(", to: "private final class DoctorResponseReader")
        XCTAssertTrue(openFn.contains("func clear()"), "OpenerBox must define clear()")
        XCTAssertTrue(openFn.contains("box.clear()"), "open() must call box.clear() on completion")

        let reader = try LoomSource.slice(src, from: "private final class DoctorResponseReader", to: "#endif")
        XCTAssertTrue(reader.contains("DispatchWorkItem { [weak self] in"), "timeout work item must capture [weak self]")
        XCTAssertTrue(reader.contains("let payload = data"), "receive() must move payload out of data buffer")
        XCTAssertTrue(reader.contains("data = Data()"), "data buffer must be cleared on finish")
        let finishFn = try LoomSource.slice(reader, from: "private func finish(", to: "\n}")
        XCTAssertTrue(finishFn.contains("data = Data()"), "finish() must release buffered data on both success and failure")
        XCTAssertTrue(finishFn.contains("let completion = self.completion"), finishFn)
        XCTAssertTrue(finishFn.contains("self.completion = nil"), "finish() must clear completion to break retain cycles")
    }

    // MARK: - 3. WebSocketRegistrationTransport.swift

    @MainActor
    func testWebSocketRegistrationTransportDisablesCacheAndCookiesAndClearsPendingOnStop() async {
        let unusedPort = Ports.pick(excluding: [])
        let transport = WebSocketRegistrationTransport(port: unusedPort, token: "test-token")
        transport.start()
        let config = transport.activeSessionConfiguration
        XCTAssertNotNil(config)
        XCTAssertNil(config?.urlCache, "ephemeral registration session must not allocate a URLCache")
        XCTAssertNil(config?.httpCookieStorage, "ephemeral registration session must not allocate cookie storage")
        XCTAssertEqual(config?.httpShouldSetCookies, false)
        XCTAssertEqual(config?.requestCachePolicy, .reloadIgnoringLocalCacheData)

        // First send enters `sending = true`, subsequent sends accumulate in `pending`.
        transport.send("{\"type\":\"first\"}")
        transport.send("{\"type\":\"second\"}")
        transport.send("{\"type\":\"third\"}")
        XCTAssertGreaterThanOrEqual(transport.pendingCount, 2)

        transport.stop()
        XCTAssertEqual(transport.pendingCount, 0, "stop() must release all queued messages")

        transport.send("{\"type\":\"after-stop\"}")
        XCTAssertEqual(transport.pendingCount, 0)
    }

    @MainActor
    func testWebSocketRegistrationTransportClearsPendingOnFinish() async {
        let unusedPort = Ports.pick(excluding: [])
        let closed = expectation(description: "transport finishes on refused loopback port")
        let transport = WebSocketRegistrationTransport(port: unusedPort, token: "test-token")
        transport.onClose = { (_: String?) in
            closed.fulfill()
        }
        transport.start()
        transport.send("{\"type\":\"one\"}")
        transport.send("{\"type\":\"two\"}")
        transport.send("{\"type\":\"three\"}")

        await fulfillment(of: [closed], timeout: 5)
        XCTAssertEqual(transport.pendingCount, 0, "finish() must release all queued messages")
    }

    // MARK: - 4a. OpenGate.swift

    func testOpenGateHeadIndexBufferCompactsAndReleasesPoppedClosuresImmediately() {
        final class Token {}

        let gate = OpenGate(limit: 1, maxWaiting: 256)
        var activeRelease: (() -> Void)?
        var startedOrder: [Int] = []

        gate.submit(priority: .page, start: { release in
            activeRelease = release
            startedOrder.append(0)
        }, cancelled: { XCTFail("initial job must not cancel") })

        weak var firstQueuedToken: Token?
        for i in 1...100 {
            let token = Token()
            if i == 1 { firstQueuedToken = token }
            gate.submit(priority: .page, start: { release in
                _ = token
                activeRelease = release
                startedOrder.append(i)
            }, cancelled: { XCTFail("job \(i) must not cancel") })
        }

        XCTAssertEqual(gate.waitingCount, 100)
        XCTAssertNotNil(firstQueuedToken)

        // Pop the first queued job and finish it before reaching the compaction threshold (64).
        activeRelease?() // starts job 1
        XCTAssertEqual(startedOrder, [0, 1])
        XCTAssertEqual(gate.pageHeadIndex, 1)
        activeRelease?() // finishes job 1, starts job 2
        XCTAssertNil(firstQueuedToken, "popped slot must nil its closure immediately without waiting for compaction")

        // Advance to exactly 64 pops while items remain; compaction resets head to 0.
        for _ in 2..<64 {
            activeRelease?()
        }
        XCTAssertEqual(gate.pageHeadIndex, 0, "buffer should compact when head >= 64 and head * 2 >= storage.count")
        XCTAssertEqual(gate.waitingCount, 36)

        // Drain the rest and confirm strict FIFO order and zero backing storage when empty.
        while gate.waitingCount > 0 {
            activeRelease?()
        }
        activeRelease?()
        XCTAssertEqual(startedOrder, Array(0...100))
        XCTAssertEqual(gate.runningCount, 0)
        XCTAssertEqual(gate.waitingCount, 0)
        XCTAssertEqual(gate.pageBackingCount, 0, "emptied queue must release backing array storage")
    }

    func testOpenGateMaxWaitingCapDefaultsTo256PerQueueClass() {
        XCTAssertEqual(OpenGate.defaultMaxWaiting, 256)
        let gate = OpenGate(limit: 2, auxiliaryLimit: 1)

        // Occupy both running slots (1 auxiliary + 1 page).
        gate.submit(priority: .auxiliary, start: { _ in }, cancelled: { XCTFail("running aux must not cancel") })
        gate.submit(priority: .page, start: { _ in }, cancelled: { XCTFail("running page must not cancel") })
        XCTAssertEqual(gate.runningCount, 2)
        XCTAssertEqual(gate.runningAuxiliaryCount, 1)

        var cancelledPages = 0
        for _ in 0..<260 {
            gate.submit(priority: .page, start: { _ in XCTFail("should not run while full") }, cancelled: {
                cancelledPages += 1
            })
        }
        var cancelledAux = 0
        for _ in 0..<260 {
            gate.submit(priority: .auxiliary, start: { _ in XCTFail("should not run while full") }, cancelled: {
                cancelledAux += 1
            })
        }

        XCTAssertEqual(cancelledPages, 4, "excess page jobs beyond 256 must call cancelled() immediately")
        XCTAssertEqual(cancelledAux, 4, "excess auxiliary jobs beyond 256 must call cancelled() immediately")
        XCTAssertEqual(gate.waitingCount, 512, "each priority class holds up to 256 waiting jobs independently")

        // Also test maxWaiting == 0 (immediate execution when a slot is free, immediate cancel when full).
        let zeroCap = OpenGate(limit: 1, maxWaiting: 0)
        var ran = false
        var overflowCancelled = false
        zeroCap.submit(priority: .page, start: { _ in ran = true }, cancelled: { XCTFail("free slot must run") })
        zeroCap.submit(priority: .page, start: { _ in XCTFail("must not run when full") }, cancelled: { overflowCancelled = true })
        XCTAssertTrue(ran)
        XCTAssertTrue(overflowCancelled)
        XCTAssertEqual(zeroCap.waitingCount, 0)
    }

    // MARK: - 4b. ChannelStatsPump / Tunnel / TunnelChannels

    func testChannelStatsPumpPausesTimerWhenIdleAndResumesOnActivity() {
        final class DeliveryRecorder: @unchecked Sendable {
            private let lock = NSLock()
            private var items: [[MacCapChannelStats]] = []
            func append(_ stats: [MacCapChannelStats]) -> Int {
                lock.lock(); defer { lock.unlock() }
                items.append(stats)
                return items.count
            }
            func snapshot() -> [[MacCapChannelStats]] {
                lock.lock(); defer { lock.unlock() }
                return items
            }
        }

        let data = DispatchQueue(label: "stage51.pump.data")
        let destination = DispatchQueue(label: "stage51.pump.destination")
        var active = false
        var current: [MacCapChannelStats] = []
        var computeCalls = 0
        let deliveries = DeliveryRecorder()

        let firstEmpty = expectation(description: "initial empty snapshot delivered")
        let resumedLive = expectation(description: "live snapshot delivered after resume")
        let drainedEmpty = expectation(description: "empty snapshot delivered after close")

        let pump = ChannelStatsPump(
            queue: data,
            interval: 0.015,
            destination: destination,
            hasActivity: { active }
        ) {
            computeCalls += 1
            return current
        }
        pump.deliver = { stats in
            let count = deliveries.append(stats)
            if count == 1 { firstEmpty.fulfill() }
            if count == 2 { resumedLive.fulfill() }
            if count == 3 { drainedEmpty.fulfill() }
        }

        data.sync { pump.start() }
        wait(for: [firstEmpty], timeout: 1)
        data.sync {
            XCTAssertFalse(pump.isRunning, "timer must pause after delivering empty snapshot when idle")
        }

        let callsAfterPause = data.sync { computeCalls }
        Thread.sleep(forTimeInterval: 0.08)
        let callsAfterSleep = data.sync { computeCalls }
        XCTAssertEqual(callsAfterSleep, callsAfterPause, "paused pump must not wake up while idle")

        // Activity arrives: resumeIfNeeded restarts the timer and delivers live stats.
        let live = [MacCapChannelStats(name: "dev", state: "ready", conns: 1, bytesIn: 42, bytesOut: 99)]
        data.sync {
            active = true
            current = live
            pump.resumeIfNeeded()
            XCTAssertTrue(pump.isRunning, "resumeIfNeeded() must restart paused timer")
        }
        wait(for: [resumedLive], timeout: 1)
        XCTAssertEqual(deliveries.snapshot()[1], live)

        // All channels/flows close: next tick delivers [] and pauses timer again.
        data.sync {
            active = false
            current = []
        }
        wait(for: [drainedEmpty], timeout: 1)
        data.sync {
            XCTAssertFalse(pump.isRunning, "timer must pause again after empty snapshot following channel close")
            pump.stop()
        }
        XCTAssertEqual(deliveries.snapshot()[2], [])
    }

    func testChannelStatsPumpPublishWhenIdlePausesTimerImmediately() {
        let data = DispatchQueue(label: "stage51.pump.publish.data")
        let destination = DispatchQueue(label: "stage51.pump.publish.destination")
        let delivered = expectation(description: "empty snapshot published")
        let pump = ChannelStatsPump(
            queue: data,
            interval: 2.0,
            destination: destination,
            hasActivity: { false }
        ) { [] }
        pump.deliver = { stats in
            XCTAssertTrue(stats.isEmpty)
            delivered.fulfill()
        }

        data.sync {
            pump.start()
            XCTAssertTrue(pump.isRunning)
            pump.publish()
            XCTAssertFalse(pump.isRunning, "publish() of empty idle snapshot must pause repeating timer immediately")
        }
        wait(for: [delivered], timeout: 1)
        data.sync { pump.stop() }
    }

    func testTunnelOpenStreamPendingOpenersAndStatsPumpGatingWiring() throws {
        let tunnel = try LoomSource.read("Tunnel.swift", target: "LoomKit")
        let openStream = try LoomSource.slice(tunnel, from: "private func openStream(", to: "private func join(")
        XCTAssertTrue(openStream.contains("let openID = UUID()"), openStream)
        XCTAssertTrue(openStream.contains("self?.pendingOpeners.removeValue(forKey: openID)"), openStream)
        XCTAssertTrue(openStream.contains("pendingOpeners[openID] = opener"), openStream)

        let observe = try LoomSource.slice(tunnel, from: "public func observeChannelStats(", to: "public func publishChannelStats()")
        XCTAssertTrue(observe.contains("hasActivity:"), observe)
        XCTAssertTrue(observe.contains("channelStreams.hasActivity"), observe)

        let channelsInit = try LoomSource.slice(tunnel, from: "private lazy var channelStreams =", to: "private var pathMonitor:")
        XCTAssertTrue(channelsInit.contains("onActivity:"), channelsInit)
        XCTAssertTrue(channelsInit.contains("statsPump?.resumeIfNeeded()"), channelsInit)

        let channels = try LoomSource.read("TunnelChannels.swift", target: "LoomKit")
        XCTAssertTrue(channels.contains("var hasActivity: Bool { !entries.isEmpty || !flows.isEmpty }"), channels)
        let setTarget = try LoomSource.slice(channels, from: "func setTarget(", to: "func open(")
        XCTAssertTrue(setTarget.contains("onActivity?()"), setTarget)
        let trackFn = try LoomSource.slice(channels, from: "private func track(", to: "func reverse(")
        XCTAssertTrue(trackFn.contains("onActivity?()"), trackFn)
    }

    // MARK: - 4c. GatewayConnection.swift (Splice half-close + error handling)

    func testSpliceFinishDirectionHandlesErrorAndHalfCloseTimeoutWiring() throws {
        let conn = try LoomSource.read("GatewayConnection.swift", target: "LoomKit")
        let splice = try LoomSource.slice(conn, from: "final class Splice:", to: "public enum GatewayPairing")
        XCTAssertTrue(splice.contains("static let halfCloseTimeout: TimeInterval = 30"), splice)
        XCTAssertTrue(splice.contains("private var halfCloseWork: DispatchWorkItem?"), splice)
        XCTAssertTrue(splice.contains("private var lastActivity: TimeInterval = MonotonicClock.now()"), splice)

        let pRead = try LoomSource.slice(splice, from: "private func pipelinedRead(", to: "private func pipelinedSend(")
        XCTAssertTrue(pRead.contains("lastActivity = MonotonicClock.now()"), pRead)
        let pSend = try LoomSource.slice(splice, from: "private func pipelinedSend(", to: "private func send(")
        XCTAssertTrue(pSend.contains("lastActivity = MonotonicClock.now()"), pSend)
        let sendFn = try LoomSource.slice(splice, from: "private func send(", to: "private func pump(")
        XCTAssertTrue(sendFn.contains("lastActivity = MonotonicClock.now()"), sendFn)
        let pumpFn = try LoomSource.slice(splice, from: "private func pump(", to: "private func filteredSend(")
        XCTAssertTrue(pumpFn.contains("lastActivity = MonotonicClock.now()"), pumpFn)

        let finish = try LoomSource.slice(splice, from: "private func finishDirection(", to: "func close()")
        XCTAssertTrue(finish.contains("completion: .contentProcessed { [self] error in"), finish)
        XCTAssertTrue(finish.contains("if error != nil {"), finish)
        XCTAssertTrue(finish.contains("else if open == 1 { armHalfCloseTimeout() }"), finish)

        let arm = try LoomSource.slice(splice, from: "private func armHalfCloseTimeout(", to: "private func closeOnQueue()")
        XCTAssertTrue(arm.contains("DispatchWorkItem { [weak self] in"), arm)
        XCTAssertTrue(arm.contains("self.halfCloseWork = nil"), arm)
        XCTAssertTrue(arm.contains("let idle = MonotonicClock.now() - self.lastActivity"), arm)
        XCTAssertTrue(arm.contains("if idle >= Self.halfCloseTimeout {"), arm)
        XCTAssertTrue(arm.contains("self.closeOnQueue()"), arm)
        XCTAssertTrue(arm.contains("self.armHalfCloseTimeout(after: Self.halfCloseTimeout - idle)"), arm)
        XCTAssertTrue(arm.contains("queue.asyncAfter(deadline: .now() + delay, execute: work)"), arm)

        let close = try LoomSource.slice(splice, from: "private func closeOnQueue()", to: "\n}")
        XCTAssertTrue(close.contains("halfCloseWork?.cancel()"), close)
        XCTAssertTrue(close.contains("halfCloseWork = nil"), close)
    }

    // MARK: - 5. BrowserDarkMode.swift (BrowserDarkFetchCache)

    func testBrowserDarkFetchCachePublicPruneExpiredAndRemoveAll() {
        var cache = BrowserDarkFetchCache<String>(ttl: 100, maxEntries: 8, maxBytes: 1000)
        cache.store("old", value: "v1", byteCount: 40, now: 10)  // expires at 110
        cache.store("fresh", value: "v2", byteCount: 60, now: 50) // expires at 150
        XCTAssertEqual(cache.count, 2)
        XCTAssertEqual(cache.totalBytes, 100)

        cache.pruneExpired(now: 110)
        XCTAssertEqual(cache.count, 1)
        XCTAssertEqual(cache.totalBytes, 60)
        XCTAssertNil(cache.get("old", now: 110))
        XCTAssertEqual(cache.get("fresh", now: 110), "v2")

        cache.pruneExpired(now: 150)
        XCTAssertEqual(cache.count, 0)
        XCTAssertEqual(cache.totalBytes, 0)

        cache.store("kept", value: "v3", byteCount: 25, now: 200)
        XCTAssertEqual(cache.count, 1)
        XCTAssertEqual(cache.totalBytes, 25)
        cache.removeAll()
        XCTAssertEqual(cache.count, 0)
        XCTAssertEqual(cache.totalBytes, 0)
    }

    // MARK: - 6. ScreenCapture.swift & LocalRuntime.swift

    func testScreenCaptureTaskCancellationTerminatesChildAndRemovesTempDir() async throws {
        let fm = FileManager.default
        let base = fm.temporaryDirectory.appendingPathComponent("argo-stage51-shot-\(UUID().uuidString)", isDirectory: true)
        try fm.createDirectory(at: base, withIntermediateDirectories: true)
        defer { try? fm.removeItem(at: base) }

        let pidFile = base.appendingPathComponent("child.pid")
        let tool = base.appendingPathComponent("fake-screencapture.sh")
        try """
        #!/bin/sh
        echo $$ > '\(pidFile.path)'
        exec sleep 30
        """.write(to: tool, atomically: true, encoding: .utf8)
        try fm.setAttributes([.posixPermissions: 0o755], ofItemAtPath: tool.path)

        let started = Date()
        let task = Task {
            await ScreenCapture.run(tool: tool, directory: base)
        }

        // Wait until the child has started and written its PID.
        var childPID: pid_t = 0
        let waitDeadline = Date().addingTimeInterval(3)
        while Date() < waitDeadline, childPID <= 1 {
            if let text = try? String(contentsOf: pidFile, encoding: .utf8),
               let parsed = Int32(text.trimmingCharacters(in: .whitespacesAndNewlines)),
               parsed > 1 {
                childPID = pid_t(parsed)
                break
            }
            try await Task.sleep(nanoseconds: 20_000_000)
        }
        XCTAssertGreaterThan(childPID, 1, "fake screencapture child should have launched")

        task.cancel()
        let outcome = await task.value
        XCTAssertEqual(outcome, .cancelled)
        XCTAssertLessThan(Date().timeIntervalSince(started), 3.0, "cancellation must not wait for 30s child sleep")

        // Confirm child actually exited.
        let exitDeadline = Date().addingTimeInterval(2)
        var gone = false
        while Date() < exitDeadline {
            if kill(childPID, 0) != 0 {
                gone = true
                break
            }
            try await Task.sleep(nanoseconds: 20_000_000)
        }
        if !gone { _ = kill(childPID, SIGKILL) }
        XCTAssertTrue(gone, "cancelling ScreenCapture.run must terminate the child process")

        let leftovers = try fm.contentsOfDirectory(atPath: base.path).filter { $0.hasPrefix("argo-shot-") }
        XCTAssertEqual(leftovers, [], "temporary argo-shot directory must be removed after cancellation")
    }

    func testScreenCaptureAlreadyCancelledTaskDoesNotSpawnOrLeaveDir() async throws {
        let fm = FileManager.default
        let base = fm.temporaryDirectory.appendingPathComponent("argo-stage51-precancel-\(UUID().uuidString)", isDirectory: true)
        try fm.createDirectory(at: base, withIntermediateDirectories: true)
        defer { try? fm.removeItem(at: base) }

        let marker = base.appendingPathComponent("ran.marker")
        let tool = base.appendingPathComponent("fake-screencapture.sh")
        try """
        #!/bin/sh
        : > '\(marker.path)'
        """.write(to: tool, atomically: true, encoding: .utf8)
        try fm.setAttributes([.posixPermissions: 0o755], ofItemAtPath: tool.path)

        let task = Task {
            try? await Task.sleep(nanoseconds: 20_000_000)
            return await ScreenCapture.run(tool: tool, directory: base)
        }
        task.cancel()
        let outcome = await task.value
        XCTAssertEqual(outcome, .cancelled)
        XCTAssertFalse(fm.fileExists(atPath: marker.path), "pre-cancelled task must not launch child process")
        let leftovers = try fm.contentsOfDirectory(atPath: base.path).filter { $0.hasPrefix("argo-shot-") }
        XCTAssertEqual(leftovers, [])
    }

    func testLocalRuntimeProcessGroupPolicyIsolatesProbesButNeverDaemonizedServe() {
        let argo = URL(fileURLWithPath: "/usr/local/bin/argo")
        let zsh = URL(fileURLWithPath: "/bin/zsh")

        XCTAssertTrue(LocalRuntimeProcessGroupPolicy.shouldIsolateProcessGroup(
            executable: zsh, arguments: ["-ilc", "printf '%s' \"$PATH\""]))
        XCTAssertTrue(LocalRuntimeProcessGroupPolicy.shouldIsolateProcessGroup(
            executable: argo, arguments: ["status", "--json"]))
        XCTAssertTrue(LocalRuntimeProcessGroupPolicy.shouldIsolateProcessGroup(
            executable: argo, arguments: ["version", "--json"]))
        XCTAssertTrue(LocalRuntimeProcessGroupPolicy.shouldIsolateProcessGroup(
            executable: argo, arguments: ["install", "--link", "/tmp/argo", "--json"]))
        XCTAssertTrue(LocalRuntimeProcessGroupPolicy.shouldIsolateProcessGroup(
            executable: argo, arguments: ["stop", "--if-local", "51000", "123", "start"]))

        XCTAssertFalse(LocalRuntimeProcessGroupPolicy.shouldIsolateProcessGroup(
            executable: argo, arguments: ["serve", "--local", "--daemon", "--port", "51000", "--link", "/tmp/argo"]),
            "daemonized serve --daemon must never be isolated/group-killed")
        XCTAssertFalse(LocalRuntimeProcessGroupPolicy.shouldIsolateProcessGroup(
            executable: argo, arguments: ["serve", "--local"]))
        XCTAssertFalse(LocalRuntimeProcessGroupPolicy.shouldIsolateProcessGroup(
            executable: argo, arguments: ["--config", "/tmp/c", "serve", "--daemon"]))
    }

    func testDarwinLocalCommandRunnerProcessGroupIsolationWiring() throws {
        let src = try LoomSource.read("LocalRuntime.swift", target: "LoomKit")
        let darwin = try LoomSource.slice(src, from: "public final class DarwinLocalCommandRunner:", to: "public struct DarwinLocalFileHasher:")
        XCTAssertTrue(darwin.contains("LocalRuntimeProcessGroupPolicy.shouldIsolateProcessGroup("), darwin)
        XCTAssertTrue(darwin.contains("POSIX_SPAWN_SETPGROUP"), darwin)
        XCTAssertTrue(darwin.contains("posix_spawnattr_setpgroup(&attr, 0)"), darwin)
        XCTAssertTrue(darwin.contains("isolated && getpgid(pid) == pid && pid != getpgrp()"), darwin)
        XCTAssertTrue(darwin.contains("groupOwned ? -pid : pid"), darwin)
        XCTAssertFalse(darwin.contains("Process()"), "DarwinLocalCommandRunner must keep a single posix_spawn process start site")

        let spawn = try LoomSource.slice(darwin, from: "private func spawnProcessLocked(", to: "private func handleSpawnedExit(")
        XCTAssertTrue(spawn.contains("if isolateProcessGroup {"), spawn)
        XCTAssertTrue(spawn.contains("source.setEventHandler { [weak self] in self?.handleSpawnedExit(fromExitEvent: true) }"), spawn)
        XCTAssertTrue(spawn.contains("ioQueue.async { [weak self] in self?.handleSpawnedExit(fromExitEvent: false) }"), spawn)

        let handleExit = try LoomSource.slice(darwin, from: "private func handleSpawnedExit(fromExitEvent: Bool)", to: "private static func decodeWaitStatus(")
        XCTAssertTrue(handleExit.contains("if fromExitEvent {"), handleExit)
        XCTAssertTrue(handleExit.contains("sourceToCancel = procSource"), handleExit)
        XCTAssertTrue(handleExit.contains("procSource = nil"), handleExit)
        XCTAssertTrue(handleExit.contains("fromExitEvent && (got == 0 || (got < 0 && errno == EINTR))"), handleExit)
        XCTAssertTrue(handleExit.contains("ioQueue.asyncAfter(deadline: .now() + .milliseconds(5))"), handleExit)
        XCTAssertTrue(handleExit.contains("self?.handleSpawnedExit(fromExitEvent: true)"), handleExit)
        XCTAssertTrue(handleExit.contains("sourceToCancel?.cancel()"), handleExit)
    }

    // MARK: - 7. OpenInAppService.swift

    func testOpenInAppServiceRunRestoresErrorPipeWithDeferDisarmAndCancellableWait() throws {
        let src = try LoomSource.read("OpenInAppService.swift")
        let run = try LoomSource.slice(src, from: "static func run(_ plan: OpenInAppLaunch)", to: "static func openApplication(")
        XCTAssertTrue(run.contains("try Task.checkCancellation()"), run)
        XCTAssertTrue(run.contains("let errorPipe = Pipe()"), run)
        XCTAssertTrue(run.contains("let errors = ErrorCollector()"), run)
        XCTAssertTrue(run.contains("if launched && process.isRunning {"), run)
        XCTAssertTrue(run.contains("if handle.availableData.isEmpty {"), run)
        XCTAssertTrue(run.contains("errorPipe.fileHandleForReading.readabilityHandler = nil"), run)
        XCTAssertTrue(run.contains("while process.isRunning && Date() < deadline && !Task.isCancelled"), run)
        XCTAssertFalse(run.contains("Darwin.open"), "OpenInAppService.run must not create unlinked temporary stderr files")
        XCTAssertTrue(src.contains("private final class ErrorCollector:"), "ErrorCollector must be restored")
    }
}
