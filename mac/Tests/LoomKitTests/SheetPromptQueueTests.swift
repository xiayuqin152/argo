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

    @MainActor
    func testAbortDocumentOrTabTagDismissesActiveAndQueuedWhilePreservingOtherTags() async {
        let queue = SheetPromptQueue<String>()
        let docTag = UUID(), hostTag = UUID()
        var docHandle: SheetPromptQueue<String>.Handle?
        var docQueuedPresented = false
        var docDismissed = 0
        var hostHandle: SheetPromptQueue<String>.Handle?

        let activeDoc = Task { @MainActor in
            await queue.run(tag: docTag, cancelledResponse: "abort",
                            present: { docHandle = $0 },
                            dismiss: { docDismissed += 1 })
        }
        while docHandle == nil { await Task.yield() }

        let queuedDoc = Task { @MainActor in
            await queue.run(tag: docTag, cancelledResponse: "abort",
                            present: { _ in docQueuedPresented = true },
                            dismiss: {})
        }
        let queuedHost = Task { @MainActor in
            await queue.run(tag: hostTag, cancelledResponse: "abort",
                            present: { hostHandle = $0 },
                            dismiss: {})
        }
        await Task.yield()

        queue.abort(tag: docTag)
        let rActive = await activeDoc.value
        let rQueued = await queuedDoc.value
        XCTAssertEqual(rActive, "abort")
        XCTAssertEqual(rQueued, "abort")
        XCTAssertEqual(docDismissed, 1)
        XCTAssertFalse(docQueuedPresented)

        while hostHandle == nil { await Task.yield() }
        hostHandle?.finish("ok-host")
        let rHost = await queuedHost.value
        XCTAssertEqual(rHost, "ok-host")
    }

    func testWindowAndBrowserTabsWireSheetPromptQueue() throws {
        let window = try LoomSource.read("LoomWindow.swift")
        XCTAssertTrue(window.contains("private let sheetPrompts = SheetPromptQueue<NSApplication.ModalResponse>()"))
        XCTAssertTrue(window.contains("private let documentPromptTag = UUID()"))
        XCTAssertTrue(window.contains("sheetPrompts.abort(tag: id)"))
        XCTAssertTrue(window.contains("sheetPrompts.abortAll(closing: true)"))
        let load = try LoomSource.slice(window, from: "private func load() {", to: "webView.load(")
        XCTAssertTrue(load.contains("sheetPrompts.abort(tag: documentPromptTag)"), load)
        let commit = try LoomSource.slice(window, from: "func webView(_ webView: WKWebView, didCommit navigation: WKNavigation!)", to: "private func reportSystemOpenRefusal(")
        XCTAssertTrue(commit.contains("sheetPrompts.abort(tag: documentPromptTag)"), commit)
        let crash = try LoomSource.slice(window, from: "func webViewWebContentProcessDidTerminate(_ webView: WKWebView)", to: "private func exportConfiguration(")
        XCTAssertTrue(crash.contains("sheetPrompts.abort(tag: documentPromptTag)"), crash)
        let openPanel = try LoomSource.slice(window, from: "runOpenPanelWith parameters: WKOpenPanelParameters", to: "func webView(_ webView: WKWebView, createWebViewWith")
        XCTAssertTrue(openPanel.contains("tag: documentPromptTag"), openPanel)
        let jsModal = try LoomSource.slice(window, from: "private func showJSModalAlert(", to: "private func showAlert(_ alert: NSAlert")
        XCTAssertTrue(jsModal.contains("showAlert(alert, host: documentPromptTag)"), jsModal)

        let tabs = try LoomSource.read("BrowserTabs.swift")
        XCTAssertTrue(tabs.contains("private let sheetPrompts = SheetPromptQueue<NSApplication.ModalResponse>()"))
        XCTAssertTrue(tabs.contains("sheetPrompts.abortAll(closing: closed)"))
        XCTAssertTrue(tabs.contains("let promptTag = UUID()"))
        XCTAssertTrue(tabs.contains("private func presentNativeAlert(_ alert: NSAlert, on window: NSWindow, tag: UUID? = nil)"))
        XCTAssertTrue(tabs.contains("private func presentNativeOpenPanel(_ panel: NSOpenPanel, on window: NSWindow, tag: UUID? = nil)"))
        XCTAssertTrue(tabs.contains("await presentNativeAlert(alert, on: window, tag: (webView as? LoomBrowserView)?.promptTag)"))
        XCTAssertTrue(tabs.contains("await self.presentNativeAlert(alert, on: window, tag: activeView.promptTag)"))
        let tabsDrop = try LoomSource.slice(tabs, from: "private func drop(_ view: LoomBrowserView) {", to: "private func release(")
        XCTAssertTrue(tabsDrop.contains("sheetPrompts.abort(tag: view.promptTag)"), tabsDrop)
        let tabsCommit = try LoomSource.slice(tabs, from: "func webView(_ webView: WKWebView, didCommit navigation: WKNavigation!) {", to: "view.commits += 1")
        XCTAssertTrue(tabsCommit.contains("sheetPrompts.abort(tag: view.promptTag)"), tabsCommit)
        let tabsCrash = try LoomSource.slice(tabs, from: "func webViewWebContentProcessDidTerminate(_ webView: WKWebView) {", to: "private func reloadAfterCrash(")
        XCTAssertTrue(tabsCrash.contains("sheetPrompts.abort(tag: view.promptTag)"), tabsCrash)
        let tabsPanel = try LoomSource.slice(tabs, from: "runOpenPanelWith parameters:", to: "/// B-12: ask the page to pick dev-machine files")
        XCTAssertTrue(tabsPanel.contains("await presentNativeOpenPanel(panel, on: window, tag: view.promptTag)"), tabsPanel)
        XCTAssertTrue(tabsPanel.contains("await presentNativeOpenPanel(panel, on: window, tag: (webView as? LoomBrowserView)?.promptTag)"), tabsPanel)
        XCTAssertTrue(tabsPanel.contains("guard response != .abort else { return nil }"), tabsPanel)
        XCTAssertFalse(tabsPanel.contains("await panel.beginSheetModal(for: window)"), "BrowserTabs open panel must go through sheetPrompts")
    }
}
