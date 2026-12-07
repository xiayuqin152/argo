import Foundation
import XCTest
@testable import LoomKit

/// The Loom (AppKit) target cannot run on Linux; these pin the maccap_ux call
/// sites (PM-01/02/03/05) by reading the source. Reverting a call site turns them red.
final class MacCapWiringTests: XCTestCase {
    func testAgentOpenNeverUsesTheForegroundOnlyUIOpener() throws {
        let bridge = try LoomSource.read("MacCap/MacCapHostBridge.swift")
        let inApp = try LoomSource.slice(bridge, from: "if r.string(\"in\") != nil", to: "guard let open else")
        XCTAssertTrue(inApp.contains("throw MacCapError(.denied"))
        XCTAssertFalse(bridge.contains("OpenInAppService.open("))
        let ordinary = try LoomSource.slice(bridge, from: "case .path(let raw):", to: "private static func open(")
        XCTAssertTrue(ordinary.contains("filePolicy().resolveForOpen(raw)"))
    }

    /// PM-01: the switch keeps the grants (D67); nothing resets them.
    func testSwitchGoesThroughThePolicyEngine() throws {
        let center = try LoomSource.read("MacCap/MacCapCenter.swift")
        let set = try LoomSource.slice(center, from: "func setEnabled(", to: "func disableAll(")
        XCTAssertTrue(set.contains("MacCapPolicyEngine.switched($0, on: on)"))
        XCTAssertNil(center.range(of: "grants = [:]"), "no path clears the grants")
        let all = try LoomSource.slice(center, from: "func disableAll(", to: "private func revoke(")
        XCTAssertTrue(all.contains("setEnabled(false, for: host)"), "⌃⌥⌘⎋ is the same switch")
    }

    /// PM-02: a grant that went to ask or off takes back what it allowed.
    func testNarrowedGrantsRevoke() throws {
        let update = try LoomSource.slice(try LoomSource.read("MacCap/MacCapCenter.swift"), from: "func update(", to: "func setEnabled(")
        XCTAssertTrue(update.contains("MacCapPolicyEngine.narrowed(cap, from: before, to: next)"))
        for call in ["narrowed(.tools)", "before.allowAllTools && !next.allowAllTools", "bridges[host]?.abortTools()", "if narrowed(.channels) {", "if narrowed(.phone) { bridges[host]?.revokePhoneChannels() }",
                     "if narrowed(.control) { bridges[host]?.abortControl() }"] {
            XCTAssertTrue(update.contains(call), call)
        }
        let abort = try LoomSource.slice(try LoomSource.read("MacCap/MacCapHostBridge.swift"), from: "func abortControl()", to: "func abortTools()")
        XCTAssertTrue(abort.contains("capability == .control"))
        XCTAssertTrue(abort.contains("controlChain?.cancel()"))
    }

    /// SEC-L2: the card's 「本次会话允许」 is kept per caller in the bridge,
    /// both checks use it, and it ends with the connection or a narrowing.
    func testSessionAnswerStaysWithTheCaller() throws {
        let bridge = try LoomSource.read("MacCap/MacCapHostBridge.swift")
        let ask = try LoomSource.slice(bridge, from: "private func ask(", to: "private struct Box")
        XCTAssertTrue(ask.contains("case \"session\": for cap in caps { sessionGrants.allow(cap, caller: r.grantee) }"))
        XCTAssertFalse(ask.contains("setGrant(.session"), "a card answer never widens the host's grant")
        let execute = try LoomSource.slice(bridge, from: "private func execute(", to: "private func copyBrowserScreenshot(")
        XCTAssertTrue(execute.contains("for need in needs {\n                switch MacCapPolicyEngine.decide(need, policy: center.policy(hostID), session: sessionGrants, caller: r.grantee)"))
        XCTAssertNil(execute.range(of: "MacCapPolicyEngine.decide(cap,"), "no second, session-blind decide")
        XCTAssertTrue(try LoomSource.slice(bridge, from: "func abortAll(", to: "func abortFiles(").contains("sessionGrants.clear()"))
        let update = try LoomSource.slice(try LoomSource.read("MacCap/MacCapCenter.swift"), from: "func update(", to: "func setEnabled(")
        XCTAssertTrue(update.contains("where narrowed(cap) { bridges[host]?.revokeSession(cap) }"))
    }

    /// PM-06/07: one card for everything a call needs, the card text from
    /// MacCapAskText, and the first 「一直允许」 use of each capability announced.
    func testOneCardAndFirstUseNotice() throws {
        let bridge = try LoomSource.read("MacCap/MacCapHostBridge.swift")
        let execute = try LoomSource.slice(bridge, from: "private func execute(", to: "private func copyBrowserScreenshot(")
        XCTAssertTrue(execute.contains("if !asks.isEmpty { try await ask(r, caps: asks, target: target) }"))
        XCTAssertEqual(execute.components(separatedBy: "try await ask(").count - 1, 1, "never two cards for one call")
        XCTAssertTrue(execute.contains("firstUse.shouldNotify(need, grant: center.policy(hostID).grant(need))"))
        let ask = try LoomSource.slice(bridge, from: "private func ask(", to: "private struct Box")
        XCTAssertTrue(ask.contains("MacCapAskText.card("))
        XCTAssertTrue(try LoomSource.slice(bridge, from: "func abortAll(", to: "func abortFiles(").contains("firstUse.clear()"))
    }

    /// PM-11: the Mac 能力 menu lists every dev machine holding a phone channel
    /// on this Mac, and its row closes that machine's phone channel only.
    func testMenuListsPhoneChannelsPerHost() throws {
        let center = try LoomSource.read("MacCap/MacCapCenter.swift")
        let menu = try LoomSource.slice(center, from: "func menuNeedsUpdate(", to: "@objc private func toggleHost(")
        XCTAssertTrue(menu.contains("bridges[host.id]?.hasPhoneChannel == true"))
        XCTAssertTrue(menu.contains("#selector(closePhoneChannel(_:))"))
        let close = try LoomSource.slice(center, from: "@objc private func closePhoneChannel(", to: "@objc func showPermissions(")
        XCTAssertTrue(close.contains("bridges[id]?.revokePhoneChannels()"))
        let hasPhone = try LoomSource.slice(try LoomSource.read("MacCap/MacCapChannels.swift"), from: "var hasPhone: Bool {", to: "func revokePhone()")
        XCTAssertTrue(hasPhone.contains("try service.saved().contains { $0.needsPhone }"))
        XCTAssertFalse(hasPhone.contains("try?"), "BG72-04: a read error is not swallowed")
        XCTAssertTrue(hasPhone.contains("NSLog(") && hasPhone.contains("return true"), "logged, and the row stays so the channel can be closed")
        let a = UUID(), b = UUID()
        XCTAssertEqual(MacCapMenuText.phoneChannels([(a, "devbox"), (b, "gpu")]).map(\.title), ["关闭 devbox 的手机通道", "关闭 gpu 的手机通道"])
        XCTAssertEqual(MacCapMenuText.phoneChannels([(b, "gpu")]).first?.host, b)
    }

    /// PM-03: loomd's phone operations light the menu bar, and end with the connection.
    func testRemoteActivityDrivesTheMenuBar() throws {
        let bridge = try LoomSource.read("MacCap/MacCapHostBridge.swift")
        let handle = try LoomSource.slice(bridge, from: "private func handle(", to: "let request: MacCapRequest")
        let frame = try LoomSource.slice(handle, from: "== \"activity\"", to: "return\n")
        XCTAssertTrue(frame.contains("remote.apply(object)"))
        XCTAssertTrue(frame.contains("case 1:") && frame.contains("center.begin()"))
        XCTAssertTrue(frame.contains("case -1:") && frame.contains("center.end()"))
        XCTAssertTrue(frame.contains("KeepAwakeCenter.shared.control(.phone, active: true"))
        XCTAssertTrue(frame.contains("KeepAwakeCenter.shared.control(.phone, active: false"))
        XCTAssertTrue(handle.contains("== \"phoneControl\""), "user takeover reaches the same native control center")
        let abort = try LoomSource.slice(bridge, from: "func abortAll(", to: "func abortFiles(")
        XCTAssertTrue(abort.contains("for id in remote.reset()"))
        XCTAssertTrue(abort.contains("center.end()"))
        XCTAssertTrue(abort.contains("phoneActivityOwners.removeValue(forKey: id)"))
        XCTAssertTrue(abort.contains("owner: phoneControlOwner"))
    }

    /// 电脑操作不再升级到L3；后台输入出口集中检查用户使用状态。
    func testControlNeverTakesTheForeground() throws {
        let control = try LoomSource.read("MacCap/MacCapControl.swift")
        XCTAssertFalse(control.contains("MacCapForeground"))
        XCTAssertFalse(control.contains("establishFocus"))
        XCTAssertTrue(control.contains("MacCapBackgroundPolicy.authorizeRequest(r)"))
        XCTAssertTrue(control.contains("MacCapBackgroundInput.post("))
    }

    func testReplyEncodesOnceAndReusesISO8601Formatter() throws {
        let bridge = try LoomSource.read("MacCap/MacCapHostBridge.swift")
        XCTAssertTrue(bridge.contains("private static let iso8601 = ISO8601DateFormatter()"))
        let send = try LoomSource.slice(bridge, from: "private func send(", to: "// MARK: Requests")
        XCTAssertTrue(send.contains("guard task != nil, let text = MacCapJSON.encode(object) else { return }"))
        XCTAssertTrue(send.contains("sendEncoded(text)"))
        XCTAssertTrue(send.contains("private func sendEncoded(_ text: String)"))
        let handle = try LoomSource.slice(bridge, from: "private func handle(", to: "private func execute(")
        XCTAssertTrue(handle.contains("if gen == self.generation, self.task != nil"))
        XCTAssertTrue(handle.contains("MacCapJSON.encode(reply)"))
        XCTAssertTrue(handle.contains("self.sendEncoded(text)"))
        XCTAssertFalse(handle.contains("self.send(reply)"), "reply must not be encoded twice")
        let execute = try LoomSource.slice(bridge, from: "private func execute(", to: "private func copyBrowserScreenshot(")
        XCTAssertTrue(execute.contains("Self.iso8601.string(from: Date())"))
        XCTAssertFalse(execute.contains("ISO8601DateFormatter()"), "reuse shared @MainActor formatter")
    }

    func testSimulatorHIDInitUsesRawPointersAndTakeRetainedValue() throws {
        let sim = try LoomSource.read("MacCap/MacSimulatorInput.swift")
        let prepare = try LoomSource.slice(sim, from: "func prepare(", to: "func release(")
        XCTAssertTrue(prepare.contains("typealias Alloc = @convention(c) (AnyClass, Selector) -> UnsafeMutableRawPointer?"))
        XCTAssertTrue(prepare.contains("typealias Initialize = @convention(c) (UnsafeMutableRawPointer, Selector, AnyObject, AutoreleasingUnsafeMutablePointer<NSError?>) -> UnsafeMutableRawPointer?"))
        XCTAssertFalse(prepare.contains("hidClass.alloc()"), "must not bridge alloc() into ARC before raw-pointer initWithDevice:error:")
        let adopted = try XCTUnwrap(prepare.range(of: "Unmanaged<AnyObject>.fromOpaque(raw).takeRetainedValue() as? NSObject"))
        let errCheck = try XCTUnwrap(prepare.range(of: "if let error { throw error }"))
        XCTAssertLessThan(adopted.lowerBound, errCheck.lowerBound, "must adopt +1 raw pointer via takeRetainedValue() before throwing error")
    }
}
