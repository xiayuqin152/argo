import Foundation
import XCTest
@testable import LoomKit

final class AppearanceTests: XCTestCase {
    func testTheSettingIsDarkLightOrSystem() {
        XCTAssertEqual(AppearanceSetting.allCases, [.dark, .light, .system])
        XCTAssertEqual(AppearanceSetting.default, .dark)
        for (raw, expected) in [("dark", AppearanceSetting.dark), ("light", .light), ("system", .system)] {
            XCTAssertEqual(AppearanceSetting.requested(raw), expected)
        }
        for bad in [nil, "auto", "Dark", "", 1] as [Any?] { XCTAssertNil(AppearanceSetting.requested(bad), "\(String(describing: bad))") }
        XCTAssertTrue(ShellCapability.all.contains(ShellCapability.appearance))
    }

    func testThePageMessageCarriesTheSettingAndWhetherToCacheIt() {
        XCTAssertEqual(AppearanceRequest(body: ["type": "appearance", "mode": "light"]), AppearanceRequest(body: ["mode": "light", "persist": true]))
        XCTAssertEqual(AppearanceRequest(body: ["mode": "system"])?.setting, .system)
        XCTAssertEqual(AppearanceRequest(body: ["mode": "dark", "persist": false])?.persist, false)
        XCTAssertNil(AppearanceRequest(body: ["mode": "sepia"]))
        XCTAssertNil(AppearanceRequest(body: [:]))
    }

    func testTheCacheStartsDarkAndKeepsTheLastSetting() throws {
        let defaults = try XCTUnwrap(UserDefaults(suiteName: "appearance-\(UUID().uuidString)"))
        let cache = AppearanceCache(defaults: defaults)
        XCTAssertEqual(cache.setting, .dark, "an upgrading Mac looks exactly as before")
        cache.setting = .system
        XCTAssertEqual(AppearanceCache(defaults: defaults).setting, .system)
        defaults.set("sepia", forKey: "loom.appearance")
        XCTAssertEqual(AppearanceCache(defaults: defaults).setting, .dark, "a value this build does not know is the default")
    }

    func testWindowColorsAreTheOnesTheWindowAlwaysHadAndThePageBackground() throws {
        let dark = Appearance.dark.windowBackground
        XCTAssertEqual([dark.red, dark.green, dark.blue], [0.075, 0.078, 0.094], "dark must stay what it was")
        // The light color is the page's own light --background, so the window does not flash before the page paints.
        let repo = URL(fileURLWithPath: #filePath).deletingLastPathComponent().deletingLastPathComponent()
            .deletingLastPathComponent().deletingLastPathComponent()
        let css = try String(contentsOf: repo.appendingPathComponent("web/css/theme-light.css"), encoding: .utf8)
        let hex = try XCTUnwrap(css.range(of: #"--background:\s*#([0-9a-fA-F]{6})"#, options: .regularExpression)
            .map { String(css[$0]).suffix(6) })
        let value = try XCTUnwrap(UInt32(hex, radix: 16))
        let light = Appearance.light.windowBackground
        XCTAssertEqual(light.red * 255, Double((value >> 16) & 0xff), accuracy: 0.001)
        XCTAssertEqual(light.green * 255, Double((value >> 8) & 0xff), accuracy: 0.001)
        XCTAssertEqual(light.blue * 255, Double(value & 0xff), accuracy: 0.001)
    }
}

/// AppKit call sites are source-checked on Linux and cross-compiled by tc.sh.
final class AppearanceWiringTests: XCTestCase {
    func testTheWindowAndTheAppFollowThePageSetting() throws {
        let center = try LoomSource.read("AppearanceCenter.swift")
        for needle in ["case .dark: return NSAppearance(named: .darkAqua)", "case .light: return NSAppearance(named: .aqua)",
                       "case .system: return nil", "if request.persist { cache.setting = request.setting }",
                       "NSApp.appearance = Self.nsAppearance(request.setting)", "NSApp.observe(\\.effectiveAppearance)"] {
            XCTAssertTrue(center.contains(needle), needle)
        }

        let delegate = try LoomSource.read("AppDelegate.swift")
        XCTAssertTrue(delegate.contains("AppearanceCenter.shared.start()"))
        XCTAssertFalse(delegate.contains("NSAppearance(named: .darkAqua)"), "the app no longer pins dark")

        let window = try LoomSource.read("LoomWindow.swift")
        XCTAssertTrue(window.contains("case \"appearance\":"))
        XCTAssertTrue(window.contains("AppearanceRequest(body: body)"))
        XCTAssertTrue(window.contains("AppearanceCenter.shared.apply(request)"))
        XCTAssertFalse(window.contains("window.appearance = NSAppearance(named: .darkAqua)"), "the window follows NSApp, not a pinned look")
        XCTAssertFalse(window.contains("NSColor(srgbRed: 0.075"), "the window colors come from the current appearance")
        XCTAssertTrue(window.contains("webView.underPageBackgroundColor = AppearanceCenter.shared.windowBackground"))
        XCTAssertTrue(window.contains("name: .loomAppearanceChanged") || window.contains("forName: .loomAppearanceChanged"))
    }
}
