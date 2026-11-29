import Foundation
import XCTest
@testable import LoomKit

/// FT124-02 「演示中」: no foreground card, no idle takeover, visible in the
/// menu bar and the page's status bar; grants untouched.
final class PresentationTests: XCTestCase {
    func testMenuRowIconAndTooltip() {
        var state = MenuBarState(macActivity: .on)
        guard case .item(let start)? = state.menuEntries.first(where: { if case .item(let e) = $0 { return e.command == .presentation }; return false }) else {
            return XCTFail("no 演示 row")
        }
        XCTAssertEqual(start.title, "开始演示")
        XCTAssertEqual(state.iconSymbol(macEnabled: true), "hand.raised")
        state.presenting = true
        guard case .item(let stop)? = state.menuEntries.first(where: { if case .item(let e) = $0 { return e.command == .presentation }; return false }) else {
            return XCTFail("no 演示 row")
        }
        XCTAssertEqual(stop.title, "结束演示")
        XCTAssertEqual(stop.symbolName, "checkmark")
        XCTAssertEqual(state.iconSymbol(macEnabled: true), "play.rectangle.fill", "the icon carries the mark")
        XCTAssertTrue(state.tooltip.contains("演示中"))
        // Running Mac work still shows first.
        state.macActivity = MacCapabilityActivity(enabled: true, working: 1, foreground: false)
        XCTAssertEqual(state.iconSymbol(macEnabled: true), "hand.point.up.left.fill")
        XCTAssertTrue(state.menuEntries.contains { if case .item(let e) = $0 { return e.command == .disableAll }; return false },
                      "the kill switch is a separate row (D67)")
    }

    func testRefusalAndPageContract() {
        XCTAssertEqual(MacCapPresentation.refusal.code, .denied)
        XCTAssertTrue(MacCapPresentation.refusal.message.hasPrefix("用户正在演示，稍后再试"))
        XCTAssertTrue(ShellCapability.all.contains(ShellCapability.presentation))
        let on = NativeBridge.presentation(on: true)
        XCTAssertTrue(on.contains(#"{"type":"presentation","on":true}"#))
        XCTAssertTrue(on.contains(#"if(m.type==="presentation")n.presentation=!!m.on;"#))
    }

    /// The AppKit call sites, pinned by source (not runnable on Linux).
    func testForegroundRefusesWhilePresenting() throws {
        let control = try LoomSource.read("MacCap/MacCapControl.swift")
        XCTAssertTrue(control.contains("MacCapBackgroundPolicy.authorizeRequest(r)"), "no foreground takeover in either presentation state")
        XCTAssertFalse(control.contains("MacCapForeground"))
        let mode = try LoomSource.read("PresentationMode.swift")
        XCTAssertNil(mode.range(of: "disableAll"), "not the kill switch: grants stay")
        let menu = try LoomSource.read("MenuBarCenter.swift")
        XCTAssertTrue(menu.contains("case .presentation: PresentationMode.shared.toggle()"))
        XCTAssertTrue(menu.contains("presenting: PresentationMode.shared.on"))
        let window = try LoomSource.read("LoomWindow.swift")
        XCTAssertTrue(window.contains("if let on = body[\"on\"] as? Bool { PresentationMode.shared.set(on) }"))
        XCTAssertEqual(window.components(separatedBy: "NativeBridge.presentation(on: PresentationMode.shared.on)").count - 1, 2,
                       "pushed on every load and on every change")
    }
}
