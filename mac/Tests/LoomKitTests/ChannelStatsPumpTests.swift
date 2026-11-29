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
        let delivered = expectation(description: "published")
        var deliveredAlready = false
        let pump = ChannelStatsPump(queue: data, destination: destination) { self.stats("one") }
        pump.deliver = { _ in deliveredAlready = true; delivered.fulfill() }
        data.sync { pump.publish() }
        XCTAssertFalse(deliveredAlready, "delivery is queued, not done inline")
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
}
