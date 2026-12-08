import Foundation
import XCTest
@testable import LoomKit

/// A pool wired to a fake clock, a fake scheduler and opens the test finishes by hand.
private final class Rig {
    final class Conn { let id: Int; var alive = true; var closed = false; init(_ id: Int) { self.id = id } }

    var clock = Date(timeIntervalSince1970: 1_000_000)
    var timers: [(at: Date, run: () -> Void)] = []
    var pending: [WarmPool<Conn>.Completion] = []
    var made = 0
    var closed: [Conn] = []
    var pool: WarmPool<Conn>!

    init(target: Int = 3, parallel: Int = 2, maxAge: TimeInterval = 60, retry: TimeInterval = 1, maxFailures: Int = 3) {
        var config = WarmPool<Conn>.Config()
        config.target = target
        config.parallel = parallel
        config.maxAge = maxAge
        config.retryDelay = retry
        config.maxFailures = maxFailures
        pool = WarmPool<Conn>(config: config,
                              open: { [unowned self] done in pending.append(done) },
                              close: { [unowned self] c in c.closed = true; closed.append(c) },
                              isAlive: { $0.alive },
                              now: { [unowned self] in clock },
                              after: { [unowned self] delay, run in timers.append((clock.addingTimeInterval(delay), run)) })
    }

    /// Finishes the oldest pending open with a new stream.
    @discardableResult func succeed(alive: Bool = true) -> Conn {
        made += 1
        let c = Conn(made)
        c.alive = alive
        guard !pending.isEmpty else { XCTFail("no open is in flight"); return c }
        pending.removeFirst()(.success(c))
        return c
    }

    func fail(_ message: String = "boom") {
        guard !pending.isEmpty else { XCTFail("no open is in flight"); return }
        pending.removeFirst()(.failure(NSError(domain: "t", code: 1, userInfo: [NSLocalizedDescriptionKey: message])))
    }

    /// Moves the clock and runs the timers that are due.
    func advance(_ seconds: TimeInterval) {
        clock = clock.addingTimeInterval(seconds)
        while let i = timers.firstIndex(where: { $0.at <= clock }) {
            let t = timers.remove(at: i)
            t.run()
        }
    }

    /// Finishes every open in flight, and the ones that finishing them starts,
    /// until the pool stops asking (a pool that never does is a bug).
    func fill() {
        var rounds = 0
        while !pending.isEmpty {
            succeed()
            rounds += 1
            if rounds > 20 { XCTFail("the pool keeps opening past its target"); return }
        }
    }
}

final class WarmPoolTests: XCTestCase {
    func testNothingOpensUntilTheControlStreamIsUpAndTheGatewayAnnouncedWarmStreams() {
        let rig = Rig()
        XCTAssertTrue(rig.pending.isEmpty)
        XCTAssertNil(rig.pool.takeIdle())
        XCTAssertEqual(rig.pool.counters.misses, 0, "a pool that is not running is not a miss")
        rig.pool.start()
        XCTAssertEqual(rig.pending.count, 2, "the background opens are bounded by `parallel`")
    }

    func testFillsToTheTargetWithBoundedConcurrency() {
        let rig = Rig(target: 3, parallel: 2)
        rig.pool.start()
        XCTAssertEqual(rig.pending.count, 2)
        rig.succeed()
        XCTAssertEqual(rig.pending.count, 2, "a finished open lets the next one start")
        rig.succeed(); rig.succeed()
        XCTAssertEqual(rig.pool.idleCount, 3)
        XCTAssertTrue(rig.pending.isEmpty, "no open beyond the target")
    }

    func testTakeGivesTheFreshestStreamAndRefillsInTheBackground() {
        let rig = Rig(target: 2, parallel: 2)
        rig.pool.start()
        let first = rig.succeed()
        rig.advance(1)
        let second = rig.succeed()
        XCTAssertTrue(rig.pool.takeIdle() === second)
        XCTAssertEqual(rig.pool.counters.hits, 1)
        XCTAssertEqual(rig.pending.count, 1, "the pool tops itself up")
        XCTAssertEqual(rig.pool.idleCount, 1)
        XCTAssertTrue(rig.pool.takeIdle() === first)
    }

    func testAnExhaustedPoolMissesAndTheCallerOpensItsOwn() {
        let rig = Rig(target: 2, parallel: 2)
        rig.pool.start()
        rig.fill()
        XCTAssertNotNil(rig.pool.takeIdle())
        XCTAssertNotNil(rig.pool.takeIdle())
        XCTAssertNil(rig.pool.takeIdle(), "more local connections than idle streams: the third opens its own")
        XCTAssertEqual(rig.pool.counters.hits, 2)
        XCTAssertEqual(rig.pool.counters.misses, 1)
        rig.fill()
        XCTAssertEqual(rig.pool.idleCount, 2, "and the pool refills afterwards")
    }

    func testAnOldStreamIsNotHandedOutAndIsReplacedBySweeping() {
        let rig = Rig(target: 1, parallel: 1, maxAge: 60)
        rig.pool.start()
        let old = rig.succeed()
        rig.clock = rig.clock.addingTimeInterval(61)
        XCTAssertNil(rig.pool.takeIdle(), "a stream past maxAge is discarded, not used")
        XCTAssertTrue(old.closed)
        XCTAssertEqual(rig.pool.counters.discarded, 1)
        rig.fill()

        let second = rig.pool.takeIdle()
        XCTAssertNotNil(second)
        rig.fill()
        let idle = rig.pool.takeIdle()!
        rig.fill()
        _ = idle
        // Sweeping replaces what grew old without anyone asking for it.
        let before = rig.pool.counters.discarded
        rig.advance(70)
        XCTAssertGreaterThan(rig.pool.counters.discarded, before)
        XCTAssertEqual(rig.pending.count, 1)
    }

    func testAStreamThatDiedWhileIdleIsNotHandedOut() {
        let rig = Rig(target: 2, parallel: 2)
        rig.pool.start()
        let a = rig.succeed(), b = rig.succeed()
        b.alive = false // the server closed it: its idle limit, a restart, a revoke
        let taken = rig.pool.takeIdle()
        XCTAssertTrue(taken === a, "the dead one is skipped, the next one is used")
        XCTAssertTrue(b.closed)
        XCTAssertEqual(rig.pool.counters.discarded, 1)
    }

    func testAllStreamsDeadMeansAMissNotADeadStream() {
        let rig = Rig(target: 2, parallel: 2)
        rig.pool.start()
        rig.succeed().alive = false
        rig.succeed().alive = false
        XCTAssertNil(rig.pool.takeIdle())
        XCTAssertEqual(rig.pool.counters.discarded, 2)
        XCTAssertEqual(rig.pool.counters.misses, 1)
    }

    func testStopClosesEveryIdleStreamAndLateOpensAreClosedToo() {
        let rig = Rig(target: 3, parallel: 3)
        rig.pool.start()
        let a = rig.succeed()
        XCTAssertEqual(rig.pending.count, 2, "two opens are still in flight")
        rig.pool.stop()
        XCTAssertTrue(a.closed, "an idle stream of the old control generation is closed")
        XCTAssertEqual(rig.pool.idleCount, 0)
        let late = rig.succeed()
        XCTAssertTrue(late.closed, "an open that finishes after the stop must not enter the pool")
        XCTAssertEqual(rig.pool.idleCount, 0)
        XCTAssertNil(rig.pool.takeIdle())
        rig.fill()
        XCTAssertEqual(rig.pool.idleCount, 0)
    }

    func testARestartedPoolIgnoresWhatTheOldRunStillHasInFlight() {
        let rig = Rig(target: 2, parallel: 2)
        rig.pool.start()
        let stale = rig.pending
        rig.pending = []
        rig.pool.stop()
        rig.pool.start() // the control stream came back
        XCTAssertEqual(rig.pending.count, 2)
        stale[0](.success(Rig.Conn(99)))
        XCTAssertEqual(rig.pool.idleCount, 0, "a stream opened for the previous generation is not counted")
    }

    func testThreeFailedOpensInARowSuspendThePool() {
        let rig = Rig(target: 2, parallel: 1, retry: 1, maxFailures: 3)
        rig.pool.start()
        rig.fail("one")
        XCTAssertTrue(rig.pending.isEmpty, "a retry waits for its delay")
        rig.advance(1)
        rig.fail("two")
        rig.advance(1)
        XCTAssertTrue(rig.pending.isEmpty, "the second retry waits twice as long")
        rig.advance(1)
        XCTAssertEqual(rig.pending.count, 1, "the delay doubles")
        rig.fail("three")
        XCTAssertTrue(rig.pool.isSuspended)
        rig.advance(600)
        XCTAssertTrue(rig.pending.isEmpty, "a suspended pool adds nothing to a bad path")
        XCTAssertEqual(rig.pool.counters.failed, 3)
        XCTAssertEqual((rig.pool.lastError as NSError?)?.localizedDescription, "three")
    }

    func testAStreamOpenedTheOrdinaryWayResumesASuspendedPool() {
        let rig = Rig(target: 1, parallel: 1, retry: 0.01, maxFailures: 2)
        rig.pool.start()
        rig.fail(); rig.advance(1); rig.fail()
        XCTAssertTrue(rig.pool.isSuspended)
        rig.pool.directOpened()
        XCTAssertFalse(rig.pool.isSuspended)
        XCTAssertEqual(rig.pending.count, 1)
        rig.succeed()
        XCTAssertEqual(rig.pool.idleCount, 1)
    }

    func testASuccessClearsTheFailureCount() {
        let rig = Rig(target: 3, parallel: 1, retry: 1, maxFailures: 3)
        rig.pool.start()
        rig.fail(); rig.advance(1)
        rig.fail(); rig.advance(2)
        rig.succeed()
        rig.fail(); rig.advance(1)
        rig.fail()
        XCTAssertFalse(rig.pool.isSuspended, "two failures since the last success are not three in a row")
    }

    func testControlComingBackStartsASuspendedPoolAgain() {
        let rig = Rig(target: 1, parallel: 1, maxFailures: 1)
        rig.pool.start()
        rig.fail()
        XCTAssertTrue(rig.pool.isSuspended)
        rig.pool.stop()
        rig.pool.start()
        XCTAssertFalse(rig.pool.isSuspended)
        XCTAssertEqual(rig.pending.count, 1)
    }

    func testSweepingDropsDeadStreamsEarlyAndRefills() {
        let rig = Rig(target: 2, parallel: 2)
        rig.pool.start()
        let a = rig.succeed()
        rig.succeed()
        a.alive = false
        rig.advance(5)
        XCTAssertTrue(a.closed)
        XCTAssertEqual(rig.pending.count, 1, "the dead one is replaced without waiting for a request to find it")
    }

    func testClaimOrWaitDeliversIdleHitSynchronously() {
        let rig = Rig(target: 2, parallel: 2)
        rig.pool.start()
        let first = rig.succeed()
        let second = rig.succeed()
        var delivered: Rig.Conn?
        var called = false
        rig.pool.claimOrWait(maxWait: 1.0) { stream in
            called = true
            delivered = stream
        }
        XCTAssertTrue(called, "idle hit must deliver synchronously")
        XCTAssertTrue(delivered === second)
        XCTAssertEqual(rig.pool.counters.hits, 1)
        XCTAssertEqual(rig.pool.counters.misses, 0)
        XCTAssertEqual(rig.pool.idleCount, 1)
        XCTAssertEqual(rig.pending.count, 1)
        _ = first
    }

    func testClaimOrWaitHandsOffInFlightOpensFIFOAndRejectsExcessImmediately() {
        let rig = Rig(target: 4, parallel: 2)
        rig.pool.start()
        XCTAssertEqual(rig.pending.count, 2)

        var gotA: Rig.Conn?
        var gotB: Rig.Conn?
        var gotC: Rig.Conn?
        var calledA = false, calledB = false, calledC = false
        rig.pool.claimOrWait(maxWait: 1.0) { calledA = true; gotA = $0 }
        rig.pool.claimOrWait(maxWait: 1.0) { calledB = true; gotB = $0 }
        // Third waiter exceeds `opening` (2) -> immediate synchronous miss with 0 ms delay.
        rig.pool.claimOrWait(maxWait: 1.0) { calledC = true; gotC = $0 }
        XCTAssertFalse(calledA)
        XCTAssertFalse(calledB)
        XCTAssertTrue(calledC, "waiters beyond opening must miss synchronously")
        XCTAssertNil(gotC)
        XCTAssertEqual(rig.pool.counters.misses, 1)

        let first = rig.succeed()
        XCTAssertTrue(calledA)
        XCTAssertTrue(gotA === first, "oldest waiter gets the first completed open")
        XCTAssertFalse(calledB)
        let second = rig.succeed()
        XCTAssertTrue(calledB)
        XCTAssertTrue(gotB === second)
        XCTAssertEqual(rig.pool.counters.hits, 2)
        XCTAssertEqual(rig.pool.idleCount, 0)
    }

    func testClaimOrWaitReleasesExcessWaiterOnOpenFailureAndSuspendsAll() {
        let rig = Rig(target: 3, parallel: 2, maxFailures: 2)
        rig.pool.start()
        var firstResult: Rig.Conn?
        var secondResult: Rig.Conn?
        var firstCalled = false, secondCalled = false
        rig.pool.claimOrWait(maxWait: 1.0) { firstCalled = true; firstResult = $0 }
        rig.pool.claimOrWait(maxWait: 1.0) { secondCalled = true; secondResult = $0 }

        // First open fails: opening drops from 2 to 1, releasing the newest excess waiter immediately.
        rig.fail("one")
        XCTAssertFalse(firstCalled)
        XCTAssertTrue(secondCalled)
        XCTAssertNil(secondResult)
        XCTAssertEqual(rig.pool.counters.misses, 1)

        // Second open fails and suspends pool: remaining waiter is released immediately.
        rig.fail("two")
        XCTAssertTrue(rig.pool.isSuspended)
        XCTAssertTrue(firstCalled)
        XCTAssertNil(firstResult)
        XCTAssertEqual(rig.pool.counters.misses, 2)
    }

    func testClaimOrWaitTimesOutAfterMaxWaitAndStopDrainsWithoutCountingMiss() {
        let rig = Rig(target: 2, parallel: 2)
        rig.pool.start()
        var timedOut = false
        var timedOutStream: Rig.Conn?
        rig.pool.claimOrWait(maxWait: 1.0) { timedOut = true; timedOutStream = $0 }
        rig.advance(0.9)
        XCTAssertFalse(timedOut)
        rig.advance(0.2)
        XCTAssertTrue(timedOut)
        XCTAssertNil(timedOutStream)
        XCTAssertEqual(rig.pool.counters.misses, 1)

        var stoppedCalled = false
        var stoppedStream: Rig.Conn?
        rig.pool.claimOrWait(maxWait: 1.0) { stoppedCalled = true; stoppedStream = $0 }
        rig.pool.stop()
        XCTAssertTrue(stoppedCalled)
        XCTAssertNil(stoppedStream)
        XCTAssertEqual(rig.pool.counters.misses, 1, "stop() must drain waiters without counting misses")
    }

    func testClaimOrWaitSkipsUnwantedWaiterAndDiscardsDeadCompletedStream() {
        let rig = Rig(target: 3, parallel: 2)
        rig.pool.start()
        var deadClientWanted = true
        var deadClientCalled = false
        var deadClientStream: Rig.Conn?
        var liveClientCalled = false
        var liveClientStream: Rig.Conn?

        rig.pool.claimOrWait(maxWait: 1.0, stillWanted: { deadClientWanted }) {
            deadClientCalled = true
            deadClientStream = $0
        }
        rig.pool.claimOrWait(maxWait: 1.0, stillWanted: { true }) {
            liveClientCalled = true
            liveClientStream = $0
        }
        deadClientWanted = false

        let live = rig.succeed(alive: true)
        XCTAssertTrue(deadClientCalled)
        XCTAssertNil(deadClientStream, "unwanted waiter must not receive a stream")
        XCTAssertTrue(liveClientCalled)
        XCTAssertTrue(liveClientStream === live, "next live waiter receives the stream")
        XCTAssertEqual(rig.pool.counters.hits, 1)

        // Test !isAlive discard for a waiter on a single-slot pool.
        let deadRig = Rig(target: 1, parallel: 1)
        deadRig.pool.start()
        XCTAssertEqual(deadRig.pending.count, 1)
        var waiterCalled = false
        var waiterStream: Rig.Conn?
        deadRig.pool.claimOrWait(maxWait: 1.0) { waiterCalled = true; waiterStream = $0 }
        let dead = deadRig.succeed(alive: false)
        XCTAssertTrue(dead.closed, "dead completed stream must be closed")
        XCTAssertEqual(deadRig.pool.counters.discarded, 1)
        XCTAssertTrue(waiterCalled, "waiter must be released when its in-flight stream arrives dead")
        XCTAssertNil(waiterStream)
        XCTAssertEqual(deadRig.pool.counters.misses, 1)
    }

    func testIdleTargetScalesDownAfterInactivityAndRestoresOnClaim() {
        var clock = Date(timeIntervalSince1970: 2_000_000)
        var timers: [(at: Date, run: () -> Void)] = []
        var pending: [WarmPool<Rig.Conn>.Completion] = []
        var made = 0
        var config = WarmPool<Rig.Conn>.Config()
        config.target = 4
        config.idleTarget = 1
        config.idleAfter = 120
        config.maxAge = 60
        config.sweepEvery = 15
        config.parallel = 4
        let pool = WarmPool<Rig.Conn>(
            config: config,
            open: { pending.append($0) },
            close: { $0.closed = true },
            isAlive: { $0.alive },
            now: { clock },
            after: { delay, run in timers.append((clock.addingTimeInterval(delay), run)) }
        )
        func drainOpens() {
            while !pending.isEmpty {
                made += 1
                pending.removeFirst()(.success(Rig.Conn(made)))
            }
        }
        func advance(_ seconds: TimeInterval) {
            clock = clock.addingTimeInterval(seconds)
            while let i = timers.firstIndex(where: { $0.at <= clock }) {
                let t = timers.remove(at: i)
                t.run()
            }
        }

        pool.start()
        drainOpens()
        XCTAssertEqual(pool.idleCount, 4, "starts at full active target")

        // Past idleAfter + maxAge, sweep drops expired streams and only refills to idleTarget (1).
        advance(190)
        drainOpens()
        XCTAssertEqual(pool.idleCount, 1, "idle pool scales down to idleTarget")

        // A new claim immediately restores full target (4).
        XCTAssertNotNil(pool.takeIdle())
        drainOpens()
        XCTAssertEqual(pool.idleCount, 4, "claim restores active target")
    }

    func testDefaultConfigUsesHighSpecMaxAgeAndIdleAfter() {
        let config = WarmPool<Rig.Conn>.Config()
        XCTAssertEqual(config.target, 8)
        XCTAssertEqual(config.maxAge, 150)
        XCTAssertLessThan(config.maxAge, 180, "must stay safely below gateway DefaultWarmIdle (180 s)")
        XCTAssertEqual(config.idleAfter, 1800)
        XCTAssertNil(config.idleTarget)
    }
}
