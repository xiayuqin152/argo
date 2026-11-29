import Foundation
import XCTest
@testable import LoomKit

private final class FakeKeepAwakeAssertion: KeepAwakeAssertion {
    var begins = 0
    var ends = 0
    var held = false
    var result = true

    func begin() -> Bool {
        begins += 1
        held = result
        return result
    }

    func end() {
        ends += 1
        held = false
    }
}

final class KeepAwakeTests: XCTestCase {
    private func fixture(_ name: String) throws -> Data {
        try Data(contentsOf: URL(fileURLWithPath: #filePath).deletingLastPathComponent()
            .appendingPathComponent("Fixtures/\(name)"))
    }

    func testModeDecisionIncludesEveryOnlineHostAndRejectsOfflineState() {
        let working = KeepAwakePage(online: true, working: true)
        let waiting = KeepAwakePage(online: true, working: false)
        let offline = KeepAwakePage(online: false, working: true)
        XCTAssertTrue(KeepAwake.holds(mode: .auto, page: working))
        XCTAssertFalse(KeepAwake.holds(mode: .auto, page: waiting), "waiting for an answer releases")
        XCTAssertTrue(KeepAwake.holds(mode: .on, page: waiting))
        XCTAssertFalse(KeepAwake.holds(mode: .off, page: working))
        for mode in KeepAwakeMode.allCases {
            XCTAssertFalse(KeepAwake.holds(mode: mode, page: offline), "offline never holds: \(mode)")
        }
        XCTAssertTrue(KeepAwake.holds(mode: .auto, page: KeepAwakePage(online: true, working: false, phone: true)))
        XCTAssertTrue(KeepAwake.holds(mode: .auto, page: KeepAwakePage(online: true, working: false, browser: true)))
        XCTAssertFalse(KeepAwake.holds(mode: .off, page: KeepAwakePage(online: true, working: true, phone: true, browser: true)))
    }

    func testPageOwnershipCreateReleaseAndDetachAreIdempotent() {
        let assertion = FakeKeepAwakeAssertion()
        let hold = KeepAwakeHold<String>(mode: .auto, assertion: assertion)
        let idle = KeepAwakePage(online: true, working: false)
        let working = KeepAwakePage(online: true, working: true)

        XCTAssertFalse(hold.set(page: idle, owner: "A").activeChanged)
        XCTAssertEqual(assertion.begins, 0)
        XCTAssertTrue(hold.set(page: working, owner: "A").activeChanged)
        XCTAssertTrue(hold.active && assertion.held)
        _ = hold.set(page: working, owner: "A")
        _ = hold.set(page: working, owner: "B")
        XCTAssertEqual(assertion.begins, 1, "repeated reports and another owner do not create another assertion")

        XCTAssertFalse(hold.detach("A").activeChanged, "B still needs the same assertion")
        XCTAssertEqual(assertion.ends, 0)
        XCTAssertTrue(hold.set(page: idle, owner: "B").activeChanged)
        XCTAssertEqual(assertion.ends, 1)
        _ = hold.set(page: idle, owner: "B")
        _ = hold.detach("B")
        _ = hold.detach("missing")
        XCTAssertEqual(assertion.ends, 1, "idle, repeated detach and unknown owners release nothing")

        _ = hold.set(page: working, owner: "A")
        XCTAssertEqual(assertion.begins, 2)
        XCTAssertTrue(hold.detach("A").activeChanged, "page navigation/close releases its contribution")
        XCTAssertEqual(assertion.ends, 2)

        _ = hold.set(mode: .on)
        _ = hold.set(page: idle, owner: "A")
        XCTAssertEqual(assertion.begins, 3, "always needs no working card")
        XCTAssertTrue(hold.set(page: KeepAwakePage(online: false, working: true), owner: "A").activeChanged,
                      "a stale working card on an offline host cannot keep the hold")
        XCTAssertEqual(assertion.ends, 3)
        _ = hold.set(page: working, owner: "A")
        _ = hold.set(mode: .off)
        XCTAssertEqual(assertion.ends, 4)
        XCTAssertFalse(hold.active)
    }

    func testNativeControlOwnersReasonsGraceAndActivityRelease() {
        let assertion = FakeKeepAwakeAssertion()
        let hold = KeepAwakeHold<String>(mode: .auto, assertion: assertion)
        var activityBegins = 0, activityEnds = 0
        let activity = ConnectionActivity<NSObject>(
            begin: { activityBegins += 1; return NSObject() },
            end: { _ in activityEnds += 1 })
        func apply(_ update: KeepAwakeHold<String>.Update) {
            activity.update(live: hold.controlling)
        }

        apply(hold.set(page: KeepAwakePage(online: true, working: true, phone: true, browser: true), owner: "page"))
        XCTAssertEqual(hold.status.reason, "Agent 正在工作、Agent 正在操控手机、Agent 正在操控浏览器")
        apply(hold.set(control: .phone, active: true, owner: "phone-command", now: 10))
        XCTAssertEqual(hold.status.reason, "Agent 正在工作、Agent 正在操控手机、Agent 正在操控浏览器",
                       "another owner never duplicates a reason")
        XCTAssertEqual(assertion.begins, 1)
        XCTAssertEqual(activityBegins, 1)

        apply(hold.set(page: KeepAwakePage(online: true, working: false), owner: "page"))
        XCTAssertEqual(hold.status.reason, "Agent 正在操控手机")
        apply(hold.set(control: .phone, active: false, owner: "phone-command", now: 20))
        XCTAssertFalse(hold.active)
        XCTAssertEqual(assertion.ends, 1)
        XCTAssertEqual(activityEnds, 1)

        apply(hold.set(control: .browser, active: true, owner: "browser-a", now: 30))
        apply(hold.set(control: .browser, active: true, owner: "browser-b", now: 31))
        XCTAssertEqual(assertion.begins, 2)
        XCTAssertEqual(activityBegins, 2)
        apply(hold.set(control: .browser, active: false, owner: "browser-a", now: 32))
        XCTAssertTrue(hold.active, "the concurrent command still owns browser control")
        apply(hold.set(control: .browser, active: false, owner: "browser-b", now: 33))
        XCTAssertTrue(hold.active, "the five-minute recent window is still control")
        XCTAssertEqual(hold.browserExpiry, 33 + KeepAwakeHold<String>.browserLinger)
        apply(hold.expire(now: 33 + KeepAwakeHold<String>.browserLinger - 1))
        XCTAssertTrue(hold.active)
        apply(hold.expire(now: 33 + KeepAwakeHold<String>.browserLinger))
        XCTAssertFalse(hold.active)
        XCTAssertEqual(assertion.ends, 2)
        XCTAssertEqual(activityEnds, 2)

        _ = hold.set(mode: .off)
        apply(hold.set(control: .phone, active: true, owner: "off-phone", now: 400))
        XCTAssertFalse(hold.active, "Off never creates a sleep assertion")
        XCTAssertTrue(activity.isHeld, "Off does not allow App Nap to suspend an active command")
        hold.stop()
        hold.stop()
        XCTAssertFalse(hold.controlling)
        XCTAssertEqual(assertion.ends, 2)
        activity.update(live: hold.controlling)
        XCTAssertEqual(activityEnds, 3)
    }

    func testPhonePageAndRunOwnersDetachOnlyTheirOwnContribution() {
        let assertion = FakeKeepAwakeAssertion()
        let hold = KeepAwakeHold<String>(mode: .auto, assertion: assertion)
        _ = hold.set(page: KeepAwakePage(online: true, working: false, phone: true), owner: "page-a")
        _ = hold.set(page: KeepAwakePage(online: true, working: false, phone: true), owner: "page-b")
        XCTAssertEqual(assertion.begins, 1)
        XCTAssertFalse(hold.detach("page-a").activeChanged, "the other open page still owns phone control")
        XCTAssertTrue(hold.detach("page-b").activeChanged, "the last page disappearing releases")
        XCTAssertEqual(assertion.ends, 1)

        _ = hold.set(control: .phone, active: true, owner: "run-a", now: 10)
        _ = hold.set(control: .phone, active: true, owner: "run-b", now: 11)
        XCTAssertEqual(assertion.begins, 2)
        XCTAssertFalse(hold.detach("run-a").activeChanged, "one run ending cannot release the other run")
        XCTAssertTrue(hold.detach("run-b").activeChanged)
        XCTAssertEqual(assertion.ends, 2)
        _ = hold.detach("run-b")
        XCTAssertEqual(assertion.ends, 2, "repeated terminal-close events are idempotent")
    }

    func testFailedCreateIsNotShownAsActiveAndARealTransitionCanRetry() {
        let assertion = FakeKeepAwakeAssertion()
        assertion.result = false
        let hold = KeepAwakeHold<String>(mode: .auto, assertion: assertion)
        let working = KeepAwakePage(online: true, working: true)
        _ = hold.set(page: working, owner: "A")
        _ = hold.set(page: working, owner: "A")
        XCTAssertEqual(assertion.begins, 1, "an identical report is idempotent even after failure")
        XCTAssertFalse(hold.active && assertion.held)
        XCTAssertFalse(hold.status.active)

        _ = hold.set(page: KeepAwakePage(online: true, working: false), owner: "A")
        assertion.result = true
        _ = hold.set(page: working, owner: "A")
        XCTAssertEqual(assertion.begins, 2)
        XCTAssertTrue(hold.active)
        hold.stop()
        hold.stop()
        XCTAssertEqual(assertion.ends, 1, "quit releases exactly once")
        XCTAssertFalse(hold.active || assertion.held)
    }

    func testAwayMayOutliveItsPageButOffAndQuitReleaseEverything() {
        let assertion = FakeKeepAwakeAssertion()
        let hold = KeepAwakeHold<String>(mode: .off, assertion: assertion)
        _ = hold.set(away: true)
        XCTAssertTrue(hold.active, "the explicit away hold survives window close")
        _ = hold.detach("A")
        XCTAssertEqual(assertion.ends, 0)
        _ = hold.set(away: false)
        XCTAssertEqual(assertion.ends, 1)

        _ = hold.set(away: true)
        hold.stop()
        XCTAssertEqual(assertion.ends, 2)
        _ = hold.set(page: KeepAwakePage(online: true, working: true), owner: "A")
        _ = hold.set(mode: .on)
        hold.stop()
        XCTAssertEqual(assertion.ends, 3)
    }

    func testSettingsDefaultAutoPersistAndBridgeValidation() throws {
        let suite = "KeepAwakeTests.\(UUID().uuidString)"
        let defaults = try XCTUnwrap(UserDefaults(suiteName: suite))
        defer { defaults.removePersistentDomain(forName: suite) }
        XCTAssertEqual(KeepAwakeSettings(defaults: defaults).mode, .auto)
        KeepAwakeSettings(defaults: defaults).mode = .on
        XCTAssertEqual(KeepAwakeSettings(defaults: defaults).mode, .on)
        defaults.set("not-a-mode", forKey: KeepAwakeSettings.key)
        XCTAssertEqual(KeepAwakeSettings(defaults: defaults).mode, .auto)

        XCTAssertEqual(KeepAwakeRequest(body: ["online": true, "working": false, "phone": true, "browser": false]),
                       .page(KeepAwakePage(online: true, working: false, phone: true, browser: false)))
        XCTAssertEqual(KeepAwakeRequest(body: ["mode": "off"]), .mode(.off))
        XCTAssertNil(KeepAwakeRequest(body: ["mode": "yes"]))
        XCTAssertNil(KeepAwakeRequest(body: ["online": "yes", "working": true, "phone": false, "browser": false]))
        XCTAssertNil(KeepAwakeRequest(body: ["online": true, "working": false, "phone": false]))
        XCTAssertNil(KeepAwakeRequest(body: ["online": true]))
        XCTAssertNil(KeepAwakeRequest(body: ["mode": "auto", "online": true, "working": true, "phone": false, "browser": false]),
                       "one message is either a setting or a page report")
    }

    func testNativeStatusCapabilityAndMenuTooltip() {
        let script = NativeBridge.keepAwake(KeepAwakeStatus(mode: .auto, active: true, reason: "Agent 正在操控浏览器"))
        XCTAssertTrue(script.contains(#"{"type":"keepAwake","mode":"auto","active":true,"reason":"Agent 正在操控浏览器"}"#), script)
        XCTAssertTrue(script.contains("n.keepAwake={mode:m.mode,active:m.active,reason:m.reason}"), script)
        XCTAssertTrue(ShellCapability.all.contains(ShellCapability.keepAwake))
        XCTAssertTrue(MenuBarState(keepAwake: true, keepAwakeReason: "Agent 正在操控浏览器").tooltip
            .hasSuffix("保持唤醒中：Agent 正在操控浏览器，已阻止睡眠（屏幕可熄灭）"))
        XCTAssertTrue(MenuBarState(keepAwake: true, keepAwakeReason: "Agent 正在工作、Agent 正在操控手机").tooltip
            .contains("Agent 正在工作、Agent 正在操控手机"))
        XCTAssertFalse(MenuBarState().tooltip.contains("空闲睡眠"))
    }

    // MARK: AppKit / IOKit wiring (not compiled by Linux swift test)

    func testIOPMAndWindowLifecycleWiring() throws {
        let assertion = try LoomSource.read("KeepAwakeAssertion.swift")
        XCTAssertTrue(assertion.contains("kIOPMAssertionTypePreventUserIdleSystemSleep"))
        XCTAssertTrue(assertion.contains("Agent 工作或手机/浏览器操控，已阻止睡眠（屏幕可熄灭）"))
        XCTAssertTrue(assertion.contains("IOPMAssertionRelease(assertionID)"))
        XCTAssertFalse(assertion.contains("PreventUserIdleDisplaySleep"), "the display may sleep")
        XCTAssertFalse(assertion.contains("NoDisplaySleep"), "the display may sleep")
        XCTAssertFalse(assertion.contains("caffeinate"), "no helper process")

        let center = try LoomSource.read("KeepAwakeCenter.swift")
        XCTAssertTrue(center.contains("IOPMKeepAwakeAssertion()"))
        XCTAssertTrue(center.contains("hold.stop()"))
        XCTAssertTrue(center.contains("ProcessInfo.processInfo.beginActivity"))
        XCTAssertTrue(center.contains(".userInitiatedAllowingIdleSystemSleep"))
        XCTAssertFalse(center.contains("idleDisplaySleepDisabled"))
        XCTAssertFalse(center.contains("idleSystemSleepDisabled"), "IOPM alone blocks idle system sleep")

        let tabs = try LoomSource.read("BrowserTabs.swift")
        XCTAssertTrue(tabs.contains("preferences.inactiveSchedulingPolicy = .none"))
        XCTAssertTrue(tabs.contains("agentSchedulingPrevious = preferences.inactiveSchedulingPolicy"))
        XCTAssertTrue(tabs.contains("preferences.inactiveSchedulingPolicy = previous"))
        XCTAssertFalse(tabs.contains("_hiddenPageDOMTimerThrottling"), "public WebKit API only")

        let automation = try LoomSource.read("BrowserAutomation.swift")
        XCTAssertTrue(automation.contains("KeepAwakeCenter.shared.control(.browser, active: true, owner: self)"))
        XCTAssertTrue(automation.contains("defer { if controlsBrowser"))
        XCTAssertTrue(automation.contains("tabs.holdAgentRender(view)"))

        let window = try LoomSource.read("LoomWindow.swift")
        let handler = try LoomSource.slice(window, from: "case \"keepAwake\":", to: "case \"fileDrag\"")
        XCTAssertTrue(handler.contains("KeepAwakeRequest(body: body)"))
        XCTAssertTrue(handler.contains("KeepAwakeCenter.shared.setMode(mode)"))
        XCTAssertTrue(handler.contains("KeepAwakeCenter.shared.update(self, page: page)"))
        XCTAssertEqual(window.components(separatedBy: "KeepAwakeCenter.shared.detach(self)").count - 1, 4,
                       "didCommit, navigation failure, renderer loss and window close all detach")
        XCTAssertTrue(window.contains("KeepAwakeCenter.shared.attach(self)"))

        let app = try LoomSource.read("AppDelegate.swift")
        XCTAssertTrue(app.contains("KeepAwakeCenter.shared.start()") && app.contains("KeepAwakeCenter.shared.stop()"))
        let menu = try LoomSource.read("MenuBarCenter.swift")
        XCTAssertTrue(menu.contains("keepAwake: KeepAwakeCenter.shared.holding"))
        XCTAssertTrue(menu.contains("keepAwakeReason: KeepAwakeCenter.shared.reason"))
        XCTAssertTrue(menu.contains("KeepAwakeCenter.shared.onChange = { [weak self] in self?.refresh() }"))
    }

    // MARK: FT23-01 「我先走了」 local/AC hold

    private func localSnapshot(_ json: String) throws -> AttentionSnapshot {
        try JSONDecoder().decode(AttentionSnapshot.self, from: Data(json.utf8))
    }

    func testLocalAwayWorkingCountAndPowerRules() throws {
        struct File: Decodable { let snapshot: AttentionSnapshot }
        let snapshot = try JSONDecoder().decode(File.self, from: fixture("attention-local-working.json")).snapshot
        XCTAssertEqual(Set(snapshot.agents?.map(\.state) ?? []), ["working", "done", "waiting"])
        XCTAssertEqual(LocalAwake.working(snapshot, online: true), 1)
        XCTAssertEqual(LocalAwake.working(snapshot, online: false), 0)
        XCTAssertEqual(LocalAwake.working(nil, online: true), 0)
        let tasksOnly = try localSnapshot(#"{"waiting":[],"errors":0,"agents":[],"working":2}"#)
        XCTAssertEqual(LocalAwake.working(tasksOnly, online: true), 2)
        XCTAssertEqual(LocalAwake.working(tasksOnly, online: false), 0)

        for (type, want) in [("AC Power", LocalAwake.Power.ac), ("Battery Power", .battery), ("UPS Power", .battery),
                             ("Off Line", .unknown)] {
            XCTAssertEqual(LocalAwake.power(providingType: type), want, type)
        }
        XCTAssertEqual(LocalAwake.power(providingType: nil), .unknown)
        XCTAssertTrue(LocalAwake.hold(enabled: true, power: .ac, working: 1))
        XCTAssertFalse(LocalAwake.hold(enabled: false, power: .ac, working: 1))
        XCTAssertFalse(LocalAwake.hold(enabled: true, power: .battery, working: 1))
        XCTAssertFalse(LocalAwake.hold(enabled: true, power: .unknown, working: 1))
        XCTAssertFalse(LocalAwake.hold(enabled: true, power: .ac, working: 0))
    }

    func testAwayMessageAndWiring() throws {
        XCTAssertEqual(AwayRequest(body: ["on": true, "notify": false, "keepAwake": true]),
                       AwayRequest(on: true, notify: false, keepAwake: true))
        XCTAssertEqual(AwayRequest(body: ["on": false]), AwayRequest(on: false, notify: true, keepAwake: false))
        XCTAssertNil(AwayRequest(body: ["on": "yes"]))
        XCTAssertNil(AwayRequest(body: [:]))
        let script = NativeBridge.away(AwayRequest(on: true, notify: false, keepAwake: true))
        XCTAssertTrue(script.contains(#"{"type":"away","on":true,"notify":false}"#), script)
        XCTAssertTrue(ShellCapability.all.contains(ShellCapability.away))

        let window = try LoomSource.read("LoomWindow.swift")
        let away = try LoomSource.slice(window, from: "case \"away\":", to: "case \"keepAwake\":")
        XCTAssertTrue(away.contains("AwayRequest(body: body)"))
        XCTAssertTrue(away.contains("KeepAwakeCenter.shared.setAway(request.on && request.keepAwake)"))
        let center = try LoomSource.read("KeepAwakeCenter.swift")
        XCTAssertTrue(center.contains("LocalAwake.hold(enabled: awayRequested, power: power, working: localWorking)"))
        XCTAssertTrue(center.contains("if mode == .off { awayRequested = false }"), "quick Off also ends the away hold")
    }
}
