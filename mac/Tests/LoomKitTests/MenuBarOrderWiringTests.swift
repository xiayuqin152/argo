import Foundation
import XCTest

/// OR-015: both producers of the menu's host rows (the status menu snapshot and
/// the Dock/Overview state) order them by the saved host list, never by UUID.
final class MenuBarOrderWiringTests: XCTestCase {
    func testMenuSnapshotOrdersHostsBySavedOrder() throws {
        let body = try LoomSource.slice(try LoomSource.read("MenuBarCenter.swift"),
                                        from: "private var snapshot: MenuBarState {", to: "private func refresh()")
        XCTAssertTrue(body.contains("MenuBarState.ordered(hosts, savedOrder: savedHosts.map(\\.id))"), body)
    }

    func testOverviewSyncUsesTheHostStoreOrder() throws {
        let body = try LoomSource.slice(try LoomSource.read("Overview.swift"),
                                        from: "func sync(sessions: [HostSession]) {", to: "guard next != state")
        XCTAssertTrue(body.contains("savedOrder: HostStore.shared.hosts.map(\\.id)"), body)
        XCTAssertFalse(body.contains("uuidString"), "hosts must not be sorted by UUID: \(body)")
    }

    /// Review L4: the attention panel and 「下一个」 use the menu's order.
    func testAttentionPanelOrdersHostsLikeTheMenu() throws {
        let body = try LoomSource.slice(try LoomSource.read("AttentionCenter.swift"),
                                        from: "var orderedHosts: [AttentionHost] {", to: "var entries: [AttentionEntry]")
        XCTAssertTrue(body.contains("MenuBarState.ordered(") && body.contains("savedOrder: HostStore.shared.hosts.map(\\.id)"), body)
        XCTAssertFalse(body.contains("$0.name"), "hosts must not be sorted by name: \(body)")

        // Combine @Published $hosts fires in willSet before HostStore.shared.hosts mutates:
        // MenuBarCenter must pass the sink's new order into AttentionCenter.hostsOrderChanged(savedOrder:).
        let menu = try LoomSource.read("MenuBarCenter.swift")
        XCTAssertTrue(menu.contains("AttentionCenter.shared.hostsOrderChanged(savedOrder: hosts.map(\\.id))"))
        let center = try LoomSource.read("AttentionCenter.swift")
        XCTAssertTrue(center.contains("func hostsOrderChanged(savedOrder: [UUID])"))
        XCTAssertTrue(center.contains("savedOrder ?? HostStore.shared.hosts.map(\\.id)"))
    }
}
