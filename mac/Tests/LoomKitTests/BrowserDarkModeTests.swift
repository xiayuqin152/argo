import Foundation
import XCTest
@testable import LoomKit

final class BrowserDarkModeTests: XCTestCase {
    func testDefaultFollowsArgoAppearanceWithoutExceptions() {
        XCTAssertTrue(ShellCapability.all.contains(ShellCapability.browserDark))
        XCTAssertTrue(ShellCapability.all.contains(ShellCapability.browserDarkAppearance))
        let configuration = BrowserDarkModeConfiguration()
        XCTAssertEqual(configuration.mode, .app)
        XCTAssertEqual(configuration.appearance, .dark)
        XCTAssertTrue(configuration.excludedSites.isEmpty)
        XCTAssertTrue(configuration.forces(URL(string: "https://coral.corp.example/map")))
        XCTAssertFalse(configuration.forces(URL(string: "file:///tmp/page.html")))
        XCTAssertFalse(configuration.forces(nil))
    }

    func testModesAgainstTheLookOfArgo() {
        let page = URL(string: "https://coral.corp.example/map")
        // 跟随 Argo 外观: pages are darkened while Argo is dark and left alone while it is light.
        XCTAssertTrue(BrowserDarkModeConfiguration(mode: .app, appearance: .dark).forces(page))
        XCTAssertFalse(BrowserDarkModeConfiguration(mode: .app, appearance: .light).forces(page))
        // 始终暗色: whatever Argo looks like.
        XCTAssertTrue(BrowserDarkModeConfiguration(mode: .dark, appearance: .dark).forces(page))
        XCTAssertTrue(BrowserDarkModeConfiguration(mode: .dark, appearance: .light).forces(page))
        // 跟随网站: never.
        XCTAssertFalse(BrowserDarkModeConfiguration(mode: .site, appearance: .dark).forces(page))
        XCTAssertFalse(BrowserDarkModeConfiguration(mode: .site, appearance: .light).forces(page))
    }

    func testForceFromBeforeTheLightAppearanceIsApp() {
        XCTAssertEqual(BrowserDarkMode.requested("force"), .app)
        XCTAssertEqual(BrowserDarkMode.requested("app"), .app)
        XCTAssertEqual(BrowserDarkMode.requested("dark"), .dark)
        XCTAssertEqual(BrowserDarkMode.requested("site"), .site)
        XCTAssertNil(BrowserDarkMode.requested("Dark"))
        XCTAssertNil(BrowserDarkMode.requested(1))
        XCTAssertNil(BrowserDarkMode.requested(nil))
    }

    func testSiteIsAHostnameAndExceptionsApplyInBothDarkeningModes() {
        XCTAssertEqual(BrowserDarkMode.site(of: URL(string: "HTTPS://Coral.Corp.Example:8443/a?x=1")), "coral.corp.example")
        for invalid in ["", "Coral.corp.example", "coral.corp.example:443", "https://coral.corp.example", "coral.corp.example/a", "*.corp.example", "user@coral.corp.example"] {
            XCTAssertNil(BrowserDarkMode.site(host: invalid), invalid)
        }
        for mode in [BrowserDarkMode.app, .dark] {
            let configuration = BrowserDarkModeConfiguration(mode: mode, excludedSites: ["coral.corp.example"])
            XCTAssertFalse(configuration.forces(URL(string: "https://coral.corp.example/map")), "\(mode)")
            XCTAssertTrue(configuration.forces(URL(string: "https://other.corp.example/map")), "\(mode)")
        }
        XCTAssertFalse(BrowserDarkModeConfiguration(mode: .site).forces(URL(string: "https://other.corp.example")))
    }

    func testPageMessageRejectsTheWholeInvalidUpdate() {
        let configuration = BrowserDarkModeConfiguration.requested([
            "mode": "app", "appearance": "light", "exceptions": ["coral.corp.example", "example.com"],
        ])
        XCTAssertEqual(configuration, .init(mode: .app, appearance: .light, excludedSites: ["coral.corp.example", "example.com"]))
        XCTAssertNil(BrowserDarkModeConfiguration.requested(["mode": "bright", "exceptions": []]))
        XCTAssertNil(BrowserDarkModeConfiguration.requested(["mode": "app", "exceptions": ["Coral.corp.example"]]))
        XCTAssertNil(BrowserDarkModeConfiguration.requested(["mode": "app", "exceptions": ["coral.corp.example", 1]]))
        XCTAssertNil(BrowserDarkModeConfiguration.requested(["mode": "app"]))
        XCTAssertNil(BrowserDarkModeConfiguration.requested(["mode": "app", "appearance": "sepia", "exceptions": []]))
        XCTAssertNil(BrowserDarkModeConfiguration.requested(["mode": "app", "appearance": 1, "exceptions": []]))
    }

    func testAPageFromBeforeTheLightAppearanceHasAnAlwaysDarkWindow() {
        let old = BrowserDarkModeConfiguration.requested(["mode": "force", "exceptions": ["coral.corp.example"]])
        XCTAssertEqual(old, .init(mode: .app, appearance: .dark, excludedSites: ["coral.corp.example"]))
        XCTAssertTrue(try XCTUnwrap(old).forces(URL(string: "https://other.corp.example")))
        XCTAssertEqual(BrowserDarkModeConfiguration.requested(["mode": "site", "exceptions": []]), .init(mode: .site))
    }

    func testTheInjectedScriptGetsTheDecisionNotTheModes() {
        XCTAssertEqual(BrowserDarkModeConfiguration(mode: .app, appearance: .dark).json["mode"] as? String, "force")
        XCTAssertEqual(BrowserDarkModeConfiguration(mode: .app, appearance: .light).json["mode"] as? String, "site")
        XCTAssertEqual(BrowserDarkModeConfiguration(mode: .dark, appearance: .light).json["mode"] as? String, "force")
        XCTAssertEqual(BrowserDarkModeConfiguration(mode: .site, appearance: .dark).json["mode"] as? String, "site")
        XCTAssertEqual(BrowserDarkModeConfiguration(mode: .dark, excludedSites: ["b.com", "a.com"]).json["exceptions"] as? [String], ["a.com", "b.com"])
    }

    func testALookChangeThatRepaintsNothingIsNotARepaint() {
        let dark = BrowserDarkModeConfiguration(mode: .dark, appearance: .dark)
        XCTAssertTrue(dark.rendersAs(.init(mode: .dark, appearance: .light)), "始终暗色 shows the same on either look")
        XCTAssertTrue(BrowserDarkModeConfiguration(mode: .site, appearance: .dark).rendersAs(.init(mode: .site, appearance: .light)))
        XCTAssertFalse(BrowserDarkModeConfiguration(mode: .app, appearance: .dark).rendersAs(.init(mode: .app, appearance: .light)))
        XCTAssertFalse(dark.rendersAs(.init(mode: .dark, appearance: .dark, excludedSites: ["a.com"])))
    }

    func testNativeCachePersistsThePageOwnedConfiguration() throws {
        let defaults = try XCTUnwrap(UserDefaults(suiteName: "browser-dark-\(UUID().uuidString)"))
        let settings = BrowserDarkModeSettings(defaults: defaults)
        XCTAssertEqual(settings.configuration, .init())
        settings.configuration = .init(mode: .dark, appearance: .light, excludedSites: ["coral.corp.example", "example.com"])
        XCTAssertEqual(BrowserDarkModeSettings(defaults: defaults).configuration,
                       .init(mode: .dark, appearance: .light, excludedSites: ["coral.corp.example", "example.com"]))
        XCTAssertEqual(defaults.stringArray(forKey: "loom.browser.dark.exceptions"), ["coral.corp.example", "example.com"])
    }

    func testACacheWrittenBeforeTheLightAppearanceReadsAsApp() throws {
        let defaults = try XCTUnwrap(UserDefaults(suiteName: "browser-dark-\(UUID().uuidString)"))
        defaults.set("force", forKey: "loom.browser.dark.mode")
        defaults.set(["coral.corp.example"], forKey: "loom.browser.dark.exceptions")
        XCTAssertEqual(BrowserDarkModeSettings(defaults: defaults).configuration,
                       .init(mode: .app, appearance: .dark, excludedSites: ["coral.corp.example"]))
        defaults.set("site", forKey: "loom.browser.dark.mode")
        XCTAssertEqual(BrowserDarkModeSettings(defaults: defaults).configuration.mode, .site)
    }

    func testNeedsApplyTargetsOnlyAffectedTabs() {
        let a = URL(string: "https://a.example/page")
        let b = URL(string: "https://b.example/page")
        let darkAll = BrowserDarkModeConfiguration(mode: .dark, appearance: .dark, excludedSites: [])
        let darkExceptA = BrowserDarkModeConfiguration(mode: .dark, appearance: .dark, excludedSites: ["a.example"])
        let lightApp = BrowserDarkModeConfiguration(mode: .app, appearance: .light, excludedSites: [])

        // Adding a single-site exception only affects tabs on that host.
        XCTAssertTrue(darkExceptA.needsApply(for: a, after: darkAll))
        XCTAssertFalse(darkExceptA.needsApply(for: b, after: darkAll))

        // Removing that exception only affects tabs on that host.
        XCTAssertTrue(darkAll.needsApply(for: a, after: darkExceptA))
        XCTAssertFalse(darkAll.needsApply(for: b, after: darkExceptA))

        // Turning darkening off globally disables previously darkened hosts and nil-URL views, skipping already-excluded hosts.
        XCTAssertFalse(lightApp.needsApply(for: a, after: darkExceptA))
        XCTAssertTrue(lightApp.needsApply(for: b, after: darkExceptA))
        XCTAssertTrue(lightApp.needsApply(for: nil, after: darkExceptA))

        // Turning darkening on globally applies only to non-excluded HTTP(S) hosts.
        XCTAssertFalse(darkExceptA.needsApply(for: a, after: lightApp))
        XCTAssertTrue(darkExceptA.needsApply(for: b, after: lightApp))
        XCTAssertFalse(darkExceptA.needsApply(for: nil, after: lightApp))
    }

    func testDarkFetchCacheEnforcesEntryCapByteCapOverwriteAccountingAndTTL() {
        var cache = BrowserDarkFetchCache<String>(ttl: 1_000, maxEntries: 3, maxBytes: 100)
        cache.store("a", value: "va", byteCount: 40, now: 100)
        cache.store("b", value: "vb", byteCount: 40, now: 200)
        XCTAssertEqual(cache.count, 2)
        XCTAssertEqual(cache.totalBytes, 80)
        XCTAssertEqual(cache.get("a", now: 250), "va")

        // Storing a 40-byte item exceeds the 100-byte cap and evicts oldest ("a").
        cache.store("c", value: "vc", byteCount: 40, now: 300)
        XCTAssertNil(cache.get("a", now: 300))
        XCTAssertEqual(cache.get("b", now: 300), "vb")
        XCTAssertEqual(cache.get("c", now: 300), "vc")
        XCTAssertEqual(cache.totalBytes, 80)

        // Overwriting an existing key adjusts totalBytes accurately.
        cache.store("b", value: "vb2", byteCount: 10, now: 350)
        XCTAssertEqual(cache.get("b", now: 350), "vb2")
        XCTAssertEqual(cache.totalBytes, 50)

        // Entry cap (3) evicts oldest ("c", expiresAt 1300) when a fourth key arrives.
        cache.store("d", value: "vd", byteCount: 10, now: 400)
        cache.store("e", value: "ve", byteCount: 10, now: 450)
        XCTAssertEqual(cache.count, 3)
        XCTAssertNil(cache.get("c", now: 450))
        XCTAssertEqual(cache.totalBytes, 30)

        // Oversized single entry (> maxBytes) is never cached, and expired entries drop out.
        cache.store("huge", value: "vh", byteCount: 101, now: 500)
        XCTAssertNil(cache.get("huge", now: 500))
        XCTAssertNil(cache.get("b", now: 1_350))
        XCTAssertEqual(cache.totalBytes, 20)

        cache.removeAll()
        XCTAssertEqual(cache.count, 0)
        XCTAssertEqual(cache.totalBytes, 0)

        XCTAssertEqual(BrowserDarkFetchCache<String>.defaultTTL, 1_800_000_000_000)
        XCTAssertEqual(BrowserDarkFetchCache<String>.defaultMaxEntries, 512)
        XCTAssertEqual(BrowserDarkFetchCache<String>.defaultMaxBytes, 128 * 1024 * 1024)
    }
}

/// AppKit call sites are source-checked on Linux and cross-compiled by tc.sh.
final class BrowserDarkModeWiringTests: XCTestCase {
    func testInjectionIsOfflineIsolatedAndAppliedLive() throws {
        let dark = try LoomSource.read("BrowserDarkMode.swift")
        for needle in ["WKContentWorld.world(name: \"loom-dark-mode\")", "injectionTime: .atDocumentStart",
                       "forMainFrameOnly: true", "BrowserResources.darkReader", "BrowserResources.darkDetector",
                       "BrowserResources.darkMode", "globalThis.__argoDarkMode?.set", "if persist { settings.configuration = next }",
                       "next.rendersAs(configuration)", "guard configuration.darkens else",
                       "private static let libraryScript: WKUserScript?", "next.needsApply(for: view.url, after: previous)",
                       "if (globalThis.__argoDarkMode) { globalThis.__argoDarkMode.set(\\(latestJSON)); } else {"] {
            XCTAssertTrue(dark.contains(needle), needle)
        }
        XCTAssertFalse(dark.contains("agentWorld"))
        XCTAssertFalse(dark.contains("https://"), "runtime resources never come from a CDN")

        let tabs = try LoomSource.read("BrowserTabs.swift")
        XCTAssertTrue(tabs.contains("darkMode.install(into: config)"))
        XCTAssertTrue(tabs.contains("darkMode.update(configuration, views: Array(views.values) + Array(provisional.values), persist: (body[\"persist\"] as? Bool) ?? true)"))
        XCTAssertFalse(dark.contains("reinstallAfterBaseReset("), "selective observe script removal preserves dark-mode scripts without a base reset")
        XCTAssertFalse(tabs.contains("reinstallAfterBaseReset("))
        let setObserving = try LoomSource.slice(tabs, from: "private func setObserving(", to: "/// Live subframe documents")
        XCTAssertTrue(setObserving.contains("content.userScripts.filter { !$0.source.hasPrefix(Self.observeScriptMarker) }"))
        XCTAssertTrue(tabs.contains("static let darkReader: String? = read(\"darkreader\")"))

        let window = try LoomSource.read("LoomWindow.swift")
        XCTAssertTrue(window.contains("case \"browserOverlay\", \"browserDark\":"))
    }

    func testDarkFetchTaskStartsSynchronouslyGuardsShutdownPreservesRedirectFailureAndCapsCache() throws {
        let dark = try LoomSource.read("BrowserDarkMode.swift")
        // Synchronous session.dataTask + delegate + resume before suspending off @MainActor.
        let fetch = try LoomSource.slice(dark, from: "func fetchCrossOriginResource(", to: "private func storeCache(")
        XCTAssertTrue(fetch.contains("guard !isShutdown else"))
        let startCall = try XCTUnwrap(fetch.range(of: "let task = fetcher.start(request: request, on: session)"))
        let waitCall = try XCTUnwrap(fetch.range(of: "let fetched = try await fetcher.wait(for: task)"))
        XCTAssertLessThan(startCall.lowerBound, waitCall.lowerBound, "task must start synchronously before suspension")
        XCTAssertTrue(fetch.contains("if !isShutdown && generation == networkGeneration"))
        XCTAssertFalse(fetch.contains("base64EncodedString()"), "base64 encoding must run off @MainActor")

        let cfg = try LoomSource.slice(dark, from: "func configureNetwork(", to: "func shutdown()")
        XCTAssertTrue(cfg.contains("isShutdown = false"))
        XCTAssertTrue(cfg.contains("networkGeneration &+= 1"))
        let shutdown = try LoomSource.slice(dark, from: "func shutdown()", to: "func update(")
        XCTAssertTrue(shutdown.contains("isShutdown = true"))
        XCTAssertTrue(shutdown.contains("networkGeneration &+= 1"))

        let startMethod = try LoomSource.slice(dark, from: "func start(request: URLRequest, on session: URLSession)", to: "func wait(for task:")
        XCTAssertTrue(startMethod.contains("let task = session.dataTask(with: request)"))
        XCTAssertTrue(startMethod.contains("task.delegate = self"))
        XCTAssertTrue(startMethod.contains("task.resume()"))

        let didReceive = try LoomSource.slice(dark, from: "didReceive response: URLResponse", to: "didReceive chunk: Data")
        let failureCheck = try XCTUnwrap(didReceive.range(of: "let hasFailure = failure != nil"))
        let statusCheck = try XCTUnwrap(didReceive.range(of: "guard (200...299).contains(http.statusCode)"))
        XCTAssertLessThan(failureCheck.lowerBound, statusCheck.lowerBound, "blocked redirect failure must not be overwritten by 3xx status")

        let complete = try LoomSource.slice(dark, from: "didCompleteWithError error: Error?", to: "\n}\n")
        XCTAssertTrue(complete.contains("bytes.base64EncodedString()"), "encoding runs inside DarkFetchTask off @MainActor")
        XCTAssertTrue(dark.contains("private static let cacheTTL: UInt64 = 1_800_000_000_000"))
        XCTAssertTrue(dark.contains("private static let maxCacheEntries = 512"))
        XCTAssertTrue(dark.contains("private static let maxCacheBytes = 128 * 1024 * 1024"))
    }

    func testOfficialDetectorAndDynamicSwitchStayInTheInjectedGlue() throws {
        let mac = URL(fileURLWithPath: #filePath).deletingLastPathComponent().deletingLastPathComponent().deletingLastPathComponent()
        let resources = mac.appendingPathComponent("Resources/browser")
        let glue = try String(contentsOf: resources.appendingPathComponent("loom-dark.js"), encoding: .utf8)
        XCTAssertTrue(glue.contains("detector.runDarkThemeDetector"))
        XCTAssertTrue(glue.contains("if (!hasDarkTheme) DarkReader.enable"))
        XCTAssertTrue(glue.contains("globalThis.__argoDarkMode"))
        let version = try String(contentsOf: resources.appendingPathComponent("DARKREADER_VERSION"), encoding: .utf8)
        XCTAssertTrue(version.contains("4.9.134"))
        XCTAssertTrue(FileManager.default.fileExists(atPath: resources.appendingPathComponent("darkreader-LICENSE.txt").path))
    }
}
