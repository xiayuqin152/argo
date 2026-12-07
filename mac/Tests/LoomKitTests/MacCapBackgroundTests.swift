import Foundation
import XCTest
@testable import LoomKit

final class MacCapBackgroundTests: XCTestCase {
    func testBackgroundBoundary() throws {
        func check(pid: Int32? = 7, front: Int32? = 8, idle: Double = 2, cancelled: Bool = false) throws {
            try MacCapBackgroundPolicy.authorizeTarget(pid, hostPid: 99, frontmostPid: front,
                                                       idleSeconds: idle, cancelled: cancelled)
        }
        XCTAssertNoThrow(try check())
        XCTAssertNoThrow(try check(idle: 1))
        for pid: Int32? in [nil, 0, -1, 99] { XCTAssertThrowsError(try check(pid: pid)) }
        XCTAssertThrowsError(try check(front: nil))
        XCTAssertThrowsError(try check(front: 7))
        for idle in [0, 0.999, -1, Double.nan, .infinity] { XCTAssertThrowsError(try check(idle: idle)) }
        XCTAssertThrowsError(try check(cancelled: true)) { XCTAssertEqual(($0 as? MacCapError)?.code, .aborted) }
        for allow in [false, true] {
            let r = MacCapRequest(id: 1, op: MacCapOp.named("click")!, run: nil, terminal: nil,
                                  args: ["allowForeground": allow])
            if allow { XCTAssertThrowsError(try MacCapBackgroundPolicy.authorizeRequest(r)) }
            else { XCTAssertNoThrow(try MacCapBackgroundPolicy.authorizeRequest(r)) }
        }
        XCTAssertNoThrow(try MacCapBackgroundPolicy.authorizeAction("AXPress"))
        for action in ["AXRaise", "AXOpen", "AXScrollToVisible", "customAction"] {
            XCTAssertThrowsError(try MacCapBackgroundPolicy.authorizeAction(action))
        }
    }

    @MainActor
    func testRunningAppIsNeverReopened() async throws {
        var launches = 0
        for _ in 0..<4 {
            let r = try await MacCapAppOpen.ensureRunning(existingPid: 7) { launches += 1; return 8 }
            XCTAssertEqual(r.pid, 7)
            XCTAssertTrue(r.alreadyRunning)
        }
        XCTAssertEqual(launches, 0)
        let r = try await MacCapAppOpen.ensureRunning(existingPid: nil) { launches += 1; return 8 }
        XCTAssertEqual(r.pid, 8)
        XCTAssertFalse(r.alreadyRunning)
        XCTAssertEqual(launches, 1)
        do {
            _ = try await MacCapAppOpen.ensureRunning(existingPid: nil) { throw MacCapError(.failed, "launch failed") }
            XCTFail("launch failure must reach the caller")
        } catch { XCTAssertEqual((error as? MacCapError)?.code, .failed) }
    }

    func testActivityPersistsAcrossThinkingAndLongCommands() {
        var hold = MacCapActivityHold()
        XCTAssertFalse(hold.working(now: 100))
        hold.begin(); hold.begin()
        hold.end(now: 100)
        XCTAssertTrue(hold.working(now: 1000))
        XCTAssertNil(hold.expiry(now: 1000))
        hold.end(now: 1000)
        XCTAssertTrue(hold.working(now: 1029.99))
        XCTAssertEqual(hold.expiry(now: 1015), 1030)
        hold.end(now: 1010)
        XCTAssertEqual(hold.expiry(now: 1015), 1030, "stray end cannot extend the hold")
        hold.begin()
        XCTAssertTrue(hold.working(now: 1040), "an active command survives expiry")
        hold.end(now: 1040)
        XCTAssertTrue(hold.working(now: 1069.99))
        XCTAssertFalse(hold.working(now: 1070))
        XCTAssertNil(hold.expiry(now: 1070))
        hold.begin(); hold.clearRecent()
        XCTAssertTrue(hold.working(now: 1100), "clearing a display hold preserves in-flight counting")
        hold.end(now: 1100)
        hold.clearRecent()
        XCTAssertFalse(hold.working(now: 1101))
        hold.begin(); hold.reset()
        XCTAssertFalse(hold.working(now: 1050))
        XCTAssertEqual(hold.count, 0)
        XCTAssertEqual(MacCapActivityHold.lingerSeconds, 30)
    }

    func testBoundedScreenshotSizes() throws {
        let landscape = try MacCapScreenshotSize.fit(width: 3024, height: 1740, maxSize: 1280)
        XCTAssertEqual(landscape.width, 1280)
        XCTAssertEqual(landscape.height, 737)
        let portrait = try MacCapScreenshotSize.fit(width: 1000, height: 4000, maxSize: 1280)
        XCTAssertEqual(portrait.width, 320)
        XCTAssertEqual(portrait.height, 1280)
        let small = try MacCapScreenshotSize.fit(width: 100, height: 50, maxSize: 1280)
        XCTAssertEqual(small.width, 100)
        XCTAssertEqual(small.height, 50)
        for (w, h, limit) in [(0.0, 10.0, 1280), (10.0, -1.0, 1280), (.infinity, 100, 1280), (.nan, 100, 1280), (10, 10, 255), (10, 10, 2561)] {
            XCTAssertThrowsError(try MacCapScreenshotSize.fit(width: w, height: h, maxSize: limit))
        }
        let op = MacCapOp.named("screenshot")!
        for args: [String: Any] in [[:], ["maxSize": 256], ["maxSize": 2560]] {
            let r = MacCapRequest(id: 1, op: op, run: nil, terminal: nil, args: args)
            XCTAssertEqual(try MacCapScreenshotSize.maxSize(r), args["maxSize"] as? Int ?? 1280)
        }
        for value: Any in [true, 255, 2561, 700.5, "1280"] {
            XCTAssertThrowsError(try MacCapScreenshotSize.maxSize(MacCapRequest(id: 1, op: op, run: nil, terminal: nil, args: ["maxSize": value])))
        }
    }

    func testPixelClickPlanNamesOnlyTheWindow() throws {
        let bounds = CGRect(x: -400, y: 80, width: 800, height: 600)
        let point = CGPoint(x: 170, y: 300)
        for version in [14, 15, 26, 27] {
            let p = try MacCapBackgroundClick.plan(point: point, bounds: bounds, button: .left, count: 1, macOSMajor: version)
            XCTAssertEqual(p.count, 5)
            XCTAssertEqual(p.map(\.kind), [.move, .down, .up, .down, .up])
            XCTAssertEqual(p.map(\.phase), [2, 1, 2, 3, 3])
            XCTAssertEqual(p.map(\.clickState), [0, 1, 1, 1, 1])
            for i in [0, 3, 4] {
                XCTAssertEqual(p[i].screen, CGPoint(x: -230, y: 380))
                XCTAssertEqual(p[i].windowLocation, version >= 27 ? point : p[i].screen)
            }
            for i in [1, 2] { XCTAssertEqual(p[i].screen, CGPoint(x: -1, y: -1)); XCTAssertEqual(p[i].windowLocation, p[i].screen) }
        }
        for point in [CGPoint(x: -1, y: 0), CGPoint(x: 800, y: 1), CGPoint(x: 0, y: 600), CGPoint(x: CGFloat.nan, y: 0)] {
            XCTAssertThrowsError(try MacCapBackgroundClick.plan(point: point, bounds: bounds, button: .left, count: 1, macOSMajor: 26))
        }
        for (button, count): (MacCapClickButton, Int) in [(.right, 1), (.middle, 1), (.left, 2), (.left, 3)] {
            XCTAssertThrowsError(try MacCapBackgroundClick.plan(point: point, bounds: bounds, button: button, count: count, macOSMajor: 26))
        }
        let upperDisplay = CGRect(x: -332, y: -1080, width: 1920, height: 1080)
        XCTAssertThrowsError(try MacCapBackgroundClick.plan(point: point, bounds: upperDisplay, button: .left, count: 1, macOSMajor: 26))
        XCTAssertNoThrow(try MacCapBackgroundClick.plan(point: point, bounds: upperDisplay, button: .left, count: 1, macOSMajor: 27))
    }

    @MainActor
    func testInputDuringAPairReleasesAndStops() async throws {
        var sent: [String] = []
        var input = false
        do {
            try await MacCapInputSequence.sendPairs([("down1", "up1"), ("down2", "up2")], send: { sent.append($0) },
                beforePair: {
                    try MacCapBackgroundPolicy.authorizeTarget(7, hostPid: 99, frontmostPid: 8,
                                                               idleSeconds: input ? 0 : 2, cancelled: false)
                }, betweenPair: { input = true; throw MacCapError(.aborted, "user input") }, afterPair: {})
            XCTFail("user input should stop this command")
        } catch { XCTAssertEqual((error as? MacCapError)?.code, .aborted) }
        XCTAssertEqual(sent, ["down1", "up1"], "always release; never send the next down")
    }

    func testNativeControlContainsNoForegroundOrClipboardPath() throws {
        for file in ["MacCapControl.swift", "MacCapInput.swift", "MacCapBackgroundInput.swift", "MacCapCapture.swift", "MacCapAX.swift"] {
            let code = try LoomSource.read("MacCap/" + file)
            for forbidden in ["CGWarpMouseCursorPosition", "CGAssociateMouseAndMouseCursorPosition", "post(tap:", "postHID(",
                              "kAXRaiseAction", "kAXFrontmostAttribute", "kAXMainAttribute", "kAXFocusedAttribute as CFString", ".activate(", "NSPasteboard", "MacCapForeground"] {
                XCTAssertFalse(code.contains(forbidden), file + " contains " + forbidden)
            }
        }
        let control = try LoomSource.read("MacCap/MacCapControl.swift")
        XCTAssertTrue(control.contains("try MacCapBackgroundPolicy.authorizeRequest(r)"))
        XCTAssertTrue(control.contains("try MacCapBackgroundInput.authorize(pid)"))
        let focusGate = try LoomSource.slice(control, from: "private func verifyFocus(", to: "private func type(")
        XCTAssertTrue(focusGate.contains("MacCapWindows.cgWindow(for: window, pid: pid), info.onScreen"))
        let native = try LoomSource.read("MacCap/MacCapBackgroundInput.swift")
        for symbol in ["SLEventPostToPid", "CGEventSetWindowLocation", "SLEventSetIntegerValueField"] { XCTAssertTrue(native.contains("dlsym(") && native.contains(symbol)) }
        XCTAssertTrue(native.contains("guard MacCapCenter.shared.backgroundClickEnabled else"))
        XCTAssertTrue(native.contains("guard let spi else"))
        let keyboard = try LoomSource.slice(native, from: "}, beforePair: {", to: "}, afterPair:")
        XCTAssertLessThan(try XCTUnwrap(keyboard.range(of: "try validate()" )).lowerBound,
                          try XCTUnwrap(keyboard.range(of: "try authorize(pid)")).lowerBound,
                          "recheck user input after potentially blocking AX reads")
        XCTAssertTrue(native.contains("current.pid == info.pid") && native.contains("current.bounds == info.bounds") && native.contains("current.onScreen"))
        let bridge = try LoomSource.read("MacCap/MacCapHostBridge.swift")
        let app = try LoomSource.slice(bridge, from: "case .app(let name):", to: "case .path(let raw):")
        XCTAssertTrue(app.contains("MacCapAppOpen.ensureRunning(existingPid: existing?.processIdentifier)"))
        XCTAssertTrue(app.contains("bundleURL?.resolvingSymlinksInPath()"))
        let center = try LoomSource.read("MacCap/MacCapCenter.swift")
        XCTAssertTrue(center.contains("var backgroundClickEnabled = false"))
        XCTAssertTrue(center.contains("activityHold.working(now: now)"))
        XCTAssertTrue(center.contains("activityHold.expiry(now: now)"))
        XCTAssertFalse(center.contains("foreground: MacCapForeground"))
    }

    func testAXBatchSentinelDecodingAndWindowHintMatching() throws {
        // Multi-attribute sentinel decoding filters error sentinels while preserving slot positions.
        let raw: [String] = ["AXButton", "<axError>", "Submit", "<null>", "AXPress"]
        let decoded = try XCTUnwrap(MacCapAXBatchValues.decode(
            count: raw.count,
            expectedCount: 5,
            valueAt: { raw[$0] },
            isSentinel: { $0 == "<axError>" || $0 == "<null>" }
        ))
        XCTAssertEqual(decoded.count, 5)
        XCTAssertEqual(decoded[0], "AXButton")
        XCTAssertNil(decoded[1])
        XCTAssertEqual(decoded[2], "Submit")
        XCTAssertNil(decoded[3])
        XCTAssertEqual(decoded[4], "AXPress")

        // Mismatched count rejects the batch cleanly.
        XCTAssertNil(MacCapAXBatchValues.decode(count: 3, expectedCount: 5, valueAt: { raw[$0] }, isSentinel: { _ in false }))

        // Window hint matching checks pid, frame tolerance (2pt), and exact title.
        let frame = CGRect(x: 100, y: 200, width: 800, height: 600)
        XCTAssertTrue(MacCapWindowMatch.matchesHint(
            pid: 42, frame: frame, title: "Editor",
            candidatePid: 42, candidateBounds: CGRect(x: 101, y: 199, width: 801, height: 599), candidateTitle: "Editor"
        ))
        XCTAssertFalse(MacCapWindowMatch.matchesHint(
            pid: 42, frame: frame, title: "Editor",
            candidatePid: 43, candidateBounds: frame, candidateTitle: "Editor"
        ))
        XCTAssertFalse(MacCapWindowMatch.matchesHint(
            pid: 42, frame: frame, title: "Editor",
            candidatePid: 42, candidateBounds: CGRect(x: 105, y: 200, width: 800, height: 600), candidateTitle: "Editor"
        ))
        XCTAssertFalse(MacCapWindowMatch.matchesHint(
            pid: 42, frame: frame, title: "Editor",
            candidatePid: 42, candidateBounds: frame, candidateTitle: "Other"
        ))

        // Single-window hint reuse requires exact AXUIElement identity AND single AX window
        // so two stacked windows sharing (pid, frame, title) never bypass uniqueness checks.
        XCTAssertTrue(MacCapWindowMatch.canUseSingleWindowHint(
            sameElement: true, axWindowCount: 1,
            pid: 42, frame: frame, title: "Editor",
            candidatePid: 42, candidateBounds: frame, candidateTitle: "Editor"
        ))
        XCTAssertFalse(MacCapWindowMatch.canUseSingleWindowHint(
            sameElement: false, axWindowCount: 1,
            pid: 42, frame: frame, title: "Editor",
            candidatePid: 42, candidateBounds: frame, candidateTitle: "Editor"
        ))
        XCTAssertFalse(MacCapWindowMatch.canUseSingleWindowHint(
            sameElement: true, axWindowCount: 2,
            pid: 42, frame: frame, title: "Editor",
            candidatePid: 42, candidateBounds: frame, candidateTitle: "Editor"
        ))
        XCTAssertTrue(MacCapWindowMatch.canCacheSingleWindowHint(cgWindowCount: 1, axWindowCount: 1))
        XCTAssertFalse(MacCapWindowMatch.canCacheSingleWindowHint(cgWindowCount: 2, axWindowCount: 1))
        XCTAssertFalse(MacCapWindowMatch.canCacheSingleWindowHint(cgWindowCount: 1, axWindowCount: 2))

        // Pin the AX batching, single-window lookup, ambiguity-safe hint caching, and off-MainActor validation wiring.
        let ax = try LoomSource.read("MacCap/MacCapAX.swift")
        XCTAssertTrue(ax.contains("AXUIElementCopyMultipleAttributeValues("))
        XCTAssertTrue(ax.contains("AXValueGetType(value as! AXValue) == .axError"))
        XCTAssertTrue(ax.contains("CGWindowListCopyWindowInfo([.optionIncludingWindow], id)"))
        XCTAssertTrue(ax.contains("CFEqual(hint.element, window)"))
        XCTAssertTrue(ax.contains("MacCapWindowMatch.canUseSingleWindowHint("))
        XCTAssertTrue(ax.contains("MacCapWindowMatch.canCacheSingleWindowHint("))
        let axWindowSlice = try LoomSource.slice(ax, from: "static func axWindow(for info: Info)", to: "static func cgWindow(for window:")
        XCTAssertFalse(axWindowSlice.contains("WindowHintCache.shared.set("), "axWindow must not blindly populate single-window hint cache")

        let control = try LoomSource.read("MacCap/MacCapControl.swift")
        XCTAssertTrue(control.contains("AX.multiple(app, [kAXFocusedUIElementAttribute, kAXFocusedWindowAttribute])"))
        let verifySyncSlice = try LoomSource.slice(control, from: "nonisolated private static func verifyFocusSync(", to: "private func type(")
        XCTAssertTrue(verifySyncSlice.contains("if let windowID"), "known CGWindowID must be verified directly without re-resolving via cgWindow(for:)")
        let native = try LoomSource.read("MacCap/MacCapBackgroundInput.swift")
        XCTAssertTrue(native.contains("Task.detached(priority: .userInitiated)"))
        let onboarding = try LoomSource.read("MacCap/MacCapOnboarding.swift")
        XCTAssertTrue(onboarding.contains("Notification.Name(\"Argo.MacCapPermissions.didChange\")"))
    }

    func testGlobalAXTimeoutAndOffMainActorControlWiring() throws {
        let ax = try LoomSource.read("MacCap/MacCapAX.swift")
        let sysWide = try LoomSource.slice(ax, from: "private static let systemWideElement", to: "static func trusted()")
        XCTAssertTrue(sysWide.contains("AXUIElementCreateSystemWide()"))
        XCTAssertTrue(sysWide.contains("AXUIElementSetMessagingTimeout(element, 1.5)"))
        XCTAssertTrue(sysWide.contains("static func systemWide() -> AXUIElement"))
        let axApp = try LoomSource.slice(ax, from: "static func app(_ pid: pid_t)", to: "static func raw(")
        XCTAssertTrue(axApp.contains("_ = systemWideElement"))
        XCTAssertTrue(ax.contains("struct Entry: @unchecked Sendable"))

        let control = try LoomSource.read("MacCap/MacCapControl.swift")
        XCTAssertFalse(control.contains("AXUIElementCreateSystemWide()"), "use AX.systemWide() so global 1.5s timeout applies")
        XCTAssertTrue(control.contains("AX.systemWide()"))

        let windowsCase = try LoomSource.slice(control, from: "case \"windows\":", to: "case \"tree\":")
        XCTAssertTrue(windowsCase.contains("Task.detached(priority: .userInitiated)"))
        XCTAssertTrue(windowsCase.contains("MacCapWindows.list("))

        let showFn = try LoomSource.slice(control, from: "private func show(", to: "// MARK: Read")
        XCTAssertTrue(showFn.contains("async"))
        XCTAssertTrue(showFn.contains("Task.detached(priority: .userInitiated)"))

        let setVal = try LoomSource.slice(control, from: "private func setValue(", to: "private func inputTarget(")
        XCTAssertTrue(setVal.contains("async throws -> Outcome"))
        let authIdx = try XCTUnwrap(setVal.range(of: "try MacCapBackgroundInput.authorize(entry.pid)")).lowerBound
        let setAttrIdx = try XCTUnwrap(setVal.range(of: "AXUIElementSetAttributeValue(")).lowerBound
        XCTAssertLessThan(authIdx, setAttrIdx, "authorize(pid) must run on @MainActor immediately before AXUIElementSetAttributeValue")

        let performStart = try XCTUnwrap(control.range(of: "private func perform("))
        let performFn = String(control[performStart.lowerBound...])
        XCTAssertTrue(performFn.contains("async throws"))
        let perfAuth = try XCTUnwrap(performFn.range(of: "try MacCapBackgroundInput.authorize(pid)")).lowerBound
        let perfAct = try XCTUnwrap(performFn.range(of: "AXUIElementPerformAction(")).lowerBound
        XCTAssertLessThan(perfAuth, perfAct, "authorize(pid) must run on @MainActor immediately before AXUIElementPerformAction")
    }

    func testDisplayScaleSelectionUsesQuartzCoordinatesWithoutNSScreen() throws {
        // Quartz coordinates: primary display at (0, 0), upper display has negative Y, lower display positive Y.
        let primary = CGRect(x: 0, y: 0, width: 1512, height: 982)
        let upper = CGRect(x: -204, y: -1080, width: 1920, height: 1080)
        let lower = CGRect(x: 0, y: 982, width: 1920, height: 1080)
        let displays = [primary, upper, lower]

        // Window entirely on upper (negative Y) display.
        XCTAssertEqual(
            MacCapScreenshotSize.bestDisplayIndex(for: CGRect(x: 100, y: -900, width: 800, height: 600), displays: displays),
            1
        )
        // Window entirely on lower display.
        XCTAssertEqual(
            MacCapScreenshotSize.bestDisplayIndex(for: CGRect(x: 50, y: 1100, width: 600, height: 400), displays: displays),
            2
        )
        // Straddling primary and upper: larger overlap on upper (height 400 vs 200).
        XCTAssertEqual(
            MacCapScreenshotSize.bestDisplayIndex(for: CGRect(x: 100, y: -400, width: 500, height: 600), displays: displays),
            1
        )
        // Straddling primary and upper: larger overlap on primary (height 450 vs 150).
        XCTAssertEqual(
            MacCapScreenshotSize.bestDisplayIndex(for: CGRect(x: 100, y: -150, width: 500, height: 600), displays: displays),
            0
        )
        // Offscreen, zero-size, or non-finite frames return nil.
        XCTAssertNil(MacCapScreenshotSize.bestDisplayIndex(for: CGRect(x: 5000, y: 5000, width: 300, height: 200), displays: displays))
        XCTAssertNil(MacCapScreenshotSize.bestDisplayIndex(for: CGRect(x: 0, y: 0, width: 0, height: 200), displays: displays))
        XCTAssertNil(MacCapScreenshotSize.bestDisplayIndex(for: CGRect(x: CGFloat.nan, y: 0, width: 300, height: 200), displays: displays))
        XCTAssertNil(MacCapScreenshotSize.bestDisplayIndex(for: CGRect(x: 0, y: 0, width: CGFloat.infinity, height: 200), displays: displays))
        XCTAssertNil(MacCapScreenshotSize.bestDisplayIndex(for: primary, displays: []))

        // Backing scale calculation from CGDisplayMode pixelWidth/width.
        XCTAssertEqual(MacCapScreenshotSize.backingScale(pixelWidth: 3024, width: 1512), 2.0)
        XCTAssertEqual(MacCapScreenshotSize.backingScale(pixelWidth: 1920, width: 1920), 1.0)
        XCTAssertEqual(MacCapScreenshotSize.backingScale(pixelWidth: 0, width: 1920), 2.0)
        XCTAssertEqual(MacCapScreenshotSize.backingScale(pixelWidth: 1920, width: 0, fallback: 1.5), 1.5)
        XCTAssertEqual(MacCapScreenshotSize.backingScale(pixelWidth: -100, width: 100), 2.0)

        let capture = try LoomSource.read("MacCap/MacCapCapture.swift")
        XCTAssertFalse(capture.contains("NSScreen"), "MacCapCapture must not read NSScreen off MainActor or mix AppKit/Quartz coordinates")
        XCTAssertTrue(capture.contains("MacCapScreenshotSize.bestDisplayIndex("))
        XCTAssertTrue(capture.contains("CGDisplayCopyDisplayMode("))
        XCTAssertTrue(capture.contains("MacCapScreenshotSize.backingScale("))
    }
}
