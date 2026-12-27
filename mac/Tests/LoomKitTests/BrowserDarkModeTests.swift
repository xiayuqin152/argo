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

    func testDarkFetchPolicyBlocksRemoteLoopbackAcrossAllSpellings() {
        let localLoopbackPage = URL(string: "http://localhost:3000/")!
        let publicHTTPSPage = URL(string: "https://app.example.com/dashboard")!
        let loopbackTargets = [
            "http://127.0.0.1:8080/a.css",
            "https://127.255.255.254:8443/a.css",
            "http://localhost:3001/a.css",
            "https://LOCALHOST./a.css",
            "http://sub.localhost:3001/a.css",
            "http://0.0.0.0:8080/a.css",
            "http://0.1.2.3:8080/a.css",
            "http://[::1]:8080/a.css",
            "http://[::]:8080/a.css",
            "http://[::ffff:127.0.0.1]:8080/a.css",
            "http://[::ffff:7f00:1]:8080/a.css",
            "http://[::127.0.0.1]:8080/a.css",
            "http://[64:ff9b::127.0.0.1]:8080/a.css",
            "http://2130706433:8080/a.css",
            "http://0x7f.0.0.1:8080/a.css",
            "http://0177.0.0.1:8080/a.css",
            "http://127.1:8080/a.css",
        ]
        // Remote host tabs must never reach loopback via argoDarkFetch regardless
        // of viaDevMachine or page origin (prevents hitting the local Mac's loopback).
        for viaDev in [true, false] {
            for page in [localLoopbackPage, publicHTTPSPage] {
                for target in loopbackTargets {
                    XCTAssertNil(
                        BrowserDarkFetchPolicy.validatedURL(target, remote: true, viaDevMachine: viaDev, pageURL: page),
                        "remote=\(true) viaDev=\(viaDev) page=\(page) target=\(target)"
                    )
                }
            }
            // Public CDN assets remain allowed on remote hosts.
            XCTAssertNotNil(
                BrowserDarkFetchPolicy.validatedURL("https://cdn.example.com/theme.css", remote: true, viaDevMachine: viaDev, pageURL: localLoopbackPage)
            )
            XCTAssertNotNil(
                BrowserDarkFetchPolicy.validatedURL("https://198.51.100.5/theme.css", remote: true, viaDevMachine: viaDev, pageURL: publicHTTPSPage)
            )
        }
    }

    func testDarkFetchPolicyEnforcesOriginScopeMainFrameAndMixedContent() {
        let publicHTTPS = URL(string: "https://evil.example/page")!
        let publicHTTP = URL(string: "http://evil.example/page")!
        let localLoopbackHTTP = URL(string: "http://localhost:3000/")!
        let localLoopbackHTTPS = URL(string: "https://localhost:3000/")!
        let localLoopbackIPv6 = URL(string: "http://[::1]:3000/")!

        // Missing or non-http(s) pageURL, and non-main-frame calls, are always rejected.
        XCTAssertNil(BrowserDarkFetchPolicy.validatedURL("https://cdn.example.com/a.css", remote: false, viaDevMachine: false, pageURL: nil))
        for badPage in ["about:blank", "file:///tmp/index.html", "data:text/html,hi", "javascript:alert(1)"] {
            XCTAssertNil(
                BrowserDarkFetchPolicy.validatedURL("https://cdn.example.com/a.css", remote: false, viaDevMachine: false, pageURL: URL(string: badPage)),
                badPage
            )
        }
        XCTAssertNil(
            BrowserDarkFetchPolicy.validatedURL("https://cdn.example.com/a.css", remote: false, viaDevMachine: false, pageURL: publicHTTPS, isMainFrame: false)
        )

        // Public pages cannot probe local loopback services (even on local host).
        for target in [
            "http://127.0.0.1:8080/secret",
            "https://127.0.0.1:8443/secret",
            "http://localhost:8080/secret",
            "https://app.localhost/secret",
            "http://0.0.0.0:8080/secret",
            "http://[::1]:8080/secret",
            "http://[::]:8080/secret",
            "http://[::ffff:127.0.0.1]:8080/secret",
            "http://2130706433:8080/secret",
            "http://%31%32%37.0.0.1:8080/secret",
            "http://[::1%25lo0]:8080/secret",
        ] {
            XCTAssertNil(
                BrowserDarkFetchPolicy.validatedURL(target, remote: false, viaDevMachine: false, pageURL: publicHTTP),
                "public http -> \(target)"
            )
            XCTAssertNil(
                BrowserDarkFetchPolicy.validatedURL(target, remote: false, viaDevMachine: false, pageURL: publicHTTPS),
                "public https -> \(target)"
            )
        }

        // Local host loopback pages may fetch local loopback assets (including cross-port).
        XCTAssertNotNil(BrowserDarkFetchPolicy.validatedURL("http://127.0.0.1:3001/a.css", remote: false, viaDevMachine: false, pageURL: localLoopbackHTTP))
        XCTAssertNotNil(BrowserDarkFetchPolicy.validatedURL("http://localhost:3001/a.css", remote: false, viaDevMachine: false, pageURL: localLoopbackHTTP))
        XCTAssertNotNil(BrowserDarkFetchPolicy.validatedURL("http://[::1]:3001/a.css", remote: false, viaDevMachine: false, pageURL: localLoopbackIPv6))
        XCTAssertNotNil(BrowserDarkFetchPolicy.validatedURL("http://127.0.0.1:3001/a.css", remote: false, viaDevMachine: false, pageURL: localLoopbackHTTPS))

        // Mixed-content downgrade (https page -> non-loopback http target) is rejected.
        XCTAssertNil(BrowserDarkFetchPolicy.validatedURL("http://cdn.example.com/a.css", remote: false, viaDevMachine: false, pageURL: publicHTTPS))
        XCTAssertNil(BrowserDarkFetchPolicy.validatedURL("http://cdn.example.com/a.css", remote: true, viaDevMachine: true, pageURL: publicHTTPS))
        XCTAssertNil(BrowserDarkFetchPolicy.validatedURL("http://cdn.example.com/a.css", remote: false, viaDevMachine: false, pageURL: localLoopbackHTTPS))
        // Non-downgrade fetches remain allowed.
        XCTAssertNotNil(BrowserDarkFetchPolicy.validatedURL("https://cdn.example.com/a.css", remote: false, viaDevMachine: false, pageURL: publicHTTPS))
        XCTAssertNotNil(BrowserDarkFetchPolicy.validatedURL("http://cdn.example.com/a.css", remote: false, viaDevMachine: false, pageURL: publicHTTP))
    }

    func testDarkFetchPolicyAlwaysBlocksLinkLocalAndCloudMetadata() {
        let metaIP = ["169", "254", "169", "254"].joined(separator: ".")
        let linkLocalStart = ["169", "254", "0", "1"].joined(separator: ".")
        let linkLocalEnd = ["169", "254", "255", "254"].joined(separator: ".")
        let blockedTargets = [
            "http://\(metaIP)/latest/meta-data/",
            "https://\(metaIP)/a.css",
            "http://\(linkLocalStart)/a.css",
            "http://\(linkLocalEnd)/a.css",
            "http://\(metaIP)./a.css",
            "http://2852039166/latest/meta-data/",
            "http://0xa9.0xfe.0xa9.0xfe/a.css",
            "http://0251.0376.0251.0376/a.css",
            "http://169.254.43518/a.css",
            "http://[::ffff:\(metaIP)]/a.css",
            "http://[::ffff:a9fe:a9fe]/a.css",
            "http://[0:0:0:0:0:ffff:a9fe:a9fe]/a.css",
            "http://[::a9fe:a9fe]/a.css",
            "http://[64:ff9b::a9fe:a9fe]/a.css",
            "http://[fe80::1]/a.css",
            "http://[febf::1234]/a.css",
            "http://[fe80::1%25en0]/a.css",
            "http://[fd00:ec2::254]/latest/meta-data/",
            "http://metadata.google.internal/computeMetadata/v1/",
            "http://metadata.goog/computeMetadata/v1/",
        ]
        let pages = [
            URL(string: "http://localhost:3000/")!,
            URL(string: "https://example.com/")!,
            URL(string: "http://example.com/")!,
        ]
        for target in blockedTargets {
            XCTAssertNil(BrowserDarkFetchPolicy.validatedURL(target, remote: false, viaDevMachine: false), "legacy -> \(target)")
            for page in pages {
                XCTAssertNil(
                    BrowserDarkFetchPolicy.validatedURL(target, remote: false, viaDevMachine: false, pageURL: page),
                    "local page=\(page) -> \(target)"
                )
                XCTAssertNil(
                    BrowserDarkFetchPolicy.validatedURL(target, remote: true, viaDevMachine: true, pageURL: page),
                    "remote page=\(page) -> \(target)"
                )
            }
        }
        // Global/documentation IPv6 and public IPv4 are not misclassified as link-local.
        XCTAssertFalse(BrowserDarkFetchPolicy.isLinkLocalOrMetadataHost("2001:db8::1"))
        XCTAssertFalse(BrowserDarkFetchPolicy.isLinkLocalOrMetadataHost("fec0::1"))
        XCTAssertFalse(BrowserDarkFetchPolicy.isLinkLocalOrMetadataHost("198.51.100.1"))
    }

    func testDarkFetchPolicyResolvesPageURLAndScopesCacheKeys() {
        let frameURL = URL(string: "https://frame.example.com/a")!
        let webViewURL = URL(string: "http://localhost:3000/")!
        let blankURL = URL(string: "about:blank")!

        XCTAssertEqual(
            BrowserDarkFetchPolicy.resolvePageURL(
                frameURL: frameURL, originScheme: "http", originHost: "other.example", originPort: 0, webViewURL: webViewURL
            ),
            frameURL
        )
        // Non-nil non-http(s) frameURL must not fall back to webViewURL.
        XCTAssertEqual(
            BrowserDarkFetchPolicy.resolvePageURL(
                frameURL: blankURL, originScheme: "", originHost: "", originPort: 0, webViewURL: webViewURL
            ),
            blankURL
        )
        // Nil frameURL derives origin from securityOrigin when present.
        XCTAssertEqual(
            BrowserDarkFetchPolicy.resolvePageURL(
                frameURL: nil, originScheme: "https", originHost: "app.example.com", originPort: 8443, webViewURL: webViewURL
            )?.absoluteString,
            "https://app.example.com:8443/"
        )
        XCTAssertEqual(
            BrowserDarkFetchPolicy.resolvePageURL(
                frameURL: nil, originScheme: "http", originHost: "::1", originPort: 3000, webViewURL: webViewURL
            )?.absoluteString,
            "http://[::1]:3000/"
        )
        // Non-http(s) securityOrigin must not inherit webViewURL.
        XCTAssertNil(
            BrowserDarkFetchPolicy.resolvePageURL(
                frameURL: nil, originScheme: "file", originHost: "", originPort: 0, webViewURL: webViewURL
            )
        )
        // Initial load fallback when both frameURL and securityOrigin are absent.
        XCTAssertEqual(
            BrowserDarkFetchPolicy.resolvePageURL(
                frameURL: nil, originScheme: "", originHost: "", originPort: 0, webViewURL: webViewURL
            ),
            webViewURL
        )

        // Cache keys isolate loopback vs public and http vs https page scopes.
        let asset = URL(string: "https://cdn.example.com/app.css")!
        let kPubHTTPS1 = BrowserDarkFetchPolicy.cacheKey(url: asset, responseType: "text", pageURL: URL(string: "https://a.example/")!)
        let kPubHTTPS2 = BrowserDarkFetchPolicy.cacheKey(url: asset, responseType: "text", pageURL: URL(string: "https://b.example/")!)
        let kPubHTTP = BrowserDarkFetchPolicy.cacheKey(url: asset, responseType: "text", pageURL: URL(string: "http://a.example/")!)
        let kLoopHTTP = BrowserDarkFetchPolicy.cacheKey(url: asset, responseType: "text", pageURL: URL(string: "http://localhost:3000/")!)
        XCTAssertEqual(kPubHTTPS1, kPubHTTPS2)
        XCTAssertNotEqual(kPubHTTPS1, kPubHTTP)
        XCTAssertNotEqual(kPubHTTP, kLoopHTTP)
    }

    func testDarkFetchPolicyTightensAllowedContentTypes() {
        // Stylesheet text mode: strictly text/css only.
        XCTAssertTrue(BrowserDarkFetchPolicy.isAllowedContentType("text/css", responseType: "text"))
        XCTAssertTrue(BrowserDarkFetchPolicy.isAllowedContentType("TEXT/CSS ; charset=UTF-8", responseType: "text"))
        for rejected in [nil, "", "   ", "; charset=utf-8", "; text/css", "text/plain", "text/plain; charset=utf-8",
                         "application/octet-stream", "text/html", "application/json", "image/png", "font/woff2"] {
            XCTAssertFalse(
                BrowserDarkFetchPolicy.isAllowedContentType(rejected, responseType: "text"),
                "text mode must reject \(String(describing: rejected))"
            )
        }

        // Data-URL mode: images and fonts only.
        for allowed in ["image/png", "image/jpeg", "image/webp", "image/svg+xml; charset=utf-8", "image/x-icon",
                        "font/woff2", "font/ttf", "application/font-woff", "application/font-woff2",
                        "application/x-font-ttf", "application/vnd.ms-fontobject"] {
            XCTAssertTrue(
                BrowserDarkFetchPolicy.isAllowedContentType(allowed, responseType: "data-url"),
                "data-url mode must allow \(allowed)"
            )
        }
        for rejected in [nil, "", "   ", "; image/png", "text/plain", "application/octet-stream",
                         "text/css", "text/html", "application/javascript", "application/json",
                         "image/", "font/", "application/font-", "image/png bad"] {
            XCTAssertFalse(
                BrowserDarkFetchPolicy.isAllowedContentType(rejected, responseType: "data-url"),
                "data-url mode must reject \(String(describing: rejected))"
            )
        }
        XCTAssertFalse(BrowserDarkFetchPolicy.isAllowedContentType("text/css", responseType: "other"))
    }

    func testIPv6LiteralSitesNormalizeForceAndExcludeProperly() throws {
        let ipv6Loopback = try XCTUnwrap(URL(string: "http://[::1]:3000/"))
        let ipv6Public = try XCTUnwrap(URL(string: "https://[2001:db8::1]/"))
        let ipv6Uppercase = try XCTUnwrap(URL(string: "https://[2001:0DB8:0000:0000:0000:0000:0000:0001]:8443/app?v=1"))
        let ipv6ExpandedLoopback = try XCTUnwrap(URL(string: "http://[0:0:0:0:0:0:0:1]:3000/"))

        // Canonical bracketed normalization across URLs and both bracketed/unbracketed host forms.
        XCTAssertEqual(BrowserDarkMode.site(of: ipv6Loopback), "[::1]")
        XCTAssertEqual(BrowserDarkMode.site(of: ipv6ExpandedLoopback), "[::1]")
        XCTAssertEqual(BrowserDarkMode.site(of: ipv6Public), "[2001:db8::1]")
        XCTAssertEqual(BrowserDarkMode.site(of: ipv6Uppercase), "[2001:db8::1]")
        XCTAssertEqual(BrowserDarkMode.site(host: "[::1]"), "[::1]")
        XCTAssertEqual(BrowserDarkMode.site(host: "::1"), "[::1]")
        XCTAssertEqual(BrowserDarkMode.site(host: "[2001:db8::1]"), "[2001:db8::1]")
        XCTAssertEqual(BrowserDarkMode.site(host: "2001:db8::1"), "[2001:db8::1]")
        XCTAssertEqual(BrowserDarkMode.site(host: "[0:0:0:0:0:0:0:1]"), "[::1]")
        XCTAssertEqual(BrowserDarkMode.site(host: "::ffff:127.0.0.1"), "[::ffff:7f00:1]")

        // Malformed IPv6, uppercase raw hosts, zone IDs, ports, and bracketed non-IPv6 are rejected.
        for invalid in ["[2001:DB8::1]", "2001:DB8::1", "[::1]:3000", "[::1]/a", "[::1", "::1]",
                        "[]", "[127.0.0.1]", "[coral.corp.example]", "[::1%lo0]", "[::1%25lo0]",
                        "127.0.0.1:8080", "coral.corp.example:443", ":::"] {
            XCTAssertNil(BrowserDarkMode.site(host: invalid), invalid)
        }
        XCTAssertNil(BrowserDarkMode.site(of: URL(string: "http://[::1%25lo0]:3000/")))

        // Enabled dark mode configurations force IPv6 literal pages.
        let appDark = BrowserDarkModeConfiguration(mode: .app, appearance: .dark)
        let alwaysDarkLight = BrowserDarkModeConfiguration(mode: .dark, appearance: .light)
        XCTAssertTrue(appDark.forces(ipv6Loopback))
        XCTAssertTrue(appDark.forces(ipv6Public))
        XCTAssertTrue(alwaysDarkLight.forces(ipv6Loopback))
        XCTAssertTrue(alwaysDarkLight.forces(ipv6Public))

        // Disabled modes never force IPv6 literal pages.
        let appLight = BrowserDarkModeConfiguration(mode: .app, appearance: .light)
        let siteDark = BrowserDarkModeConfiguration(mode: .site, appearance: .dark)
        XCTAssertFalse(appLight.forces(ipv6Loopback))
        XCTAssertFalse(appLight.forces(ipv6Public))
        XCTAssertFalse(siteDark.forces(ipv6Loopback))
        XCTAssertFalse(siteDark.forces(ipv6Public))

        // Per-site exclusion works with both canonical bracketed and unbracketed entries.
        for excluded in [Set(["[::1]"]), Set(["::1"]), Set(["0:0:0:0:0:0:0:1"])] {
            let cfg = BrowserDarkModeConfiguration(mode: .dark, appearance: .dark, excludedSites: excluded)
            XCTAssertFalse(cfg.forces(ipv6Loopback), "excluded=\(excluded)")
            XCTAssertFalse(cfg.forces(ipv6ExpandedLoopback), "excluded=\(excluded)")
            XCTAssertTrue(cfg.forces(ipv6Public), "excluded=\(excluded)")
        }

        // Page messages and settings persistence normalize IPv6 exceptions.
        let requested = try XCTUnwrap(BrowserDarkModeConfiguration.requested([
            "mode": "app",
            "appearance": "dark",
            "exceptions": ["[::1]", "2001:db8::1"],
        ]))
        XCTAssertEqual(requested.excludedSites, ["[::1]", "[2001:db8::1]"])
        XCTAssertFalse(requested.forces(ipv6Loopback))
        XCTAssertFalse(requested.forces(ipv6Public))
        XCTAssertTrue(requested.needsApply(for: ipv6Loopback, after: appDark))
        XCTAssertNil(BrowserDarkModeConfiguration.requested([
            "mode": "app", "appearance": "dark", "exceptions": ["[::1]:3000"],
        ]))

        let defaults = try XCTUnwrap(UserDefaults(suiteName: "browser-dark-ipv6-\(UUID().uuidString)"))
        let settings = BrowserDarkModeSettings(defaults: defaults)
        settings.configuration = requested
        XCTAssertEqual(BrowserDarkModeSettings(defaults: defaults).configuration, requested)
    }

    func testEndToEndDarkFetchPolicyAndConfigurationForIPv6LocalTabs() throws {
        let enabled = BrowserDarkModeConfiguration(mode: .app, appearance: .dark)
        let disabled = BrowserDarkModeConfiguration(mode: .site, appearance: .dark)
        let excludedLoopback = BrowserDarkModeConfiguration(mode: .app, appearance: .dark, excludedSites: ["[::1]"])

        // Both direct frameURL and early-load securityOrigin resolution produce a forced IPv6 loopback pageURL.
        let directPage = try XCTUnwrap(BrowserDarkFetchPolicy.resolvePageURL(
            frameURL: URL(string: "http://[::1]:3000/"),
            originScheme: nil, originHost: nil, originPort: 0, webViewURL: nil
        ))
        let originPage = try XCTUnwrap(BrowserDarkFetchPolicy.resolvePageURL(
            frameURL: nil,
            originScheme: "http", originHost: "::1", originPort: 3000, webViewURL: nil
        ))
        XCTAssertEqual(directPage, originPage)

        for pageURL in [directPage, originPage] {
            // Mirrors BrowserDarkModeController.fetchCrossOriginResource gate chain on local tabs.
            XCTAssertTrue(enabled.darkens)
            XCTAssertTrue(enabled.forces(pageURL))
            XCTAssertFalse(disabled.forces(pageURL))
            XCTAssertFalse(excludedLoopback.forces(pageURL))

            XCTAssertNotNil(BrowserDarkFetchPolicy.validatedURL(
                "http://[::1]:3001/styles.css",
                remote: false, viaDevMachine: false, pageURL: pageURL, isMainFrame: true
            ))
            XCTAssertNotNil(BrowserDarkFetchPolicy.validatedURL(
                "http://127.0.0.1:3001/styles.css",
                remote: false, viaDevMachine: false, pageURL: pageURL, isMainFrame: true
            ))
            XCTAssertNotNil(BrowserDarkFetchPolicy.validatedURL(
                "https://cdn.example.com/styles.css",
                remote: false, viaDevMachine: false, pageURL: pageURL, isMainFrame: true
            ))
            // Subframes and remote loopback fetches remain blocked.
            XCTAssertNil(BrowserDarkFetchPolicy.validatedURL(
                "http://[::1]:3001/styles.css",
                remote: false, viaDevMachine: false, pageURL: pageURL, isMainFrame: false
            ))
            XCTAssertNil(BrowserDarkFetchPolicy.validatedURL(
                "http://[::1]:3001/styles.css",
                remote: true, viaDevMachine: false, pageURL: pageURL, isMainFrame: true
            ))
        }

        // Public IPv6 HTTPS tab is forced and allowed to fetch HTTPS CDN assets,
        // while loopback probing, mixed-content downgrade, and cache-key sharing with loopback stay blocked.
        let publicIPv6 = try XCTUnwrap(URL(string: "https://[2001:db8::1]/"))
        XCTAssertTrue(enabled.forces(publicIPv6))
        XCTAssertNotNil(BrowserDarkFetchPolicy.validatedURL(
            "https://cdn.example.com/styles.css",
            remote: false, viaDevMachine: false, pageURL: publicIPv6, isMainFrame: true
        ))
        XCTAssertNil(BrowserDarkFetchPolicy.validatedURL(
            "http://[::1]:3001/secret.css",
            remote: false, viaDevMachine: false, pageURL: publicIPv6, isMainFrame: true
        ))
        XCTAssertNil(BrowserDarkFetchPolicy.validatedURL(
            "http://cdn.example.com/styles.css",
            remote: false, viaDevMachine: false, pageURL: publicIPv6, isMainFrame: true
        ))

        let asset = try XCTUnwrap(URL(string: "https://cdn.example.com/styles.css"))
        let loopKey = BrowserDarkFetchPolicy.cacheKey(url: asset, responseType: "text", pageURL: directPage)
        let publicKey = BrowserDarkFetchPolicy.cacheKey(url: asset, responseType: "text", pageURL: publicIPv6)
        XCTAssertNotEqual(loopKey, publicKey)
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

        XCTAssertTrue(fetch.contains("guard rawType == \"text\" else"), "controller restricts cross-origin fetch relay to text stylesheets only")
        XCTAssertFalse(fetch.contains("\"data-url\""), "controller rejects data-url image/font proxying")

        let complete = try LoomSource.slice(dark, from: "didCompleteWithError error: Error?", to: "\n}\n")
        XCTAssertFalse(complete.contains("bytes.base64EncodedString()"), "data-url base64 encoding path is removed")
        XCTAssertTrue(dark.contains("BrowserDarkFetchCache<[String: Any]>(mode: PerformanceModeCenter.shared.mode)"))
        XCTAssertTrue(dark.contains("fetchCache.apply(mode: mode, now: DispatchTime.now().uptimeNanoseconds)"))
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

    func testDarkFetchRelayEnforcesMainFrameOriginScopeProxyConfigAndRedirectValidation() throws {
        let dark = try LoomSource.read("BrowserDarkMode.swift")

        // Relay captures frameInfo (isMainFrame, request.url, securityOrigin) and webView URL.
        let relay = try LoomSource.slice(dark, from: "private final class BrowserDarkFetchRelay", to: "private struct DarkFetchResult")
        XCTAssertTrue(relay.contains("message.name == BrowserDarkModeController.fetchHandlerName"))
        XCTAssertTrue(relay.contains("let frameInfo = message.frameInfo"))
        XCTAssertTrue(relay.contains("let isMainFrame = frameInfo.isMainFrame"))
        XCTAssertTrue(relay.contains("let origin = frameInfo.securityOrigin"))
        XCTAssertTrue(relay.contains("BrowserDarkFetchPolicy.resolvePageURL("))
        XCTAssertTrue(relay.contains("pageURL: pageURL"))
        XCTAssertTrue(relay.contains("isMainFrame: isMainFrame"))

        // fetchCrossOriginResource enforces main frame, site exception via forces(pageURL),
        // origin-scoped validatedURL, and scoped cacheKey.
        let fetch = try LoomSource.slice(dark, from: "func fetchCrossOriginResource(", to: "private func storeCache(")
        XCTAssertTrue(fetch.contains("guard isMainFrame else"))
        XCTAssertTrue(fetch.contains("guard let pageURL, configuration.forces(pageURL) else"))
        XCTAssertTrue(fetch.contains("BrowserDarkFetchPolicy.validatedURL("))
        XCTAssertTrue(fetch.contains("pageURL: pageURL"))
        XCTAssertTrue(fetch.contains("isMainFrame: isMainFrame"))
        XCTAssertTrue(fetch.contains("BrowserDarkFetchPolicy.cacheKey(url: url, responseType: responseType, pageURL: pageURL)"))

        // activeFetchSession uses Network.ProxyConfiguration (never legacy CFNetwork SOCKS dict).
        let session = try LoomSource.slice(dark, from: "private func activeFetchSession(", to: "private func apply(")
        XCTAssertTrue(session.contains("ProxyConfiguration(socksv5Proxy:"))
        XCTAssertTrue(session.contains("proxy.allowFailover = false"))
        XCTAssertTrue(session.contains("config.proxyConfigurations = [proxy]"))
        XCTAssertFalse(session.contains("kCFNetworkProxiesSOCKS"))

        // Redirect validation re-checks pageURL and isMainFrame.
        let redirect = try LoomSource.slice(dark, from: "willPerformHTTPRedirection response: HTTPURLResponse", to: "didReceive response: URLResponse")
        XCTAssertTrue(redirect.contains("BrowserDarkFetchPolicy.validatedURL("))
        XCTAssertTrue(redirect.contains("pageURL: pageURL"))
        XCTAssertTrue(redirect.contains("isMainFrame: isMainFrame"))

        // Completion fails closed instead of substituting empty MIME with application/octet-stream.
        let complete = try LoomSource.slice(dark, from: "didCompleteWithError error: Error?", to: "\n}\n")
        XCTAssertTrue(complete.contains("BrowserDarkFetchPolicy.isAllowedContentType(ct, responseType: responseType)"))
        XCTAssertFalse(complete.contains("application/octet-stream"))
    }
}
