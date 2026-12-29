import Foundation
import XCTest
@testable import LoomKit

/// Stage 62 macOS browser bridge fixes that live in the AppKit target (which
/// Linux `swift test` cannot compile), pinned by source wiring plus the pure
/// LoomKit budget/message checks.
final class Stage62BrowserMacTests: XCTestCase {
    func testAgentEvictionErrorCarriesReloadRecoveryHint() {
        XCTAssertTrue(BrowserMemoryWatchdog.evictionLoadError.contains("3.5 GB"))
        XCTAssertTrue(BrowserMemoryWatchdog.agentEvictionLoadError.hasPrefix(BrowserMemoryWatchdog.evictionLoadError))
        XCTAssertTrue(BrowserMemoryWatchdog.agentEvictionLoadError.contains("（CLI/MCP 可执行 reload 或 goto 重新加载）"))
    }

    func testCallTimeoutHonorsExplicitRequestBudgetAndRemainingDeadline() throws {
        let auto = try LoomSource.read("BrowserAutomation.swift")
        let timeoutFn = try LoomSource.slice(auto, from: "private func callTimeout(", to: "/// Small bounded probe")
        XCTAssertTrue(timeoutFn.contains("if activeRequest?.op == \"ask-user\""))
        XCTAssertTrue(timeoutFn.contains("activeGate?.remainingSeconds(cap: BrowserCallBudget.maximum)"))
        XCTAssertTrue(timeoutFn.contains("BrowserCallBudget.timeout(cap: cap, requestedMilliseconds: activeRequest?.number(\"timeout\")"))
        XCTAssertTrue(timeoutFn.contains("remainingSeconds: remaining)"))

        let framesFn = try LoomSource.slice(auto, from: "private func frames(_ view: LoomBrowserView)", to: "private func agent(")
        XCTAssertTrue(framesFn.contains("self?.callTimeout(cap: 15)"))
        let evalFn = try LoomSource.slice(auto, from: "private func evaluate(_ view: WKWebView", to: "private static func jsonSafe")
        XCTAssertTrue(evalFn.contains("timeout: callTimeout(cap: 15)"))
        let snapshotFn = try LoomSource.slice(auto, from: "private func snapshot(_ view: LoomBrowserView", to: "private func waitIdle(")
        XCTAssertTrue(snapshotFn.contains("timeout: callTimeout(cap: 15)"))
        let pdfFn = try LoomSource.slice(auto, from: "private func pdf(", to: "private func paperSize(")
        XCTAssertTrue(pdfFn.contains("timeout: callTimeout(cap: 15)"))
        XCTAssertFalse(evalFn.contains("timeout: 15"))
        XCTAssertFalse(snapshotFn.contains("timeout: 15"))
        XCTAssertFalse(pdfFn.contains("view.pdf(configuration: config, timeout: 15)"))
    }

    func testEvalNormalizesWebKitUnsupportedValuesBeforeReturning() throws {
        let auto = try LoomSource.read("BrowserAutomation.swift")
        let norm = try LoomSource.slice(auto, from: "private static let normalizeValueJS", to: "/// Runs in the page's own world")
        for needle in ["const safeStr = (v, fallback) => {",
                       "try { return String(v); } catch (_) { return fallback; }",
                       "const __argoNorm", "new WeakSet()", "'[Circular]'",
                       "Number.isFinite(v) ? v : safeStr(v, 'NaN')",
                       "safeStr(v, '0')", "safeStr(v, '[Symbol]')", "safeStr(v, '[Function]')",
                       "typeof Node !== 'undefined' && v instanceof Node",
                       "v.ownerDocument", "typeof v.cloneNode === 'function'",
                       "Object.defineProperty(object, key, { value: walk(value, seen), enumerable: true, configurable: true, writable: true })",
                       "Object.defineProperty(out, key, { value: walk(value, seen), enumerable: true, configurable: true, writable: true })",
                       "'[object NodeList]'", "'[object HTMLCollection]'", "instanceof Error", "v.toISOString()",
                       "instanceof RegExp", "instanceof URL", "instanceof Map", "instanceof Set"] {
            XCTAssertTrue(norm.contains(needle), "normalizeValueJS missing \(needle)")
        }
        XCTAssertFalse(norm.contains("return typeof v.nodeType === 'number' && typeof v.nodeName === 'string';"),
                       "Node detection must not duck-type plain data objects")
        XCTAssertFalse(norm.contains("out[key] = walk"))
        XCTAssertFalse(norm.contains("object[key] = walk"))
        XCTAssertEqual(norm.components(separatedBy: "String(v)").count - 1, 1,
                       "every String(v) conversion goes through safeStr")
        let evalFn = try LoomSource.slice(auto, from: "private func evaluate(_ view: WKWebView", to: "private static func jsonSafe")
        XCTAssertTrue(evalFn.contains("return __argoNorm(await (\\n\\(js)\\n));"))
        XCTAssertTrue(evalFn.contains("const __argoResult = await (async () => {"))
        XCTAssertTrue(evalFn.contains("return __argoNorm(__argoResult);"))
    }

    func testHeavySpaOpenTimeoutKeepsCommittedInteractivePage() throws {
        let auto = try LoomSource.read("BrowserAutomation.swift")
        let open = try LoomSource.slice(auto, from: "if r.op == \"open\" {", to: "let initialTabs = try requireTabs()")
        let commits = try XCTUnwrap(open.range(of: "let commitsBefore = view.commits"))
        let wait = try XCTUnwrap(open.range(of: "let loaded = try await waitLoad("))
        let committed = try XCTUnwrap(open.range(of: "let committed = view.commits > commitsBefore && view.lastError == nil"))
        let probe = try XCTUnwrap(open.range(of: "let readyState = committed ? await documentReadyState(view) : nil"))
        let interactive = try XCTUnwrap(open.range(of: "guard readyState == \"interactive\" || readyState == \"complete\" else {"))
        let rollback = try XCTUnwrap(open.range(of: "tabsRef?.closeAgentTab(meta.id)"))
        XCTAssertLessThan(commits.lowerBound, wait.lowerBound)
        XCTAssertLessThan(wait.lowerBound, committed.lowerBound)
        XCTAssertLessThan(committed.lowerBound, probe.lowerBound)
        XCTAssertLessThan(probe.lowerBound, interactive.lowerBound)
        XCTAssertLessThan(interactive.lowerBound, rollback.lowerBound, "only non-interactive/failed opens roll back")

        let probeFn = try LoomSource.slice(auto, from: "private func documentReadyState(", to: "private func waitLoad(")
        XCTAssertTrue(probeFn.contains("\"return document.readyState\""))
        XCTAssertTrue(probeFn.contains("let timeout = probeTimeout()"))
        XCTAssertTrue(probeFn.contains("guard timeout > 0 else { return nil }"))
    }

    func testEvictionRecoveryValidatesBeforeClearingAndAllowsCloseStop() throws {
        let auto = try LoomSource.read("BrowserAutomation.swift")
        let run = try LoomSource.slice(auto, from: "func run(_ command: BrowserCommand, gate: BrowserGate)", to: "private func focusedTarget(")
        XCTAssertFalse(run.contains("clearMemoryEviction"), "run must not clear eviction before validation")

        let execute = try LoomSource.slice(auto, from: "let initialTabs = try requireTabs()", to: "initialTabs.holdAgentRender(view)")
        let closeStop = try XCTUnwrap(execute.range(of: "if r.op == \"close\" || r.op == \"stop\" {"))
        let validate = try XCTUnwrap(execute.range(of: "try validateEvictedNavigation(r, id: resolvedID, tabs: initialTabs)"))
        let clear = try XCTUnwrap(execute.range(of: "initialTabs.clearMemoryEviction(for: resolvedID)"))
        let target = try XCTUnwrap(execute.range(of: "let (id, view) = try target("))
        XCTAssertLessThan(closeStop.lowerBound, validate.lowerBound)
        XCTAssertLessThan(validate.lowerBound, clear.lowerBound)
        XCTAssertLessThan(clear.lowerBound, target.lowerBound)

        let validateFn = try LoomSource.slice(auto, from: "private func validateEvictedNavigation(", to: "private func target(")
        for needle in ["try currentGate().check()", "throw BrowserError.takenOver", "let target = try checkedURL(",
                       "tabs.loopbackRefusalMessage(for: target)"] {
            XCTAssertTrue(validateFn.contains(needle), "validateEvictedNavigation missing \(needle)")
        }
        let targetFn = try LoomSource.slice(auto, from: "private func target(_ r: BrowserRequest", to: "private func tabResult(")
        XCTAssertTrue(targetFn.contains("BrowserMemoryWatchdog.agentEvictionLoadError"))
    }

    func testBackgroundHoverChoosesOnePathAfterCommit() throws {
        let auto = try LoomSource.read("BrowserAutomation.swift")
        let body = try LoomSource.slice(auto, from: "case \"click\", \"hover\":", to: "case \"fill\":")
        XCTAssertTrue(body.contains("if r.op == \"hover\", view.parked || at.hidden"))
        XCTAssertTrue(body.contains("at.affine.invert(p)"), "remote frames need local coordinates")
        let commit = try XCTUnwrap(body.range(of: "try await commitWrite(view, r"))
        let synthetic = try XCTUnwrap(body.range(of: "syntheticHover(ref, x, y)"))
        let native = try XCTUnwrap(body.range(of: "} else {\n                try mouse(view, .mouseMoved, p, count: 0)"))
        XCTAssertLessThan(commit.lowerBound, synthetic.lowerBound)
        XCTAssertLessThan(synthetic.lowerBound, native.lowerBound)
    }

    func testRemoteFrameActionabilityRemapsBeforeParentHitChecks() throws {
        let frames = try LoomSource.read("BrowserPageFrames.swift")
        let attempt = try LoomSource.slice(frames, from: "func attempt(_ t: BrowserFrameTarget", to: "private func refCallRaw(")
        XCTAssertTrue(attempt.contains("var m: Mapped"))
        let actionable = try XCTUnwrap(attempt.range(of: "return __loomAgent.actionable(ref, action, clip, allowRelocate, historyArgs)"))
        let remap = try XCTUnwrap(attempt.range(of: "m = try await mapped(map.doc(of: t) ?? doc)",
                                               range: actionable.upperBound..<attempt.endIndex))
        let hit = try XCTUnwrap(attempt.range(of: "frameHit(rel, slot, x, y)", range: remap.upperBound..<attempt.endIndex))
        XCTAssertLessThan(actionable.lowerBound, remap.lowerBound)
        XCTAssertLessThan(remap.lowerBound, hit.lowerBound,
                          "parent frameHit probes must use offsets re-read after actionable scrolling")
        XCTAssertTrue(attempt.contains("a.affine = m.affine"))
        XCTAssertTrue(attempt.contains("a.rect = a.localRect.map { m.affine.apply($0) }"))
    }
}
