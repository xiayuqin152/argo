import Foundation
import XCTest
@testable import LoomKit

final class BrowserViewScaleTests: XCTestCase {
    func testActualScaleIsActual() {
        XCTAssertTrue(BrowserViewScale.actual.isActual)
        XCTAssertTrue(BrowserViewScale(pageZoom: 1.0004, magnification: 0.9996).isActual, "float noise is not a zoom")
        XCTAssertEqual(BrowserViewScale.actual.factor, 1)
        XCTAssertFalse(BrowserViewScale(pageZoom: 0.67, magnification: 1).isActual)
        // Both parts count: 1.25 x 0.8 draws at 100% but neither part is 1.
        let cancelling = BrowserViewScale(pageZoom: 1.25, magnification: 0.8)
        XCTAssertEqual(cancelling.factor, 1, accuracy: 1e-9)
        XCTAssertFalse(cancelling.isActual)
        XCTAssertEqual(BrowserViewScale(pageZoom: 0.67, magnification: 1).factor, 0.67, accuracy: 1e-9)
    }

    func testTheUserMagnificationIsRestoredForANewDocument() {
        // A package's restoreActualSize: the page zoom (the fit's or the site's) stays, the
        // trackpad's pinch does not follow the page to the next document.
        let pinched = BrowserViewScale(pageZoom: 0.8, magnification: 1.5)
        XCTAssertTrue(pinched.isMagnified)
        XCTAssertEqual(pinched.factor, 1.2, accuracy: 1e-9)
        XCTAssertEqual(pinched.restored(), BrowserViewScale(pageZoom: 0.8, magnification: 1))
        XCTAssertEqual(pinched.restored().factor, 0.8, accuracy: 1e-9)
        XCTAssertFalse(BrowserViewScale(pageZoom: 1, magnification: 1.0004).isMagnified, "float noise is not a pinch")
        XCTAssertFalse(BrowserViewScale.actual.isMagnified)
    }

    func testPerfSnapshotCarriesEachViewsScale() throws {
        let views = [
            BrowserViewMetrics(tab: "tab-b", scale: BrowserViewScale(pageZoom: 0.67, magnification: 1),
                               size: CGSize(width: 815.4, height: 912), shown: true, mode: .adaptive, fitMinWidth: 1250.4),
            BrowserViewMetrics(tab: "tab-a", scale: .actual, size: CGSize(width: 800, height: 600), shown: false),
        ]
        let snapshot = NativeBridge.perfSnapshot(id: 3, window: .zero, content: .zero, webView: .zero,
                                                 scale: 2, screen: nil, key: true, occluded: false, browserViews: views)
        XCTAssertTrue(snapshot.contains(#""browserViews":[{"fitMin":1250,"h":912,"magnification":1,"mode":"adaptive","pageZoom":0.67,"shown":true,"tab":"tab-b","w":815},"#), snapshot)
        XCTAssertTrue(snapshot.contains(#"{"h":600,"magnification":1,"mode":"adaptive","pageZoom":1,"shown":false,"tab":"tab-a","w":800}]"#), snapshot)
        let manual = BrowserViewMetrics(tab: "t", scale: BrowserViewScale(pageZoom: 1.1, magnification: 1), size: .zero, shown: true, mode: .manual)
        XCTAssertEqual(manual.json["mode"] as? String, "manual")
        XCTAssertNil(manual.json["fitMin"], "no overflow seen, no minimum")
        // No views: the key is absent, so an old page never sees an empty list.
        XCTAssertFalse(NativeBridge.perfSnapshot(id: 3, window: .zero, content: .zero, webView: .zero,
                                                 scale: 2, screen: nil, key: true, occluded: false).contains("browserViews"))
        // A hostile tab id stays inside its JSON string.
        let hostile = NativeBridge.perfSnapshot(id: 1, window: .zero, content: .zero, webView: .zero, scale: 1, screen: nil, key: false, occluded: false,
            browserViews: [BrowserViewMetrics(tab: "\"});alert(1);({\"", scale: .actual, size: .zero, shown: true)])
        XCTAssertTrue(hostile.contains(#"\"});alert(1);({\""#), hostile)
        XCTAssertFalse(hostile.contains(#""tab":""});"#), hostile)
    }
}
