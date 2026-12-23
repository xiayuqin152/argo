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

    func testHostDeletionRetiresLayoutWriterAndSerializesFileRemoval() throws {
        let window = try LoomSource.read("LoomWindow.swift")
        let unbind = try LoomSource.slice(window, from: "func unbind(_ id: UUID)", to: "private func installCallbacks(")
        let forget = try XCTUnwrap(unbind.range(of: "layoutWriter.forget(hostID: id)"))
        let removeBound = try XCTUnwrap(unbind.range(of: "guard let session = bound.removeValue(forKey: id) else { return }"))
        XCTAssertLessThan(forget.lowerBound, removeBound.lowerBound,
                          "unbind must retire layoutWriter state even if the host was not currently bound")

        let store = try LoomSource.read("HostStore.swift")
        XCTAssertTrue(store.contains("private let pageStates = HostPageStateStore()"))
        let deleteBody = try LoomSource.slice(store, from: "func delete(_ id: UUID, completion:", to: "/// Local ports")
        let removeHost = try XCTUnwrap(deleteBody.range(of: "hosts.removeAll { $0.id == id }"))
        let deleteLayout = try XCTUnwrap(deleteBody.range(of: "try HostLayoutWriter.delete(hostID: id, from: layouts)"))
        let deletePageState = try XCTUnwrap(deleteBody.range(of: "try HostLayoutWriter.deletePageState(hostID: id, from: pageStates)"))
        XCTAssertLessThan(removeHost.lowerBound, deleteLayout.lowerBound,
                          "HostStore.delete must remove the host before deleting its layout on HostLayoutWriter.queue")
        XCTAssertLessThan(removeHost.lowerBound, deletePageState.lowerBound,
                          "HostStore.delete must remove the host before deleting its page state on HostLayoutWriter.queue")
        XCTAssertFalse(deleteBody.contains("layouts.delete(hostID:"),
                       "HostStore.delete must not unlink Layouts/<id>.json directly off HostLayoutWriter.queue")
        XCTAssertFalse(deleteBody.contains("pageStates.delete(hostID:"),
                       "HostStore.delete must not unlink PageState/<id>.json directly off HostLayoutWriter.queue")
    }
}
