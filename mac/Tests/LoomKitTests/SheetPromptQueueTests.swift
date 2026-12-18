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

    @MainActor
    func testMultiTagSharedQueueSeparatesControllerHostDownloadAndTabAborts() async {
        let queue = SheetPromptQueue<String>()
        let hostA = UUID(), hostB = UUID()
        let ctrlA = UUID(), ctrlB = UUID()
        let dlA = UUID(), dlItemA = UUID(), tab1 = UUID(), tabB = UUID()
        var windowHostAHandle: SheetPromptQueue<String>.Handle?
        var tab1Presented = false
        var downloadPresented = false
        var hostBHandle: SheetPromptQueue<String>.Handle?
        var windowHostADismissed = 0

        // 1. LoomWindow host-level prompt for hostA (e.g. confirmPtydUpgrade / FileTransferCenter).
        let windowHostA = Task { @MainActor in
            await queue.run(
                tag: hostA,
                cancelledResponse: "abort",
                present: { windowHostAHandle = $0 },
                dismiss: { windowHostADismissed += 1 }
            )
        }
        while windowHostAHandle == nil { await Task.yield() }

        // 2. HostA BrowserTabs tab prompt (tagged with host, controller, and tab).
        let tabsA = Task { @MainActor in
            await queue.run(
                tags: [hostA, ctrlA, tab1],
                cancelledResponse: "abort",
                present: { _ in tab1Presented = true },
                dismiss: {}
            )
        }

        // 3. HostA BrowserDownloads prompt (tagged with host, controller, downloads, and item).
        let downloadA = Task { @MainActor in
            await queue.run(
                tags: [hostA, ctrlA, dlA, dlItemA],
                cancelledResponse: "abort",
                present: { _ in downloadPresented = true },
                dismiss: {}
            )
        }

        // 4. HostB BrowserTabs prompt on the same shared window queue.
        let tabsB = Task { @MainActor in
            await queue.run(
                tags: [hostB, ctrlB, tabB],
                cancelledResponse: "abort",
                present: { hostBHandle = $0 },
                dismiss: {}
            )
        }
        await Task.yield()

        // Aborting only downloadA cancels its queued prompt without touching tabs or LoomWindow sheets.
        queue.abort(tag: dlA)
        let resDlA = await downloadA.value
        XCTAssertEqual(resDlA, "abort")
        XCTAssertFalse(downloadPresented)

        // BrowserTabs.abortNativePrompts() aborts ctrlA without cancelling LoomWindow's hostA sheet or hostB.
        queue.abort(tag: ctrlA)
        let resTabsA = await tabsA.value
        XCTAssertEqual(resTabsA, "abort")
        XCTAssertFalse(tab1Presented)
        XCTAssertEqual(windowHostADismissed, 0)
        XCTAssertNil(hostBHandle)

        // LoomWindow.unbind(hostA) aborts hostA's remaining active sheet and promotes hostB cleanly.
        queue.abort(tag: hostA)
        let resWindowA = await windowHostA.value
        XCTAssertEqual(resWindowA, "abort")
        XCTAssertEqual(windowHostADismissed, 1)

        while hostBHandle == nil { await Task.yield() }
        hostBHandle?.finish("ok-b")
        let resTabsB = await tabsB.value
        XCTAssertEqual(resTabsB, "ok-b")
    }

    @MainActor
    func testOnFinishAbortsQueuedHostSheetBeforeNextPromptPresents() async {
        let queue = SheetPromptQueue<String>()
        let hostB = UUID(), ctrlB = UUID(), dlB = UUID()
        let hostC = UUID(), ctrlC = UUID()
        var confirmHandle: SheetPromptQueue<String>.Handle?
        var downloadPresented = false
        var hostCHandle: SheetPromptQueue<String>.Handle?

        // Simulate HostActions.confirmRemove(hostB) active on LoomWindow while a
        // BrowserDownloads sheet for hostB and a sheet for hostC queue behind it.
        let confirmRemove = Task { @MainActor in
            await queue.run(
                tag: hostB,
                cancelledResponse: "abort",
                present: { confirmHandle = $0 },
                dismiss: {},
                onFinish: { answer in
                    if answer == "delete" {
                        queue.abort(tag: hostB)
                    }
                }
            )
        }
        while confirmHandle == nil { await Task.yield() }

        let queuedDownload = Task { @MainActor in
            await queue.run(
                tags: [hostB, ctrlB, dlB],
                cancelledResponse: "abort",
                present: { _ in downloadPresented = true },
                dismiss: {}
            )
        }
        let queuedHostC = Task { @MainActor in
            await queue.run(
                tags: [hostC, ctrlC],
                cancelledResponse: "abort",
                present: { hostCHandle = $0 },
                dismiss: {}
            )
        }
        await Task.yield()

        confirmHandle?.finish("delete")
        let confirmResult = await confirmRemove.value
        let downloadResult = await queuedDownload.value
        XCTAssertEqual(confirmResult, "delete")
        XCTAssertEqual(downloadResult, "abort")
        XCTAssertFalse(downloadPresented, "aborted queued sheet for deleted host must never be handed to AppKit")

        while hostCHandle == nil { await Task.yield() }
        hostCHandle?.finish("ok-c")
        let hostCResult = await queuedHostC.value
        XCTAssertEqual(hostCResult, "ok-c")
    }

    func testWindowAndBrowserTabsWireSheetPromptQueue() throws {
        let window = try LoomSource.read("LoomWindow.swift")
        XCTAssertTrue(window.contains("private let sheetPrompts = SheetPromptQueue<NSApplication.ModalResponse>()"))
        XCTAssertTrue(window.contains("private let documentPromptTag = UUID()"))
        XCTAssertTrue(window.contains("private lazy var browserDownloads = BrowserDownloads(window: window, sheetPrompts: sheetPrompts)"))
        XCTAssertTrue(window.contains("let tabs = BrowserTabsController(hostID: id, page: webView, sheetPrompts: sheetPrompts)"))
        XCTAssertTrue(window.contains("sheetPrompts.abort(tag: id)"))
        XCTAssertTrue(window.contains("sheetPrompts.abortAll(closing: true)"))
        XCTAssertEqual(window.components(separatedBy: "beginSheetModal(").count - 1, 2,
                       "LoomWindow must only call beginSheetModal inside sheetPrompts.run (openPanel + showAlert)")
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
        XCTAssertTrue(tabs.contains("private let sheetPrompts: SheetPromptQueue<NSApplication.ModalResponse>"))
        XCTAssertFalse(tabs.contains("private let sheetPrompts = SheetPromptQueue<NSApplication.ModalResponse>()"),
                       "BrowserTabsController must share LoomWindowController's SheetPromptQueue instead of creating an isolated per-host queue")
        XCTAssertTrue(tabs.contains("private let controllerPromptTag = UUID()"))
        XCTAssertTrue(tabs.contains("sheetPrompts.abort(tag: controllerPromptTag)"))
        XCTAssertFalse(tabs.contains("sheetPrompts.abortAll("),
                       "BrowserTabsController must not close or abort the shared window queue for other hosts")
        XCTAssertTrue(tabs.contains("BrowserDownloads(window: container.window, sheetPrompts: sheetPrompts, promptTags: [hostID, controllerPromptTag]"))
        XCTAssertTrue(tabs.contains("let promptTag = UUID()"))
        XCTAssertTrue(tabs.contains("private func presentNativeAlert(_ alert: NSAlert, on window: NSWindow, tag: UUID? = nil)"))
        XCTAssertTrue(tabs.contains("private func presentNativeOpenPanel(_ panel: NSOpenPanel, on window: NSWindow, tag: UUID? = nil)"))
        XCTAssertTrue(tabs.contains("await presentNativeAlert(alert, on: window, tag: (webView as? LoomBrowserView)?.promptTag)"))
        XCTAssertTrue(tabs.contains("await self.presentNativeAlert(alert, on: window, tag: activeView.promptTag)"))
        XCTAssertEqual(tabs.components(separatedBy: "beginSheetModal(").count - 1, 2,
                       "BrowserTabs must route every NSAlert/NSOpenPanel (including requestNativeGrant) through presentNativeAlert/presentNativeOpenPanel")
        let grant = try LoomSource.slice(tabs, from: "private func requestNativeGrant(ws: String)", to: "/// Page operations that are the user working in that tab")
        XCTAssertTrue(grant.contains("await self.presentNativeAlert(alert, on: window)"), grant)
        XCTAssertFalse(grant.contains("beginSheetModal"), grant)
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

        let downloads = try LoomSource.read("BrowserDownloads.swift")
        XCTAssertTrue(downloads.contains("private let sheetPrompts: SheetPromptQueue<NSApplication.ModalResponse>"))
        XCTAssertTrue(downloads.contains("sheetPrompts.abort(tag: promptTag)"))
        XCTAssertTrue(downloads.contains("sheetPrompts.abort(tag: entry.promptTag)"))
        XCTAssertEqual(downloads.components(separatedBy: "beginSheetModal(").count - 1, 2,
                       "BrowserDownloads must route executable alerts, save panels, and failure alerts through SheetPromptQueue")
        let fail = try LoomSource.slice(downloads, from: "didFailWithError error: Error", to: "func cancelPrompts()")
        XCTAssertTrue(fail.contains("await self.presentAlert(alert, on: window)"), fail)
        XCTAssertFalse(fail.contains("beginSheetModal"), fail)

        let hostActions = try LoomSource.read("HostActions.swift")
        XCTAssertTrue(hostActions.contains("if let controller = window.windowController as? LoomWindowController"))
        XCTAssertTrue(hostActions.contains("controller.presentAlert(alert, host: host, onFinish: onFinish)"))
    }
}
