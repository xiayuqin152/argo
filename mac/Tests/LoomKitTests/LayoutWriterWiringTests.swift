import Foundation
import XCTest
@testable import LoomKit

/// The Loom (AppKit) target cannot be built or run on Linux, so the perf_audit M6 call-site
/// decisions (saves are queued, the flush barrier is acknowledged after the queue) are pinned
/// by reading the source.
final class LayoutWriterWiringTests: XCTestCase {
    func testLayoutSaveIsQueuedAndTheFlushBarrierWaitsForIt() throws {
        let text = try LoomSource.read("LoomWindow.swift")
        let save = try LoomSource.slice(text, from: "case \"layoutSave\":", to: "case \"layoutFlush\":")
        // One window saves every host's layout under the host the message names (B line).
        XCTAssertTrue(save.contains("layoutWriter.save(hostID: id, snapshot: snapshot, merge: (body[\"merge\"] as? Bool) == true)"))
        XCTAssertFalse(save.contains("layoutStore.save("), "no validation, JSON or disk write on the main thread")
        let flush = try LoomSource.slice(text, from: "case \"layoutFlush\":", to: "default:\n            break")
        let barrier = try XCTUnwrap(flush.range(of: "layoutWriter.barrier {"))
        let ack = try XCTUnwrap(flush.range(of: "flushCoordinator.ack(flush"))
        XCTAssertTrue(barrier.lowerBound < ack.lowerBound, "the page's flush is acknowledged inside the barrier, after the queued saves are on disk")
        XCTAssertFalse(text.contains("lastLayoutSaveOK"), "the barrier reports the writes; there is no main-thread flag any more")
    }

    func testTheShellAdvertisesLayoutPatchSoAPageMaySendOneWorkspace() {
        // Without this a new page keeps sending the complete set (an old shell would replace its snapshot with a partial one).
        XCTAssertEqual(ShellCapability.layoutPatch, "layout.patch")
        XCTAssertTrue(ShellCapability.all.contains(ShellCapability.layoutPatch))
    }
}
