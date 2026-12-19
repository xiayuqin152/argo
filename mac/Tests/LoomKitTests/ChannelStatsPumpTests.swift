import Dispatch
import Foundation
import XCTest
@testable import LoomKit

final class ChannelStatsPumpTests: XCTestCase {
    private func stats(_ name: String = "web") -> [MacCapChannelStats] {
        [MacCapChannelStats(name: name, state: "ready", conns: 1, bytesIn: 2, bytesOut: 3)]
    }

    func testTheSnapshotIsComputedOnTheDataQueueAndDeliveredElsewhere() {
        let data = DispatchQueue(label: "pump.data")
        let destination = DispatchQueue(label: "pump.destination")
        let dataKey = DispatchSpecificKey<String>()
        let destinationKey = DispatchSpecificKey<String>()
        data.setSpecific(key: dataKey, value: "data")
        destination.setSpecific(key: destinationKey, value: "destination")

        let delivered = expectation(description: "stats delivered")
        var computedOnData = false
        var deliveredOnDestination = false
        var computedOnDestination = false
        let pump = ChannelStatsPump(queue: data, interval: 0.02, destination: destination) {
            computedOnData = DispatchQueue.getSpecific(key: dataKey) == "data"
            computedOnDestination = DispatchQueue.getSpecific(key: destinationKey) == "destination"
            return self.stats()
        }
        pump.deliver = { stats in
            XCTAssertEqual(stats.first?.name, "web")
            deliveredOnDestination = DispatchQueue.getSpecific(key: destinationKey) == "destination"
            delivered.fulfill()
        }

        data.sync { pump.start() }
        wait(for: [delivered], timeout: 2)
        data.sync { pump.stop() }

        XCTAssertTrue(computedOnData, "the snapshot must be built on the tunnel queue")
        XCTAssertFalse(computedOnDestination)
        XCTAssertTrue(deliveredOnDestination, "the UI queue only receives the value")
    }

    func testPublishDeliversAsynchronouslyWithoutBlockingTheDataQueue() {
        let data = DispatchQueue(label: "pump.publish.data")
        let destination = DispatchQueue(label: "pump.publish.destination")
        let gate = DispatchSemaphore(value: 0)
        let destinationBlocked = expectation(description: "destination occupied")
        destination.async {
            destinationBlocked.fulfill()
            gate.wait()
        }
        wait(for: [destinationBlocked], timeout: 2)

        let delivered = expectation(description: "published")
        var deliveredAlready = false
        let pump = ChannelStatsPump(queue: data, destination: destination) { self.stats("one") }
        pump.deliver = { _ in deliveredAlready = true; delivered.fulfill() }
        data.sync { pump.publish() }
        XCTAssertFalse(deliveredAlready, "delivery is queued, not done inline")
        gate.signal()
        wait(for: [delivered], timeout: 2)
    }

    func testStopStopsDelivering() {
        let data = DispatchQueue(label: "pump.stop.data")
        let destination = DispatchQueue(label: "pump.stop.destination")
        let delivered = expectation(description: "no delivery after stop")
        delivered.isInverted = true
        let pump = ChannelStatsPump(queue: data, interval: 0.01, destination: destination) { self.stats() }
        pump.deliver = { _ in delivered.fulfill() }
        data.sync { pump.start(); pump.stop() }
        wait(for: [delivered], timeout: 0.2)
    }

    func testUnchangedPeriodicTicksDoNotRedeliverUntilStatsChange() {
        let data = DispatchQueue(label: "pump.dedupe.data")
        let destination = DispatchQueue(label: "pump.dedupe.destination")
        var current: [MacCapChannelStats] = []
        var deliveries: [[MacCapChannelStats]] = []
        let first = expectation(description: "initial empty stats delivered once")
        let changed = expectation(description: "changed non-empty stats delivered")

        let pump = ChannelStatsPump(queue: data, interval: 0.015, destination: destination) { current }
        pump.deliver = { stats in
            deliveries.append(stats)
            if deliveries.count == 1 { first.fulfill() }
            if deliveries.count == 2 { changed.fulfill() }
        }

        data.sync { pump.start() }
        wait(for: [first], timeout: 1)
        // Let multiple periodic ticks run with unchanged [] stats.
        Thread.sleep(forTimeInterval: 0.08)
        destination.sync {}
        XCTAssertEqual(deliveries.count, 1, "unchanged periodic ticks must not wake destination again")

        data.sync { current = self.stats("ssh") }
        wait(for: [changed], timeout: 1)
        data.sync { pump.stop() }
        XCTAssertEqual(deliveries.count, 2)
        XCTAssertEqual(deliveries[1].first?.name, "ssh")
    }

    func testResetAndPublishRedeliverUnchangedIdleChannelAcrossReconnect() {
        let data = DispatchQueue(label: "pump.reconnect.data")
        let destination = DispatchQueue(label: "pump.reconnect.destination")
        let idleAdb = [MacCapChannelStats(name: "adb", state: "ready", conns: 0, bytesIn: 0, bytesOut: 0)]
        var current: [MacCapChannelStats] = idleAdb
        var deliveries: [[MacCapChannelStats]] = []
        let initial = expectation(description: "initial idle stats delivered")
        let publishedAfterRestore = expectation(description: "restored idle stats delivered via publish()")
        let redeliveredAfterReset = expectation(description: "unchanged idle stats redelivered on tick after reset()")

        let pump = ChannelStatsPump(queue: data, interval: 0.015, destination: destination) { current }
        pump.deliver = { stats in
            deliveries.append(stats)
            if deliveries.count == 1 { initial.fulfill() }
            if deliveries.count == 2 { publishedAfterRestore.fulfill() }
            if deliveries.count == 3 { redeliveredAfterReset.fulfill() }
        }

        data.sync { pump.start() }
        wait(for: [initial], timeout: 1)

        // Rapid disconnect + reconnect + channel restore within one tick interval:
        // live stats return to the exact same idle snapshot (0 conns, 0 bytes).
        data.sync {
            current = []
            pump.reset()
            current = idleAdb
            pump.publish()
        }
        wait(for: [publishedAfterRestore], timeout: 1)
        XCTAssertEqual(deliveries[1], idleAdb)

        // Steady-state periodic ticks must stay deduplicated after publish().
        Thread.sleep(forTimeInterval: 0.06)
        destination.sync {}
        XCTAssertEqual(deliveries.count, 2, "steady-state ticks must stay deduplicated after publish()")

        // reset() alone also forces the next periodic tick to redeliver even if stats match.
        data.sync { pump.reset() }
        wait(for: [redeliveredAfterReset], timeout: 1)
        XCTAssertEqual(deliveries[2], idleAdb)

        Thread.sleep(forTimeInterval: 0.06)
        destination.sync {}
        data.sync { pump.stop() }
        XCTAssertEqual(deliveries.count, 3, "periodic ticks stay deduplicated after reset redelivery")
    }

    func testReattachingDeliverResetsDeduplicationWithoutRestartingTimer() {
        let data = DispatchQueue(label: "pump.reattach.data")
        let destination = DispatchQueue(label: "pump.reattach.destination")
        let idle = [MacCapChannelStats(name: "to-mac", state: "ready", conns: 0, bytesIn: 0, bytesOut: 0)]
        let firstObserverHit = expectation(description: "first observer gets initial stats")
        let secondObserverHit = expectation(description: "reattached observer gets unchanged stats")
        var secondDeliveries: [[MacCapChannelStats]] = []

        let pump = ChannelStatsPump(queue: data, interval: 0.015, destination: destination) { idle }
        pump.deliver = { _ in firstObserverHit.fulfill() }

        data.sync { pump.start() }
        wait(for: [firstObserverHit], timeout: 1)

        data.sync {
            // Re-attaching a callback on an already running pump must clear lastDelivered.
            pump.deliver = { stats in
                secondDeliveries.append(stats)
                if secondDeliveries.count == 1 { secondObserverHit.fulfill() }
            }
            pump.start()
        }
        wait(for: [secondObserverHit], timeout: 1)
        Thread.sleep(forTimeInterval: 0.06)
        destination.sync {}
        data.sync { pump.stop() }
        XCTAssertEqual(secondDeliveries, [idle], "reattached observer receives snapshot once, then deduplicates")
    }

    func testPublishWithoutDeliverClearsLastDelivered() {
        let data = DispatchQueue(label: "pump.nodeliver.data")
        let destination = DispatchQueue(label: "pump.nodeliver.destination")
        let idle = [MacCapChannelStats(name: "usbmux", state: "ready", conns: 0, bytesIn: 0, bytesOut: 0)]
        let first = expectation(description: "first delivery")
        let resumed = expectation(description: "resumed delivery")
        var resumedCount = 0

        let pump = ChannelStatsPump(queue: data, interval: 0.015, destination: destination) { idle }
        pump.deliver = { _ in first.fulfill() }
        data.sync { pump.start() }
        wait(for: [first], timeout: 1)

        data.sync {
            pump.deliver = nil
            pump.publish()
            pump.deliver = { _ in
                resumedCount += 1
                if resumedCount == 1 { resumed.fulfill() }
            }
        }
        wait(for: [resumed], timeout: 1)
        data.sync { pump.stop() }
        XCTAssertEqual(resumedCount, 1)
    }

    func testReconnectStatsPublishWiringAcrossTunnelAndBridge() throws {
        let proto = try LoomSource.read("MacCap/MacCapChannels.swift", target: "LoomKit")
        let transportProto = try LoomSource.slice(proto, from: "public protocol MacCapChannelTransport:", to: "public extension MacCapChannelTransport")
        XCTAssertTrue(transportProto.contains("func publishChannelStats()"), transportProto)
        let transportExt = try LoomSource.slice(proto, from: "public extension MacCapChannelTransport", to: "/// Per-host saved intent.")
        XCTAssertTrue(transportExt.contains("func publishChannelStats() {}"), transportExt)

        let tunnel = try LoomSource.read("Tunnel.swift", target: "LoomKit")
        let observe = try LoomSource.slice(tunnel, from: "public func observeChannelStats(", to: "public func publishChannelStats()")
        let resetIdx = try XCTUnwrap(observe.range(of: "pump.reset()")).lowerBound
        let startIdx = try XCTUnwrap(observe.range(of: "pump.start()")).lowerBound
        XCTAssertLessThan(resetIdx, startIdx, "observeChannelStats must reset deduplication before start()")

        let publish = try LoomSource.slice(tunnel, from: "public func publishChannelStats()", to: "public func setPairRecordAuthorizer(")
        XCTAssertTrue(publish.contains("queue.async"), "publishChannelStats must dispatch asynchronously on Tunnel.queue")
        XCTAssertFalse(publish.contains("queue.sync"), "publishChannelStats must never block @MainActor with queue.sync")
        XCTAssertTrue(publish.contains("self.statsPump?.publish()"), publish)

        let closeAll = try LoomSource.slice(tunnel, from: "public func closeChannels()", to: "/// The hello of the live control stream")
        XCTAssertTrue(closeAll.contains("statsPump?.reset()"), closeAll)

        let bridge = try LoomSource.read("MacCap/MacCapHostBridge.swift")
        let start = try LoomSource.slice(bridge, from: "    func start() {", to: "    private func pushChannelStats(")
        let obsIdx = try XCTUnwrap(start.range(of: "transport.observeChannelStats")).lowerBound
        let connIdx = try XCTUnwrap(start.range(of: "connect()")).lowerBound
        XCTAssertLessThan(obsIdx, connIdx, "start() must attach stats observer before initial connect() publishes")

        let connect = try LoomSource.slice(bridge, from: "private func connect()", to: "private func ping(")
        let clearIdx = try XCTUnwrap(connect.range(of: "self.lastSentStats = nil")).lowerBound
        let pubIdx = try XCTUnwrap(connect.range(of: "transport.publishChannelStats()")).lowerBound
        XCTAssertLessThan(clearIdx, pubIdx, "connect() must clear lastSentStats before triggering fresh live stats publish")
        XCTAssertFalse(connect.contains("pushChannelStats("), "connect() must never replay cached pre-disconnect stats")

        let channelsInit = try LoomSource.slice(bridge, from: "private lazy var channels =", to: "private let session:")
        XCTAssertTrue(channelsInit.contains("if action == \"channel.open\", error == nil"), channelsInit)
        XCTAssertTrue(channelsInit.contains("self.transport.publishChannelStats()"), channelsInit)
        XCTAssertTrue(channelsInit.contains("onRestoreErrorsChange:"), channelsInit)
        XCTAssertTrue(channelsInit.contains("self.sendMergedChannelStats()"), channelsInit)

        let mergePush = try LoomSource.slice(bridge, from: "    private func pushChannelStats(", to: "    func stop(")
        XCTAssertTrue(mergePush.contains("MacCapChannelStats.merge(transport: lastTransportStats, restoreErrors: channels.restoreErrors)"), mergePush)
    }

    func testMergedChannelStatsReportsPreflightErrorsDeduplicatesAndCapsAt32() {
        // Empty transport + preflight restore errors emits state: "error" with lastError, sorted deterministically.
        let emptyMerged = MacCapChannelStats.merge(
            transport: [],
            restoreErrors: [
                "usbmux": "Mac 的 /var/run/usbmuxd 不可用",
                "hdc": "Mac 的 hdc server 未监听 127.0.0.1:8710，请先在 Mac 启动服务",
                "blank": "",
            ]
        )
        XCTAssertEqual(emptyMerged, [
            MacCapChannelStats(name: "hdc", state: "error", conns: 0, bytesIn: 0, bytesOut: 0,
                               lastError: "Mac 的 hdc server 未监听 127.0.0.1:8710，请先在 Mac 启动服务"),
            MacCapChannelStats(name: "usbmux", state: "error", conns: 0, bytesIn: 0, bytesOut: 0,
                               lastError: "Mac 的 /var/run/usbmuxd 不可用"),
        ])

        // Live transport stats win on name collision and output is deterministically sorted by name.
        let liveWeb = MacCapChannelStats(name: "web", state: "ready", conns: 2, bytesIn: 100, bytesOut: 200)
        let liveAdb = MacCapChannelStats(name: "adb", state: "opening", conns: 0, bytesIn: 0, bytesOut: 0)
        let merged = MacCapChannelStats.merge(
            transport: [liveWeb, liveAdb],
            restoreErrors: ["adb": "stale preflight", "hdc": "hdc down"]
        )
        XCTAssertEqual(merged, [
            liveAdb,
            MacCapChannelStats(name: "hdc", state: "error", conns: 0, bytesIn: 0, bytesOut: 0, lastError: "hdc down"),
            liveWeb,
        ])

        // Cap at loomd's 32-entry limit; live transport entries are prioritized over restoreErrors.
        let live30 = (0..<30).map { i in
            MacCapChannelStats(name: String(format: "live-%02d", i), state: "ready", conns: 0, bytesIn: 0, bytesOut: 0)
        }
        var extraErrors: [String: String] = [:]
        for i in 0..<10 { extraErrors[String(format: "err-%02d", i)] = "preflight \(i)" }
        let capped = MacCapChannelStats.merge(transport: live30, restoreErrors: extraErrors)
        XCTAssertEqual(capped.count, MacCapChannelStats.maxChannels)
        XCTAssertEqual(capped.filter { $0.state == "ready" }.count, 30)
        XCTAssertEqual(capped.filter { $0.state == "error" }.count, 2)
        XCTAssertEqual(capped.map(\.name), capped.map(\.name).sorted())
    }

    func testRestoreTerminalErrorPolicyFiltersTransientCancelledAndNarrowedFailures() {
        // Immediate non-retryable preflight/refusal errors record at elapsed == 0.
        for code: MacCapCode in [.denied, .notFound, .usage] {
            XCTAssertTrue(MacCapChannelRestorePolicy.shouldRecordTerminalError(
                error: MacCapError(code, "terminal"),
                elapsed: 0,
                isTaskCancelled: false,
                revisionMatches: true,
                channelCancelled: false,
                stillSaved: true,
                canRestore: true,
                alreadyActive: false
            ), "code \(code) should immediately publish terminal error")
        }

        // Transient errors stay restoring while retry budget remains, then record once exhausted.
        for code: MacCapCode in [.failed, .timeout, .unavailable] {
            XCTAssertFalse(MacCapChannelRestorePolicy.shouldRecordTerminalError(
                error: MacCapError(code, "transient"),
                elapsed: 10,
                isTaskCancelled: false,
                revisionMatches: true,
                channelCancelled: false,
                stillSaved: true,
                canRestore: true,
                alreadyActive: false
            ))
            XCTAssertTrue(MacCapChannelRestorePolicy.shouldRecordTerminalError(
                error: MacCapError(code, "exhausted"),
                elapsed: 35,
                isTaskCancelled: false,
                revisionMatches: true,
                channelCancelled: false,
                stillSaved: true,
                canRestore: true,
                alreadyActive: false
            ))
        }

        // Aborted, cancelled, suspended, closed, policy-narrowed, or already-active channels never publish error.
        let terminal = MacCapError(.notFound, "missing")
        XCTAssertFalse(MacCapChannelRestorePolicy.shouldRecordTerminalError(
            error: MacCapError(.aborted, "aborted"), elapsed: 0, isTaskCancelled: false, revisionMatches: true,
            channelCancelled: false, stillSaved: true, canRestore: true, alreadyActive: false))
        XCTAssertFalse(MacCapChannelRestorePolicy.shouldRecordTerminalError(
            error: terminal, elapsed: 0, isTaskCancelled: true, revisionMatches: true,
            channelCancelled: false, stillSaved: true, canRestore: true, alreadyActive: false))
        XCTAssertFalse(MacCapChannelRestorePolicy.shouldRecordTerminalError(
            error: terminal, elapsed: 0, isTaskCancelled: false, revisionMatches: false,
            channelCancelled: false, stillSaved: true, canRestore: true, alreadyActive: false))
        XCTAssertFalse(MacCapChannelRestorePolicy.shouldRecordTerminalError(
            error: terminal, elapsed: 0, isTaskCancelled: false, revisionMatches: true,
            channelCancelled: true, stillSaved: true, canRestore: true, alreadyActive: false))
        XCTAssertFalse(MacCapChannelRestorePolicy.shouldRecordTerminalError(
            error: terminal, elapsed: 0, isTaskCancelled: false, revisionMatches: true,
            channelCancelled: false, stillSaved: false, canRestore: true, alreadyActive: false))
        XCTAssertFalse(MacCapChannelRestorePolicy.shouldRecordTerminalError(
            error: terminal, elapsed: 0, isTaskCancelled: false, revisionMatches: true,
            channelCancelled: false, stillSaved: true, canRestore: false, alreadyActive: false))
        XCTAssertFalse(MacCapChannelRestorePolicy.shouldRecordTerminalError(
            error: terminal, elapsed: 0, isTaskCancelled: false, revisionMatches: true,
            channelCancelled: false, stillSaved: true, canRestore: true, alreadyActive: true))
    }
}
