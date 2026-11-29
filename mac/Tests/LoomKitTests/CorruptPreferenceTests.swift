import Foundation
import XCTest
@testable import LoomKit

/// S-12: a damaged preference is backed up, logged once and reported to
/// 性能诊断; it is never silently the default value with the raw data gone.
final class CorruptPreferenceTests: XCTestCase {
    private let host = UUID(uuidString: "44444444-4444-4444-4444-444444444444")!

    private func defaults() -> (UserDefaults, String) {
        let name = "loom.corrupt.test." + UUID().uuidString
        let defaults = UserDefaults(suiteName: name)!
        defaults.removePersistentDomain(forName: name)
        return (defaults, name)
    }

    override func setUp() {
        super.setUp()
        ShellDiagnostics.shared.removeAll()
    }

    func testCorruptZoomPrefsAreBackedUpAndReadAsEmpty() {
        let (defaults, suite) = defaults()
        defer { defaults.removePersistentDomain(forName: suite) }
        let key = BrowserZoomSettings.defaultsKey(host: host)
        let garbage = Data(#"{"entries":[{"host":"a","level":"oops"}]"#.utf8)
        defaults.set(garbage, forKey: key)

        let settings = BrowserZoomSettings(host: host, defaults: defaults)
        XCTAssertEqual(settings.prefs, BrowserZoomPrefs(), "a corrupt value reads as empty, not as a fabricated level")
        XCTAssertEqual(defaults.data(forKey: key + ".corrupt"), garbage, "the original bytes are kept under <key>.corrupt")
        XCTAssertNil(defaults.data(forKey: key), "the unreadable value is dropped after the backup")
        XCTAssertTrue(ShellDiagnostics.shared.snapshot().contains { $0.contains(key) && $0.contains(key + ".corrupt") })

        // Reading again does not add a second identical diagnostic line.
        let once = ShellDiagnostics.shared.snapshot().count
        _ = settings.prefs
        XCTAssertEqual(ShellDiagnostics.shared.snapshot().count, once)
    }

    func testCorruptBrowserHistoryIsBackedUpAndReadAsEmpty() {
        let (defaults, suite) = defaults()
        defer { defaults.removePersistentDomain(forName: suite) }
        let key = "loom.browser.history." + host.uuidString.lowercased()
        let garbage = Data([0xff, 0x00, 0x7b])
        defaults.set(garbage, forKey: key)

        let settings = BrowserHistorySettings(host: host, defaults: defaults)
        XCTAssertEqual(settings.visits, BrowserVisitPrefs(), "a corrupt value reads as empty history")
        XCTAssertEqual(defaults.data(forKey: key + ".corrupt"), garbage)
        XCTAssertNil(defaults.data(forKey: key))
        XCTAssertTrue(ShellDiagnostics.shared.snapshot().contains { $0.contains(key + ".corrupt") })
    }

    func testValidValuesAreNotBackedUpOrReported() throws {
        let (defaults, suite) = defaults()
        defer { defaults.removePersistentDomain(forName: suite) }
        let key = BrowserZoomSettings.defaultsKey(host: host)
        var prefs = BrowserZoomPrefs()
        prefs.set(0.8, for: "example.com")
        defaults.set(try JSONEncoder().encode(prefs), forKey: key)

        let read = BrowserZoomSettings(host: host, defaults: defaults).prefs
        XCTAssertEqual(read.level(for: "example.com"), 0.8)
        XCTAssertNil(defaults.data(forKey: key + ".corrupt"))
        XCTAssertTrue(ShellDiagnostics.shared.snapshot().isEmpty)
    }

    func testMissingValueIsNotACorruption() {
        let (defaults, suite) = defaults()
        defer { defaults.removePersistentDomain(forName: suite) }
        XCTAssertEqual(BrowserZoomSettings(host: host, defaults: defaults).prefs, BrowserZoomPrefs())
        XCTAssertEqual(BrowserHistorySettings(host: host, defaults: defaults).visits, BrowserVisitPrefs())
        XCTAssertTrue(ShellDiagnostics.shared.snapshot().isEmpty)
    }

    /// K-5: deleting a host or clearing its history removes the sensitive
    /// `.corrupt` backup too, not only the live key.
    func testRemovingAHostAlsoRemovesItsCorruptBackups() {
        let (defaults, suite) = defaults()
        defer { defaults.removePersistentDomain(forName: suite) }
        let historyKey = "loom.browser.history." + host.uuidString.lowercased()
        let zoomKey = BrowserZoomSettings.defaultsKey(host: host)
        defaults.set(Data("bad-history".utf8), forKey: historyKey + ".corrupt")
        defaults.set(Data("bad-zoom".utf8), forKey: zoomKey + ".corrupt")

        BrowserHistorySettings(host: host, defaults: defaults).removeAll()
        BrowserZoomSettings.remove(host: host, defaults: defaults)

        XCTAssertNil(defaults.data(forKey: historyKey + ".corrupt"))
        XCTAssertNil(defaults.data(forKey: zoomKey + ".corrupt"))
    }
}
