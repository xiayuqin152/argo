import Foundation
import XCTest

final class OcclusionSnapshotWiringTests: XCTestCase {
    func testOcclusionSnapshotOffloadsDarkFrameAndCompositingWithCancellationAndRevalidation() throws {
        let window = try LoomSource.read("LoomWindow.swift")

        // Sendable overlay struct & nonisolated pixel/compositing helpers.
        XCTAssertTrue(window.contains("private struct OcclusionBrowserOverlay: Sendable"))
        XCTAssertTrue(window.contains("let checkUniformDark: Bool"))
        XCTAssertTrue(window.contains("nonisolated private static func compositeBrowserSnapshots("))
        XCTAssertTrue(window.contains("nonisolated private static func isUniformDarkFrame("))

        // Cancellable Task.detached wrapper via withTaskCancellationHandler.
        let runner = try LoomSource.slice(window, from: "private static func runDetachedCancellable<T: Sendable>(", to: "nonisolated private static func compositeBrowserSnapshots(")
        XCTAssertTrue(runner.contains("Task.detached(priority: .userInitiated"))
        XCTAssertTrue(runner.contains("withTaskCancellationHandler"))
        XCTAssertTrue(runner.contains("work.cancel()"))

        // compositeBrowserSnapshots checks Task.isCancelled before allocating RGBA CGContext.
        let composite = try LoomSource.slice(window, from: "nonisolated private static func compositeBrowserSnapshots(", to: "nonisolated private static func isUniformDarkFrame(")
        let cancelCheck = try XCTUnwrap(composite.range(of: "!Task.isCancelled"))
        let ctxAlloc = try XCTUnwrap(composite.range(of: "CGContext("))
        XCTAssertLessThan(cancelCheck.lowerBound, ctxAlloc.lowerBound, "must abort on cancellation before allocating full-Retina RGBA CGContext")

        // captureOcclusionSnapshot offloads base dark check & browser overlay filtering + compositing,
        // skips dark check for sleepCoverImage, enables it for live snapshots, and re-validates state/seq/meta.
        let capture = try LoomSource.slice(window, from: "private func captureOcclusionSnapshot(", to: "private func enterOccludedState(")
        XCTAssertTrue(capture.contains("!Task.isCancelled"))
        XCTAssertTrue(capture.contains("!controller.closed"))
        XCTAssertTrue(capture.contains("controller.pageLoaded"))
        XCTAssertTrue(capture.contains("!controller.retainedHidden"))
        XCTAssertTrue(capture.contains("controller.overlay.isHidden"))
        XCTAssertTrue(capture.contains("controller.occlusionSnapshotSeq == seq"))
        XCTAssertTrue(capture.contains("controller.currentOcclusionMeta() == startMeta"))
        XCTAssertTrue(capture.contains("checkUniformDark: false"))
        XCTAssertTrue(capture.contains("checkUniformDark: true"))
        XCTAssertGreaterThanOrEqual(capture.components(separatedBy: "await Self.runDetachedCancellable").count - 1, 2,
                                    "both base dark check and browser overlay filter+composite must run detached")
        XCTAssertTrue(capture.contains("Self.isUniformDarkFrame(baseCG)"))
        XCTAssertTrue(capture.contains("overlay.checkUniformDark && Self.isUniformDarkFrame(overlay.cg)"))
        XCTAssertTrue(capture.contains("Self.compositeBrowserSnapshots("))
        // Re-validation runs after every await before mutating occlusionSnapshotImage.
        let compositedIdx = try XCTUnwrap(capture.range(of: "guard isStillValid(self), let resultCG = composited.image")).lowerBound
        let assignIdx = try XCTUnwrap(capture.range(of: "self.occlusionSnapshotImage = cg")).lowerBound
        XCTAssertLessThan(compositedIdx, assignIdx)
    }
}
