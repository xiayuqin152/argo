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
}
