import Foundation
import XCTest
@testable import LoomKit

/// K-3: a declined downgrade is remembered per host and per build pair.
final class DowngradeDeclineTests: XCTestCase {
    private let host = UUID(uuidString: "55555555-5555-5555-5555-555555555555")!

    private func defaults() -> (UserDefaults, String) {
        let name = "loom.downgrade.test." + UUID().uuidString
        let defaults = UserDefaults(suiteName: name)!
        defaults.removePersistentDomain(forName: name)
        return (defaults, name)
    }

    func testSameBuildPairDoesNotAskAgain() {
        let current = DowngradeDecline(runningBuild: 1300, bundledBuild: 1264)
        XCTAssertTrue(DowngradeDecision.shouldAsk(remembered: nil, current: current))
        XCTAssertFalse(DowngradeDecision.shouldAsk(remembered: current, current: current))
    }

    func testAnyChangedSideAsksAgain() {
        let remembered = DowngradeDecline(runningBuild: 1300, bundledBuild: 1264)
        XCTAssertTrue(DowngradeDecision.shouldAsk(
            remembered: remembered, current: DowngradeDecline(runningBuild: 1301, bundledBuild: 1264)))
        XCTAssertTrue(DowngradeDecision.shouldAsk(
            remembered: remembered, current: DowngradeDecline(runningBuild: 1300, bundledBuild: 1265)))
    }

    func testStoreRoundTripsPerHost() {
        let (a, suite) = defaults()
        defer { a.removePersistentDomain(forName: suite) }
        let (b, suiteB) = defaults()
        defer { b.removePersistentDomain(forName: suiteB) }
        let store = DowngradeDeclineStore(hostID: host, defaults: a)
        XCTAssertNil(store.decline())
        let decline = DowngradeDecline(runningBuild: 1300, bundledBuild: 1264)
        store.remember(decline)
        XCTAssertEqual(store.decline(), decline)
        XCTAssertNil(DowngradeDeclineStore(hostID: host, defaults: b).decline(),
                     "another host does not inherit the decline")
        store.clear()
        XCTAssertNil(store.decline())
    }

    func testMalformedStoredValueIsIgnored() {
        let (defaults, suite) = defaults()
        defer { defaults.removePersistentDomain(forName: suite) }
        defaults.set("not-a-pair", forKey: DowngradeDeclineStore.defaultsKey(hostID: host))
        XCTAssertNil(DowngradeDeclineStore(hostID: host, defaults: defaults).decline())
        defaults.set("1300-1264-1", forKey: DowngradeDeclineStore.defaultsKey(hostID: host))
        XCTAssertNil(DowngradeDeclineStore(hostID: host, defaults: defaults).decline())
    }

    /// K-3 regression lock: the session must consult the remembered pair
    /// before prompting, and the status-bar entry must clear it. This fails if
    /// the memory is removed (the reviewer's mutation).
    func testTheSessionConsultsAndClearsTheRememberedDecline() throws {
        let mac = URL(fileURLWithPath: #filePath)
            .deletingLastPathComponent().deletingLastPathComponent().deletingLastPathComponent()
        let candidates = [
            mac.appendingPathComponent("Sources/Loom/HostSession.swift"),
            URL(fileURLWithPath: FileManager.default.currentDirectoryPath)
                .appendingPathComponent("Sources/Loom/HostSession.swift"),
        ]
        guard let source = candidates.lazy.compactMap({ try? String(contentsOf: $0, encoding: .utf8) }).first else {
            throw XCTSkip("HostSession.swift not found next to the test bundle")
        }
        XCTAssertTrue(source.contains("DowngradeDecision.shouldAsk"), source)
        XCTAssertTrue(source.contains("DowngradeDeclineStore(hostID: hostID)"), source)
        XCTAssertTrue(source.contains("store.remember(decline)"), source)
        XCTAssertTrue(source.contains("DowngradeDeclineStore(hostID: hostID).clear()"),
                      "the 「降级…」 entry clears the remembered decline")
        // IN-05: the push goes through the plan's confirmation guard, and the
        // confirmation of a same-build replacement names the commit it saw.
        XCTAssertTrue(source.contains("guard plan.allowsPush(confirmed: confirmed) else { return hello }"), source)
        XCTAssertTrue(source.contains("replaceCommit: confirmed && skew?.isSameBuildConflict == true ? skew?.runningCommit : nil"), source)
        XCTAssertTrue(source.contains("guard let skew = currentSkew, skew.needsConfirmation else { return }"), source)
    }

    /// IN-05: a declined same-build replacement remembers the commits, so a
    /// third commit at the same build asks again; old stored values still load.
    func testSameBuildDeclineIncludesCommits() {
        var running = GatewayHello(version: "0.1.0", commit: "aaaaaaa", ptyd: 2, arch: "amd64", build: 1264)
        let bundled = LoomdVersion(version: "0.1.0", commit: "bbbbbbb", ptyd: 2, build: 1264)
        guard let skew = LoomdSkew(hello: running, bundled: bundled) else { return XCTFail("skew") }
        let decline = DowngradeDecline(skew)
        XCTAssertEqual(decline.rawValue, "1264-1264@aaaaaaa@bbbbbbb")
        XCTAssertEqual(DowngradeDecline(rawValue: decline.rawValue), decline)
        running.commit = "ccccccc"
        guard let third = LoomdSkew(hello: running, bundled: bundled) else { return XCTFail("skew") }
        XCTAssertTrue(DowngradeDecision.shouldAsk(remembered: decline, current: DowngradeDecline(third)))
        XCTAssertFalse(DowngradeDecision.shouldAsk(remembered: decline, current: DowngradeDecline(skew)))
        XCTAssertEqual(DowngradeDecline(rawValue: "1300-1264"), DowngradeDecline(runningBuild: 1300, bundledBuild: 1264))
        XCTAssertNil(DowngradeDecline(rawValue: "1264-1264@a"))
        // A downgrade decline is keyed by builds only, as before.
        let down = LoomdSkew(hello: GatewayHello(version: "0.1.0", commit: "x", ptyd: 2, arch: "amd64", build: 1300), bundled: bundled)!
        XCTAssertEqual(DowngradeDecline(down).rawValue, "1300-1264")
    }
}
