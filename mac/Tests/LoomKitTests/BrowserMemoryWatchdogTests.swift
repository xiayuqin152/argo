import Foundation
import XCTest
@testable import LoomKit

final class BrowserMemoryWatchdogTests: XCTestCase {
    private let gb: UInt64 = 1024 * 1024 * 1024
    private let mb: UInt64 = 1024 * 1024

    func testThresholdsAndMessages() {
        XCTAssertEqual(BrowserMemoryWatchdog.pollInterval, 5)
        XCTAssertEqual(BrowserMemoryWatchdog.ephemeralHardLimitBytes, 1_500 * mb)
        XCTAssertEqual(BrowserMemoryWatchdog.tabHardLimitBytes, 3_500 * mb)
        XCTAssertEqual(BrowserMemoryWatchdog.parkedSoftLimitBytes, 2_000 * mb)
        XCTAssertTrue(BrowserMemoryWatchdog.evictionLoadError.contains("3.5 GB"))
    }

    func testEvaluateEnforcesHardSoftAndPagePIDExclusionsInOrder() {
        let samples: [BrowserMemoryWatchdog.Sample] = [
            // Shared with Argo's own workspace UI page PID -> strictly excluded even at 10 GB.
            .init(kind: .tab(id: "ui-shared", parked: false, idle: false), pid: 100, footprintBytes: 10 * gb),
            .init(kind: .ephemeral(key: 99), pid: 100, footprintBytes: 10 * gb),
            // Invalid PIDs ignored.
            .init(kind: .tab(id: "no-pid", parked: true, idle: true), pid: 0, footprintBytes: 9 * gb),
            .init(kind: .tab(id: "init-pid", parked: true, idle: true), pid: 1, footprintBytes: 9 * gb),
            // Soft sleep candidate (> 2.0 GB parked idle).
            .init(kind: .tab(id: "parked-heavy", parked: true, idle: true), pid: 201, footprintBytes: 2_000 * mb + 1),
            // Parked but NOT idle (acting/dialog/etc.) -> stays awake below 3.5 GB.
            .init(kind: .tab(id: "parked-busy", parked: true, idle: false), pid: 202, footprintBytes: 2_800 * mb),
            // Visible active tab at 3.5 GB exact boundary -> stays alive.
            .init(kind: .tab(id: "visible-at-limit", parked: false, idle: false), pid: 203, footprintBytes: 3_500 * mb),
            // Visible active tab exceeding 3.5 GB -> hard evicted!
            .init(kind: .tab(id: "runaway-tab", parked: false, idle: false), pid: 204, footprintBytes: 3_500 * mb + 1),
            // Provisional popup exceeding 3.5 GB -> dropped!
            .init(kind: .provisional(id: "p7"), pid: 205, footprintBytes: 4 * gb),
            // Ephemeral view at exact 1.5 GB boundary -> stays alive.
            .init(kind: .ephemeral(key: 1), pid: 206, footprintBytes: 1_500 * mb),
            // Ephemeral view exceeding 1.5 GB -> released first!
            .init(kind: .ephemeral(key: 2), pid: 207, footprintBytes: 1_500 * mb + 1),
        ]

        let actions = BrowserMemoryWatchdog.evaluate(samples: samples, pagePID: 100, pressure: .normal)
        XCTAssertEqual(actions, [
            .releaseEphemeral(key: 2, pid: 207, footprintBytes: 1_500 * mb + 1),
            .evictTab(id: "runaway-tab", pid: 204, footprintBytes: 3_500 * mb + 1),
            .dropProvisional(id: "p7", pid: 205, footprintBytes: 4 * gb),
            .softSleepTab(id: "parked-heavy", pid: 201, footprintBytes: 2_000 * mb + 1),
        ])
    }

    func testCriticalPressureSoftSleepsIdleParkedTabsBelowSoftLimit() {
        let samples: [BrowserMemoryWatchdog.Sample] = [
            .init(kind: .tab(id: "parked-idle-small", parked: true, idle: true), pid: 301, footprintBytes: 400 * mb),
            .init(kind: .tab(id: "parked-busy-small", parked: true, idle: false), pid: 302, footprintBytes: 400 * mb),
            .init(kind: .tab(id: "visible-small", parked: false, idle: true), pid: 303, footprintBytes: 400 * mb),
        ]
        XCTAssertEqual(BrowserMemoryWatchdog.evaluate(samples: samples, pagePID: 100, pressure: .normal), [])
        XCTAssertEqual(BrowserMemoryWatchdog.evaluate(samples: samples, pagePID: 100, pressure: .warning), [])
        XCTAssertEqual(
            BrowserMemoryWatchdog.evaluate(samples: samples, pagePID: 100, pressure: .critical),
            [.softSleepTab(id: "parked-idle-small", pid: 301, footprintBytes: 400 * mb)]
        )
    }

    func testSharedRunawayPIDEvictsAllTabsSharingThatProcess() {
        let samples: [BrowserMemoryWatchdog.Sample] = [
            .init(kind: .tab(id: "t1", parked: false, idle: false), pid: 444, footprintBytes: 5 * gb),
            .init(kind: .tab(id: "t2", parked: true, idle: true), pid: 444, footprintBytes: 5 * gb),
        ]
        XCTAssertEqual(
            BrowserMemoryWatchdog.evaluate(samples: samples, pagePID: 100),
            [
                .evictTab(id: "t1", pid: 444, footprintBytes: 5 * gb),
                .evictTab(id: "t2", pid: 444, footprintBytes: 5 * gb),
            ]
        )
    }

    func testProcessIdentityMatchingPreventsRecycledPIDKill() {
        let start = BrowserProcessStartTime(uid: 501, sec: 1_700_000_000, usec: 123_456)
        XCTAssertTrue(BrowserProcessMemory.matchesExpectedProcess(current: start, expected: start, currentUID: 501))
        // Different UID
        XCTAssertFalse(BrowserProcessMemory.matchesExpectedProcess(current: start, expected: start, currentUID: 502))
        XCTAssertFalse(BrowserProcessMemory.matchesExpectedProcess(
            current: BrowserProcessStartTime(uid: 0, sec: 1_700_000_000, usec: 123_456),
            expected: start,
            currentUID: 501
        ))
        // Recycled PID with newer start timestamp
        XCTAssertFalse(BrowserProcessMemory.matchesExpectedProcess(
            current: BrowserProcessStartTime(uid: 501, sec: 1_700_000_001, usec: 123_456),
            expected: start,
            currentUID: 501
        ))
        XCTAssertFalse(BrowserProcessMemory.matchesExpectedProcess(
            current: BrowserProcessStartTime(uid: 501, sec: 1_700_000_000, usec: 123_457),
            expected: start,
            currentUID: 501
        ))
        // Missing identity
        XCTAssertFalse(BrowserProcessMemory.matchesExpectedProcess(current: nil, expected: start, currentUID: 501))
        XCTAssertFalse(BrowserProcessMemory.matchesExpectedProcess(current: start, expected: nil, currentUID: 501))
    }

    func testOffscreenCaptureConcurrencyLimits() {
        XCTAssertNil(BrowserOffscreenCaptureLimit.refusal(activeTotal: 0, activeForSourceTab: 0))
        XCTAssertNil(BrowserOffscreenCaptureLimit.refusal(activeTotal: 1, activeForSourceTab: 0))
        XCTAssertEqual(BrowserOffscreenCaptureLimit.refusal(activeTotal: 1, activeForSourceTab: 1)?.code, "busy")
        XCTAssertEqual(BrowserOffscreenCaptureLimit.refusal(activeTotal: 2, activeForSourceTab: 0)?.code, "busy")
        XCTAssertEqual(BrowserOffscreenCaptureLimit.refusal(activeTotal: 3, activeForSourceTab: 1)?.code, "busy")
    }

    func testBrowserSleepUnderMemoryPressureIgnoresEnabledAndAgentGrantButKeepsActiveHolds() {
        XCTAssertEqual(BrowserSleep.hold(.init(enabled: false)), .disabled)
        XCTAssertEqual(BrowserSleep.hold(.init(agentGranted: true)), .agent)

        // Under memory pressure, disabled setting and workspace-wide agentGranted do not hold parked tabs awake.
        XCTAssertNil(BrowserSleep.hold(.init(enabled: false, agentGranted: true), underMemoryPressure: true))

        // Active operations still hold even under memory pressure.
        XCTAssertEqual(BrowserSleep.hold(.init(enabled: false, agentActing: true), underMemoryPressure: true), .agent)
        XCTAssertEqual(BrowserSleep.hold(.init(enabled: false, takeover: true), underMemoryPressure: true), .agent)
        XCTAssertEqual(BrowserSleep.hold(.init(enabled: false, demoOrPick: true), underMemoryPressure: true), .agent)
        XCTAssertEqual(BrowserSleep.hold(.init(enabled: false, renderHeld: true), underMemoryPressure: true), .agent)
        XCTAssertEqual(BrowserSleep.hold(.init(enabled: false, downloading: true), underMemoryPressure: true), .download)
        XCTAssertEqual(BrowserSleep.hold(.init(enabled: false, dialogOpen: true), underMemoryPressure: true), .dialog)
        XCTAssertEqual(BrowserSleep.hold(.init(enabled: false, recording: true), underMemoryPressure: true), .recording)
        XCTAssertEqual(BrowserSleep.hold(.init(enabled: false, unsaved: true), underMemoryPressure: true), .unsaved)
    }

    func testBrowserGateRemainingSecondsRespectsCapAndExpiry() {
        let noDeadline = BrowserGate(deadline: nil) {}
        XCTAssertEqual(noDeadline.remainingSeconds(cap: 15, now: 1_000), 15)

        let far = BrowserGate(deadline: 100_000_000_000) {}
        XCTAssertEqual(far.remainingSeconds(cap: 15, now: 10_000_000_000), 15, accuracy: 0.001)

        let near = BrowserGate(deadline: 13_500_000_000) {}
        XCTAssertEqual(near.remainingSeconds(cap: 15, now: 10_000_000_000), 3.5, accuracy: 0.001)

        let expired = BrowserGate(deadline: 10_000_000_000) {}
        XCTAssertEqual(expired.remainingSeconds(cap: 15, now: 10_000_000_000), 0)
        XCTAssertEqual(expired.remainingSeconds(cap: 15, now: 12_000_000_000), 0)
    }

    @MainActor
    func testBrowserAsyncRaceCompletesTimesOutAndCancelsWithoutHanging() async throws {
        // 1) Synchronous completion inside start.
        let syncVal: Int = try await BrowserAsyncRace.run(
            timeout: 5,
            timeoutError: { BrowserError("timeout", "t") }
        ) { box in
            box.finish(.success(42))
            box.finish(.success(99)) // duplicate finish must be a safe no-op
        }
        XCTAssertEqual(syncVal, 42)

        // 2) Wedged callback loses to monotonic timeout; late callback is ignored.
        var leakedBox: BrowserOneShotContinuation<String>?
        do {
            let _: String = try await BrowserAsyncRace.run(
                timeout: 0.05,
                timeoutError: { BrowserError("timeout", "wedged") }
            ) { box in
                leakedBox = box
            }
            XCTFail("expected timeout")
        } catch let error as BrowserError {
            XCTAssertEqual(error.code, "timeout")
            XCTAssertEqual(error.message, "wedged")
        }
        leakedBox?.finish(.success("too late"))

        // 3) Wedged callback unwinds immediately on Task cancellation.
        var cancelBox: BrowserOneShotContinuation<String>?
        let task = Task { @MainActor () async throws -> String in
            try await BrowserAsyncRace.run(
                timeout: 30,
                timeoutError: { BrowserError("timeout", "should not timeout") }
            ) { box in
                cancelBox = box
            }
        }
        try await Task.sleep(nanoseconds: 20_000_000)
        task.cancel()
        do {
            _ = try await task.value
            XCTFail("expected cancellation")
        } catch is CancellationError {
            // expected
        }
        cancelBox?.finish(.success("late after cancel"))

        // 4) JS result unwrapping handles Void, boxed Optional.none, Optional.some, NSNull, and values.
        XCTAssertNil(BrowserAsyncRace.unwrapJSResult(()))
        let boxedNil: Any = Optional<Any>.none as Any
        XCTAssertNil(BrowserAsyncRace.unwrapJSResult(boxedNil))
        let boxedSome: Any = Optional<Any>.some("ok") as Any
        XCTAssertEqual(BrowserAsyncRace.unwrapJSResult(boxedSome) as? String, "ok")
        XCTAssertTrue(BrowserAsyncRace.unwrapJSResult(NSNull()) is NSNull)
        XCTAssertEqual(BrowserAsyncRace.unwrapJSResult(7) as? Int, 7)
    }

    @MainActor
    func testFrameMapPrunesDeadMainFrameEntries() {
        let map = BrowserFrameMap()
        for i in 1...200 {
            let token = String(format: "%024x", i)
            if i % 2 == 0, let prev = map.mainToken {
                map.gone(token: prev)
            }
            map.report(token: token, isMain: true, url: "https://example.test/\(i)", path: [], width: 1000, height: 700)
        }
        let mainDocs = map.docs.values.filter(\.isMain)
        XCTAssertEqual(mainDocs.count, 1, "dead main-frame docs must be pruned instead of accumulating forever")
        XCTAssertEqual(mainDocs.first?.token, map.mainToken)
        XCTAssertEqual(mainDocs.first?.alive, true)

        // Pagehide on current main keeps it until the next main frame replaces it.
        let current = map.mainToken!
        map.gone(token: current)
        XCTAssertNotNil(map.docs[current])
        let nextToken = String(format: "%024x", 201)
        map.report(token: nextToken, isMain: true, url: "https://example.test/201", path: [], width: 1000, height: 700)
        XCTAssertNil(map.docs[current])
        XCTAssertNotNil(map.docs[nextToken])
    }

    func testFitCoordinatorStartsEmptyUntilLoadedAndScrollbarDoesNotOscillate() {
        // Coordinator must not owe phantom late checks before didFinish calls loaded(now:).
        var coordinator = BrowserFitCoordinator()
        XCTAssertFalse(coordinator.owesLateChecks)
        var preLoadLoop = coordinator.restart(delays: [0.3], mode: .adaptive)!
        XCTAssertEqual(preLoadLoop.next(now: 500_000), .sleep(0.3))
        XCTAssertEqual(preLoadLoop.next(now: 500_000.3), .measure(late: false))
        preLoadLoop.measured(changed: false)
        XCTAssertEqual(preLoadLoop.next(now: 500_000.3), .done)

        coordinator.loaded(now: 500_001)
        XCTAssertTrue(coordinator.owesLateChecks)

        // Classic 15 pt scrollbar toggling across a failed viewport-bound trial must not clear viewportBound.
        var zoom = BrowserTabZoom()
        _ = zoom.navigated(host: nil, prefs: BrowserZoomPrefs())
        // 100% with scrollbar present -> clientWidth = 985, paneWidth = 1000, viewport-following overflow +300.
        XCTAssertEqual(zoom.measured(BrowserFitMeasure(contentWidth: 1285, viewportWidth: 985, paneWidth: 1000)), 0.9)
        // At 90% scrollbar disappears -> clientWidth = 1000/0.9 = 1111.11, still overflows by +300 -> reverts and binds.
        XCTAssertEqual(zoom.measured(BrowserFitMeasure(contentWidth: 1411.11, viewportWidth: 1111.11, paneWidth: 1000)), 1.0)
        // Back at 100% scrollbar returns -> clientWidth = 985, paneWidth still 1000 -> must stay bound (no oscillation!).
        XCTAssertNil(zoom.measured(BrowserFitMeasure(contentWidth: 1285, viewportWidth: 985, paneWidth: 1000)))

        // Same stability even when paneWidth is nil (15 pt scrollbar delta is within scrollbarRoom).
        var zoomNoPane = BrowserTabZoom()
        _ = zoomNoPane.navigated(host: nil, prefs: BrowserZoomPrefs())
        XCTAssertEqual(zoomNoPane.measured(BrowserFitMeasure(contentWidth: 1285, viewportWidth: 985)), 0.9)
        XCTAssertEqual(zoomNoPane.measured(BrowserFitMeasure(contentWidth: 1411.11, viewportWidth: 1111.11)), 1.0)
        XCTAssertNil(zoomNoPane.measured(BrowserFitMeasure(contentWidth: 1285, viewportWidth: 985)))
        // A real pane resize (e.g. +200 pt) retries as expected.
        XCTAssertEqual(zoomNoPane.measured(BrowserFitMeasure(contentWidth: 1500, viewportWidth: 1200)), 0.9)
    }

    func testLifecycleTeardownWatchdogAndBoundedAsyncWiring() throws {
        let tabs = try LoomSource.read("BrowserTabs.swift")
        // Safe private selector wrappers.
        for sel in ["\"_webProcessIdentifier\"", "\"_close\"", "\"_killWebContentProcess\"",
                    "responds(to: Self.webProcessIdentifierSelector)",
                    "responds(to: Self.closeWebPageSelector)",
                    "responds(to: Self.killWebContentProcessSelector)",
                    "unsafeBitCast("] {
            XCTAssertTrue(tabs.contains(sel), "BrowserTabs missing \(sel)")
        }

        // release(_ view:) teardown order and unshared PID kill + 600ms fallback.
        let release = try LoomSource.slice(tabs, from: "private func release(_ view: LoomBrowserView) {", to: "private static func uptimeSeconds()")
        XCTAssertTrue(release.contains("let pid = view.webProcessPID()"))
        XCTAssertTrue(release.contains("let expectedStart = BrowserProcessMemory.processStartTime(pid: pid)"))
        XCTAssertTrue(release.contains("setObserving(view, false, closing: true)"))
        XCTAssertTrue(release.contains("view.frameInfos.removeAll()"))
        XCTAssertTrue(release.contains("view.quote = nil"))
        XCTAssertTrue(release.contains("cueBoxes.removeValue(forKey: view.tabID)?.removeFromSuperview()"))
        XCTAssertTrue(release.contains("cueGenerations.forget(view.tabID)"))
        XCTAssertTrue(release.contains("content.removeAllScriptMessageHandlers()"))
        XCTAssertTrue(release.contains("content.removeAllUserScripts()"))
        XCTAssertTrue(release.contains("if !view.closeWebPage() {\n            view.loadHTMLString(\"\", baseURL: nil)\n        }"))
        XCTAssertTrue(release.contains("view.killWebProcess()"))
        XCTAssertTrue(release.contains("scheduleForceKillWebProcess(pid: pid, expectedStart: expectedStart)"))

        // releaseOffscreenCaptureView teardown.
        let offscreenRelease = try LoomSource.slice(tabs, from: "func releaseOffscreenCaptureView(", to: "private func drop(_ view: LoomBrowserView)")
        XCTAssertTrue(offscreenRelease.contains("content.removeAllScriptMessageHandlers()"))
        XCTAssertTrue(offscreenRelease.contains("content.removeAllUserScripts()"))
        XCTAssertTrue(offscreenRelease.contains("view.killWebProcess()"))
        XCTAssertTrue(offscreenRelease.contains("view.closeWebPage()"))
        XCTAssertTrue(offscreenRelease.contains("scheduleForceKillWebProcess(pid: pid, expectedStart: expectedStart)"))

        // frameReported immediately drops WKFrameInfo on "gone".
        let frameRep = try LoomSource.slice(tabs, from: "func frameReported(_ message: WKScriptMessage)", to: "private static let userAgent")
        XCTAssertTrue(frameRep.contains("view.frameInfos.removeValue(forKey: token)"))

        // webViewWebContentProcessDidTerminate suppresses reload for memory-evicted tabs.
        let crash = try LoomSource.slice(tabs, from: "func webViewWebContentProcessDidTerminate(", to: "// MARK: WKUIDelegate")
        let evictGuard = try XCTUnwrap(crash.range(of: "guard !memoryEvicted.contains(view.tabID), views[view.tabID] === view else { return }")).lowerBound
        let crashReload = try XCTUnwrap(crash.range(of: "reloadAfterCrash(")).lowerBound
        XCTAssertLessThan(evictGuard, crashReload)

        // scheduleFit checks Task.isCancelled after awaiting fitOnce.
        let fit = try LoomSource.slice(tabs, from: "private func scheduleFit(", to: "private func fitOnce(")
        let fitCall = try XCTUnwrap(fit.range(of: "let changed = await self.fitOnce(view)")).lowerBound
        let cancelAfter = try XCTUnwrap(fit.range(of: "guard !Task.isCancelled else { return }", range: fitCall..<fit.endIndex)).lowerBound
        let adoptLoop = try XCTUnwrap(fit.range(of: "view.fitCoordinator.adopt(loop)")).lowerBound
        XCTAssertLessThan(cancelAfter, adoptLoop)

        // VisibleBrowserSurface holds view weakly; windowWillClose closes WebPageProxy & clears handlers.
        let surface = try LoomSource.slice(tabs, from: "struct VisibleBrowserSurface {", to: "func visibleBrowserSurfaces()")
        XCTAssertTrue(surface.contains("weak var view: LoomBrowserView?"))
        let window = try LoomSource.read("LoomWindow.swift")
        let willClose = try LoomSource.slice(window, from: "func windowWillClose(", to: "onClose?(self)")
        XCTAssertTrue(willClose.contains("userContentController.removeAllScriptMessageHandlers()"))
        XCTAssertTrue(willClose.contains("userContentController.removeAllUserScripts()"))
        XCTAssertTrue(willClose.contains("webView.closeWebPage()"))
        let relieve = try LoomSource.slice(window, from: "func relieveMemory(", to: "func windowDidBecomeKey(")
        XCTAssertTrue(relieve.contains("tabs.checkMemoryWatchdog(pressure: level)"))

        // BrowserAutomation has no unowned tabs reference and fast-paths host memory reads.
        let auto = try LoomSource.read("BrowserAutomation.swift")
        XCTAssertFalse(auto.contains("unowned let tabs"))
        XCTAssertFalse(auto.contains("[unowned self]"))
        XCTAssertTrue(auto.contains("private weak var tabsRef: BrowserTabsController?"))
        XCTAssertTrue(auto.contains("private func requireTabs() throws -> BrowserTabsController"))
        XCTAssertTrue(auto.contains("private static let hostMemoryReadOps: Set<String> = ["))
        let autoRun = try LoomSource.slice(auto, from: "func run(_ command: BrowserCommand, gate: BrowserGate)", to: "private func focusedTarget(")
        let fastPath = try XCTUnwrap(autoRun.range(of: "if Self.hostMemoryReadOps.contains(command.op)")).lowerBound
        let renderLoad = try XCTUnwrap(autoRun.range(of: "tabs.webView(for: $0")).lowerBound
        XCTAssertLessThan(fastPath, renderLoad, "console/network/history fast-path must run before webView(for:) or holdAgentRender")

        // scheduleForceKillWebProcess re-verifies PID ownership on @MainActor after the 600ms sleep.
        let forceKill = try LoomSource.slice(tabs, from: "private func scheduleForceKillWebProcess(", to: "private func startMemoryWatchdog()")
        XCTAssertTrue(forceKill.contains("[weak self, weak page]"))
        let sleepCall = try XCTUnwrap(forceKill.range(of: "Task.sleep(nanoseconds: 600_000_000)")).lowerBound
        let recheck = try XCTUnwrap(forceKill.range(of: "self.isWebProcessPIDShared(pid, excluding: nil)")).lowerBound
        let killCall = try XCTUnwrap(forceKill.range(of: "BrowserProcessMemory.forceKillIfSameProcess(pid: pid, expectedStart: expectedStart)")).lowerBound
        XCTAssertLessThan(sleepCall, recheck, "PID ownership must be re-checked after the 600ms sleep")
        XCTAssertLessThan(recheck, killCall, "PID ownership must be re-checked before calling forceKillIfSameProcess")

        // handleFrame re-pushes eviction loadError on workspace switch (.pushTabs).
        let frameHandler = try LoomSource.slice(tabs, from: "private func handleFrame(", to: "private func handleControl(")
        let pushTabsIdx = try XCTUnwrap(frameHandler.range(of: "case .pushTabs:\n                pushTabs()")).lowerBound
        let repushEvicted = try XCTUnwrap(frameHandler.range(of: "for tab in catalog.tabs where tab.ws == ws && memoryEvicted.contains(tab.id)")).lowerBound
        let pushAssistIdx = try XCTUnwrap(frameHandler.range(of: "case .pushAssistance:")).lowerBound
        XCTAssertLessThan(pushTabsIdx, repushEvicted)
        XCTAssertLessThan(repushEvicted, pushAssistIdx)
        XCTAssertTrue(frameHandler.contains("BrowserMemoryWatchdog.evictionLoadError"))

        // webView(for:load:) runs layout() when a newly created view already has a shown pane.
        let webViewFor = try LoomSource.slice(tabs, from: "func webView(for id: String, load: Bool = true)", to: "private func loadInitial(")
        XCTAssertTrue(webViewFor.contains("if panes.shownPane(for: id, ws: tab.ws) != nil { layout() }"))

        // Bounded async wrapper covers all 4 WKWebView async primitives.
        let asyncWrapper = try LoomSource.read("BrowserWebViewAsync.swift")
        for fn in ["func callAsyncJavaScript(", "func evaluateJavaScript(", "func takeSnapshot(", "func pdf(", "BrowserAsyncRace.run("] {
            XCTAssertTrue(asyncWrapper.contains(fn), "BrowserWebViewAsync missing \(fn)")
        }

        // SSO async window.open popup support with per-tab burst rate limiting and per-tab WKProcessPool isolation.
        let tabCfg = try LoomSource.slice(tabs, from: "private func configuration() -> WKWebViewConfiguration {", to: "private func makeView(")
        XCTAssertTrue(tabCfg.contains("config.websiteDataStore = store"))
        XCTAssertTrue(tabCfg.contains("config.processPool = WKProcessPool()"))
        XCTAssertTrue(tabCfg.contains("config.preferences.javaScriptCanOpenWindowsAutomatically = true"))
        let makeViewSrc = try LoomSource.slice(tabs, from: "private func makeView(tabID: String, configuration: WKWebViewConfiguration? = nil)", to: "func webView(for id: String, load: Bool = true)")
        XCTAssertTrue(makeViewSrc.contains("let config = configuration ?? self.configuration()"))
        XCTAssertFalse(makeViewSrc.contains("processPool ="), "popup WKWebViewConfiguration passed from WebKit must keep its opener processPool")
        let offscreenMake = try LoomSource.slice(tabs, from: "func makeOffscreenCaptureView(", to: "func releaseOffscreenCaptureView(")
        XCTAssertTrue(offscreenMake.contains("config.websiteDataStore = store"))
        XCTAssertTrue(offscreenMake.contains("config.processPool = WKProcessPool()"))
        let createPopup = try LoomSource.slice(tabs, from: "func webView(_ webView: WKWebView, createWebViewWith configuration: WKWebViewConfiguration,", to: "func webViewDidClose(")
        XCTAssertTrue(createPopup.contains("BrowserPopupRateGate.classify(action.request.url)"))
        XCTAssertTrue(createPopup.contains("popupRateGate.allow("))
        XCTAssertFalse(createPopup.contains("processPool ="), "createWebViewWith must pass WebKit's popup configuration untouched")

        // Strict-aliasing pointer hygiene for proc_pid_rusage in BrowserMemoryWatchdog.
        let watchdogSrc = try LoomSource.read("BrowserMemoryWatchdog.swift", target: "LoomKit")
        let footprintFn = try LoomSource.slice(watchdogSrc, from: "public static func physicalFootprint(pid: Int32) -> UInt64? {", to: "/// Reads process UID and start timestamp")
        XCTAssertTrue(footprintFn.contains("withUnsafeMutablePointer(to: &info)"))
        XCTAssertTrue(footprintFn.contains("withMemoryRebound(to: rusage_info_t?.self, capacity: 1)"))
        XCTAssertTrue(footprintFn.contains("proc_pid_rusage(pid, RUSAGE_INFO_V4, $0)"))
        XCTAssertFalse(footprintFn.contains("assumingMemoryBound"))

        // Per-(pageHost, cssURL) burst guard in BrowserDarkModeController runs after URL validation and before cache hits.
        let dark = try LoomSource.read("BrowserDarkMode.swift")
        XCTAssertTrue(dark.contains("private var fetchBurstGuard = BrowserDarkFetchBurstGuard()"))
        let fetch = try LoomSource.slice(dark, from: "func fetchCrossOriginResource(", to: "private func storeCache(")
        let validatedIdx = try XCTUnwrap(fetch.range(of: "BrowserDarkFetchPolicy.validatedURL(")).lowerBound
        let guardIdx = try XCTUnwrap(fetch.range(of: "guard fetchBurstGuard.allow(pageURL: pageURL, url: url, now: now) else")).lowerBound
        let guardErrIdx = try XCTUnwrap(fetch.range(of: "return [\"ok\": false, \"error\": \"fetch throttled\"]")).lowerBound
        let cacheGetIdx = try XCTUnwrap(fetch.range(of: "fetchCache.get(cacheKey, now: now)")).lowerBound
        XCTAssertLessThan(validatedIdx, guardIdx, "burst guard runs after URL validation")
        XCTAssertLessThan(guardIdx, guardErrIdx)
        XCTAssertLessThan(guardErrIdx, cacheGetIdx, "burst guard must gate cache hits too so runaway stylesheet loops cannot pump strings across XPC IPC")
        let clearCache = try LoomSource.slice(dark, from: "func clearFetchCache() {", to: "func install(")
        XCTAssertTrue(clearCache.contains("fetchBurstGuard.pruneExpired("))
        let darkShutdown = try LoomSource.slice(dark, from: "func shutdown() {", to: "func update(")
        XCTAssertTrue(darkShutdown.contains("fetchBurstGuard.removeAll()"))
    }

    func testDarkFetchBurstGuardBoundsPerHostURLBurstsAndMemory() throws {
        XCTAssertEqual(BrowserDarkFetchBurstGuard.defaultMaxRequests, 8)
        XCTAssertEqual(BrowserDarkFetchBurstGuard.defaultWindowNs, 10_000_000_000)
        XCTAssertEqual(BrowserDarkFetchBurstGuard.defaultMaxKeys, 256)

        let sec: UInt64 = 1_000_000_000
        var limiter = BrowserDarkFetchBurstGuard()
        let page1 = try XCTUnwrap(URL(string: "https://App.Example.com/doc/1"))
        let page2 = try XCTUnwrap(URL(string: "https://app.example.com/doc/2"))
        let otherHostPage = try XCTUnwrap(URL(string: "https://other.example.com/doc/1"))
        let cssA = try XCTUnwrap(URL(string: "https://cdn.example.com/assets/theme.css"))
        let cssB = try XCTUnwrap(URL(string: "https://cdn.example.com/assets/extra.css"))

        // Safe at now == 0 (no unsigned underflow) and case-insensitive across page paths on the same host.
        for i in 0..<8 {
            let page = (i % 2 == 0) ? page1 : page2
            XCTAssertTrue(limiter.allow(pageURL: page, url: cssA, now: UInt64(i) * sec), "request #\(i + 1) should be allowed")
        }
        // 9th request within 10s window is blocked.
        XCTAssertFalse(limiter.allow(pageURL: page1, url: cssA, now: 8 * sec))
        XCTAssertFalse(limiter.allow(pageURL: page2, url: cssA, now: 10 * sec - 1))

        // Different pageHost or different cssURL remains unaffected.
        XCTAssertTrue(limiter.allow(pageURL: otherHostPage, url: cssA, now: 8 * sec))
        XCTAssertTrue(limiter.allow(pageURL: page1, url: cssB, now: 8 * sec))

        // Sliding window expires exact 10s after the earliest allowed request (t = 0).
        XCTAssertTrue(limiter.allow(pageURL: page1, url: cssA, now: 10 * sec))
        // Immediately hitting again at 10.5s still has 8 active timestamps [1..7, 10] -> blocked.
        XCTAssertFalse(limiter.allow(pageURL: page1, url: cssA, now: 10 * sec + 500_000_000))

        // Bounded key count: expired keys are pruned first, and actively hammered rate-limited keys
        // are retained over older idle keys.
        var bounded = BrowserDarkFetchBurstGuard(maxRequests: 2, windowNs: 10 * sec, maxKeys: 3)
        XCTAssertTrue(bounded.allow(pageHost: "idle.example.com", cssURL: "https://cdn.example.com/idle.css", now: 1 * sec))
        XCTAssertTrue(bounded.allow(pageHost: "loop.example.com", cssURL: "https://cdn.example.com/loop.css", now: 2 * sec))
        XCTAssertTrue(bounded.allow(pageHost: "loop.example.com", cssURL: "https://cdn.example.com/loop.css", now: 3 * sec))
        XCTAssertTrue(bounded.allow(pageHost: "mid.example.com", cssURL: "https://cdn.example.com/mid.css", now: 4 * sec))
        XCTAssertEqual(bounded.count, 3)

        // Hammer the looping key so its lastSeen stays newer than idle.example.com.
        XCTAssertFalse(bounded.allow(pageHost: "loop.example.com", cssURL: "https://cdn.example.com/loop.css", now: 5 * sec))
        // Adding a 4th distinct key evicts the oldest idle key, keeping maxKeys == 3 and keeping loop.example.com blocked.
        XCTAssertTrue(bounded.allow(pageHost: "new.example.com", cssURL: "https://cdn.example.com/new.css", now: 6 * sec))
        XCTAssertEqual(bounded.count, 3)
        XCTAssertFalse(bounded.allow(pageHost: "loop.example.com", cssURL: "https://cdn.example.com/loop.css", now: 7 * sec))

        // pruneExpired drops expired buckets and preserves active ones.
        bounded.pruneExpired(now: 15 * sec)
        XCTAssertEqual(bounded.count, 1) // only new.example.com (t = 6s, expires at 16s) remains
        bounded.pruneExpired(now: 16 * sec)
        XCTAssertEqual(bounded.count, 0)

        // Safe near UInt64.max (no overflow) and removeAll resets state.
        let nearMax = UInt64.max - 5
        XCTAssertTrue(bounded.allow(pageHost: "max.example.com", cssURL: "https://cdn.example.com/m.css", now: nearMax))
        XCTAssertTrue(bounded.allow(pageHost: "max.example.com", cssURL: "https://cdn.example.com/m.css", now: UInt64.max))
        XCTAssertFalse(bounded.allow(pageHost: "max.example.com", cssURL: "https://cdn.example.com/m.css", now: UInt64.max))
        bounded.removeAll()
        XCTAssertEqual(bounded.count, 0)
    }

    func testPopupRateGateSupportsAsyncSSOPopupsAndBlocksPopupStorms() throws {
        XCTAssertEqual(BrowserPopupRateGate.classify(nil), .adopt(try XCTUnwrap(URL(string: "about:blank"))))
        XCTAssertEqual(BrowserPopupRateGate.classify(URL(string: "")), .adopt(try XCTUnwrap(URL(string: "about:blank"))))
        XCTAssertEqual(BrowserPopupRateGate.classify(URL(string: "about:blank#sso")), .adopt(try XCTUnwrap(URL(string: "about:blank"))))
        let loginURL = try XCTUnwrap(URL(string: "https://auth.example.com/oauth/authorize"))
        XCTAssertEqual(BrowserPopupRateGate.classify(loginURL), .adopt(loginURL))
        let customScheme = try XCTUnwrap(URL(string: "myapp://callback"))
        XCTAssertEqual(BrowserPopupRateGate.classify(customScheme), .external(customScheme))
        XCTAssertEqual(BrowserPopupRateGate.classify(URL(string: "https://")), .reject)

        var gate = BrowserPopupRateGate(maxAutomatic: 4, windowSeconds: 10)
        for i in 0..<4 {
            XCTAssertTrue(gate.allow(tab: "t1", automatic: true, now: 100 + Double(i)))
        }
        XCTAssertFalse(gate.allow(tab: "t1", automatic: true, now: 104), "5th automatic popup within 10s blocked")
        XCTAssertTrue(gate.allow(tab: "t1", automatic: false, now: 104), "explicit user navigation popup still allowed")
        XCTAssertTrue(gate.allow(tab: "t2", automatic: true, now: 104), "independent opener tab unaffected")
        XCTAssertTrue(gate.allow(tab: "t1", automatic: true, now: 111), "sliding window expires after 10s")
        gate.forget("t1")
        XCTAssertTrue(gate.allow(tab: "t1", automatic: true, now: 111))
    }
}
