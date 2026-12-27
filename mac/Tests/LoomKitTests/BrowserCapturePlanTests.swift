import Foundation
import XCTest
@testable import LoomKit

final class BrowserCapturePlanTests: XCTestCase {
    private let pageURL = URL(string: "https://argos.example.com/dashboard/overview")!

    func testViewportResolutionDefaultsAndValidation() throws {
        XCTAssertEqual(try BrowserCapturePlan.resolveViewport(width: nil, height: nil),
                       CGSize(width: 1440, height: 900))
        XCTAssertEqual(try BrowserCapturePlan.resolveViewport(width: 1920, height: nil),
                       CGSize(width: 1920, height: 900))
        XCTAssertEqual(try BrowserCapturePlan.resolveViewport(width: nil, height: 1080),
                       CGSize(width: 1440, height: 1080))
        XCTAssertEqual(try BrowserCapturePlan.resolveViewport(width: 320, height: 240),
                       CGSize(width: 320, height: 240))
        XCTAssertEqual(try BrowserCapturePlan.resolveViewport(width: 3840, height: 2160),
                       CGSize(width: 3840, height: 2160))

        for badW in [319.0, 3841.0, 0.0, -100.0, Double.nan, Double.infinity] {
            XCTAssertThrowsError(try BrowserCapturePlan.resolveViewport(width: badW, height: nil)) { error in
                XCTAssertEqual((error as? BrowserError)?.code, "usage")
            }
        }
        for badH in [239.0, 2161.0, 0.0, -1.0, Double.nan, Double.infinity] {
            XCTAssertThrowsError(try BrowserCapturePlan.resolveViewport(width: nil, height: badH)) { error in
                XCTAssertEqual((error as? BrowserError)?.code, "usage")
            }
        }
        // Boolean values must never silently pass as 0/1 or valid widths.
        XCTAssertThrowsError(try BrowserCapturePlan.parseDimension(true, name: "width", min: 320, max: 3840)) { error in
            XCTAssertEqual((error as? BrowserError)?.code, "usage")
        }
    }

    func testExplicitOffscreenRequiredWhenWidthHeightOrHideSelectorsSet() throws {
        let byWidth = try BrowserCapturePlan.resolve(
            full: false, annotate: false, ref: nil, selector: nil, hasClip: false,
            widthRaw: 1600, sourceURL: pageURL)
        XCTAssertEqual(byWidth.mode, .required(size: CGSize(width: 1600, height: 900)))
        XCTAssertTrue(byWidth.isOffscreen)

        let byHeight = try BrowserCapturePlan.resolve(
            full: false, annotate: false, ref: nil, selector: nil, hasClip: false,
            heightRaw: 1080, sourceURL: pageURL)
        XCTAssertEqual(byHeight.mode, .required(size: CGSize(width: 1440, height: 1080)))

        let byHide = try BrowserCapturePlan.resolve(
            full: true, annotate: false, ref: nil, selector: nil, hasClip: false,
            hideSelectorsRaw: [".sidebar", "#banner"], scrollSelectorRaw: "main.content",
            sourceURL: pageURL)
        XCTAssertEqual(byHide.mode, .required(size: CGSize(width: 1440, height: 900)))
        XCTAssertEqual(byHide.hideSelectors, [".sidebar", "#banner"])
        XCTAssertEqual(byHide.scrollSelector, "main.content")
    }

    func testExplicitOffscreenRejectsNonHttpSourcesAndLiveOnlyOptions() {
        for badURL in [URL(string: "about:blank"), URL(string: "blob:https://example.com/1"),
                       URL(string: "data:text/html,hi"), nil] {
            XCTAssertThrowsError(try BrowserCapturePlan.resolve(
                full: true, annotate: false, ref: nil, selector: nil, hasClip: false,
                widthRaw: 1440, sourceURL: badURL)) { error in
                XCTAssertEqual((error as? BrowserError)?.code, "unsupported")
            }
        }
        XCTAssertThrowsError(try BrowserCapturePlan.resolve(
            full: false, annotate: false, ref: "e12", selector: nil, hasClip: false,
            widthRaw: 1440, sourceURL: pageURL)) { error in
            XCTAssertEqual((error as? BrowserError)?.code, "usage")
        }
        XCTAssertThrowsError(try BrowserCapturePlan.resolve(
            full: true, annotate: true, ref: nil, selector: nil, hasClip: false,
            widthRaw: 1440, sourceURL: pageURL)) { error in
            XCTAssertEqual((error as? BrowserError)?.code, "usage")
        }
        XCTAssertThrowsError(try BrowserCapturePlan.resolve(
            full: false, annotate: false, ref: nil, selector: nil, hasClip: false,
            hideSelectorsRaw: [""], sourceURL: pageURL)) { error in
            XCTAssertEqual((error as? BrowserError)?.code, "usage")
        }
        XCTAssertThrowsError(try BrowserCapturePlan.resolve(
            full: false, annotate: false, ref: nil, selector: nil, hasClip: false,
            scrollSelectorRaw: "   ", sourceURL: pageURL)) { error in
            XCTAssertEqual((error as? BrowserError)?.code, "usage")
        }
    }

    func testPlainScreenshotsStayLiveWithoutExplicitOffscreenOptions() throws {
        // Q12: plain full/selector screenshots stay .live so ephemeral SPA/POST/
        // modal/sessionStorage state is never lost to an unexpected GET reload.
        let plainFull = try BrowserCapturePlan.resolve(
            full: true, annotate: false, ref: nil, selector: nil, hasClip: false,
            sourceURL: pageURL)
        XCTAssertEqual(plainFull.mode, .live)
        XCTAssertFalse(plainFull.isOffscreen)
        XCTAssertNil(plainFull.size)

        let plainSelector = try BrowserCapturePlan.resolve(
            full: false, annotate: false, ref: nil, selector: "#metrics-card", hasClip: false,
            sourceURL: pageURL)
        XCTAssertEqual(plainSelector.mode, .live)
        XCTAssertFalse(plainSelector.isOffscreen)

        let viewportOnly = try BrowserCapturePlan.resolve(
            full: false, annotate: false, ref: nil, selector: nil, hasClip: false,
            sourceURL: pageURL)
        XCTAssertEqual(viewportOnly.mode, .live)

        let withRef = try BrowserCapturePlan.resolve(
            full: false, annotate: false, ref: "e5", selector: nil, hasClip: false,
            sourceURL: pageURL)
        XCTAssertEqual(withRef.mode, .live)

        let withAnnotate = try BrowserCapturePlan.resolve(
            full: true, annotate: true, ref: nil, selector: nil, hasClip: false,
            sourceURL: pageURL)
        XCTAssertEqual(withAnnotate.mode, .live)

        let withClip = try BrowserCapturePlan.resolve(
            full: false, annotate: false, ref: nil, selector: nil, hasClip: true,
            sourceURL: pageURL)
        XCTAssertEqual(withClip.mode, .live)

        let aboutBlank = try BrowserCapturePlan.resolve(
            full: true, annotate: false, ref: nil, selector: nil, hasClip: false,
            sourceURL: URL(string: "about:blank"))
        XCTAssertEqual(aboutBlank.mode, .live)
    }

    func testScrollSelectorRestrictedToFullOrSelector() throws {
        // Allowed: full or selector (both live and explicit offscreen).
        let liveFull = try BrowserCapturePlan.resolve(
            full: true, annotate: false, ref: nil, selector: nil, hasClip: false,
            scrollSelectorRaw: "main.content", sourceURL: pageURL)
        XCTAssertEqual(liveFull.mode, .live)
        XCTAssertEqual(liveFull.scrollSelector, "main.content")

        let liveSelector = try BrowserCapturePlan.resolve(
            full: false, annotate: false, ref: nil, selector: "#card", hasClip: false,
            scrollSelectorRaw: "main.content", sourceURL: pageURL)
        XCTAssertEqual(liveSelector.mode, .live)
        XCTAssertEqual(liveSelector.scrollSelector, "main.content")

        let liveFullAnnotate = try BrowserCapturePlan.resolve(
            full: true, annotate: true, ref: nil, selector: nil, hasClip: false,
            scrollSelectorRaw: "main.content", sourceURL: pageURL)
        XCTAssertEqual(liveFullAnnotate.mode, .live)
        XCTAssertEqual(liveFullAnnotate.scrollSelector, "main.content")

        // Rejected: ref, clip, viewport-only, bare annotate, and offscreen viewport-only.
        XCTAssertThrowsError(try BrowserCapturePlan.resolve(
            full: false, annotate: false, ref: "e5", selector: nil, hasClip: false,
            scrollSelectorRaw: ".main", sourceURL: pageURL)) { error in
            let e = error as? BrowserError
            XCTAssertEqual(e?.code, "usage")
            XCTAssertTrue(e?.message.contains("scrollSelector") == true)
        }
        XCTAssertThrowsError(try BrowserCapturePlan.resolve(
            full: false, annotate: false, ref: nil, selector: nil, hasClip: true,
            scrollSelectorRaw: ".main", sourceURL: pageURL)) { error in
            XCTAssertEqual((error as? BrowserError)?.code, "usage")
        }
        XCTAssertThrowsError(try BrowserCapturePlan.resolve(
            full: false, annotate: false, ref: nil, selector: nil, hasClip: false,
            scrollSelectorRaw: ".main", sourceURL: pageURL)) { error in
            XCTAssertEqual((error as? BrowserError)?.code, "usage")
        }
        XCTAssertThrowsError(try BrowserCapturePlan.resolve(
            full: false, annotate: true, ref: nil, selector: nil, hasClip: false,
            scrollSelectorRaw: ".main", sourceURL: pageURL)) { error in
            XCTAssertEqual((error as? BrowserError)?.code, "usage")
        }
        XCTAssertThrowsError(try BrowserCapturePlan.resolve(
            full: false, annotate: false, ref: nil, selector: nil, hasClip: false,
            widthRaw: 1440, scrollSelectorRaw: ".main", sourceURL: pageURL)) { error in
            XCTAssertEqual((error as? BrowserError)?.code, "usage")
        }
        // Offscreen + ref + scrollSelector preserves offscreen-ref error precedence.
        XCTAssertThrowsError(try BrowserCapturePlan.resolve(
            full: false, annotate: false, ref: "e5", selector: nil, hasClip: false,
            widthRaw: 1440, scrollSelectorRaw: ".main", sourceURL: pageURL)) { error in
            let e = error as? BrowserError
            XCTAssertEqual(e?.code, "usage")
            XCTAssertTrue(e?.message.contains("离屏宽屏截图") == true)
        }
    }

    func testLooksLikeLoginRedirectDetectsCommonSSOPatternsWithoutFalsePositives() {
        let source = URL(string: "https://grafana.corp.test/d/abc/service-metrics")!
        for target in [
            "https://grafana.corp.test/login",
            "https://grafana.corp.test/user/signin?next=/d/abc",
            "https://grafana.corp.test/sso/start",
            "https://grafana.corp.test/oauth/authorize?client_id=1",
            "https://grafana.corp.test/cas/login?service=https://grafana.corp.test",
            "https://login.corp.test/",
            "https://sso.corp.test/verify",
            "https://auth.corp.test/session",
            "https://accounts.corp.test/v3/select",
            "https://grafana.corp.test/#/login",
        ] {
            XCTAssertTrue(BrowserCapturePlan.looksLikeLoginRedirect(source: source, final: URL(string: target)!), target)
        }

        // Non-redirects, normal dashboard routes, and login-to-login transitions must NOT trigger.
        for target in [
            "https://grafana.corp.test/d/abc/service-metrics?from=now-1h",
            "https://grafana.corp.test/cases/123",
            "https://grafana.corp.test/author/profile",
            "https://grafana.corp.test/dashboard/overview",
        ] {
            XCTAssertFalse(BrowserCapturePlan.looksLikeLoginRedirect(source: source, final: URL(string: target)!), target)
        }
        let loginSource = URL(string: "https://grafana.corp.test/login")!
        let ssoFinal = URL(string: "https://sso.corp.test/cas/login")!
        XCTAssertFalse(BrowserCapturePlan.looksLikeLoginRedirect(source: loginSource, final: ssoFinal),
                       "source already on a login page is not a surprise login redirect")
    }

    func testExplicitOffscreenCaptureIsReadOnlyDuringTakeover() {
        XCTAssertFalse(BrowserCapturePolicy.mutates(full: true, ref: nil, selector: nil, hasClip: false, width: 1440))
        XCTAssertFalse(BrowserCapturePolicy.mutates(full: false, ref: nil, selector: "#card", hasClip: false, height: 900))
        XCTAssertFalse(BrowserCapturePolicy.mutates(full: true, ref: nil, selector: nil, hasClip: false, hideSelectors: [".nav"]))
        // Existing 4-argument behavior stays unchanged.
        XCTAssertTrue(BrowserCapturePolicy.mutates(full: true, ref: nil, selector: nil, hasClip: false))
        XCTAssertFalse(BrowserCapturePolicy.mutates(full: false, ref: nil, selector: nil, hasClip: false))
        // Q02/Q16: scrollSelector and positive padding mutate live tabs, never explicit offscreen captures.
        XCTAssertTrue(BrowserCapturePolicy.mutates(full: false, ref: nil, selector: nil, hasClip: false, scrollSelector: ".main"))
        XCTAssertFalse(BrowserCapturePolicy.mutates(full: false, ref: nil, selector: nil, hasClip: false, scrollSelector: "   "))
        XCTAssertFalse(BrowserCapturePolicy.mutates(full: false, ref: nil, selector: nil, hasClip: false, width: 1440, scrollSelector: ".main"))
        XCTAssertTrue(BrowserCapturePolicy.mutates(full: false, ref: nil, selector: nil, hasClip: false, padding: 24))
        XCTAssertFalse(BrowserCapturePolicy.mutates(full: false, ref: nil, selector: nil, hasClip: false, padding: 0))
        XCTAssertFalse(BrowserCapturePolicy.mutates(full: false, ref: nil, selector: nil, hasClip: false, padding: Double.nan))
        XCTAssertFalse(BrowserCapturePolicy.mutates(full: false, ref: nil, selector: nil, hasClip: false, height: 900, padding: 24))

        let now: UInt64 = 1_000_000
        let tab = BrowserTab(id: "t1", ws: "w1", order: 0, url: "https://a.example", owner: "agent:r1", takeover: true)
        let grant = BrowserGrant(epoch: "e1", token: "g1", workspace: "w1", expiresAtUptime: now + 10_000)

        let wideShot = BrowserCommand(id: 1, epoch: "e1", grant: "g1", workspace: "w1", tab: "t1",
                                      op: "screenshot", args: ["full": true, "width": 1440], tabMeta: nil,
                                      caller: BrowserCaller(run: "r1"), catalogRevision: 1, deadlineMs: 30_000)
        XCTAssertNil(BrowserAuthorization.dispatch(command: wideShot, epoch: "e1", ready: true,
                                                   appliedRevision: 1, grant: grant, tabs: [tab], now: now))
        XCTAssertNil(BrowserAuthorization.continuation(command: wideShot, epoch: "e1", ready: true,
                                                       grant: grant, tabs: [tab], now: now))

        let hideShot = BrowserCommand(id: 2, epoch: "e1", grant: "g1", workspace: "w1", tab: "t1",
                                      op: "screenshot", args: ["selector": "#main", "hideSelectors": [".sidebar"]], tabMeta: nil,
                                      caller: BrowserCaller(run: "r1"), catalogRevision: 1, deadlineMs: 30_000)
        XCTAssertNil(BrowserAuthorization.continuation(command: hideShot, epoch: "e1", ready: true,
                                                       grant: grant, tabs: [tab], now: now))

        // Live full, scrollSelector, and positive-padding screenshots remain gated by takeover.
        let liveFull = BrowserCommand(id: 3, epoch: "e1", grant: "g1", workspace: "w1", tab: "t1",
                                      op: "screenshot", args: ["full": true], tabMeta: nil,
                                      caller: BrowserCaller(run: "r1"), catalogRevision: 1, deadlineMs: 30_000)
        XCTAssertEqual(BrowserAuthorization.continuation(command: liveFull, epoch: "e1", ready: true,
                                                         grant: grant, tabs: [tab], now: now), .takenOver)

        let liveScroll = BrowserCommand(id: 4, epoch: "e1", grant: "g1", workspace: "w1", tab: "t1",
                                        op: "screenshot", args: ["scrollSelector": ".main"], tabMeta: nil,
                                        caller: BrowserCaller(run: "r1"), catalogRevision: 1, deadlineMs: 30_000)
        XCTAssertEqual(BrowserAuthorization.dispatch(command: liveScroll, epoch: "e1", ready: true,
                                                     appliedRevision: 1, grant: grant, tabs: [tab], now: now), .takenOver)
        XCTAssertEqual(BrowserAuthorization.continuation(command: liveScroll, epoch: "e1", ready: true,
                                                         grant: grant, tabs: [tab], now: now), .takenOver)

        let livePadded = BrowserCommand(id: 5, epoch: "e1", grant: "g1", workspace: "w1", tab: "t1",
                                        op: "screenshot", args: ["padding": 200], tabMeta: nil,
                                        caller: BrowserCaller(run: "r1"), catalogRevision: 1, deadlineMs: 30_000)
        XCTAssertEqual(BrowserAuthorization.dispatch(command: livePadded, epoch: "e1", ready: true,
                                                     appliedRevision: 1, grant: grant, tabs: [tab], now: now), .takenOver)
        XCTAssertEqual(BrowserAuthorization.continuation(command: livePadded, epoch: "e1", ready: true,
                                                         grant: grant, tabs: [tab], now: now), .takenOver)
    }

    func testOffscreenCaptureLifecycleAndDelegateWiring() throws {
        let tabs = try LoomSource.read("BrowserTabs.swift")
        let make = try LoomSource.slice(tabs, from: "func makeOffscreenCaptureView(", to: "func releaseOffscreenCaptureView(")
        XCTAssertTrue(make.contains("config.websiteDataStore = store"))
        XCTAssertTrue(make.contains("config.preferences.javaScriptCanOpenWindowsAutomatically = false"))
        XCTAssertTrue(make.contains("config.preferences.inactiveSchedulingPolicy = .none"))
        XCTAssertTrue(make.contains("Self.installBaseScripts(config.userContentController)"))
        XCTAssertTrue(make.contains("BrowserFrameRelay(tabs: self)"))
        XCTAssertTrue(make.contains("view.pageZoom = 1.0"))
        XCTAssertTrue(make.contains("view.magnification = 1.0"))
        XCTAssertTrue(make.contains("view.parked = true"))
        XCTAssertTrue(make.contains("view.isHidden = false"))
        XCTAssertTrue(make.contains("container.addSubview(view, positioned: .below, relativeTo: page)"))
        XCTAssertTrue(make.contains("ephemeralCaptures[key] = view"))

        let release = try LoomSource.slice(tabs, from: "func releaseOffscreenCaptureView(", to: "private func drop(_ view: LoomBrowserView)")
        XCTAssertTrue(release.contains("guard ephemeralCaptures.removeValue(forKey: key) != nil else { return }"))
        XCTAssertTrue(release.contains("view.stopLoading()"))
        XCTAssertTrue(release.contains("removeScriptMessageHandler(forName: BrowserFrameRelay.name"))
        XCTAssertTrue(release.contains("view.navigationDelegate = nil"))
        XCTAssertTrue(release.contains("view.uiDelegate = nil"))
        XCTAssertTrue(release.contains("view.removeFromSuperview()"))

        let stopped = try LoomSource.slice(tabs, from: "func hostStopped(reason: String) {", to: "abandonUncommitted()")
        XCTAssertTrue(stopped.contains("for view in Array(ephemeralCaptures.values) { releaseOffscreenCaptureView(view) }"))

        let shutdown = try LoomSource.slice(tabs, from: "func shutdown() {", to: "// No `closed` frame here")
        XCTAssertTrue(shutdown.contains("for view in Array(ephemeralCaptures.values) { releaseOffscreenCaptureView(view) }"))

        let delegate = try LoomSource.slice(tabs, from: "private final class OffscreenCaptureDelegate:", to: "runOpenPanelWith parameters:")
        XCTAssertTrue(delegate.contains("tabs.networkSetupError"))
        XCTAssertTrue(delegate.contains("tabs.loopbackRefusalMessage(for: url)"))
        XCTAssertTrue(delegate.contains("status == 204 || status == 205"))
        XCTAssertTrue(delegate.contains("if response.canShowMIMEType { return .allow }"))
        XCTAssertTrue(delegate.contains("func webViewWebContentProcessDidTerminate(_ webView: WKWebView)"))
        XCTAssertTrue(delegate.contains("view.offscreenTerminated = true"))
        XCTAssertTrue(delegate.contains("view.onOffscreenTerminate?()"))

        let auto = try LoomSource.read("BrowserAutomation.swift")
        let shot = try LoomSource.slice(auto, from: "private func screenshot(", to: "private func captureMutationAllowed")
        XCTAssertTrue(shot.contains("BrowserCapturePlan.resolve("))
        XCTAssertTrue(shot.contains("tabs.releaseOffscreenCaptureView(offscreenView)"))
        XCTAssertTrue(shot.contains("withTaskCancellationHandler"))
        XCTAssertTrue(shot.contains("cancelSlot.register($0)"))
        XCTAssertTrue(shot.contains("cancelSlot.cancel()"))
        XCTAssertTrue(shot.contains("pendingPaintScroll"))
        XCTAssertTrue(shot.contains("let leadX = max(0, clipRect.minX - page.originX)"))
        XCTAssertTrue(shot.contains("let leadY = max(0, clipRect.minY - page.originY)"))
        XCTAssertTrue(shot.contains("visibleBoxes(targetView, scroll: scroll, clipRect: clipRect, origin: contentOrigin)"))
        XCTAssertTrue(shot.contains("result[\"offscreen\"] = true"))
        XCTAssertTrue(shot.contains("result[\"viewport\"] ="))

        let prep = try LoomSource.slice(auto, from: "private func prepareOffscreenCapture(", to: "private func captureRegion(")
        XCTAssertTrue(prep.contains("tabs.loopbackRefusalMessage(for: sourceURL)"))
        XCTAssertTrue(prep.contains("tabs.makeOffscreenCaptureView(size: size, sourceTab: sourceTab)"))
        XCTAssertTrue(prep.contains("BrowserCapturePlan.looksLikeLoginRedirect(source: sourceURL, final: finalURL)"))
        XCTAssertTrue(prep.contains("离屏截图页面未能加载任何内容"))
        XCTAssertTrue(prep.contains("var commitsAtHide = captureView.commits"))
        XCTAssertTrue(prep.contains("__loomAgent.hideSelectors(selectors)"))
        XCTAssertTrue(prep.contains("__loomAgent.settleState(selector, false)"))
        XCTAssertTrue(prep.contains("__loomAgent.settleState(selector)"))
        XCTAssertTrue(prep.contains("nonEmptyCanvas >= canvasCount"))
        XCTAssertTrue(prep.contains("waitIdle(captureView, healthCheck:"))
    }
}
