import Foundation
import XCTest
@testable import LoomKit

final class OpenGateTests: XCTestCase {
    func testJobsBeyondTheLimitWaitInOrderAndStartWhenASlotFrees() {
        let gate = OpenGate(limit: 2)
        var started: [Int] = []
        var releases: [Int: () -> Void] = [:]
        for i in 1...5 {
            gate.submit(start: { release in started.append(i); releases[i] = release }, cancelled: { XCTFail("not cancelled") })
        }
        XCTAssertEqual(started, [1, 2])
        XCTAssertEqual(gate.runningCount, 2)
        XCTAssertEqual(gate.waitingCount, 3)
        releases[1]?()
        XCTAssertEqual(started, [1, 2, 3], "first come, first served")
        releases[3]?(); releases[2]?()
        XCTAssertEqual(started, [1, 2, 3, 4, 5])
        XCTAssertEqual(gate.runningCount, 2)
    }

    func testReleasingTwiceDoesNotFreeASecondSlot() {
        let gate = OpenGate(limit: 1)
        var started: [Int] = []
        var first: (() -> Void)?
        gate.submit(start: { first = $0; started.append(1) }, cancelled: {})
        gate.submit(start: { _ in started.append(2) }, cancelled: {})
        first!(); first!()
        XCTAssertEqual(started, [1, 2])
        gate.submit(start: { _ in started.append(3) }, cancelled: {})
        XCTAssertEqual(started, [1, 2], "job 2 still holds the only slot")
    }

    func testCancelAllFailsTheWaitingJobsAndLateReleasesCannotCorruptTheCount() {
        let gate = OpenGate(limit: 1)
        var cancelled: [Int] = []
        var running: (() -> Void)?
        gate.submit(start: { running = $0 }, cancelled: { cancelled.append(1) })
        gate.submit(start: { _ in XCTFail("must not start after cancelAll") }, cancelled: { cancelled.append(2) })
        gate.submit(start: { _ in XCTFail("must not start after cancelAll") }, cancelled: { cancelled.append(3) })
        gate.cancelAll()
        XCTAssertEqual(cancelled, [2, 3])
        XCTAssertEqual(gate.waitingCount, 0)
        running!() // the open that was running finishes after the stop
        var next = false
        gate.submit(start: { _ in next = true }, cancelled: {})
        XCTAssertTrue(next)
        var blocked = true
        gate.submit(start: { _ in blocked = false }, cancelled: {})
        XCTAssertTrue(blocked, "the stale release did not give out a second slot")
    }

    func testPageStreamsLeaveTheGateBeforeAuxiliaryOnes() {
        let gate = OpenGate(limit: 2)
        var started: [String] = []
        var releases: [String: () -> Void] = [:]
        func submit(_ name: String, _ priority: OpenGatePriority) {
            gate.submit(priority: priority, start: { release in
                started.append(name)
                releases[name] = release
            }, cancelled: { XCTFail("\(name) must not be cancelled") })
        }
        submit("socks-1", .auxiliary)
        submit("socks-2", .auxiliary)
        submit("socks-3", .auxiliary)
        submit("socks-4", .auxiliary)
        submit("page-1", .page)
        submit("page-2", .page)
        XCTAssertEqual(started, ["socks-1", "socks-2"])

        releases["socks-1"]?()
        XCTAssertEqual(started.last, "page-1", "a waiting page stream jumps ahead of queued SOCKS")
        releases["socks-2"]?()
        XCTAssertEqual(started.last, "page-2")
        releases["page-1"]?()
        XCTAssertEqual(started.last, "socks-3", "auxiliary streams run once no page is waiting")
        releases["page-2"]?()
        XCTAssertEqual(started.last, "socks-4")
    }

    /// Forty browser CONNECTs may be in flight at once: the page still gets
    /// its stream on the first freed slot, and the gate never runs more than
    /// Never-released auxiliary streams may not take the page's reserve: the
    /// gateway's slots for SOCKS/forwards are also the page's lifeline.
    func testTwelveHeldAuxiliaryStreamsCannotBlockAPageStream() {
        let gate = OpenGate(limit: LocalStreamLimits.directOpens,
                            auxiliaryLimit: LocalStreamLimits.auxiliaryRunning)
        var auxiliaryStarted = 0
        var pageStarted = false
        var peakRunning = 0
        for _ in 0..<12 {
            gate.submit(priority: .auxiliary, start: { _ in
                auxiliaryStarted += 1
                peakRunning = max(peakRunning, gate.runningCount)
            }, cancelled: { XCTFail("a CONNECT must not be cancelled") })
        }
        XCTAssertEqual(auxiliaryStarted, LocalStreamLimits.auxiliaryRunning,
                       "auxiliary streams stop at the limit that keeps the page reserve")
        XCTAssertEqual(gate.runningAuxiliaryCount, LocalStreamLimits.auxiliaryRunning)
        XCTAssertEqual(gate.waitingCount, 12 - LocalStreamLimits.auxiliaryRunning)

        gate.submit(priority: .page, start: { _ in
            pageStarted = true
            peakRunning = max(peakRunning, gate.runningCount)
        }, cancelled: { XCTFail("the page stream must not be cancelled") })
        XCTAssertTrue(pageStarted, "the page starts at once even with 12 auxiliary CONNECTs held")
        XCTAssertLessThanOrEqual(peakRunning, LocalStreamLimits.directOpens)
        XCTAssertEqual(gate.runningCount, LocalStreamLimits.auxiliaryRunning + 1)
    }

    /// The full ledger for the gateway's 16 unauthenticated connections per
    /// address: 11 gate + 4 warm + 1 spare for control/token/upgrade/pair.
    func testThePerAddressBudgetLeavesASpareForControlAndUpgrade() {
        XCTAssertEqual(LocalStreamLimits.directOpens, 11)
        XCTAssertEqual(LocalStreamLimits.warmOpens, 4)
        XCTAssertEqual(LocalStreamLimits.auxiliaryRunning, LocalStreamLimits.directOpens - 4)
        XCTAssertEqual(LocalStreamLimits.directOpens + LocalStreamLimits.warmOpens + 1,
                       LocalStreamLimits.unauthenticatedPerAddress)
    }

    func testTheWarmPoolKeepsItsOwnShareOfThePerAddressLimit() {
        XCTAssertEqual(WarmPool<Int>.Config().parallel, LocalStreamLimits.warmOpens)
        XCTAssertLessThan(LocalStreamLimits.directOpens + WarmPool<Int>.Config().parallel,
                          LocalStreamLimits.unauthenticatedPerAddress,
                          "one slot stays free for control, token, upgrade and pair")
    }
}
