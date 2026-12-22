import Foundation
import XCTest
@testable import LoomKit

/// The Loom (AppKit) target cannot be built or run on Linux, so the perf_audit M2 call-site
/// decision (which thread encodes, which gate runs after it) is pinned by reading the source.
/// Putting the encode back on the main actor, or dropping the gate, turns these red.
final class BrowserScreenshotWiringTests: XCTestCase {
    func testScreenshotEncodesOffTheMainActorAndChecksTheGateAfterIt() throws {
        let body = try LoomSource.slice(try LoomSource.read("BrowserAutomation.swift"),
                             from: "private func screenshot(", to: "private func captureMutationAllowed")
        let detached = try XCTUnwrap(body.range(of: "Task.detached"), "the encode runs in a detached task")
        let value = try XCTUnwrap(body.range(of: "}.value", range: detached.upperBound..<body.endIndex))
        let encode = try XCTUnwrap(body.range(of: "representation(using: .png"))
        XCTAssertTrue(detached.lowerBound < encode.lowerBound && encode.upperBound < value.lowerBound,
                      "representation(using: .png) is inside the detached task, not on the main actor")
        XCTAssertEqual(body.components(separatedBy: "representation(using:").count - 1, 1, "and nowhere else")
        XCTAssertNil(body.range(of: "base64EncodedString"), "base64 is BrowserScreenshotEncoding's, run in the same task")
        XCTAssertTrue(body[detached.lowerBound..<value.lowerBound].contains("BrowserScreenshotEncoding.encode("))
        // The tab may be closed, taken over or the grant revoked while the task runs.
        let after = String(body[value.upperBound...])
        let gate = try XCTUnwrap(after.range(of: "try check(view)"))
        let reply = try XCTUnwrap(after.range(of: "BrowserScreenshotEncoding.reply("))
        XCTAssertTrue(gate.lowerBound < reply.lowerBound, "the gate is checked again before the reply is built or anything is copied")
    }

    func testFocusedTargetDefersAllTargetsAndExcludesMain() throws {
        let source = try LoomSource.read("BrowserAutomation.swift")
        let body = try LoomSource.slice(source, from: "private func focusedTarget(", to: "private func commitWrite(")
        let focus = try XCTUnwrap(body.range(of: "historyFocus(key)"), "historyFocus runs before allTargets")
        let all = try XCTUnwrap(body.range(of: "f.allTargets()"))
        XCTAssertTrue(focus.lowerBound < all.lowerBound, "allTargets is deferred until a child frame is focused")
        XCTAssertTrue(body.contains("$0 != .main"), "exclude .main without dropping same-origin local iframes")
        XCTAssertFalse(body.contains("!$0.isMain"), "same-origin local iframes also have isMain == true")
        XCTAssertTrue(body.contains("candidatesByPath"))
        XCTAssertTrue(body.contains("withThrowingTaskGroup"))
        XCTAssertTrue(body.contains("catch is BrowserFrameStale"))
    }

    func testPDFRepagesAndEncodesOffTheMainActorAndChecksTheGate() throws {
        let source = try LoomSource.read("BrowserAutomation.swift")
        let body = try LoomSource.slice(source, from: "private func pdf(", to: "private func paperSize(")
        XCTAssertTrue(body.contains("\"%PDF-\".utf8"))
        XCTAssertFalse(body.contains("Array(\"%PDF-\".utf8)"))
        let webPDF = try XCTUnwrap(body.range(of: "view.pdf(configuration: config, timeout:"))
        let detached = try XCTUnwrap(body.range(of: "Task.detached"), "PDF repage and base64 run in a detached task")
        let value = try XCTUnwrap(body.range(of: "}.value", range: detached.upperBound..<body.endIndex))
        let midGate = try XCTUnwrap(body.range(of: "try check(view)", range: webPDF.upperBound..<detached.lowerBound),
                                    "check gate after view.pdf before spawning detached work")
        XCTAssertTrue(webPDF.upperBound <= midGate.lowerBound && midGate.upperBound <= detached.lowerBound)
        let inside = body[detached.lowerBound..<value.lowerBound]
        XCTAssertTrue(inside.contains("BrowserAutomation.repage("))
        XCTAssertTrue(inside.contains("BrowserFrames.maxScreenshot"))
        XCTAssertTrue(inside.contains("base64EncodedString()"))
        let after = String(body[value.upperBound...])
        let postGate = try XCTUnwrap(after.range(of: "try check(view)"), "recheck gate after detached PDF work")
        let ret = try XCTUnwrap(after.range(of: "return ["))
        XCTAssertTrue(postGate.lowerBound < ret.lowerBound)
        XCTAssertTrue(source.contains("nonisolated private static func repage("),
                      "repage must be nonisolated so Task.detached runs off @MainActor")
    }

    func testClickGuardsLoopbackRefusalPolling() throws {
        let source = try LoomSource.read("BrowserAutomation.swift")
        XCTAssertTrue(source.contains("private static let loopbackProbeURL = URL(string: \"http://127.0.0.1\")!"))
        let body = try LoomSource.slice(source, from: "case \"click\", \"hover\":", to: "case \"fill\":")
        let mark = try XCTUnwrap(body.range(of: "let mark = tabs.loopbackRefusalMark"))
        let guardPoll = try XCTUnwrap(body.range(of: "if tabs.loopbackRefusalMessage(for: Self.loopbackProbeURL) != nil"))
        let take = try XCTUnwrap(body.range(of: "tabs.takeLoopbackRefusal(after: mark)"))
        XCTAssertTrue(mark.lowerBound < guardPoll.lowerBound && guardPoll.lowerBound < take.lowerBound)
    }

    func testOccludedScreenshotScrollAndSharedPreferencesDoNotStallOrLeak() throws {
        let source = try LoomSource.read("BrowserAutomation.swift")
        let shot = try LoomSource.slice(source, from: "private func screenshot(", to: "private func captureMutationAllowed")
        XCTAssertTrue(shot.contains("var scrolledDuringCapture = false"))
        XCTAssertTrue(shot.contains("let canRestore = tabs.catalog.tab(view.tabID)?.takeover != true"))
        XCTAssertTrue(shot.contains("if canRestore, let originalScroller, scrolledDuringCapture"),
                      "inner scroller restoration runs only when scrolled and not taken over")
        XCTAssertTrue(shot.contains("if canRestore, (mayHaveScrolledWindow || (originalScroller == nil && scrolledDuringCapture))"),
                      "viewport-only screenshot must not call scrollTo when no scroll happened")
        let scroll = try LoomSource.slice(source, from: "private func scrollTo(", to: "private func snapshot(")
        XCTAssertTrue(scroll.contains("setTimeout(finish, 50)"),
                      "scrollTo must resolve via setTimeout when rAF is paused while display-asleep or occluded")

        let tabs = try LoomSource.read("BrowserTabs.swift")
        let sleep = try LoomSource.slice(tabs, from: "private func putToSleep(", to: "private static func sleepFrame(")
        XCTAssertTrue(sleep.contains("config.afterScreenUpdates = view.window?.occlusionState.contains(.visible) == true"))
        let hold = try LoomSource.slice(tabs, from: "func holdAgentRender(", to: "func releaseRender(")
        XCTAssertTrue(hold.contains("ObjectIdentifier(preferences)"),
                      "shared WKPreferences across opener and popup tabs must refcount inactiveSchedulingPolicy")
    }

    func testLoopbackProxyBypassScrollRestoreCleanupAndUserDisconnectWiring() throws {
        let auto = try LoomSource.read("BrowserAutomation.swift")
        let shot = try LoomSource.slice(auto, from: "private func screenshot(", to: "private func captureMutationAllowed")
        let scrollerRestore = try XCTUnwrap(shot.range(of: "await restoreScroll(view, to: originalScroller)"))
        let resetScroller = try XCTUnwrap(shot.range(of: "await resetCaptureScroller(view)"))
        let windowRestore = try XCTUnwrap(shot.range(of: "await restoreScroll(view, to: originalWindow)"))
        XCTAssertTrue(scrollerRestore.lowerBound < resetScroller.lowerBound && resetScroller.lowerBound < windowRestore.lowerBound,
                      "live cleanup must restore inner scroller, reset captureScroller, and then restore original window scroll")
        let restore = try LoomSource.slice(auto, from: "private func restoreScroll(", to: "private func restoreFixed(")
        XCTAssertTrue(restore.contains("checkGate: false"))

        let artifact = try LoomSource.read("ArtifactPreview.swift")
        let content = try LoomSource.slice(artifact, from: "func content()", to: "private final class ArtifactDownloadDelegate")
        XCTAssertTrue(content.contains("config.connectionProxyDictionary = [:]"),
                      "loopback artifact Bearer requests must never traverse the system proxy")

        let diag = try LoomSource.read("DiagExport.swift")
        let part = try LoomSource.slice(diag, from: "nonisolated private static func part(", to: "nonisolated private static func shellLog(")
        XCTAssertTrue(part.contains("Health.session.data(for: request)"),
                      "local diagnostic bundle fetch must use proxy-free loopback session")
        XCTAssertFalse(part.contains("URLSession.shared"))

        let window = try LoomSource.read("LoomWindow.swift")
        let ports = try LoomSource.slice(window, from: "case \"localPorts\":", to: "case \"showConnections\":")
        XCTAssertTrue(ports.contains("routed.disconnectByUser()"))

        let update = try LoomSource.read("AppUpdateCenter.swift")
        let hosts = try LoomSource.slice(update, from: "private func agentHosts(", to: "private enum WaitingChoice")
        XCTAssertTrue(hosts.contains("LocalRuntimeBundle.loadManifest(resources: Bundle.main.resourceURL, arch: arch).manifest.loomd"))
    }
}
