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
}
