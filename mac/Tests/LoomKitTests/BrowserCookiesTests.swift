import Foundation
import XCTest
@testable import LoomKit

/// U142: third-party cookies in the Argo browser. The WebKit switch itself is
/// private SPI and only exists on a Mac; everything that decides what to do
/// with it runs here against a fake switch.
final class BrowserCookiesTests: XCTestCase {
    /// A data store's ITP switch. `sticky` makes it ignore writes (a WebKit that
    /// accepts the call but does nothing); `available == false` is a WebKit
    /// without the selectors.
    private final class FakeSwitch: TrackingPreventionSwitch {
        var available = true
        var sticky = false
        var enabled: Bool? = true // WebKit's own default for Argo: ITP on
        private(set) var writes: [Bool] = []
        var isAvailable: Bool { available }
        var isEnabled: Bool? { available ? enabled : nil }
        func setEnabled(_ value: Bool) {
            writes.append(value)
            if !sticky { enabled = value }
        }
    }

    private func defaults() throws -> UserDefaults {
        let name = "loom.tests.cookies.\(UUID().uuidString)"
        let defaults = try XCTUnwrap(UserDefaults(suiteName: name))
        addTeardownBlock { defaults.removePersistentDomain(forName: name) }
        return defaults
    }

    // MARK: default and persistence

    func testDefaultIsChromesAllow() throws {
        XCTAssertTrue(BrowserCookies.defaultAllowThirdParty)
        let settings = BrowserCookieSettings(host: UUID(), defaults: try defaults())
        XCTAssertTrue(settings.allowThirdParty, "nothing saved: Chrome's default, allow")
    }

    func testChoiceIsSavedPerHost() throws {
        let store = try defaults()
        let a = UUID(), b = UUID()
        BrowserCookieSettings(host: a, defaults: store).allowThirdParty = false
        XCTAssertFalse(BrowserCookieSettings(host: a, defaults: store).allowThirdParty, "survives a new settings value (a relaunch)")
        XCTAssertTrue(BrowserCookieSettings(host: b, defaults: store).allowThirdParty, "another host keeps its own policy")
        BrowserCookieSettings(host: a, defaults: store).allowThirdParty = true
        XCTAssertTrue(BrowserCookieSettings(host: a, defaults: store).allowThirdParty)
    }

    func testHostKeyIsCaseInsensitive() throws {
        let store = try defaults()
        let id = UUID()
        BrowserCookieSettings(host: id, defaults: store).allowThirdParty = false
        let lowered = try XCTUnwrap(UUID(uuidString: id.uuidString.lowercased()))
        XCTAssertFalse(BrowserCookieSettings(host: lowered, defaults: store).allowThirdParty)
    }

    func testMalformedSavedValueFallsBackToAllow() throws {
        let store = try defaults()
        let id = UUID()
        store.set("nope", forKey: "loom.browser.thirdPartyCookies." + id.uuidString.lowercased())
        XCTAssertTrue(BrowserCookieSettings(host: id, defaults: store).allowThirdParty)
    }

    /// F9: deleting a host removes the policy this Mac saved for it.
    func testRemoveForgetsOnlyThatHostsPolicy() throws {
        let store = try defaults()
        let a = UUID(), b = UUID()
        BrowserCookieSettings(host: a, defaults: store).allowThirdParty = false
        BrowserCookieSettings(host: b, defaults: store).allowThirdParty = false
        BrowserCookieSettings(host: a, defaults: store).remove()
        XCTAssertTrue(BrowserCookieSettings(host: a, defaults: store).allowThirdParty, "back to the default")
        XCTAssertFalse(BrowserCookieSettings(host: b, defaults: store).allowThirdParty, "another host keeps its policy")
        XCTAssertNil(store.object(forKey: "loom.browser.thirdPartyCookies." + a.uuidString.lowercased()))
    }

    // MARK: applying the policy

    func testAllowTurnsItpOffAndTakes() {
        let itp = FakeSwitch()
        let state = BrowserCookies.apply(allowThirdParty: true, to: itp)
        XCTAssertEqual(itp.writes, [false], "allow = ITP off for this store")
        XCTAssertEqual(state, BrowserCookieState(allowThirdParty: true, status: .applied))
        XCTAssertFalse(state.degraded)
    }

    func testBlockTurnsItpOnAndTakes() {
        let itp = FakeSwitch()
        itp.enabled = false
        let state = BrowserCookies.apply(allowThirdParty: false, to: itp)
        XCTAssertEqual(itp.writes, [true], "block = ITP on, WebKit's own behaviour")
        XCTAssertEqual(state, BrowserCookieState(allowThirdParty: false, status: .applied))
        XCTAssertFalse(state.degraded)
    }

    func testApplyingTwiceIsHarmless() {
        let itp = FakeSwitch()
        _ = BrowserCookies.apply(allowThirdParty: true, to: itp)
        let again = BrowserCookies.apply(allowThirdParty: true, to: itp)
        XCTAssertEqual(again.status, .applied)
        XCTAssertEqual(itp.enabled, false)
    }

    func testTogglingMovesTheStoreBothWays() {
        let itp = FakeSwitch()
        XCTAssertEqual(BrowserCookies.apply(allowThirdParty: true, to: itp).status, .applied)
        XCTAssertEqual(itp.enabled, false)
        XCTAssertEqual(BrowserCookies.apply(allowThirdParty: false, to: itp).status, .applied)
        XCTAssertEqual(itp.enabled, true)
        XCTAssertEqual(BrowserCookies.apply(allowThirdParty: true, to: itp).status, .applied)
        XCTAssertEqual(itp.enabled, false)
    }

    func testMissingSwitchDegradesWithoutTouchingTheStore() {
        let itp = FakeSwitch()
        itp.available = false
        let state = BrowserCookies.apply(allowThirdParty: true, to: itp)
        XCTAssertEqual(itp.writes, [], "a selector WebKit does not have is never called")
        XCTAssertEqual(state, BrowserCookieState(allowThirdParty: true, status: .unsupported))
        XCTAssertTrue(state.degraded, "the user wanted allow and gets block: tell them")
        XCTAssertTrue(BrowserCookies.degradedNotice(state).contains("没有提供放开第三方 Cookie 的开关"))
    }

    func testBlockNeedsNoSwitch() {
        let itp = FakeSwitch()
        itp.available = false
        let state = BrowserCookies.apply(allowThirdParty: false, to: itp)
        XCTAssertEqual(itp.writes, [])
        XCTAssertEqual(state, BrowserCookieState(allowThirdParty: false, status: .applied),
                       "a WebKit without the switch already blocks; that is what the user asked for")
        XCTAssertFalse(state.degraded)
    }

    func testSwitchThatDoesNotTakeIsReportedAsFailed() {
        let itp = FakeSwitch()
        itp.sticky = true
        let state = BrowserCookies.apply(allowThirdParty: true, to: itp)
        XCTAssertEqual(itp.writes, [false])
        XCTAssertEqual(state, BrowserCookieState(allowThirdParty: true, status: .failed),
                       "the read-back still says ITP is on: do not claim success")
        XCTAssertTrue(state.degraded)
        XCTAssertTrue(BrowserCookies.degradedNotice(state).contains("没有生效"))
    }

    func testUnreadableSwitchIsNotClaimedAsApplied() {
        final class WriteOnly: TrackingPreventionSwitch {
            var isAvailable: Bool { true }
            var isEnabled: Bool? { nil }
            func setEnabled(_ enabled: Bool) {}
        }
        XCTAssertEqual(BrowserCookies.apply(allowThirdParty: true, to: WriteOnly()).status, .failed)
        XCTAssertEqual(BrowserCookies.apply(allowThirdParty: false, to: WriteOnly()).status, .failed)
    }

    func testNoNoticeWhenNothingIsWrong() {
        XCTAssertEqual(BrowserCookies.degradedNotice(BrowserCookieState(allowThirdParty: true, status: .applied)), "")
    }

    // MARK: page messages

    func testPageRequestMustBeABoolean() {
        XCTAssertEqual(BrowserCookies.requested(["type": "browserCookies", "allowThirdParty": true]), true)
        XCTAssertEqual(BrowserCookies.requested(["type": "browserCookies", "allowThirdParty": false]), false)
        XCTAssertNil(BrowserCookies.requested(["type": "browserCookies"]))
        XCTAssertNil(BrowserCookies.requested(["allowThirdParty": "true"]))
        XCTAssertNil(BrowserCookies.requested(["allowThirdParty": NSNull()]))
        XCTAssertNil(BrowserCookies.requested(["allowThirdParty": ["x": 1]]))
    }

    func testNativeMessageCarriesTheStateToThePageForItsOwnHost() throws {
        let host = UUID(uuidString: "BBBBBBBB-0000-4000-8000-000000000002")!
        let id = host.uuidString.lowercased()
        let cases: [(BrowserCookieState, String)] = [
            (BrowserCookieState(allowThirdParty: true, status: .applied), #"{"type":"browserCookies","hostID":"\#(id)","allowThirdParty":true,"status":"applied"}"#),
            (BrowserCookieState(allowThirdParty: true, status: .unsupported), #"{"type":"browserCookies","hostID":"\#(id)","allowThirdParty":true,"status":"unsupported"}"#),
            (BrowserCookieState(allowThirdParty: false, status: .failed), #"{"type":"browserCookies","hostID":"\#(id)","allowThirdParty":false,"status":"failed"}"#),
        ]
        for (state, json) in cases {
            let script = NativeBridge.browserCookies(state, hostID: host)
            XCTAssertTrue(script.contains("(\(json));"), "the message is passed to the handler as one JSON object: \(script)")
            XCTAssertTrue(script.contains(#"if(m.type==="browserCookies"){var b=n.browserCookies=n.browserCookies||{};b[m.hostID]={allowThirdParty:m.allowThirdParty,status:m.status};}"#),
                          "the latest state of each host stays in window.loomNative.browserCookies[hostID] for a settings page opened later")
            XCTAssertTrue(script.contains(#"new CustomEvent("loom:native",{detail:m})"#), "and an open settings page hears it")
            let decoded = try XCTUnwrap(JSONSerialization.jsonObject(with: Data(json.utf8)) as? [String: Any])
            XCTAssertEqual(decoded["hostID"] as? String, id)
            XCTAssertEqual(decoded["allowThirdParty"] as? Bool, state.allowThirdParty)
            XCTAssertEqual(decoded["status"] as? String, state.status.rawValue)
        }
    }
}
