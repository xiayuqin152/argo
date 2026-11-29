import Foundation
import XCTest
@testable import LoomKit

/// N2: the page-delivery script is one pure string in LoomKit, so the exact
/// text the Mac runs can be unit-tested here and executed by the Chromium e2e.
final class ShellEventScriptTests: XCTestCase {
    private let host = UUID(uuidString: "22222222-2222-2222-2222-222222222222")!

    func testAfterBootAppendsTheEventToTheBootWait() {
        let event = NativeBridge.focusHost(host, ws: "ws-1")
        let script = NativeBridge.afterBoot(event)
        XCTAssertTrue(script.hasPrefix(NativeBridge.pageBootWait))
        XCTAssertTrue(script.hasSuffix(event))
        XCTAssertTrue(NativeBridge.afterBoot(event).contains("(function(m)"), "the event is the normal NativeBridge script")
    }

    func testTheBootWaitWaitsForThePagesOwnReadyMarker() throws {
        let wait = NativeBridge.pageBootWait
        XCTAssertTrue(wait.contains("document.documentElement.dataset.ready !== '1'"))
        XCTAssertTrue(wait.contains("new MutationObserver(check)"), "a marker set later must still wake the wait")
        XCTAssertTrue(wait.contains("observer.observe(document.documentElement, { attributes: true, attributeFilter: ['data-ready'] })"))

        // The page may already be ready when delivery starts: observe first,
        // then check once, or that case would wait forever.
        let observe = try XCTUnwrap(wait.range(of: "observer.observe"))
        let check = try XCTUnwrap(wait.range(of: "check();"))
        XCTAssertLessThan(observe.lowerBound, check.lowerBound)
    }

    func testOpenSettingsUsesTheSameBootWait() {
        let event = NativeBridge.openSettings("hosts")
        XCTAssertTrue(NativeBridge.afterBoot(event).hasPrefix(NativeBridge.pageBootWait))
        XCTAssertTrue(event.contains(#""section":"hosts""#))
    }
}
