import XCTest

/// AppKit input routing is checked here; page layout and wheel delivery run in WebKit.
final class BrowserScrollingWiringTests: XCTestCase {
    func testPageScrollersKeepHorizontalGestures() throws {
        let text = try LoomSource.read("BrowserTabs.swift")
        let make = try LoomSource.slice(text, from: "private func makeView(", to: "func webView(for")
        XCTAssertTrue(make.contains("view.allowsBackForwardNavigationGestures = true"),
                      "native browser history gestures remain available alongside nested scrolling")
        XCTAssertTrue(make.contains("view.allowsMagnification = true"))
    }

    func testFitReceivesTheViewportClippingMeasurement() throws {
        let text = try LoomSource.read("BrowserTabs.swift")
        let measure = try LoomSource.slice(text, from: "private func measurePage(", to: "private func userZoom(")
        XCTAssertTrue(measure.contains("callAsyncJavaScript(BrowserFitMeasure.script,"))
        XCTAssertTrue(measure.contains("values.count == 3"))
        XCTAssertTrue(measure.contains("clipsHorizontally: values[2].boolValue"))
    }

    func testMonitoringAndPickingForwardTheWholeWheelEvent() throws {
        let tabs = try LoomSource.read("BrowserTabs.swift")
        let monitor = try LoomSource.slice(tabs, from: "inputMonitor = NSEvent.addLocalMonitorForEvents", to: "installLifecycleObservers()")
        XCTAssertTrue(monitor.contains("self?.noticeUserInput(event)\n            return event"))
        let pointer = try LoomSource.slice(tabs, from: "pointerMonitor = NSEvent.addLocalMonitorForEvents", to: "guard takeoverTimer == nil")
        XCTAssertTrue(pointer.contains(".scrollWheel"))
        XCTAssertTrue(pointer.contains("self?.noticeUserInput(event)\n                return event"))
        let pick = try LoomSource.read("BrowserPick.swift")
        XCTAssertTrue(pick.contains("view.scrollWheel(with: event)"))
        XCTAssertTrue(pick.contains("override func scrollWheel(with event: NSEvent) { onScroll?(event) }"))
    }
}
