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

    func testOpenerGraceWindowAndAgentActivityBoundPopupInheritance() {
        let t0: UInt64 = 10_000_000_000
        XCTAssertFalse(BrowserExternalAppPolicy.isOpenerFresh(openedAt: 0, now: t0))
        XCTAssertTrue(BrowserExternalAppPolicy.isOpenerFresh(openedAt: t0, now: t0))
        XCTAssertTrue(BrowserExternalAppPolicy.isOpenerFresh(openedAt: t0, now: t0 + BrowserExternalAppPolicy.openerGrace))
        XCTAssertFalse(BrowserExternalAppPolicy.isOpenerFresh(openedAt: t0, now: t0 + BrowserExternalAppPolicy.openerGrace + 1))
        XCTAssertFalse(BrowserExternalAppPolicy.isOpenerFresh(openedAt: t0 + 100, now: t0))

        var actors = BrowserTabActors()
        actors.agentBegan("opener", now: t0 - 500)
        actors.agentEnded("opener", now: t0 - 400)
        actors.userUsed("opener", now: t0 - 100)

        // Fresh popup from a user-clicked Agent tab inherits user-initiated status.
        XCTAssertTrue(BrowserExternalAppPolicy.isOpenerUserInitiated(
            openerTabID: "opener", openerOpenedAt: t0, viewTabID: "popup", actors: actors, now: t0 + 500
        ))
        // Nil opener or expired (> 10 s) popup cannot inherit opener authorization.
        XCTAssertFalse(BrowserExternalAppPolicy.isOpenerUserInitiated(
            openerTabID: nil, openerOpenedAt: t0, viewTabID: "popup", actors: actors, now: t0 + 500
        ))
        XCTAssertFalse(BrowserExternalAppPolicy.isOpenerUserInitiated(
            openerTabID: "opener", openerOpenedAt: t0, viewTabID: "popup", actors: actors,
            now: t0 + BrowserExternalAppPolicy.openerGrace + 1
        ))
        // Once any Agent command acts on the popup tab, opener inheritance is permanently blocked.
        actors.agentBegan("popup", now: t0 + 1_000)
        XCTAssertFalse(BrowserExternalAppPolicy.isOpenerUserInitiated(
            openerTabID: "opener", openerOpenedAt: t0, viewTabID: "popup", actors: actors, now: t0 + 1_100
        ))
        actors.agentEnded("popup", now: t0 + 1_200)
        XCTAssertFalse(BrowserExternalAppPolicy.isOpenerUserInitiated(
            openerTabID: "opener", openerOpenedAt: t0, viewTabID: "popup", actors: actors, now: t0 + 5_000_000_000
        ))
    }

    func testBrowserTabsTracksOpenerLifetimeAndSupportsFreshlyAdoptedPopups() throws {
        let tabs = try LoomSource.read("BrowserTabs.swift")
        let viewDecl = try LoomSource.slice(tabs, from: "final class LoomBrowserView: WKWebView {", to: "var parked = true")
        XCTAssertTrue(viewDecl.contains("var openerTabID: String?"))
        XCTAssertTrue(viewDecl.contains("var openerOpenedAt: UInt64 = 0"))

        let openProv = try LoomSource.slice(tabs, from: "private func openProvisional(", to: "func adopterForPopup(")
        XCTAssertTrue(openProv.contains("view.openerOpenedAt = opener != nil ? DispatchTime.now().uptimeNanoseconds : 0"))

        let agentBegan = try LoomSource.slice(tabs, from: "func agentCommandBegan(", to: "func agentCommandEnded(")
        XCTAssertTrue(agentBegan.contains("view.openerTabID = nil"))
        XCTAssertTrue(agentBegan.contains("view.openerOpenedAt = 0"))

        let didFinish = try LoomSource.slice(tabs, from: "func webView(_ webView: WKWebView, didFinish navigation: WKNavigation!)", to: "func webView(_ webView: WKWebView, didFailProvisionalNavigation")
        XCTAssertTrue(didFinish.contains("scheme == \"http\" || scheme == \"https\""))
        XCTAssertTrue(didFinish.contains("view.openerTabID = nil"))

        let handle = try LoomSource.slice(tabs, from: "private func handleExternalAppScheme(", to: "func webView(_ webView: WKWebView, didCommit navigation:")
        XCTAssertTrue(handle.contains("(provisional[view.tabID] === view || views[view.tabID] === view)"))
        XCTAssertTrue(handle.contains("BrowserExternalAppPolicy.isOpenerFresh(openedAt: view.openerOpenedAt, now: now)"))
        XCTAssertTrue(handle.contains("BrowserExternalAppPolicy.isOpenerUserInitiated("))
    }

    func testHostSessionQueuesEgressReconnectDuringActiveConnectAndUsesLiveTunnelSocksPortOnAttach() throws {
        let session = try LoomSource.read("HostSession.swift")
        XCTAssertTrue(session.contains("private var pendingEgressReconnect = false"))

        let update = try LoomSource.slice(session, from: "func updateHost(_ host: LoomHost)", to: "var attempts:")
        XCTAssertTrue(update.contains("case .reconnect:"))
        XCTAssertTrue(update.contains("if connectTask != nil {"))
        XCTAssertTrue(update.contains("pendingEgressReconnect = true"))

        let attach = try LoomSource.slice(session, from: "func attach(tabs: BrowserTabsController)", to: "private func recordAppliedEgress(")
        XCTAssertTrue(attach.contains("let reserved = tunnel != nil ? tunnel!.socksPort : activeSocksPort"))
        XCTAssertTrue(attach.contains("BrowserEgress.socksPort(for: host, reserved: reserved)"))

        let connect = try LoomSource.slice(session, from: "private func connect(manual: Bool)", to: "private nonisolated static func uptime()")
        XCTAssertTrue(connect.contains("if self.pendingEgressReconnect {"))
        XCTAssertTrue(connect.contains("if !self.stopped && !Task.isCancelled {"))
        XCTAssertTrue(connect.contains("self.manualReconnect()"))
    }
}
