import Foundation
import XCTest
@testable import LoomKit

/// F2: switching focus to a host must take every other host's native browser
/// views off the screen, whether or not the page sent their hide frame.
final class BrowserFocusTests: XCTestCase {
    private let alpha = UUID(uuidString: "11111111-1111-1111-1111-111111111111")!
    private let beta = UUID(uuidString: "22222222-2222-2222-2222-222222222222")!
    private let gamma = UUID(uuidString: "33333333-3333-3333-3333-333333333333")!

    func testEveryOtherHostYields() {
        XCTAssertEqual(BrowserFocus.hostsToYield(focused: beta, all: [alpha, beta, gamma]),
                       [alpha, gamma])
    }

    func testTheFocusedHostNeverYieldsItsOwnViews() {
        XCTAssertFalse(BrowserFocus.hostsToYield(focused: alpha, all: [alpha]).contains(alpha))
    }

    func testOneHostHasNothingToYield() {
        XCTAssertTrue(BrowserFocus.hostsToYield(focused: alpha, all: [alpha]).isEmpty)
        XCTAssertTrue(BrowserFocus.hostsToYield(focused: alpha, all: []).isEmpty)
    }

    func testAFocusedHostThatIsNotBoundYieldsEveryBoundHost() {
        XCTAssertEqual(BrowserFocus.hostsToYield(focused: gamma, all: [alpha, beta]), [alpha, beta])
    }
}
