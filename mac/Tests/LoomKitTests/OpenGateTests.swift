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

    func testCancellingAWaitingJobRemovesItAtOnceAndFreesWaitingCapacity() {
        let gate = OpenGate(limit: 1, maxWaiting: 2)
        var releases: [Int: () -> Void] = [:]
        var started: [Int] = []
        var cancelled: [Int] = []

        let running = gate.submit(start: { release in
            releases[1] = release
            started.append(1)
        }, cancelled: { XCTFail("the running job must not be cancelled") })
        let second = gate.submit(start: { release in
            releases[2] = release
            started.append(2)
        }, cancelled: { cancelled.append(2) })
        let third = gate.submit(start: { release in
            releases[3] = release
            started.append(3)
        }, cancelled: { cancelled.append(3) })
        XCTAssertEqual(gate.waitingCount, 2)

        var overflowCancelled = false
        gate.submit(start: { _ in started.append(4) }, cancelled: { overflowCancelled = true })
        XCTAssertTrue(overflowCancelled, "a full queue rejects a new job")
        XCTAssertEqual(gate.waitingCount, 2)

        second.cancel()
        second.cancel()
        XCTAssertEqual(cancelled, [2], "cancellation is idempotent and reports once")
        XCTAssertEqual(gate.waitingCount, 1, "the cancelled job leaves the waiting queue immediately")

        var fifthStarted = false
        gate.submit(start: { release in
            releases[5] = release
            started.append(5)
            fifthStarted = true
        }, cancelled: { XCTFail("freed waiting capacity must accept the new job") })
        XCTAssertEqual(gate.waitingCount, 2)

        running.cancel()
        XCTAssertEqual(cancelled, [2], "cancelling a job that already started does nothing")
        XCTAssertEqual(gate.runningCount, 1)

        releases[1]?()
        XCTAssertEqual(started, [1, 3], "a cancelled job is skipped; the next waiting job starts")
        third.cancel()
        XCTAssertEqual(cancelled, [2])
        releases[3]?()
        XCTAssertEqual(started, [1, 3, 5])
        XCTAssertTrue(fifthStarted)
        XCTAssertEqual(gate.waitingCount, 0)
        releases[5]?()
        XCTAssertEqual(gate.runningCount, 0)
    }

    func testOverflowPrunesStaleWaitingJobsBeforeRejectingAndDrainSkipsThem() {
        let gate = OpenGate(limit: 1, maxWaiting: 2)
        var releases: [Int: () -> Void] = [:]
        var started: [Int] = []
        var cancelled: [Int] = []
        var wanted: [Int: Bool] = [1: true, 2: true, 3: true, 4: true]

        func submit(_ id: Int) {
            gate.submit(stillWanted: { wanted[id] ?? true }, start: { release in
                releases[id] = release
                started.append(id)
            }, cancelled: { cancelled.append(id) })
        }

        submit(1)
        submit(2)
        submit(3)
        XCTAssertEqual(gate.waitingCount, 2)

        wanted[2] = false
        submit(4)
        XCTAssertEqual(cancelled, [2], "a stale waiting job is pruned instead of rejecting the live one")
        XCTAssertEqual(gate.waitingCount, 2, "the live job 3 and the new job 4 remain")
        XCTAssertEqual(started, [1])

        wanted[3] = false
        releases[1]?()
        XCTAssertEqual(cancelled, [2, 3], "drain drops a stale head and gives its slot to job 4")
        XCTAssertEqual(started, [1, 4])
        XCTAssertEqual(gate.waitingCount, 0)
        releases[4]?()
        XCTAssertEqual(gate.runningCount, 0)
    }

    func testTicketIsWaitingOnlyWhileQueued() {
        let gate = OpenGate(limit: 1, maxWaiting: 1)
        var release: (() -> Void)?
        let running = gate.submit(start: { release = $0 }, cancelled: { XCTFail("running job must not cancel") })
        XCTAssertFalse(running.isWaiting, "a job that ran synchronously is not waiting")

        let waiting = gate.submit(start: { _ in XCTFail("queued job must not start") }, cancelled: {})
        XCTAssertTrue(waiting.isWaiting)

        let overflow = gate.submit(start: { _ in XCTFail("full queue must reject") }, cancelled: {})
        XCTAssertFalse(overflow.isWaiting, "an overflow-rejected job never waited")

        waiting.cancel()
        XCTAssertFalse(waiting.isWaiting, "a cancelled ticket is no longer waiting")

        var nextRelease: (() -> Void)?
        let next = gate.submit(start: { nextRelease = $0 }, cancelled: { XCTFail("freed capacity must accept the job") })
        XCTAssertTrue(next.isWaiting)
        release?()
        XCTAssertFalse(next.isWaiting, "a job that starts leaves the waiting state")
        nextRelease?()
        XCTAssertEqual(gate.runningCount, 0)
        XCTAssertEqual(gate.waitingCount, 0)
    }

    func testConcurrentCancellationAndReleasesNeverLeakSlotsOrDoubleCompleteJobs() {
        final class TicketList: @unchecked Sendable {
            private let lock = NSLock()
            private var tickets: [OpenGateTicket] = []
            func append(_ ticket: OpenGateTicket) {
                lock.lock(); tickets.append(ticket); lock.unlock()
            }
            var snapshot: [OpenGateTicket] {
                lock.lock(); defer { lock.unlock() }; return tickets
            }
        }

        let queue = DispatchQueue(label: "OpenGateTests.race")
        let gate = OpenGate(limit: 2, auxiliaryLimit: 1, maxWaiting: 512, queue: queue)
        let total = 200
        let tickets = TicketList()
        var releases: [Int: (() -> Void)?] = [:]
        var outcomes: [Int: String] = [:]
        var duplicates: [String] = []

        queue.sync {
            for id in 0..<total {
                let priority: OpenGatePriority = id % 2 == 0 ? .page : .auxiliary
                let ticket = gate.submit(priority: priority, start: { release in
                    if outcomes[id] != nil { duplicates.append("start \(id)") }
                    outcomes[id] = "start"
                    releases[id] = release
                }, cancelled: {
                    if outcomes[id] != nil { duplicates.append("cancel \(id)") }
                    outcomes[id] = "cancel"
                })
                tickets.append(ticket)
            }
        }
        XCTAssertEqual(gate.runningCount, 2)
        XCTAssertEqual(gate.waitingCount, total - 2)

        let snapshot = tickets.snapshot
        // Deterministically cancel a few queued jobs first, then race the
        // remaining cancellations against slot releases on the owner queue.
        queue.sync {
            for index in 2..<20 { snapshot[index].cancel() }
        }
        queue.sync {}
        queue.sync {
            for index in 2..<20 {
                XCTAssertEqual(outcomes[index], "cancel", "queued job \(index) must cancel")
            }
        }

        let group = DispatchGroup()
        for worker in 0..<4 {
            group.enter()
            DispatchQueue.global().async {
                for index in stride(from: worker, to: total, by: 4) {
                    snapshot[index].cancel()
                }
                group.leave()
            }
        }

        var rounds = 0
        while true {
            let finished: Bool = queue.sync {
                if let (id, release) = releases.first(where: { $0.value != nil }) {
                    releases[id] = nil
                    release?()
                    return false
                }
                return gate.runningCount == 0 && gate.waitingCount == 0
            }
            if finished { break }
            rounds += 1
            if rounds > total * 4 {
                XCTFail("gate did not drain")
                break
            }
        }
        group.wait()
        queue.sync {}

        queue.sync {
            XCTAssertEqual(duplicates, [], "no job may both start and cancel or report twice")
            for id in 0..<total {
                XCTAssertNotNil(outcomes[id], "job \(id) must complete exactly once")
            }
            XCTAssertTrue(outcomes.values.contains("start"))
            XCTAssertTrue(outcomes.values.contains("cancel"))
            XCTAssertEqual(gate.runningCount, 0)
            XCTAssertEqual(gate.runningAuxiliaryCount, 0)
            XCTAssertEqual(gate.waitingCount, 0)
        }

        queue.sync {
            var startedNow = 0
            var newReleases: [() -> Void] = []
            for _ in 0..<2 {
                gate.submit(start: { release in
                    startedNow += 1
                    newReleases.append(release)
                }, cancelled: { XCTFail("freed slots must run a new job") })
            }
            XCTAssertEqual(startedNow, 2, "no slot permit leaked during the race")
            newReleases.forEach { $0() }
            XCTAssertEqual(gate.runningCount, 0)
        }
    }
}
