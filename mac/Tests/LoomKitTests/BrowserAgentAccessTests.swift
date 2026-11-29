import Foundation
import XCTest
@testable import LoomKit

/// D66 修订: one persisted decision, every host reconciles to it.
final class BrowserAgentAccessTests: XCTestCase {
    func testDecisionPersistsAndDefaultsOff() throws {
        let suite = "BrowserAgentAccessTests.\(UUID().uuidString)"
        let defaults = try XCTUnwrap(UserDefaults(suiteName: suite))
        defer { defaults.removePersistentDomain(forName: suite) }
        // R8: 浏览器 Agent 授权默认开启（双向通道全权限）；显式写入仍可覆盖。
        XCTAssertTrue(BrowserAgentAccessStore(defaults: defaults).allowed)
        BrowserAgentAccessStore(defaults: defaults).allowed = false
        XCTAssertFalse(BrowserAgentAccessStore(defaults: defaults).allowed, "an explicit off is persisted across relaunch")
        BrowserAgentAccessStore(defaults: defaults).allowed = true
        XCTAssertTrue(BrowserAgentAccessStore(defaults: defaults).allowed, "a relaunch keeps the answer")
    }

    func testReconcileTable() {
        typealias Row = (allowed: Bool, suspended: Bool, ready: Bool, all: Bool, held: String?, requested: String?, want: BrowserGrantAction)
        let rows: [Row] = [
            // Not ready (connecting, reconnecting): nothing, whatever the decision.
            (true, false, false, true, nil, nil, .none),
            // A current loomd: grant every workspace on ready, once.
            (true, false, true, true, nil, nil, .grantAll),
            (true, false, true, true, "*", nil, .none),
            // A workspace grant from before is widened.
            (true, false, true, true, "w1", nil, .grantAll),
            // Revoked everywhere / suspended by sleep: drop what is held.
            (false, false, true, true, "*", nil, .revoke),
            (true, true, true, true, "*", nil, .revoke),
            (false, false, true, true, nil, nil, .none),
            (true, true, true, true, nil, "w1", .none),
            // An older loomd: answer the workspace it asks for, without a card.
            (true, false, true, false, nil, "w1", .grantWorkspace("w1")),
            (true, false, true, false, "w1", "w1", .none),
            (true, false, true, false, "w1", "w2", .grantWorkspace("w2")),
            (true, false, true, false, nil, nil, .none),
            (false, false, true, false, nil, "w1", .none),
        ]
        for r in rows {
            XCTAssertEqual(BrowserGrantPlan.reconcile(allowed: r.allowed, suspended: r.suspended, ready: r.ready,
                                                      supportsAll: r.all, held: r.held, requested: r.requested),
                           r.want, "\(r)")
        }
    }

    func testHelloScopes() {
        XCTAssertTrue(BrowserGrantPlan.supportsAll(hello: ["grantScopes": ["workspace", "all"]]))
        XCTAssertFalse(BrowserGrantPlan.supportsAll(hello: ["grantScopes": ["workspace"]]))
        XCTAssertFalse(BrowserGrantPlan.supportsAll(hello: [:]), "an older argo has no grantScopes")
    }

    /// The "*" grant admits commands, shows `available` and keeps the same
    /// token/epoch/TTL checks; a workspace grant still covers only its own.
    func testAllWorkspacesGrantCoversEveryWorkspaceButNotAnotherEpochOrToken() {
        let all = BrowserGrant(epoch: "e1", token: "g_all", workspace: BrowserGrant.allWorkspaces, expiresAtUptime: 100)
        XCTAssertTrue(all.covers("w1") && all.covers("w2"))
        XCTAssertTrue(all.isActive(epoch: "e1", workspace: "w2", now: 50))
        XCTAssertFalse(all.isActive(epoch: "e2", workspace: "w2", now: 50))
        XCTAssertFalse(all.isActive(epoch: "e1", workspace: "w2", now: 100))
        let one = BrowserGrant(epoch: "e1", token: "g1", workspace: "w1", expiresAtUptime: 100)
        XCTAssertTrue(one.covers("w1"))
        XCTAssertFalse(one.covers("w2"))
        XCTAssertFalse(BrowserGrant.scope("", covers: "w1"))
        let shown = BrowserHostAvailability(displayedWorkspace: "w2", grant: all, epoch: "e1", now: 50)
        XCTAssertTrue(shown.available && shown.leaseActive)
        XCTAssertFalse(BrowserHostAvailability(displayedWorkspace: "w2", grant: one, epoch: "e1", now: 50).available)
    }
}
