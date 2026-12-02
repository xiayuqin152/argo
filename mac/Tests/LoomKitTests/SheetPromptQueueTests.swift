import Foundation
import XCTest
@testable import LoomKit

final class SheetPromptQueueTests: XCTestCase {
    @MainActor
    func testActiveCancellationDismissesAndResumesOnceEvenWithLateCompletion() async {
        let queue = SheetPromptQueue<String>()
        var capturedHandle: SheetPromptQueue<String>.Handle?
        var presentedCount = 0
        var dismissedCount = 0

        let task = Task { @MainActor in
            await queue.run(
                cancelledResponse: "abort",
                present: { handle in
                    presentedCount += 1
                    capturedHandle = handle
                },
                dismiss: {
                    dismissedCount += 1
                }
            )
        }

        // Wait until the prompt is active.
        while presentedCount == 0 { await Task.yield() }
        XCTAssertEqual(presentedCount, 1)
        XCTAssertEqual(dismissedCount, 0)

        task.cancel()
        let result = await task.value
        XCTAssertEqual(result, "abort")
        XCTAssertEqual(dismissedCount, 1)

        // A late AppKit sheet completion must be ignored without double-resuming.
        capturedHandle?.finish("ok")
    }

    @MainActor
    func testQueuedCancellationNeverPresentsAndResumesImmediately() async {
        let queue = SheetPromptQueue<String>()
        var firstHandle: SheetPromptQueue<String>.Handle?
        var secondPresented = false
        var secondDismissed = false

        let first = Task { @MainActor in
            await queue.run(
                cancelledResponse: "abort",
                present: { firstHandle = $0 },
                dismiss: {}
            )
        }
        while firstHandle == nil { await Task.yield() }

        let second = Task { @MainActor in
            await queue.run(
                cancelledResponse: "abort",
                present: { _ in secondPresented = true },
                dismiss: { secondDismissed = true }
            )
        }
        await Task.yield()
        XCTAssertFalse(secondPresented, "second sheet stays queued while first is active")

        second.cancel()
        let secondResult = await second.value
        XCTAssertEqual(secondResult, "abort")
        XCTAssertFalse(secondPresented)
        XCTAssertFalse(secondDismissed)

        firstHandle?.finish("confirm")
        let firstResult = await first.value
        XCTAssertEqual(firstResult, "confirm")
        XCTAssertFalse(secondPresented)
    }

    @MainActor
    func testAbortAllOnCloseResumesActiveAndQueuedPromptsOnce() async {
        let queue = SheetPromptQueue<String>()
        var firstHandle: SheetPromptQueue<String>.Handle?
        var secondPresented = false
        var firstDismissed = 0

        let first = Task { @MainActor in
            await queue.run(
                cancelledResponse: "abort",
                present: { firstHandle = $0 },
                dismiss: { firstDismissed += 1 }
            )
        }
        while firstHandle == nil { await Task.yield() }

        let second = Task { @MainActor in
            await queue.run(
                cancelledResponse: "abort",
                present: { _ in secondPresented = true },
                dismiss: {}
            )
        }
        await Task.yield()

        queue.abortAll(closing: true)
        let r1 = await first.value
        let r2 = await second.value
        XCTAssertEqual(r1, "abort")
        XCTAssertEqual(r2, "abort")
        XCTAssertEqual(firstDismissed, 1)
        XCTAssertFalse(secondPresented)

        // Late AppKit callback and new prompts after close both stay safe.
        firstHandle?.finish("late")
        let afterClose = await queue.run(
            cancelledResponse: "abort",
            present: { _ in XCTFail("closed queue must never present") },
            dismiss: {}
        )
        XCTAssertEqual(afterClose, "abort")
    }

    @MainActor
    func testAbortByHostTagOnlyAbortsMatchingPrompts() async {
        let queue = SheetPromptQueue<String>()
        let hostA = UUID(), hostB = UUID()
        var handleA: SheetPromptQueue<String>.Handle?
        var handleB: SheetPromptQueue<String>.Handle?

        let taskA = Task { @MainActor in
            await queue.run(tag: hostA, cancelledResponse: "abort", present: { handleA = $0 }, dismiss: {})
        }
        while handleA == nil { await Task.yield() }

        let taskB = Task { @MainActor in
            await queue.run(tag: hostB, cancelledResponse: "abort", present: { handleB = $0 }, dismiss: {})
        }
        await Task.yield()

        queue.abort(tag: hostA)
        let resA = await taskA.value
        XCTAssertEqual(resA, "abort")
        while handleB == nil { await Task.yield() }

        handleB?.finish("ok-b")
        let resB = await taskB.value
        XCTAssertEqual(resB, "ok-b")
    }

    func testWindowAndBrowserTabsWireSheetPromptQueue() throws {
        let window = try LoomSource.read("LoomWindow.swift")
        XCTAssertTrue(window.contains("private let sheetPrompts = SheetPromptQueue<NSApplication.ModalResponse>()"))
        XCTAssertTrue(window.contains("sheetPrompts.abort(tag: id)"))
        XCTAssertTrue(window.contains("sheetPrompts.abortAll(closing: true)"))

        let tabs = try LoomSource.read("BrowserTabs.swift")
        XCTAssertTrue(tabs.contains("private let sheetPrompts = SheetPromptQueue<NSApplication.ModalResponse>()"))
        XCTAssertTrue(tabs.contains("sheetPrompts.abortAll(closing: closed)"))
        XCTAssertTrue(tabs.contains("await presentNativeAlert(alert, on: window)"))
    }
}
