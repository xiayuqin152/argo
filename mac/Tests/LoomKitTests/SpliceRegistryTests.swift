import Foundation
import XCTest
@testable import LoomKit

final class SpliceRegistryTests: XCTestCase {
    private final class Stream {
        var closed = 0
        func close() { closed += 1 }
    }

    func testAStreamAddedAfterTheDropIsNotSuspect() {
        let registry = SpliceRegistry()
        let old = Stream(), fresh = Stream()
        registry.add(old) { old.close() }

        registry.markSuspect()
        registry.add(fresh) { fresh.close() }

        XCTAssertEqual(registry.closeSuspect(), 1)
        XCTAssertEqual(old.closed, 1, "a stream that existed at the drop and stayed silent is closed")
        XCTAssertEqual(fresh.closed, 0, "a stream opened after the drop belongs to the new path")
        XCTAssertEqual(registry.count, 1)
    }

    func testASuspectStreamThatStillReceivesBytesIsKept() {
        let registry = SpliceRegistry()
        let old = Stream()
        registry.add(old) { old.close() }
        registry.markSuspect()
        registry.noteActivity(old) // a download delivered a chunk

        XCTAssertEqual(registry.closeSuspect(), 0)
        XCTAssertEqual(old.closed, 0, "traffic after the drop proves the path still works")
        XCTAssertEqual(registry.count, 1)

        // It stays registered and closes normally later.
        registry.closeAll()
        XCTAssertEqual(old.closed, 1)
    }

    func testASuspectStreamThatStillSendsBytesIsKept() {
        let registry = SpliceRegistry()
        let upload = Stream()
        registry.add(upload) { upload.close() }
        registry.markSuspect()
        registry.noteActivity(upload) // an upload delivered a body chunk

        XCTAssertEqual(registry.closeSuspect(), 0,
                       "an upload has no remote bytes until the response but is still healthy")
    }

    func testActivityBeforeTheDropDoesNotSaveASilentStream() {
        let registry = SpliceRegistry()
        let idle = Stream()
        registry.add(idle) { idle.close() }
        registry.noteActivity(idle) // traffic before the drop
        registry.markSuspect()      // not activity after it

        XCTAssertEqual(registry.closeSuspect(), 1)
        XCTAssertEqual(idle.closed, 1)
    }

    func testClosingASuspectStreamIsIdempotent() {
        let registry = SpliceRegistry()
        let stream = Stream()
        registry.add(stream) { stream.close() }
        registry.markSuspect()
        XCTAssertEqual(registry.closeSuspect(), 1)
        XCTAssertEqual(registry.closeSuspect(), 0)
        XCTAssertEqual(stream.closed, 1)
    }

    /// A failed reconnect attempt drops the control again. That second drop
    /// must not capture a stream opened after the first one, and must not
    /// erase the traffic evidence of a stream that proved its path (G5).
    func testARepeatedDropDoesNotCaptureNewStreamsOrResetEvidence() {
        let registry = SpliceRegistry()
        let old = Stream(), fresh = Stream()
        registry.add(old) { old.close() }
        registry.markSuspect()
        registry.noteActivity(old) // the old stream moved bytes after the first drop
        registry.add(fresh) { fresh.close() } // opened during the failed reconnect
        registry.markSuspect() // a later failed attempt drops control again

        XCTAssertEqual(registry.closeSuspect(), 0,
                       "the old stream keeps its evidence and the new one was never suspect")
        XCTAssertEqual(old.closed, 0)
        XCTAssertEqual(fresh.closed, 0)
    }

    func testANewOutageAfterAHelloMarksEverythingThatExistsThen() {
        let registry = SpliceRegistry()
        let first = Stream()
        registry.add(first) { first.close() }
        registry.markSuspect()
        XCTAssertEqual(registry.closeSuspect(), 1)

        let second = Stream()
        registry.add(second) { second.close() }
        registry.markSuspect() // a new outage, not the same reconnect cycle
        XCTAssertEqual(registry.closeSuspect(), 1)
        XCTAssertEqual(second.closed, 1)
    }

    func testRemoveAndCloseAll() {
        let registry = SpliceRegistry()
        let kept = Stream(), done = Stream(), other = Stream()
        registry.add(kept) { kept.close() }
        registry.add(done) { done.close() }
        registry.remove(done)
        XCTAssertEqual(registry.count, 1)
        registry.closeAll()
        XCTAssertEqual(kept.closed, 1)
        XCTAssertEqual(other.closed, 0)
        XCTAssertEqual(done.closed, 0, "a removed stream is not closed by the registry")
        XCTAssertEqual(registry.count, 0)
    }

    func testSuspectGenerationTracksMonotonicOutagesAndResetsToZero() {
        let registry = SpliceRegistry()
        XCTAssertEqual(registry.activeSuspectGeneration, 0)
        registry.markSuspect()
        let gen1 = registry.activeSuspectGeneration
        XCTAssertGreaterThan(gen1, 0)
        registry.markSuspect()
        XCTAssertEqual(registry.activeSuspectGeneration, gen1, "repeated drops in one outage keep the same generation")
        registry.closeSuspect()
        XCTAssertEqual(registry.activeSuspectGeneration, 0)

        registry.markSuspect()
        let gen2 = registry.activeSuspectGeneration
        XCTAssertGreaterThan(gen2, gen1, "each new outage advances activeSuspectGeneration")
        registry.closeAll()
        XCTAssertEqual(registry.activeSuspectGeneration, 0)
    }

    func testCloseCallbacksRunUnlockedAndReentrantRemoveDoesNotDeadlock() {
        let registry = SpliceRegistry()
        let s1 = Stream(), s2 = Stream()
        registry.add(s1) {
            s1.close()
            registry.remove(s1)
        }
        registry.add(s2) {
            s2.close()
            registry.remove(s2)
        }
        registry.markSuspect()
        XCTAssertEqual(registry.closeSuspect(), 2)
        XCTAssertEqual(s1.closed, 1)
        XCTAssertEqual(s2.closed, 1)
        XCTAssertEqual(registry.count, 0)
    }

    func testConcurrentActivityAndLifecycleAreThreadSafe() {
        let registry = SpliceRegistry()
        let streams = (0..<64).map { _ in Stream() }
        let group = DispatchGroup()
        let q1 = DispatchQueue(label: "test.splice.control")
        let q2 = DispatchQueue(label: "test.splice.data", attributes: .concurrent)

        for s in streams {
            registry.add(s) { s.close() }
        }
        for round in 0..<20 {
            group.enter()
            q1.async {
                registry.markSuspect()
                if round % 2 == 1 {
                    _ = registry.closeSuspect()
                }
                group.leave()
            }
            for s in streams {
                group.enter()
                q2.async {
                    if registry.activeSuspectGeneration != 0 {
                        registry.noteActivity(s)
                    }
                    group.leave()
                }
            }
        }
        XCTAssertEqual(group.wait(timeout: .now() + 10), .success)
        registry.closeAll()
        XCTAssertEqual(registry.count, 0)
        XCTAssertEqual(registry.activeSuspectGeneration, 0)
    }
}
