import Foundation
import XCTest
@testable import LoomKit

final class BrowserExternalAppTests: XCTestCase {
    func testAllowsCustomAppSchemesAndBlocksWebAndDangerousSchemes() {
        for ok in [
            "feishu://client/auth?ticket=abc",
            "lark://applink.feishu.cn/client/web_url/open?url=https%3A%2F%2Fexample.com",
            "zoommtg://zoom.us/join?confno=123",
            "mailto:ops@example.com",
            "slack://open?team=T1",
        ] {
            XCTAssertTrue(BrowserExternalAppPolicy.canOpenExternalScheme(URL(string: ok)!), ok)
        }
        for bad in [
            "http://example.com",
            "https://example.com",
            "about:blank",
            "blob:https://example.com/1",
            "data:text/html,hi",
            "file:///etc/passwd",
            "javascript:alert(1)",
            "vbscript:msgbox(1)",
            "ws://example.com",
            "wss://example.com",
            "applescript://com.apple.scripteditor",
            "x-apple.systempreferences:com.apple.preference.security",
        ] {
            XCTAssertFalse(BrowserExternalAppPolicy.canOpenExternalScheme(URL(string: bad)!), bad)
        }
        let oversized = URL(string: "feishu://auth?" + String(repeating: "a", count: BrowserExternalAppPolicy.maxURLBytes + 1))!
        XCTAssertFalse(BrowserExternalAppPolicy.canOpenExternalScheme(oversized))
    }

    func testOriginHostPrefersHTTPPageURLAndNormalizes() {
        XCTAssertEqual(
            BrowserExternalAppPolicy.originHost(
                pageURL: URL(string: "HTTPS://Security.Feishu.CN./auth"),
                sourceFrameURL: URL(string: "about:blank")
            ),
            "security.feishu.cn"
        )
        XCTAssertEqual(
            BrowserExternalAppPolicy.originHost(
                pageURL: URL(string: "about:blank"),
                sourceFrameURL: URL(string: "https://login.example.com/step")
            ),
            "login.example.com"
        )
        XCTAssertNil(BrowserExternalAppPolicy.originHost(pageURL: URL(string: "about:blank"), sourceFrameURL: nil))
        XCTAssertNil(BrowserExternalAppPolicy.originHost(pageURL: URL(string: "file:///tmp/a.html"), sourceFrameURL: nil))
    }

    func testIsUserInitiatedBlocksAutonomousAgentAndAllowsUserInAgentTab() {
        var actors = BrowserTabActors()
        let t0: UInt64 = 10_000_000_000

        // Untouched user tab is permitted.
        XCTAssertTrue(BrowserExternalAppPolicy.isUserInitiated(agentTab: false, actors: actors, tab: "u1", now: t0))
        // Untouched Agent tab is blocked so background/autonomous Agent loads cannot launch Mac apps.
        XCTAssertFalse(BrowserExternalAppPolicy.isUserInitiated(agentTab: true, actors: actors, tab: "a1", now: t0))

        // Agent acts on a granted user tab: blocked during and within grace window.
        actors.agentBegan("u1", now: t0)
        XCTAssertFalse(BrowserExternalAppPolicy.isUserInitiated(agentTab: false, actors: actors, tab: "u1", now: t0 + 100))
        actors.agentEnded("u1", now: t0 + 200)
        XCTAssertFalse(BrowserExternalAppPolicy.isUserInitiated(agentTab: false, actors: actors, tab: "u1", now: t0 + 500))

        // User clicks the Feishu auth button inside an Agent tab (e.g. during browser_ask_user): allowed!
        actors.agentBegan("a1", now: t0)
        actors.agentEnded("a1", now: t0 + 100)
        actors.userUsed("a1", now: t0 + 300)
        XCTAssertTrue(BrowserExternalAppPolicy.isUserInitiated(agentTab: true, actors: actors, tab: "a1", now: t0 + 400))
    }

    func testAllowlistStoreRemembersOriginAndSchemeAndRefusesOpaqueOrigin() throws {
        let defaults = try XCTUnwrap(UserDefaults(suiteName: "browser-ext-app-\(UUID().uuidString)"))
        let store = BrowserExternalAppStore(defaults: defaults)
        XCTAssertFalse(store.isAllowed(originHost: "security.feishu.cn", scheme: "feishu"))
        store.allow(originHost: "Security.Feishu.CN.", scheme: "FEISHU")
        XCTAssertTrue(store.isAllowed(originHost: "security.feishu.cn", scheme: "feishu"))
        XCTAssertFalse(store.isAllowed(originHost: "security.feishu.cn", scheme: "lark"))
        XCTAssertFalse(store.isAllowed(originHost: "other.example.com", scheme: "feishu"))

        // Opaque origins are never persisted.
        store.allow(originHost: nil, scheme: "feishu")
        XCTAssertFalse(store.isAllowed(originHost: nil, scheme: "feishu"))
        store.clear()
        XCTAssertFalse(store.isAllowed(originHost: "security.feishu.cn", scheme: "feishu"))
    }

    func testDeduperSuppressesRapidMultiVectorTriggersAndAllowsLaterRetry() {
        var deduper = BrowserExternalAppDeduper()
        let url = "feishu://auth?ticket=1"
        XCTAssertTrue(deduper.begin(tab: "t1", url: url, now: 1_000_000_000))
        // Simultaneous hidden iframe probe while sheet is still open: suppressed.
        XCTAssertFalse(deduper.begin(tab: "t1", url: url, now: 1_100_000_000))
        deduper.end(tab: "t1", url: url, now: 1_200_000_000)
        // Immediate duplicate within cooldown: suppressed.
        XCTAssertFalse(deduper.begin(tab: "t1", url: url, now: 2_000_000_000))
        // User clicks again after cooldown: allowed.
        XCTAssertTrue(deduper.begin(tab: "t1", url: url, now: 3_000_000_000))
    }

    func testLiveEgressUpdateAppliesImmediatelyOrReconnectsWhenTunnelLacksSocks() {
        var prev = LoomHost(name: "dev", address: "192.0.2.2", gatewayPort: 6779, fingerprint: "fp", deviceID: "dev-1")
        prev.browserViaDevMachine = true
        var off = prev
        off.browserViaDevMachine = false

        // Turning off applies immediately with socksPort 0.
        XCTAssertEqual(
            BrowserEgress.liveUpdateAction(previous: prev, current: off, hasTunnel: true, tunnelSocksPort: 34400, reserved: 34400),
            .apply(socksPort: 0, report: true)
        )
        // Turning back on when tunnel already bound its SOCKS port applies immediately.
        XCTAssertEqual(
            BrowserEgress.liveUpdateAction(previous: off, current: prev, hasTunnel: true, tunnelSocksPort: 34400, reserved: 34400),
            .apply(socksPort: 34400, report: true)
        )
        // Turning on when tunnel connected without a SOCKS listener triggers reconnect.
        XCTAssertEqual(
            BrowserEgress.liveUpdateAction(previous: off, current: prev, hasTunnel: true, tunnelSocksPort: 0, reserved: 34400),
            .reconnect
        )
        // Unchanged setting is a no-op.
        XCTAssertEqual(
            BrowserEgress.liveUpdateAction(previous: prev, current: prev, hasTunnel: true, tunnelSocksPort: 34400, reserved: 34400),
            .none
        )
    }

    func testDarkFetchPolicyValidatesURLAndContentTypes() {
        XCTAssertNotNil(BrowserDarkFetchPolicy.validatedURL("https://cdn.example.com/app.css", remote: true, viaDevMachine: false))
        XCTAssertNil(BrowserDarkFetchPolicy.validatedURL("http://127.0.0.1:8080/a.css", remote: true, viaDevMachine: false))
        XCTAssertNotNil(BrowserDarkFetchPolicy.validatedURL("http://127.0.0.1:8080/a.css", remote: true, viaDevMachine: true))
        XCTAssertNotNil(BrowserDarkFetchPolicy.validatedURL("http://127.0.0.1:8080/a.css", remote: false, viaDevMachine: false))
        XCTAssertNil(BrowserDarkFetchPolicy.validatedURL("file:///etc/passwd", remote: false, viaDevMachine: false))
        XCTAssertNil(BrowserDarkFetchPolicy.validatedURL("https://user:pass@cdn.example.com/a.css", remote: false, viaDevMachine: false))

        XCTAssertTrue(BrowserDarkFetchPolicy.isAllowedContentType("text/css; charset=utf-8", responseType: "text"))
        XCTAssertFalse(BrowserDarkFetchPolicy.isAllowedContentType("text/html; charset=utf-8", responseType: "text"))
        XCTAssertTrue(BrowserDarkFetchPolicy.isAllowedContentType("image/png", responseType: "data-url"))
        XCTAssertFalse(BrowserDarkFetchPolicy.isAllowedContentType("application/javascript", responseType: "data-url"))
    }
}
