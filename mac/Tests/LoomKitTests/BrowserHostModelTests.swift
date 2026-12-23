import Dispatch
import Foundation
import XCTest
@testable import LoomKit

final class BrowserGroupClosuresTests: XCTestCase {
    private func confirmation(ws: String = "w1", group: String = "g1", epoch: String = "e1",
                              revision: Int = 13, members: [[String: String]]? = nil, live: [[String: String]] = []) -> [String: Any] {
        ["requestId": "close-1", "ws": ws, "group": group, "closure": ["epoch": epoch, "revision": revision,
          "live": live, "tabs": members ?? [["id": "t1", "created": ""], ["id": "t2", "created": ""]]]]
    }

    private func prepareAndConfirm(_ closures: inout BrowserGroupClosures, _ body: [String: Any],
                                   catalog: BrowserCatalog) -> [String]? {
        XCTAssertTrue(closures.prepare(body, catalog: catalog))
        return closures.confirm(body, catalog: catalog)
    }

    private func catalog() -> BrowserCatalog {
        BrowserCatalog(revision: 10, tabs: [
            BrowserTab(id: "t1", ws: "w1", url: "https://one.test", group: "g1"),
            BrowserTab(id: "t2", ws: "w1", url: "https://two.test", group: "g1"),
            BrowserTab(id: "other-group", ws: "w1", url: "https://other.test", group: "g2"),
            BrowserTab(id: "other-workspace", ws: "w2", url: "https://other.test", group: "g1"),
            BrowserTab(id: "ungrouped", ws: "w1", url: "https://other.test"),
        ], active: ["w1": "t1"], current: ["w1/user": "t1"])
    }

    func testConfirmationReleasesOnlyTheExactCanonicalGroupOnce() {
        var closures = BrowserGroupClosures()
        let original = catalog()
        let message = confirmation()
        XCTAssertEqual(prepareAndConfirm(&closures, message, catalog: original), ["t1", "t2"])
        XCTAssertTrue(closures.contains("t1"))
        XCTAssertTrue(closures.contains("t2"))
        for id in ["other-group", "other-workspace", "ungrouped"] { XCTAssertFalse(closures.contains(id)) }
        XCTAssertEqual(closures.confirm(message, catalog: original), nil, "duplicate success is a no-op")
        XCTAssertEqual(original, catalog(), "local release must not manufacture catalog metadata")
    }

    func testStaleCatalogCannotReloadAndReconnectConverges() {
        var closures = BrowserGroupClosures()
        let original = catalog()
        _ = prepareAndConfirm(&closures, confirmation(), catalog: original)
        closures.reconcile(original, epoch: "e1")
        XCTAssertTrue(closures.contains("t1"), "a late pre-delete snapshot cannot recreate the view")
        var next = original
        next.revision = 13
        next.tabs.removeAll { $0.ws == "w1" && $0.group == "g1" }
        next.active["w1"] = "other-group"
        next.current["w1/user"] = "other-group"
        closures.reconcile(next, epoch: "e1")
        XCTAssertFalse(closures.contains("t1"))
        XCTAssertFalse(closures.contains("t2"))
        XCTAssertEqual(closures.confirm(confirmation(), catalog: next), nil,
                       "the catalog may have arrived before the HTTP completion")
        XCTAssertEqual(next.activeID(ws: "w1"), "other-group")
        XCTAssertEqual(next.currentTab(ws: "w1", run: nil), "other-group")
    }

    func testAuthoritativeMoveRetiresTheOldGroupRestriction() {
        var closures = BrowserGroupClosures()
        var next = catalog()
        _ = prepareAndConfirm(&closures, confirmation(), catalog: next)
        next.tabs[0].group = "g2"
        next.tabs[1].ws = "w2"
        next.revision += 1
        closures.reconcile(next, epoch: "e1")
        XCTAssertFalse(closures.contains("t1"))
        XCTAssertFalse(closures.contains("t2"))
    }

    func testMalformedScopeAndOrdinaryHideCannotConfirmAGroup() {
        var closures = BrowserGroupClosures()
        for body: [String: Any] in [[:], ["ws": "w1"], ["group": "g1"],
                                   ["ws": "", "group": "g1"], ["ws": "w1", "group": ""],
                                   ["ws": 1, "group": "g1"], ["ws": "w1", "group": 1],
                                   ["ws": "w3", "group": "g1"]] {
            XCTAssertEqual(closures.confirm(body, catalog: catalog()), nil)
        }
        var panes = BrowserPaneModel()
        XCTAssertEqual(panes.apply(["type": "browserFrame", "pane": "p1", "ws": "w1", "tab": "t1",
                                   "visible": true, "rect": ["width": 600, "height": 400]]), .changed)
        XCTAssertEqual(panes.apply(["type": "browserFrame", "pane": "p1", "ws": "w1", "visible": false]), .changed)
        XCTAssertFalse(closures.contains("t1"), "hide does not close a tab")
        XCTAssertNotNil(catalog().tab("t1"))
    }

    func testUnseenDeletedMemberSurvivesPreCommitAbsenceAndNewHello() {
        var closures = BrowserGroupClosures()
        var local = catalog()
        local.tabs.removeAll { $0.id == "t2" }
        XCTAssertEqual(prepareAndConfirm(&closures, confirmation(epoch: "e2", revision: 14), catalog: local), ["t1"])
        closures.reconcile(local, epoch: "e2")
        XCTAssertFalse(closures.contains("t2"), "it has no current catalog entry yet")
        var lateHello = catalog()
        lateHello.revision = 11
        closures.reconcile(lateHello, epoch: "e2")
        XCTAssertTrue(closures.contains("t2"), "the DELETE receipt includes this previously unseen member")
        // A new socket must not silently forget the same deleted instance.
        closures.reconcile(lateHello, epoch: "e3")
        XCTAssertTrue(closures.contains("t2"))
    }

    func testNewIncarnationAndDelayedConfirmationDoNotCloseTheNewPage() {
        var closures = BrowserGroupClosures()
        let original = catalog()
        let receipt = confirmation()
        _ = prepareAndConfirm(&closures, receipt, catalog: original)
        var reset = original
        reset.revision = 3
        reset.tabs[0].created = "2026-11-14T02:00:00Z"
        reset.tabs[0].url = "https://new.test/"
        closures.reconcile(reset, epoch: "reset")
        XCTAssertFalse(closures.contains("t1"))
        XCTAssertTrue(closures.contains("t2"), "same old instance remains blocked even on a new epoch")
        XCTAssertEqual(closures.confirm(receipt, catalog: reset), nil)
        XCTAssertFalse(closures.contains("t1"), "an old HTTP completion cannot close the new instance")
        reset.tabs[1].url = "https://navigated.test/"
        closures.reconcile(reset, epoch: "reset")
        XCTAssertTrue(closures.contains("t2"), "URL is mutable page state, not instance identity")
    }

    func testOnlyTheReceiptEpochCanRetireAtItsCommitRevision() {
        var closures = BrowserGroupClosures()
        _ = prepareAndConfirm(&closures, confirmation(epoch: "pending", revision: 14), catalog: catalog())
        closures.reconcile(BrowserCatalog(revision: 100), epoch: "different-catalog")
        var old = catalog()
        old.revision = 11
        closures.reconcile(old, epoch: "pending")
        XCTAssertTrue(closures.contains("t2"), "unrelated revision 100 did not discard the receipt")
        closures.reconcile(BrowserCatalog(revision: 14), epoch: "pending")
        closures.reconcile(old, epoch: "restored")
        XCTAssertFalse(closures.contains("t2"), "the committed catalog retired this receipt")
    }

    func testNoHostAtDeleteStillGuardsLateMembersAndAllowsFreshInstances() {
        var closures = BrowserGroupClosures()
        var local = catalog()
        local.tabs.removeAll { $0.id == "t2" }
        _ = prepareAndConfirm(&closures, confirmation(epoch: ""), catalog: local)
        closures.reconcile(local, epoch: "")
        var next = catalog()
        closures.reconcile(next, epoch: "new-socket")
        XCTAssertTrue(closures.contains("t2"))
        next.tabs[1].created = "fresh"
        closures.reconcile(next, epoch: "new-socket")
        XCTAssertFalse(closures.contains("t2"))
    }

    func testReceiptIsAuthoritativeAndMalformedMembersCannotPartiallyClose() {
        let original = catalog()
        var closures = BrowserGroupClosures()
        let surviving = [["id": "t1", "created": ""], ["id": "t2", "created": ""]]
        XCTAssertEqual(prepareAndConfirm(&closures, confirmation(members: [], live: surviving), catalog: original), [])
        XCTAssertEqual(prepareAndConfirm(&closures, confirmation(members: [["id": "t2", "created": ""]],
                           live: [["id": "t1", "created": ""]]), catalog: original), ["t2"])
        XCTAssertFalse(closures.contains("t1"), "an instance still present elsewhere must be preserved")
        for members: [[String: Any]] in [
            [["id": "t1", "created": ""], ["id": "t1", "created": ""]],
            [["id": "t1", "created": ""], ["id": "t2"]],
            [["id": "t1", "created": 5]],
        ] {
            var invalid = BrowserGroupClosures()
            let body: [String: Any] = ["requestId": "close-1", "ws": "w1", "group": "g1", "closure": ["epoch": "e1", "revision": 13, "tabs": members, "live": []]]
            XCTAssertNil(prepareAndConfirm(&invalid, body, catalog: original))
            XCTAssertFalse(invalid.hasSnapshot(body))
            XCTAssertFalse(invalid.contains("t1"))
        }
    }

    func testOriginalHostRoutesEvenWithMatchingIDsOnAnotherHost() throws {
        let a = UUID(), b = UUID()
        var hosts = [a: BrowserGroupClosures(), b: BrowserGroupClosures()]
        let known = Set(hosts.keys)
        var message = confirmation()
        message["hostID"] = a.uuidString
        let routed = try XCTUnwrap(HostRoute.target(message["hostID"], known: known))
        XCTAssertEqual(routed, a)
        XCTAssertEqual(hosts[routed]?.prepare(message, catalog: catalog()), true)
        XCTAssertEqual(hosts[routed]?.confirm(message, catalog: catalog()), ["t1", "t2"])
        XCTAssertEqual(hosts[a]?.contains("t1"), true)
        XCTAssertEqual(hosts[b]?.contains("t1"), false, "same tab/workspace/group on B is untouched")
        XCTAssertNil(HostRoute.target(nil, known: known))
        XCTAssertNil(HostRoute.target(UUID().uuidString, known: known))
        XCTAssertNil(HostRoute.target("invalid", known: known))
    }
    func testAlreadyDeletedMemberClosesForEmptyAndPartialRemainder() {
        for members in [[], [["id": "t2", "created": ""]]] {
            var closures = BrowserGroupClosures()
            let body = confirmation(epoch: "", members: members)
            let original = catalog()
            XCTAssertTrue(closures.prepare(body, catalog: original))
            XCTAssertFalse(closures.contains("t1"), "capture never releases")
            XCTAssertEqual(closures.confirm(body, catalog: original), ["t1", "t2"])
            XCTAssertFalse(closures.hasSnapshot(body))
            XCTAssertNil(closures.confirm(body, catalog: original), "duplicate completion cannot recapture")
            closures.reconcile(original, epoch: "late-hello")
            XCTAssertTrue(closures.contains("t1"))
        }
    }

    func testRequestSnapshotPreservesMovedAndNewInstancesBeforeTheResponse() {
        var closures = BrowserGroupClosures()
        let body = confirmation(epoch: "", members: [])
        var current = catalog()
        XCTAssertTrue(closures.prepare(body, catalog: current))
        current.revision = 3
        current.tabs[0].created = "new-instance"
        current.tabs[1].group = "g2"
        closures.reconcile(current, epoch: "restored")
        XCTAssertEqual(closures.confirm(body, catalog: current), [])
        XCTAssertFalse(closures.contains("t1"))
        XCTAssertFalse(closures.contains("t2"))
        // A server-side move that the native directory has not received yet is
        // protected by the complete live set, regardless of destination scope.
        var delayed = BrowserGroupClosures()
        XCTAssertEqual(prepareAndConfirm(&delayed, confirmation(members: [], live: [
            ["id": "t1", "created": ""], ["id": "t2", "created": ""]]), catalog: catalog()), [])
    }

    func testCaptureIsRequiredScopedAndCleanedOnCancelResetAndMalformedReceipt() {
        let body = confirmation()
        var closures = BrowserGroupClosures()
        XCTAssertNil(closures.confirm(body, catalog: catalog()))
        XCTAssertTrue(closures.prepare(body, catalog: catalog()))
        XCTAssertFalse(closures.prepare(body, catalog: catalog()))
        var wrong = body; wrong["ws"] = "w2"
        XCTAssertNil(closures.confirm(wrong, catalog: catalog()))
        XCTAssertFalse(closures.cancel(wrong))
        XCTAssertTrue(closures.hasSnapshot(body))
        XCTAssertTrue(closures.cancel(body), "cancel/timeout discards the snapshot without releasing")
        XCTAssertFalse(closures.hasSnapshot(body))
        XCTAssertNil(closures.confirm(body, catalog: catalog()))
        XCTAssertFalse(closures.contains("t1"))
        XCTAssertTrue(closures.prepare(body, catalog: catalog()))
        closures.cancelAll()
        XCTAssertFalse(closures.hasSnapshot(body), "page reset/shutdown has no retained snapshots")
        for live: Any in [NSNull(), [["id": "t1"]], [["id": "t3", "created": ""], ["id": "t3", "created": ""]],
                          [["id": "t1", "created": ""]]] {
            var bad = body
            var receipt = bad["closure"] as! [String: Any]; receipt["live"] = live; bad["closure"] = receipt
            XCTAssertNil(prepareAndConfirm(&closures, bad, catalog: catalog()))
            XCTAssertFalse(closures.hasSnapshot(bad))
            XCTAssertFalse(closures.contains("t1"))
        }
    }

}

final class BrowserSocketOwnerTests: XCTestCase {
    func testRecoveryMessageUsesUserLanguageAndRequiresNewPermission() {
        let message = BrowserReconnectPolicy.exhaustedMessage
        XCTAssertTrue(message.contains("连续 3 次"))
        XCTAssertTrue(message.contains("重试会重新连接"))
        XCTAssertTrue(message.contains("需要你重新允许"))
        for term in ["epoch", "hello", "ref", "ready"] { XCTAssertFalse(message.contains(term)) }
        XCTAssertEqual(BrowserError.hostNotReady.message, "本地浏览器尚未就绪")
    }

    func testLateCloseFromPreviousSocketCannotOwnTheNewLink() {
        var owner = BrowserSocketOwner()
        let policy = BrowserReconnectPolicy(queue: DispatchQueue(label: "browser-socket-owner"))
        owner.begin(generation: 1, taskIdentifier: 100)
        XCTAssertEqual(policy.transportClosed(code: nil), .reconnect(after: 1))
        owner.dropCurrent()
        XCTAssertTrue(owner.ownsPermanentClose(taskIdentifier: 100),
                      "A's late 4000 is terminal while no B exists")
        // A failed, then B connected.
        owner.begin(generation: 2, taskIdentifier: 200)
        XCTAssertFalse(owner.owns(taskIdentifier: 100),
                       "late ordinary close(A) must not drop the healthy B link")
        XCTAssertFalse(owner.ownsPermanentClose(taskIdentifier: 100),
                       "A's late 4000 is superseded once B owns the link")
        XCTAssertTrue(owner.ownsPermanentClose(taskIdentifier: 200))
        XCTAssertEqual(policy.failureCount, 1, "A contributed exactly one failure")
        XCTAssertEqual(policy.transportClosed(code: nil), .reconnect(after: 2),
                       "B's own close spends B's failure, not A's late callback")
        XCTAssertEqual(policy.failureCount, 2)
        owner.dropCurrent()
        XCTAssertFalse(owner.ownsPermanentClose(taskIdentifier: 100))
        XCTAssertTrue(owner.ownsPermanentClose(taskIdentifier: 200),
                      "the immediately dropped B is still terminal")
        owner.clear()
        XCTAssertFalse(owner.ownsPermanentClose(taskIdentifier: 200))
    }
}

final class BrowserAdoptionMapTests: XCTestCase {
    func testResponseMustMatchRequestIdAndProvisional() {
        var map = BrowserAdoptionMap()
        map.begin(requestId: "a1", provisional: "p1")
        XCTAssertEqual(map.resolve(requestId: "a2", provisional: "p1"), .stale(provisional: "p1"))
        XCTAssertTrue(map.isEmpty, "a mismatched response still drops that provisional")
        map.begin(requestId: "a2", provisional: "p2")
        XCTAssertEqual(map.resolve(requestId: "a2", provisional: "p2"), .matched(provisional: "p2"))
        XCTAssertTrue(map.isEmpty)
        XCTAssertEqual(map.resolve(requestId: "a2", provisional: "p2"), .unknown)
    }

    func testDisconnectClearsOutstandingAdoptions() {
        var map = BrowserAdoptionMap()
        map.begin(requestId: "a1", provisional: "p1")
        map.clear()
        XCTAssertTrue(map.isEmpty)
        XCTAssertEqual(map.resolve(requestId: "a1", provisional: "p1"), .unknown)
    }
}

final class BrowserGrantApprovalTests: XCTestCase {
    func testSleepDisconnectEpochAndWorkspaceInvalidateTheSheet() {
        var approval = BrowserGrantApproval()
        let ticket = approval.begin(epoch: "e1", workspace: "w1")
        XCTAssertTrue(approval.accepts(ticket, connected: true, ready: true,
                                       epoch: "e1", displayedWorkspace: "w1"))
        XCTAssertFalse(approval.accepts(ticket, connected: false, ready: true,
                                        epoch: "e1", displayedWorkspace: "w1"))
        XCTAssertFalse(approval.accepts(ticket, connected: true, ready: false,
                                        epoch: "e1", displayedWorkspace: "w1"))
        XCTAssertFalse(approval.accepts(ticket, connected: true, ready: true,
                                        epoch: "e2", displayedWorkspace: "w1"))
        XCTAssertFalse(approval.accepts(ticket, connected: true, ready: true,
                                        epoch: "e1", displayedWorkspace: "w2"))

        approval.invalidate()
        XCTAssertFalse(approval.accepts(ticket, connected: true, ready: true,
                                        epoch: "e1", displayedWorkspace: "w1"),
                       "a pre-sleep sheet cannot authorize after wake")
    }

    func testNewerPromptCannotBeAuthorizedByAnOlderCallback() {
        var approval = BrowserGrantApproval()
        let old = approval.begin(epoch: "e1", workspace: "w1")
        let new = approval.begin(epoch: "e1", workspace: "w1")
        XCTAssertFalse(approval.accepts(old, connected: true, ready: true,
                                        epoch: "e1", displayedWorkspace: "w1"))
        XCTAssertTrue(approval.accepts(new, connected: true, ready: true,
                                       epoch: "e1", displayedWorkspace: "w1"))
    }

    func testContractTimeoutsAreBoundedLocally() {
        XCTAssertEqual(BrowserHostTimeouts.ready, 10)
        XCTAssertEqual(BrowserHostTimeouts.stableLink, 1)
    }
}

final class BrowserAuthorizationTests: XCTestCase {
    private let now: UInt64 = 1_000_000

    private func tab(_ id: String = "t1", ws: String = "w1", takeover: Bool = false) -> BrowserTab {
        BrowserTab(id: id, ws: ws, order: 0, url: "https://a.example", owner: "agent:r1", takeover: takeover)
    }

    private func command(id: Int = 1, epoch: String = "e1", grant: String = "g1", ws: String = "w1",
                         tab: String? = "t1", op: String = "click", meta: BrowserTab? = nil,
                         revision: Int = 43, args: [String: Any] = [:]) -> BrowserCommand {
        BrowserCommand(id: id, epoch: epoch, grant: grant, workspace: ws, tab: tab, op: op,
                       args: args, tabMeta: meta, caller: BrowserCaller(run: "r1"),
                       catalogRevision: revision, deadlineMs: 30_000)
    }

    private func grant(_ token: String = "g1", ws: String = "w1") -> BrowserGrant {
        BrowserGrant(epoch: "e1", token: token, workspace: ws, expiresAtUptime: now + 1_000)
    }

    func testAssistanceOwnsItsTakeoverOnlyAfterAdmission() {
        let ask = command(op: "ask-user")
        XCTAssertEqual(BrowserAuthorization.dispatch(command: ask, epoch: "e1", ready: true,
            appliedRevision: 43, grant: grant(), tabs: [tab(takeover: true)], now: now), .takenOver)
        XCTAssertNil(BrowserAuthorization.continuation(command: ask, epoch: "e1", ready: true,
            grant: grant(), tabs: [tab(takeover: true)], now: now))
        XCTAssertEqual(BrowserAuthorization.continuation(command: command(op: "fill"), epoch: "e1", ready: true,
            grant: grant(), tabs: [tab(takeover: true)], now: now), .takenOver)
        XCTAssertEqual(BrowserAuthorization.continuation(command: ask, epoch: "e1", ready: true,
            grant: nil, tabs: [tab(takeover: true)], now: now), .controlRequired)
        XCTAssertEqual(BrowserAuthorization.continuation(command: ask, epoch: "e1", ready: true,
            grant: grant("g2"), tabs: [tab(takeover: true)], now: now), .controlRevoked)
        XCTAssertEqual(BrowserAuthorization.continuation(command: ask, epoch: "e1", ready: true,
            grant: grant(), tabs: [tab(ws: "w2", takeover: true)], now: now)?.code, "tab_not_found")
    }

    func testScrollFindStopsAtTakeoverDuringContinuation() {
        let read = command(op: "find", args: ["text": "客户"])
        let scroll = command(op: "find", args: ["text": "客户", "scroll": true])
        XCTAssertNil(BrowserAuthorization.continuation(command: read, epoch: "e1", ready: true,
            grant: grant(), tabs: [tab(takeover: true)], now: now))
        XCTAssertEqual(BrowserAuthorization.dispatch(command: scroll, epoch: "e1", ready: true,
            appliedRevision: 43, grant: grant(), tabs: [tab(takeover: true)], now: now), .takenOver)
        XCTAssertEqual(BrowserAuthorization.continuation(command: scroll, epoch: "e1", ready: true,
            grant: grant(), tabs: [tab(takeover: true)], now: now), .takenOver)
        XCTAssertEqual(BrowserAuthorization.continuation(command: scroll, epoch: "e1", ready: true,
            grant: nil, tabs: [tab()], now: now), .controlRequired)
    }

    func testDispatchRequiresExactEpochTokenWorkspaceAndDeadline() {
        let c = command()
        XCTAssertNil(BrowserAuthorization.dispatch(command: c, epoch: "e1", ready: true, appliedRevision: 43,
                                                   grant: grant(), tabs: [tab()], now: now))
        XCTAssertEqual(BrowserAuthorization.dispatch(command: c, epoch: "e2", ready: true, appliedRevision: 43,
                                                     grant: grant(), tabs: [tab()], now: now), .controlRevoked)
        XCTAssertEqual(BrowserAuthorization.dispatch(command: c, epoch: "e1", ready: false, appliedRevision: 43,
                                                     grant: grant(), tabs: [tab()], now: now), .hostNotReady)
        XCTAssertEqual(BrowserAuthorization.dispatch(command: c, epoch: "e1", ready: true, appliedRevision: 42,
                                                     grant: grant(), tabs: [tab()], now: now), .catalogStale)
        XCTAssertEqual(BrowserAuthorization.dispatch(command: c, epoch: "e1", ready: true, appliedRevision: 43,
                                                     grant: nil, tabs: [tab()], now: now), .controlRequired)
        XCTAssertEqual(BrowserAuthorization.dispatch(command: c, epoch: "e1", ready: true, appliedRevision: 43,
                                                     grant: grant("g2"), tabs: [tab()], now: now), .controlRevoked,
                       "same-workspace regrant rejects the old command token")
        XCTAssertEqual(BrowserAuthorization.dispatch(command: c, epoch: "e1", ready: true, appliedRevision: 43,
                                                     grant: grant(ws: "w2"), tabs: [tab()], now: now), .controlRevoked)
    }

    /// D66 修订: the global grant admits a command of any workspace, but the
    /// tab must still belong to the command's workspace.
    func testGlobalGrantAdmitsEveryWorkspaceButKeepsTheTabScope() {
        let all = grant(ws: BrowserGrant.allWorkspaces)
        XCTAssertNil(BrowserAuthorization.dispatch(command: command(ws: "w2"), epoch: "e1", ready: true, appliedRevision: 43,
                                                   grant: all, tabs: [tab(ws: "w2")], now: now))
        XCTAssertNil(BrowserAuthorization.continuation(command: command(ws: "w2"), epoch: "e1", ready: true,
                                                       grant: all, tabs: [tab(ws: "w2")], now: now))
        XCTAssertEqual(BrowserAuthorization.dispatch(command: command(ws: "w2"), epoch: "e1", ready: true, appliedRevision: 43,
                                                     grant: all, tabs: [tab(ws: "w1")], now: now)?.code, "tab_not_found")
        XCTAssertEqual(BrowserAuthorization.dispatch(command: command(grant: "g0", ws: "w2"), epoch: "e1", ready: true, appliedRevision: 43,
                                                     grant: all, tabs: [tab(ws: "w2")], now: now), .controlRevoked)
    }

    func testContinuationRechecksTokenAndNeverUsesAReplacementGrant() {
        let c = command()
        XCTAssertNil(BrowserAuthorization.continuation(command: c, epoch: "e1", ready: true,
                                                       grant: grant(), tabs: [tab()], now: now))
        XCTAssertEqual(BrowserAuthorization.continuation(command: c, epoch: "e1", ready: true,
                                                        grant: grant("g2"), tabs: [tab()], now: now),
                       .controlRevoked)
        XCTAssertEqual(BrowserAuthorization.continuation(command: c, epoch: "e1", ready: true,
                                                        grant: grant(), tabs: [tab()], now: now + 2_000),
                       .controlRevoked)
    }

    func testScopeAndTakeover() {
        XCTAssertEqual(BrowserAuthorization.dispatch(command: command(ws: "w2", tab: "t1"), epoch: "e1",
                                                     ready: true, appliedRevision: 43, grant: grant(ws: "w2"),
                                                     tabs: [tab()], now: now),
                       BrowserError("tab_not_found", "tab 不属于授权工作区"))
        XCTAssertEqual(BrowserAuthorization.dispatch(command: command(tab: "t9"), epoch: "e1",
                                                     ready: true, appliedRevision: 43, grant: grant(),
                                                     tabs: [tab()], now: now),
                       BrowserError("tab_not_found", "标签已不在目录里"))
        XCTAssertEqual(BrowserAuthorization.dispatch(command: command(op: "click"), epoch: "e1",
                                                     ready: true, appliedRevision: 43, grant: grant(),
                                                     tabs: [tab(takeover: true)], now: now), .takenOver)
        XCTAssertNil(BrowserAuthorization.dispatch(command: command(op: "snapshot"), epoch: "e1",
                                                   ready: true, appliedRevision: 43, grant: grant(),
                                                   tabs: [tab(takeover: true)], now: now))
    }

    func testScreenshotMutationIsGatedByTakeoverAtEveryProductionCheck() {
        let full = command(op: "screenshot", args: ["full": true])
        XCTAssertEqual(BrowserAuthorization.continuation(command: full, epoch: "e1", ready: true,
                                                         grant: grant(), tabs: [tab(takeover: true)],
                                                         now: now), .takenOver)
        let ref = command(op: "screenshot", args: ["ref": "e1"])
        XCTAssertEqual(BrowserAuthorization.continuation(command: ref, epoch: "e1", ready: true,
                                                         grant: grant(), tabs: [tab(takeover: true)],
                                                         now: now), .takenOver)
        let selector = command(op: "screenshot", args: ["selector": "#a"])
        XCTAssertEqual(BrowserAuthorization.continuation(command: selector, epoch: "e1", ready: true,
                                                         grant: grant(), tabs: [tab(takeover: true)],
                                                         now: now), .takenOver)
        let clip = command(op: "screenshot", args: ["clip": [0, 0, 10, 10]])
        XCTAssertEqual(BrowserAuthorization.continuation(command: clip, epoch: "e1", ready: true,
                                                         grant: grant(), tabs: [tab(takeover: true)],
                                                         now: now), .takenOver)
        let viewport = command(op: "screenshot")
        XCTAssertNil(BrowserAuthorization.continuation(command: viewport, epoch: "e1", ready: true,
                                                       grant: grant(), tabs: [tab(takeover: true)],
                                                       now: now),
                     "viewport-only read remains allowed during takeover")

        let fullCommand = command(op: "screenshot", args: ["full": true])
        XCTAssertNil(BrowserAuthorization.continuation(command: fullCommand, epoch: "e1", ready: true,
                                                       grant: grant(), tabs: [tab(takeover: false)],
                                                       now: now))
        // The same exact check is invoked after resource/injection awaits and
        // before the next page mutation.
        XCTAssertEqual(BrowserAuthorization.continuation(command: fullCommand, epoch: "e1", ready: true,
                                                         grant: grant(), tabs: [tab(takeover: true)],
                                                         now: now), .takenOver)
    }

    func testPerCommandGateStopsWhenTakeoverHappensDuringAnAwait() throws {
        let c = command(op: "screenshot", args: ["full": true])
        var live = [tab(takeover: false)]
        let gate = BrowserGate {
            if let error = BrowserAuthorization.continuation(
                command: c, epoch: "e1", ready: true, grant: self.grant(),
                tabs: live, now: self.now) {
                throw error
            }
        }
        try gate.check()
        live[0].takeover = true
        XCTAssertThrowsError(try gate.check()) { error in
            XCTAssertEqual((error as? BrowserError)?.code, "takeover")
        }
        let viewport = command(op: "screenshot")
        let readGate = BrowserGate {
            if let error = BrowserAuthorization.continuation(
                command: viewport, epoch: "e1", ready: true, grant: self.grant(),
                tabs: live, now: self.now) {
                throw error
            }
        }
        XCTAssertNoThrow(try readGate.check(), "viewport-only capture remains a read")
    }

    func testAgentOpenUsesTabMetaBeforeCommitAndRejectsWrongWorkspace() {
        let meta = BrowserTab(id: "t43", ws: "w1", order: 7, url: "https://example.com",
                              owner: "agent:r1")
        let open = command(tab: "t43", op: "open", meta: meta)
        XCTAssertNil(BrowserAuthorization.dispatch(command: open, epoch: "e1", ready: true,
                                                   appliedRevision: 43, grant: grant(),
                                                   tabs: [], now: now))
        var wrong = meta
        wrong.ws = "w2"
        XCTAssertEqual(BrowserAuthorization.dispatch(command: command(tab: "t43", op: "open", meta: wrong),
                                                     epoch: "e1", ready: true, appliedRevision: 43,
                                                     grant: grant(), tabs: [], now: now),
                       BrowserError("scope_mismatch", "tabMeta 工作区不匹配"))
    }

    func testProductionAdmissionRegistersExactlyOnceAndRejectsOldGrantAndDuplicate() {
        var book = BrowserCommandBook()
        let c = command()
        guard case .success(let record) = BrowserCommandAdmission.admit(
            c, epoch: "e1", ready: true, appliedRevision: 43, grant: grant(),
            tabs: [tab()], now: now, book: &book) else {
            return XCTFail("first admission must succeed")
        }
        XCTAssertEqual(record.id, c.id)
        XCTAssertEqual(record.deadlineUptime, now + 30_000_000_000)
        XCTAssertNotNil(book.record(c.id))
        guard case .failure(let duplicate) = BrowserCommandAdmission.admit(
            c, epoch: "e1", ready: true, appliedRevision: 43, grant: grant(),
            tabs: [tab()], now: now, book: &book) else {
            return XCTFail("duplicate live id must fail")
        }
        XCTAssertEqual(duplicate.code, "usage")
        _ = book.finish(c.id)
        guard case .failure(let regrant) = BrowserCommandAdmission.admit(
            c, epoch: "e1", ready: true, appliedRevision: 43, grant: grant("g2"),
            tabs: [tab()], now: now, book: &book) else {
            return XCTFail("old command token must not run with a regrant")
        }
        XCTAssertEqual(regrant.code, "control_revoked")
        XCTAssertNil(book.record(c.id))
    }
}

final class BrowserGateTests: XCTestCase {
    func testGateEnforcesMonotonicDeadlineAfterAnAwait() async {
        var calls = 0
        let gate = BrowserGate(deadline: BrowserGate.deadline(now: DispatchTime.now().uptimeNanoseconds,
                                                              milliseconds: 5)) {
            calls += 1
        }
        do {
            try await gate.sleep(20_000_000)
            XCTFail("deadline must win after the await")
        } catch let error as BrowserError {
            XCTAssertEqual(error.code, "timeout")
        } catch {
            XCTFail("unexpected error: \(error)")
        }
        XCTAssertEqual(calls, 1, "body checked before sleeping, deadline checked after")
    }

    func testTheGateChecksOnTheMainActor() async throws {
        // F-N1 shape: a non-isolated async sleep would call this on the global executor.
        let gate = BrowserGate { MainActor.preconditionIsolated() }
        try await gate.sleep(1_000_000)
    }

    func testPastDeadlineFailsBeforeTheBody() {
        var called = false
        let gate = BrowserGate(deadline: DispatchTime.now().uptimeNanoseconds) { called = true }
        XCTAssertThrowsError(try gate.check()) { error in
            XCTAssertEqual((error as? BrowserError)?.code, "timeout")
        }
        XCTAssertFalse(called)
    }

    func testFinalReplyCheckAfterAwaitRejectsExpiredDeadlineAndRevoke() async {
        let deadlineGate = BrowserGate(deadline: BrowserGate.deadline(
            now: DispatchTime.now().uptimeNanoseconds, milliseconds: 2)) {}
        try? await Task.sleep(nanoseconds: 5_000_000)
        XCTAssertThrowsError(try deadlineGate.check()) { error in
            XCTAssertEqual((error as? BrowserError)?.code, "timeout")
        }

        var authorized = true
        let revokeGate = BrowserGate { if !authorized { throw BrowserError.controlRevoked } }
        try? await Task.sleep(nanoseconds: 1_000_000)
        authorized = false
        XCTAssertThrowsError(try revokeGate.check()) { error in
            XCTAssertEqual((error as? BrowserError)?.code, "control_revoked")
        }
    }

    func testDeadlineSaturatesInsteadOfOverflowing() {
        XCTAssertEqual(BrowserGate.deadline(now: 5, milliseconds: 2), 2_000_005)
        XCTAssertEqual(BrowserGate.deadline(now: UInt64.max, milliseconds: 1), UInt64.max)
        XCTAssertEqual(BrowserGate.deadline(now: 10, milliseconds: -1), 10)
    }

    func testTwoCommandsKeepIndependentGates() throws {
        var firstRevoked = false
        var secondRevoked = false
        let first = BrowserGate { if firstRevoked { throw BrowserError.controlRevoked } }
        let second = BrowserGate { if secondRevoked { throw BrowserError.controlRevoked } }
        firstRevoked = true
        XCTAssertThrowsError(try first.check())
        XCTAssertNoThrow(try second.check())
        secondRevoked = true
        XCTAssertThrowsError(try second.check())
    }
}

final class BrowserHandshakeTests: XCTestCase {
    func testEmptyCatalogDecodesAndStartsReady() throws {
        let json = #"{"revision":42,"workspaces":[],"tabs":[],"active":{},"current":{}}"#
        let catalog = try JSONDecoder().decode(BrowserCatalog.self, from: Data(json.utf8))
        XCTAssertEqual(catalog.tabs, [])
        var handshake = BrowserHandshake()
        XCTAssertEqual(handshake.start(revision: catalog.revision), 42)
        XCTAssertTrue(handshake.ready)
        XCTAssertFalse(handshake.initialReadySettled)
    }

    func testStaleHelloSendsReadyUntilAProofFrameSettlesIt() {
        var handshake = BrowserHandshake()
        XCTAssertEqual(handshake.start(revision: 42), 42)
        XCTAssertEqual(handshake.catalog(revision: 43), 43)
        XCTAssertTrue(handshake.ready)
        XCTAssertFalse(handshake.initialReadySettled)
        XCTAssertEqual(handshake.catalog(revision: 44), 44,
                       "a newer catalog before readiness still needs its own ready")
        handshake.settleInitial()
        XCTAssertNil(handshake.catalog(revision: 45), "after readiness later catalogs never resend ready")
        XCTAssertTrue(handshake.ready)
        XCTAssertEqual(handshake.revision, 45)
    }

    func testDisconnectClearsReadyAndResetStartsOver() {
        var handshake = BrowserHandshake()
        _ = handshake.start(revision: 1)
        handshake.settleInitial()
        handshake.disconnected()
        XCTAssertFalse(handshake.ready)
        handshake.reset()
        XCTAssertEqual(handshake.start(revision: 9), 9)
        XCTAssertFalse(handshake.initialReadySettled)
    }

    func testInactiveGrantStateAndPreReadyUIResultDoNotSettleInitialHandshake() {
        var handshake = BrowserHandshake()
        XCTAssertEqual(handshake.start(revision: 42), 42)

        // Inactive grantState frames (host_not_ready, usage, workspace_not_found, expired)
        // can arrive while loomd still has !hs.ready and must never settle initial handshake.
        handshake.observeGrantState(active: false)
        XCTAssertFalse(handshake.initialReadySettled)

        // uiResult with client_unavailable / usage / empty code can arrive before !hs.ready clears.
        handshake.observeUIResult(ok: false, code: "client_unavailable")
        XCTAssertFalse(handshake.initialReadySettled)
        handshake.observeUIResult(ok: false, code: "usage")
        XCTAssertFalse(handshake.initialReadySettled)
        handshake.observeUIResult(ok: false, code: "")
        XCTAssertFalse(handshake.initialReadySettled)

        // Subsequent catalog revisions continue emitting ready until server proves readiness.
        XCTAssertEqual(handshake.catalog(revision: 43), 43)
        XCTAssertEqual(handshake.catalog(revision: 44), 44)
        XCTAssertFalse(handshake.initialReadySettled)

        // Active grantState proves hs.ready == true on loomd.
        handshake.observeGrantState(active: true)
        XCTAssertTrue(handshake.initialReadySettled)
        XCTAssertNil(handshake.catalog(revision: 45))

        // Post-ready uiResult (ok: true, or a post-ready domain error) also settles initial readiness.
        var byOK = BrowserHandshake()
        _ = byOK.start(revision: 10)
        byOK.observeUIResult(ok: true, code: "")
        XCTAssertTrue(byOK.initialReadySettled)

        var byPostReadyError = BrowserHandshake()
        _ = byPostReadyError.start(revision: 10)
        byPostReadyError.observeUIResult(ok: false, code: "tab_not_found")
        XCTAssertTrue(byPostReadyError.initialReadySettled)
    }

    func testPreReadyClosedAckDoesNotSettleInitialHandshakeWhilePostReadyAckDoes() {
        var handshake = BrowserHandshake()
        XCTAssertEqual(handshake.start(revision: 42), 42)

        // Pre-ready client_unavailable / usage / empty code must not settle initial handshake.
        handshake.observeClosedAck(ok: false, code: "client_unavailable")
        XCTAssertFalse(handshake.initialReadySettled)
        handshake.observeClosedAck(ok: false, code: "usage")
        XCTAssertFalse(handshake.initialReadySettled)
        handshake.observeClosedAck(ok: false, code: "")
        XCTAssertFalse(handshake.initialReadySettled)

        // Stale-hello reconciliation still emits ready for subsequent catalog revisions.
        XCTAssertEqual(handshake.catalog(revision: 43), 43)
        XCTAssertEqual(handshake.catalog(revision: 44), 44)
        XCTAssertFalse(handshake.initialReadySettled)

        // Post-ready ok: true settles initial readiness.
        handshake.observeClosedAck(ok: true, code: "")
        XCTAssertTrue(handshake.initialReadySettled)
        XCTAssertNil(handshake.catalog(revision: 45))

        // Post-ready domain error (e.g. failed persistence) also proves readiness.
        var byFailed = BrowserHandshake()
        _ = byFailed.start(revision: 10)
        byFailed.observeClosedAck(ok: false, code: "failed")
        XCTAssertTrue(byFailed.initialReadySettled)
    }

    func testShouldRetryPendingGrantGuardsAgainstSpinLoopAndRetriesAfterNewerReady() {
        var handshake = BrowserHandshake()
        XCTAssertEqual(handshake.start(revision: 42), 42)
        let firstIssuedAt = handshake.readySentRevision
        XCTAssertEqual(firstIssuedAt, 42)

        // If host_not_ready arrives before a newer catalog advanced readySentRevision,
        // do not retry immediately (wait for catalog -> ready -> reconcileGrant to avoid spin loop).
        XCTAssertFalse(handshake.shouldRetryPendingGrant(reason: "host_not_ready", issuedAtReadyRevision: firstIssuedAt))

        // Normal loomd wire order: catalog(43) -> ready(43) precedes grantState(host_not_ready) for rev 42's grant.
        XCTAssertEqual(handshake.catalog(revision: 43), 43)
        XCTAssertTrue(handshake.shouldRetryPendingGrant(reason: "host_not_ready", issuedAtReadyRevision: firstIssuedAt))

        // Non-host_not_ready rejections never trigger an automatic retry.
        for reason in ["expired", "usage", "workspace_not_found", "user", ""] {
            XCTAssertFalse(handshake.shouldRetryPendingGrant(reason: reason, issuedAtReadyRevision: firstIssuedAt), reason)
        }

        // Retried grant issued at rev 43 does not spin before rev 44, and retries after rev 44.
        let secondIssuedAt = handshake.readySentRevision
        XCTAssertFalse(handshake.shouldRetryPendingGrant(reason: "host_not_ready", issuedAtReadyRevision: secondIssuedAt))
        XCTAssertEqual(handshake.catalog(revision: 44), 44)
        XCTAssertTrue(handshake.shouldRetryPendingGrant(reason: "host_not_ready", issuedAtReadyRevision: secondIssuedAt))

        // Disconnected handshake never retries.
        handshake.disconnected()
        XCTAssertFalse(handshake.shouldRetryPendingGrant(reason: "host_not_ready", issuedAtReadyRevision: secondIssuedAt))
    }
}

final class BrowserReconnectPolicyTests: XCTestCase {
    func testThreeFailuresIncludingFirstThenExhausted() {
        let p = BrowserReconnectPolicy(queue: DispatchQueue(label: "browser-reconnect"))
        XCTAssertEqual(p.transportClosed(code: nil), .reconnect(after: 1))
        XCTAssertEqual(p.transportClosed(code: 1006), .reconnect(after: 2))
        XCTAssertEqual(p.transportClosed(code: 1006), .exhausted)
        XCTAssertTrue(p.isExhausted)
        XCTAssertEqual(p.transportClosed(code: 1006), .exhausted)
    }

    func testCloseCode4000StopsEvenWithoutAReplacedJSONFrame() {
        let p = BrowserReconnectPolicy(queue: DispatchQueue(label: "browser-replace"))
        XCTAssertTrue(BrowserReconnectPolicy.isPermanentClose(4000),
                      "the URLSession close-code delegate uses this exact predicate")
        XCTAssertFalse(BrowserReconnectPolicy.isPermanentClose(1000))
        XCTAssertFalse(BrowserReconnectPolicy.isPermanentClose(nil))
        XCTAssertEqual(p.transportClosed(code: 4000), .stopped)
        XCTAssertFalse(p.isExhausted)
        p.manualRetry()
        XCTAssertEqual(p.transportClosed(code: 4000), .stopped, "replacement is always terminal")
    }

    func testStableLinkResetsFailuresAndManualRetryRevivesExhaustion() {
        let p = BrowserReconnectPolicy(queue: DispatchQueue(label: "browser-reset"))
        _ = p.transportClosed(code: nil)
        _ = p.transportClosed(code: nil)
        p.stableLink()
        XCTAssertEqual(p.failureCount, 0)
        _ = p.transportClosed(code: nil)
        _ = p.transportClosed(code: nil)
        _ = p.transportClosed(code: nil)
        XCTAssertTrue(p.isExhausted)
        p.stop()
        p.stableLink()
        XCTAssertTrue(p.isExhausted, "socket teardown and a stale ready timer cannot revive exhaustion")
        XCTAssertEqual(p.failureCount, 3)
        p.manualRetry()
        XCTAssertFalse(p.isExhausted)
        XCTAssertEqual(p.transportClosed(code: nil), .reconnect(after: 1))
    }
}

final class BrowserPendingOpensTests: XCTestCase {
    private func tab(_ id: String) -> BrowserTab {
        BrowserTab(id: id, ws: "w1", order: 0, url: "about:blank", owner: "agent:r1")
    }

    func testPendingOpenStaysOwnedUntilCatalogCommit() {
        var p = BrowserPendingOpens()
        XCTAssertTrue(p.begin(tab("t43")))
        XCTAssertTrue(p.contains("t43"))
        XCTAssertFalse(p.begin(tab("t43")), "duplicate pending open is rejected")
        XCTAssertEqual(p.commit("t43")?.id, "t43")
        XCTAssertFalse(p.contains("t43"))
    }

    func testCancelErrorRevokeAndDisconnectAbandonWithoutTouchingOthers() {
        var p = BrowserPendingOpens()
        XCTAssertTrue(p.begin(tab("t43")))
        XCTAssertTrue(p.begin(tab("t44")))
        XCTAssertEqual(p.abandon("t43")?.id, "t43")
        XCTAssertEqual(p.tabs.keys.sorted(), ["t44"])
        XCTAssertEqual(p.abandonAll().map(\.id), ["t44"])
        XCTAssertTrue(p.tabs.isEmpty)
    }

    func testReplyThenRevokeBeforeCatalogAbandonsAndLateRollbackIsNoop() {
        let meta = tab("t43")
        var pending = BrowserPendingOpens()
        var book = BrowserCommandBook()
        XCTAssertTrue(pending.begin(meta))
        XCTAssertTrue(book.register(BrowserActiveCommand(id: 18, epoch: "e1", tab: "t43",
                                                         op: "open", deadlineUptime: 1)))
        XCTAssertNotNil(book.finish(18), "the success reply finishes the command record")
        XCTAssertTrue(pending.contains("t43"), "but the page stays owned until catalog commit")
        XCTAssertEqual(pending.abandonAll().map(\.id), ["t43"],
                       "local revoke/expiry must drop the replied-but-uncommitted page")
        XCTAssertNil(pending.abandon("t43"), "a later server rollback is idempotent/no-op")
    }
}

final class BrowserCommandBookTests: XCTestCase {
    func testCancelIsEpochScopedAndRemovesTheRecord() {
        var book = BrowserCommandBook()
        let record = BrowserActiveCommand(id: 17, epoch: "e1", tab: "t1", op: "click", deadlineUptime: 100)
        XCTAssertTrue(book.register(record))
        XCTAssertFalse(book.register(record), "duplicate ids are rejected")
        XCTAssertNil(book.cancel(17, epoch: "e2"))
        XCTAssertNotNil(book.record(17))
        XCTAssertEqual(book.cancel(17, epoch: "e1"), record)
        XCTAssertNil(book.record(17))
    }

    func testFinishAndCancelAllKeepOnlyLiveRecords() {
        var book = BrowserCommandBook()
        _ = book.register(BrowserActiveCommand(id: 1, epoch: "e1", tab: "t1", op: "open", deadlineUptime: 1))
        _ = book.register(BrowserActiveCommand(id: 2, epoch: "e1", tab: "t2", op: "goto", deadlineUptime: 2))
        _ = book.finish(1)
        XCTAssertEqual(book.cancelAll(epoch: "e2"), [])
        XCTAssertEqual(book.cancelAll(epoch: "e1").map(\.id), [2])
        XCTAssertTrue(book.records.isEmpty)
    }

    func testOpenOwnershipThroughCancelAndCatalogCommit() {
        let meta = BrowserTab(id: "t43", ws: "w1", order: 7, url: "https://example.com", owner: "agent:r1")
        let command = BrowserCommand(id: 18, epoch: "e1", grant: "g1", workspace: "w1",
                                     tab: "t43", op: "open", args: [:], tabMeta: meta,
                                     caller: BrowserCaller(run: "r1"), catalogRevision: 43,
                                     deadlineMs: 30_000)
        let grant = BrowserGrant(epoch: "e1", token: "g1", workspace: "w1",
                                 expiresAtUptime: 2_000)
        var book = BrowserCommandBook()
        var pending = BrowserPendingOpens()
        guard case .success(let record) = BrowserCommandAdmission.admit(
            command, epoch: "e1", ready: true, appliedRevision: 43, grant: grant,
            tabs: [], now: 1_000, book: &book) else {
            return XCTFail("open admission")
        }
        XCTAssertTrue(pending.begin(meta))
        XCTAssertEqual(record.tab, "t43")
        XCTAssertEqual(book.cancel(18, epoch: "e1")?.tab, "t43")
        XCTAssertEqual(pending.abandon("t43")?.id, "t43",
                       "cancel/revoke closes only the uncommitted page and never a catalog tab")

        XCTAssertTrue(pending.begin(meta))
        XCTAssertNotNil(book.register(record))
        XCTAssertEqual(pending.commit("t43")?.id, "t43",
                       "a catalog commit is the only success transition")
        XCTAssertFalse(pending.contains("t43"))
        XCTAssertNotNil(book.finish(18))
    }
}

final class BrowserHostAvailabilityTests: XCTestCase {
    func testAvailableOnlyForTheDisplayedGrantedWorkspace() {
        let now: UInt64 = 1_000
        let grant = BrowserGrant(epoch: "e1", token: "g1", workspace: "w1", expiresAtUptime: now + 1)
        let mine = BrowserHostAvailability(displayedWorkspace: "w1", grant: grant, epoch: "e1", now: now)
        XCTAssertTrue(mine.available)
        XCTAssertTrue(mine.leaseActive)
        XCTAssertEqual(mine.leaseWorkspace, "w1")
        let other = BrowserHostAvailability(displayedWorkspace: "w2", grant: grant, epoch: "e1", now: now)
        XCTAssertFalse(other.available)
        XCTAssertTrue(other.leaseActive, "another workspace may display the active lease")
        XCTAssertEqual(other.leaseWorkspace, "w1")
        let stale = BrowserHostAvailability(displayedWorkspace: "w1", grant: grant, epoch: "e1", now: now + 1)
        XCTAssertFalse(stale.available)
        XCTAssertFalse(stale.leaseActive)
        XCTAssertEqual(stale.leaseWorkspace, "")
    }
}

final class BrowserEvalRetryTests: XCTestCase {
    func testRevokeDuringFirstAwaitWinsOverSyntaxFallback() {
        var retried = false
        XCTAssertThrowsError(try BrowserEvalRetry.allowsFallback(
            after: "SyntaxError: Unexpected token",
            check: { throw BrowserError.controlRevoked }))
        XCTAssertFalse(retried, "no second evaluation is started")
        retried = false
        XCTAssertFalse(try BrowserEvalRetry.allowsFallback(
            after: "TypeError: boom", check: { retried = true }))
        XCTAssertFalse(retried, "a non-syntax error never retries")
    }
}

final class BrowserCapturePolicyTests: XCTestCase {
    func testViewportReadStaysAllowedButScrollingCapturesRespectTakeover() {
        XCTAssertFalse(BrowserCapturePolicy.mutates(full: false, ref: nil, selector: nil, hasClip: false))
        XCTAssertTrue(BrowserCapturePolicy.mutates(full: true, ref: nil, selector: nil, hasClip: false))
        XCTAssertTrue(BrowserCapturePolicy.mutates(full: false, ref: "e1", selector: nil, hasClip: false))
        XCTAssertTrue(BrowserCapturePolicy.mutates(full: false, ref: nil, selector: "#a", hasClip: false))
        XCTAssertTrue(BrowserCapturePolicy.mutates(full: false, ref: nil, selector: nil, hasClip: true))
        XCTAssertTrue(BrowserCapturePolicy.allowsMutation(takeover: false))
        XCTAssertFalse(BrowserCapturePolicy.allowsMutation(takeover: true))
    }
}

final class BrowserPaneModelTests: XCTestCase {
    private func frame(pane: String = "browser:1", ws: String = "w1", tab: Any = "t1",
                       visible: Bool = true, x: Double = 10, y: Double = 80,
                       width: Double = 900, height: Double = 700) -> [String: Any] {
        ["type": "browserFrame", "pane": pane, "ws": ws, "tab": tab, "visible": visible,
         "rect": ["x": x, "y": y, "width": width, "height": height]]
    }

    func testPreviewModeChangesEvenWhenTheFrameHasNotMoved() {
        var model = BrowserPaneModel()
        var body = frame()
        XCTAssertEqual(model.apply(body), .changed)
        body["preview"] = true
        XCTAssertEqual(model.apply(body), .changed)
        XCTAssertEqual(model.apply(body), .unchanged)
        XCTAssertEqual(model.shownPane(for: "t1", ws: "w1")?.preview, true)
        XCTAssertEqual(model.apply(frame()), .changed)
        XCTAssertEqual(model.shownPane(for: "t1", ws: "w1")?.preview, false)
    }

    func testWebFrameParsesAndSideBySideFocusStaysVisible() {
        var model = BrowserPaneModel()
        var body = frame()
        body["focused"] = true
        body["firstResponder"] = "terminal"
        XCTAssertEqual(model.apply(body), .changed)
        XCTAssertTrue(model.isVisible(tab: "t1", ws: "w1"),
                      "focus/responder fields never hide a still-visible pane")
        XCTAssertEqual(model.visibleWorkspace, "w1")
        let pane = model.shownPane(for: "t1", ws: "w1")
        XCTAssertEqual(pane?.rect, CGRect(x: 10, y: 80, width: 900, height: 700))
    }

    func testNullHiddenZeroWorkspaceClearTheNativePage() {
        var model = BrowserPaneModel()
        _ = model.apply(frame())
        XCTAssertEqual(model.apply(frame(tab: NSNull())), .changed)
        XCTAssertFalse(model.isVisible(tab: "t1", ws: "w1"))
        _ = model.apply(frame())
        XCTAssertEqual(model.apply(frame(visible: false)), .changed)
        XCTAssertFalse(model.isVisible(tab: "t1", ws: "w1"))
        _ = model.apply(frame())
        XCTAssertEqual(model.apply(frame(width: 0, height: 0)), .changed)
        XCTAssertFalse(model.isVisible(tab: "t1", ws: "w1"))
        _ = model.apply(frame(ws: "w2"))
        XCTAssertFalse(model.isVisible(tab: "t1", ws: "w1"),
                       "a pane in another workspace cannot show this tab")
        XCTAssertTrue(model.isVisible(tab: "t1", ws: "w2"))
    }

    func testVisibleFalseWithoutATabStringStillClearsBeforeParsingTab() {
        var model = BrowserPaneModel()
        _ = model.apply(frame())
        var body = frame(visible: false)
        body["tab"] = NSNull()
        XCTAssertEqual(model.apply(body), .changed)
        XCTAssertFalse(model.isVisible(tab: "t1", ws: "w1"))
    }

    // The page re-sends a frame after every re-render and the shell answers
    // each frame with layout work, so an identical frame must report no change.
    func testRepeatingTheNewestFrameIsUnchangedAndAnyRealChangeIsNot() {
        var model = BrowserPaneModel()
        XCTAssertEqual(model.apply(frame()), .changed)
        XCTAssertEqual(model.apply(frame()), .unchanged)
        XCTAssertEqual(model.apply(frame()), .unchanged)
        XCTAssertEqual(model.apply(frame(x: 11)), .changed)
        XCTAssertEqual(model.apply(frame(x: 11)), .unchanged)
        XCTAssertEqual(model.apply(frame(x: 11, width: 901)), .changed)
        XCTAssertEqual(model.apply(frame(tab: "t2", x: 11, width: 901)), .changed)
        XCTAssertEqual(model.apply(frame(tab: "t2", x: 11, width: 901)), .unchanged)
        XCTAssertEqual(model.apply(frame(ws: "w2", tab: "t2", x: 11, width: 901)), .changed,
                       "another workspace is a change even with the same geometry")
    }

    func testClearingOnlyChangesWhatWasThere() {
        var model = BrowserPaneModel()
        XCTAssertEqual(model.apply(frame(visible: false)), .changed, "first sight of the workspace")
        XCTAssertEqual(model.apply(frame(visible: false)), .unchanged)
        XCTAssertEqual(model.apply(frame(tab: NSNull())), .unchanged)
        _ = model.apply(frame())
        XCTAssertEqual(model.apply(frame(visible: false)), .changed)
        XCTAssertEqual(model.apply(frame(visible: false)), .unchanged)
    }

    func testInvalidFramesAreReportedAndChangeNothing() {
        var model = BrowserPaneModel()
        _ = model.apply(frame())
        XCTAssertEqual(model.apply(["type": "browserFrame", "ws": "w1"]), .invalid)
        XCTAssertEqual(model.apply(["type": "browserFrame", "pane": "browser:1"]), .invalid)
        XCTAssertEqual(model.apply(frame()), .unchanged)
    }

    func testTheSameFrameFromANewerPaneStillHandsOverTheView() {
        var model = BrowserPaneModel()
        _ = model.apply(frame(pane: "browser:1"))
        _ = model.apply(frame(pane: "browser:2"))
        XCTAssertEqual(model.shownPane(for: "t1", ws: "w1")?.rect, CGRect(x: 10, y: 80, width: 900, height: 700))
        XCTAssertEqual(model.apply(frame(pane: "browser:1")), .changed,
                       "pane 1 is not the newest owner, so focusing it is a real change")
        XCTAssertEqual(model.apply(frame(pane: "browser:1")), .unchanged)
    }

    func testAdoptionRekeysThePaneToTheStableTab() {
        var model = BrowserPaneModel()
        _ = model.apply(frame(tab: "p1"))
        XCTAssertTrue(model.isVisible(tab: "p1", ws: "w1"))
        model.rekey("browser:1", to: "t43", ws: "w1")
        XCTAssertTrue(model.isVisible(tab: "t43", ws: "w1"))
        XCTAssertFalse(model.isVisible(tab: "p1", ws: "w1"))
    }

    // A reload or renderer crash replaces the document: the panes it reported
    // are gone when the new page starts.
    func testResetForgetsPanesAndMakesTheNextFrameAChange() {
        var model = BrowserPaneModel()
        _ = model.apply(frame())
        _ = model.apply(frame(pane: "browser:2"))
        model.reset()
        XCTAssertEqual(model.panes, [:])
        XCTAssertNil(model.visibleWorkspace)
        XCTAssertFalse(model.isVisible(tab: "t1", ws: "w1"))
        XCTAssertEqual(model.apply(frame()), .changed, "a frame after a reset is never unchanged")
        XCTAssertTrue(model.isVisible(tab: "t1", ws: "w1"))
    }
}

final class BrowserOverlayCoverageTests: XCTestCase {
    // A popup that misses the pane must not move the native view at all; a
    // sidebar menu next to the pane is the common case.
    func testAPopupOutsideThePaneDoesNotCoverIt() {
        let pane = CGRect(x: 260, y: 60, width: 900, height: 700)
        let sidebarMenu = CGRect(x: 4, y: 200, width: 220, height: 320)
        XCTAssertFalse(BrowserOverlayCoverage.covers(pane, overlays: [sidebarMenu]))
        XCTAssertEqual(BrowserOverlayCoverage.holes(in: pane, overlays: [sidebarMenu]), [])
    }

    func testAToastThatMissesThePaneDoesNotCoverIt() {
        let pane = CGRect(x: 100, y: 100, width: 600, height: 400)
        let toast = CGRect(x: 700, y: 850, width: 220, height: 40)
        XCTAssertFalse(BrowserOverlayCoverage.covers(pane, overlays: [toast]))
    }

    func testAPartiallyOverlappingPopupCoverAllAndPunchesExactlyTheIntersection() {
        let pane = CGRect(x: 100, y: 100, width: 600, height: 400)
        let menu = CGRect(x: 50, y: 150, width: 200, height: 100)
        XCTAssertTrue(BrowserOverlayCoverage.covers(pane, overlays: [menu]))
        XCTAssertEqual(BrowserOverlayCoverage.holes(in: pane, overlays: [menu]),
                       [CGRect(x: 0, y: 50, width: 150, height: 100)])
    }

    func testMultiplePopupsKeepEveryIntersectionInPaneCoordinates() {
        let pane = CGRect(x: 10, y: 20, width: 300, height: 200)
        let top = CGRect(x: 0, y: 0, width: 100, height: 50)
        let bottom = CGRect(x: 200, y: 180, width: 400, height: 100)
        XCTAssertEqual(BrowserOverlayCoverage.holes(in: pane, overlays: [top, bottom]), [
            CGRect(x: 0, y: 0, width: 90, height: 30),
            CGRect(x: 190, y: 160, width: 110, height: 40),
        ])
    }

    func testFullscreenBackdropCoversTheWholePane() {
        let pane = CGRect(x: 120, y: 40, width: 800, height: 600)
        let backdrop = CGRect(x: 0, y: 0, width: 1440, height: 1000)
        XCTAssertEqual(BrowserOverlayCoverage.holes(in: pane, overlays: [backdrop]),
                       [CGRect(x: 0, y: 0, width: 800, height: 600)])
    }

    func testZeroSizedAndMalformedRectsAreDropped() {
        let pane = CGRect(x: 0, y: 0, width: 100, height: 100)
        XCTAssertFalse(BrowserOverlayCoverage.covers(pane, overlays: [CGRect(x: 10, y: 10, width: 0, height: 10)]))
        XCTAssertFalse(BrowserOverlayCoverage.covers(.zero, overlays: [CGRect(x: 0, y: 0, width: 100, height: 100)]))
        let parsed = BrowserOverlayCoverage.rects([
            ["x": 10, "y": 20, "width": 30, "height": 40],
            ["x": 1, "y": 2, "width": 0, "height": 40],
            ["x": 1, "y": 2, "width": 30],
            ["x": "no", "y": 2, "width": 3, "height": 4],
        ])
        XCTAssertEqual(parsed, [CGRect(x: 10, y: 20, width: 30, height: 40)])
        XCTAssertEqual(BrowserOverlayCoverage.rects(NSNull()), [])
        XCTAssertEqual(BrowserOverlayCoverage.rects(nil), [])
    }

    func testAnEmptyOverlayListRestoresTheWholePane() {
        let pane = CGRect(x: 0, y: 0, width: 500, height: 400)
        XCTAssertFalse(BrowserOverlayCoverage.covers(pane, overlays: []))
    }

    // The mask uses even-odd fill. Two overlapping holes would cancel in the
    // overlap and paint the snapshot back over the popup, so the union must be
    // split into non-overlapping rectangles first.
    func testOverlappingHolesAreSplitIntoADisjointUnion() {
        let outer = CGRect(x: 0, y: 0, width: 100, height: 100)
        let inner = CGRect(x: 20, y: 20, width: 40, height: 40)
        let union = BrowserOverlayCoverage.disjoint([outer, inner])
        XCTAssertFalse(union.isEmpty)
        for (i, a) in union.enumerated() {
            for b in union[(i + 1)...] {
                XCTAssertTrue(a.intersection(b).isNull || a.intersection(b).isEmpty,
                              "union pieces must not overlap: \(a) / \(b)")
            }
        }
        let area = union.reduce(CGFloat(0)) { $0 + $1.width * $1.height }
        XCTAssertEqual(area, CGFloat(100 * 100), "the inner hole adds no area to the outer one")
    }

    func testPartiallyOverlappingHolesKeepTheWholeUnionArea() {
        let a = CGRect(x: 0, y: 0, width: 60, height: 60)
        let b = CGRect(x: 40, y: 40, width: 60, height: 60)
        let union = BrowserOverlayCoverage.disjoint([a, b])
        let area = union.reduce(CGFloat(0)) { $0 + $1.width * $1.height }
        XCTAssertEqual(area, CGFloat(60 * 60 + 60 * 60 - 20 * 20))
        for (i, x) in union.enumerated() {
            for y in union[(i + 1)...] {
                XCTAssertTrue(x.intersection(y).isNull || x.intersection(y).isEmpty)
            }
        }
    }

    func testDisjointHolesAndEmptyInputAreStable() {
        let a = CGRect(x: 0, y: 0, width: 10, height: 10)
        let b = CGRect(x: 50, y: 50, width: 20, height: 20)
        XCTAssertEqual(BrowserOverlayCoverage.disjoint([a, b]), [a, b])
        XCTAssertEqual(BrowserOverlayCoverage.disjoint([]), [])
        XCTAssertEqual(BrowserOverlayCoverage.disjoint([.zero]), [])
    }
}

final class BrowserEgressTests: XCTestCase {
    func testRemoteDefaultUsesReservedSocksAndNeverFallsBackDirect() {
        var host = LoomHost(name: "dev", address: "127.0.0.1", gatewayPort: 6779,
                            fingerprint: "", deviceID: "d1")
        XCTAssertTrue(host.browserViaDevMachine)
        XCTAssertEqual(BrowserEgress.socksPort(for: host, reserved: 34400), 34400)
        XCTAssertNil(BrowserEgress.socksPort(for: host, reserved: 0),
                     "missing required SOCKS withholds navigation, not direct/guessed")
        host.browserViaDevMachine = false
        XCTAssertEqual(BrowserEgress.socksPort(for: host, reserved: 34400), 0)
    }

    func testLoopbackHostsThatWouldReachThisMac() {
        for text in ["http://localhost:3000/", "http://127.0.0.1:3000", "http://127.8.9.10/x",
                     "http://[::1]:8080/", "http://0.0.0.0:9000/", "https://app.localhost/"] {
            XCTAssertTrue(BrowserEgress.isLoopback(URL(string: text)!), text)
        }
        for text in ["https://example.test/", "http://203.0.113.1/", "http://128.0.0.1/", "http://127.example.test/"] {
            XCTAssertFalse(BrowserEgress.isLoopback(URL(string: text)!), text)
        }
    }

    func testLoopbackSpellingsAreNormalizedLikeTheFinalCheck() {
        // X1: pre-check and final check must agree about the same address.
        for text in ["http://localhost.:3000/", "http://foo.localhost.:3000/",
                     "http://[::ffff:127.0.0.1]:3000/", "http://[::ffff:7f00:1]:3000/",
                     "http://[::]:3000/", "http://[0:0:0:0:0:0:0:1]:3000/",
                     "http://2130706433:3000/", "http://0x7f.0.0.1:3000/", "http://127.1:3000/",
                     "http://0x:3000/", "http://0X:3000/", "http://ＬＯＣＡＬＨＯＳＴ:3000/",
                     "http://localhost。:3000/", "http://ⓛocalhost:3000/", "http://127.0.0.1。:3000/",
                     "http://１２７.０.０.１:3000/"] {
            guard let url = URL(string: text) else {
                XCTFail("URL rejected the spelling \(text)")
                continue
            }
            XCTAssertTrue(BrowserEgress.isLoopback(url), text)
        }
        for text in ["http://[::ffff:8.8.8.8]:3000/", "http://example.com/", "http://128.0.0.1/"] {
            XCTAssertFalse(BrowserEgress.isLoopback(URL(string: text)!), text)
        }
        // The host parser itself, for forms a URL type may hand over untouched.
        for host in ["localhost.", "foo.localhost.", "[::ffff:127.0.0.1]", "[::ffff:7f00:1]", "[::]",
                     "[0:0:0:0:0:0:0:1]", "2130706433", "0x7f.0.0.1", "127.1", "017700000001",
                     "0x", "0X", "ＬＯＣＡＬＨＯＳＴ", "localhost。", "ⓛocalhost", "127.0.0.1。",
                     "１２７.０.０.１"] {
            XCTAssertTrue(BrowserEgress.isLoopbackHost(host), host)
        }
        XCTAssertFalse(BrowserEgress.isLoopbackHost("[::ffff:8.8.8.8]"))
        XCTAssertFalse(BrowserEgress.isLoopbackHost("example.com"))
    }

    func testOnlyADirectRemoteBrowserRefusesLoopback() {
        let url = URL(string: "http://localhost:3000/")!
        XCTAssertTrue(BrowserEgress.refusesLoopback(url: url, remote: true, viaDevMachine: false))
        XCTAssertFalse(BrowserEgress.refusesLoopback(url: url, remote: false, viaDevMachine: false),
                       "the local host's loopback is this Mac")
        XCTAssertFalse(BrowserEgress.refusesLoopback(url: url, remote: true, viaDevMachine: true),
                       "egress through the dev machine resolves it there")
        XCTAssertFalse(BrowserEgress.refusesLoopback(url: URL(string: "https://example.test/")!,
                                                     remote: true, viaDevMachine: false))
    }

    func testForwardTargetKeepsPathQueryAndScheme() {
        XCTAssertEqual(BrowserEgress.forwardTarget(URL(string: "http://localhost:3000/docs?x=1#frag")!),
                       BrowserForwardTarget(port: 3000, path: "/docs?x=1", secure: false))
        XCTAssertEqual(BrowserEgress.forwardTarget(URL(string: "https://localhost:3443/a%20b?q=%2F")!),
                       BrowserForwardTarget(port: 3443, path: "/a%20b?q=%2F", secure: true))
        XCTAssertEqual(BrowserEgress.forwardTarget(URL(string: "http://localhost/")!),
                       BrowserForwardTarget(port: 80, path: "/", secure: false))
        XCTAssertNil(BrowserEgress.forwardTarget(URL(string: "ftp://localhost:21/")!))
        // The page-supplied path can never become a different authority.
        XCTAssertEqual(BrowserEgress.checkedForwardPath("/docs?x=1"), "/docs?x=1")
        XCTAssertEqual(BrowserEgress.checkedForwardPath("/docs?next=http://example.test/"), "/docs?next=http://example.test/",
                       "a query may carry a URL")
        XCTAssertEqual(BrowserEgress.checkedForwardPath("//api/x"), "//api/x",
                       "after the fixed authority a // path cannot change the host")
        XCTAssertNil(BrowserEgress.checkedForwardPath("docs"))
        XCTAssertNil(BrowserEgress.checkedForwardPath("/\\evil.test/"))
        XCTAssertNil(BrowserEgress.checkedForwardPath("/x\nHost: evil"))
        XCTAssertNil(BrowserEgress.checkedForwardPath("/a b"))
        XCTAssertEqual(BrowserEgress.forwardedURL(port: 40001, path: "/docs?x=1", secure: false)?.absoluteString,
                       "http://127.0.0.1:40001/docs?x=1")
        XCTAssertEqual(BrowserEgress.forwardedURL(port: 40002, path: "/a%20b?q=%2F", secure: true)?.absoluteString,
                       "https://127.0.0.1:40002/a%20b?q=%2F")
        XCTAssertEqual(BrowserEgress.forwardedURL(port: 3000, path: "/docs?x=1", secure: false, host: "localhost")?.absoluteString,
                       "http://localhost:3000/docs?x=1")
        XCTAssertNil(BrowserEgress.forwardedURL(port: 0, path: "/", secure: false))
    }

    func testSystemOpenNeverFallsBackForAnUnforwardableLoopback() {
        func remote(_ text: String) -> BrowserSystemOpen {
            guard let url = URL(string: text) else { return .refused("invalid URL") }
            return BrowserEgress.systemOpen(url: url, remote: true)
        }
        // The inputs the review called out: they must be forwarded or refused,
        // never turned into "open directly on this Mac" (N1).
        XCTAssertEqual(remote("http://localhost:8080/proxy/https://x"),
                       .forward(BrowserForwardTarget(port: 8080, path: "/proxy/https://x", secure: false)))
        XCTAssertEqual(remote("http://localhost:8080//api/x"),
                       .forward(BrowserForwardTarget(port: 8080, path: "//api/x", secure: false)))
        XCTAssertEqual(remote("http://localhost:3000/docs?x=1"),
                       .forward(BrowserForwardTarget(port: 3000, path: "/docs?x=1", secure: false)))
        XCTAssertEqual(remote("https://localhost:3443/a?b=1"),
                       .forward(BrowserForwardTarget(port: 3443, path: "/a?b=1", secure: true)))
        if case .refused(let reason) = remote("http://localhost:0/") {
            XCTAssertTrue(reason.contains("端口"), reason)
        } else {
            XCTFail("port 0 must be refused, not opened directly")
        }
        if case .refused(let reason) = remote("http://localhost:99999/") {
            XCTAssertTrue(reason.contains("端口"), reason)
        } else {
            XCTFail("port 99999 must be refused, not opened directly")
        }
        let tooLong = "http://localhost:3000/" + String(repeating: "a", count: 5000)
        if case .refused(let reason) = remote(tooLong) {
            XCTAssertTrue(reason.contains("路径"), reason)
        } else {
            XCTFail("an over-long path must be refused, not opened directly")
        }
        // Not ours: the caller opens it normally.
        XCTAssertEqual(remote("https://example.test/"), .notRemoteLoopback)
        XCTAssertEqual(BrowserEgress.systemOpen(url: URL(string: "http://localhost:3000/")!, remote: false),
                       .notRemoteLoopback, "the local host's loopback is this Mac itself")
    }

    /// U159: the three kinds of project — this Mac's, a remote one whose
    /// browser egresses through it, a remote one on the Mac's network — for
    /// every loopback spelling, in the Argo browser and the system browser.
    /// This Mac's project opens this Mac; a remote one never does.
    func testALoopbackOpensOnTheMachineOfItsProject() {
        for text in ["http://localhost:3000/a?b=1", "http://127.0.0.1:8080/", "http://[::1]:5173/x", "https://app.localhost/"] {
            let url = URL(string: text)!
            // Argo browser (address bar, page/Agent open, Agent goto, popups, navigation policy).
            XCTAssertFalse(BrowserEgress.refusesLoopback(url: url, remote: false, viaDevMachine: false), "\(text): this Mac")
            XCTAssertFalse(BrowserEgress.refusesLoopback(url: url, remote: true, viaDevMachine: true), "\(text): the remote host resolves it")
            XCTAssertTrue(BrowserEgress.refusesLoopback(url: url, remote: true, viaDevMachine: false), "\(text): not this Mac's port")
            // System browser (link menu, openExternal, page link clicks).
            XCTAssertEqual(BrowserEgress.systemOpen(url: url, remote: false), .notRemoteLoopback, text)
            guard case .forward(let target) = BrowserEgress.systemOpen(url: url, remote: true) else {
                return XCTFail("\(text): a remote project's loopback goes through its tunnel")
            }
            XCTAssertEqual(target.port, url.port ?? (url.scheme == "https" ? 443 : 80))
        }
    }

    func testClosedProvisionalsTrackPreAdoptClosesAndGuardEpochAndShutdown() {
        var tracker = BrowserClosedProvisionals()
        XCTAssertTrue(tracker.isEmpty)

        // Normal pre-adopt close: consumed once when open and epoch matches.
        tracker.markClosed("p1")
        XCTAssertTrue(tracker.contains("p1"))
        XCTAssertTrue(tracker.consumeForAdopt("p1", closed: false, epochMatches: true))
        XCTAssertFalse(tracker.contains("p1"))
        XCTAssertFalse(tracker.consumeForAdopt("p1", closed: false, epochMatches: true))

        // Unknown provisional ID never authorizes a close.
        XCTAssertFalse(tracker.consumeForAdopt("p99", closed: false, epochMatches: true))

        // Epoch mismatch or shutdown must NOT authorize sending `closed`, and still clears the ID.
        tracker.markClosed("p2")
        XCTAssertFalse(tracker.consumeForAdopt("p2", closed: false, epochMatches: false))
        XCTAssertFalse(tracker.contains("p2"))

        tracker.markClosed("p3")
        XCTAssertFalse(tracker.consumeForAdopt("p3", closed: true, epochMatches: true))
        XCTAssertFalse(tracker.contains("p3"))

        // Explicit rejection clears the ID without authorizing close.
        tracker.markClosed("p4")
        XCTAssertTrue(tracker.clear("p4"))
        XCTAssertFalse(tracker.clear("p4"))
        XCTAssertFalse(tracker.consumeForAdopt("p4", closed: false, epochMatches: true))

        // Disconnect / epoch change / shutdown clears all tracked IDs.
        tracker.markClosed("p5")
        tracker.markClosed("p6")
        tracker.clearAll()
        XCTAssertTrue(tracker.isEmpty)
    }

    func testBrowserTabsOpenExternalRoutesThroughWindowEgressPolicy() throws {
        let tabs = try LoomSource.read("BrowserTabs.swift")
        XCTAssertTrue(tabs.contains("var onOpenExternal: ((URL) -> Void)?"))
        let openExt = try LoomSource.slice(tabs, from: "case \"openExternal\":", to: "case \"zoom\":")
        XCTAssertTrue(openExt.contains("scheme == \"http\" || scheme == \"https\""),
                      "BrowserTabs openExternal must restrict to http/https schemes")
        XCTAssertTrue(openExt.contains("onOpenExternal?(url)"),
                      "BrowserTabs openExternal must delegate to onOpenExternal")
        XCTAssertFalse(openExt.contains("NSWorkspace.shared.open"),
                       "BrowserTabs openExternal must never bypass BrowserEgress via raw NSWorkspace.open")

        let window = try LoomSource.read("LoomWindow.swift")
        let bind = try LoomSource.slice(window, from: "func bind(_ session: HostSession) {", to: "private func clearVisibleAgents()")
        XCTAssertTrue(bind.contains("tabs.onOpenExternal = { [weak self] url in self?.openBrowserExternalURL(url, hostID: id) }"))
        let helper = try LoomSource.slice(window, from: "private func openBrowserExternalURL(_ url: URL, hostID: UUID) {", to: "func webView(_ webView: WKWebView, didFinish")
        XCTAssertTrue(helper.contains("guard !closed, let routed = bound[hostID] else { return }"))
        XCTAssertTrue(helper.contains("BrowserEgress.systemOpen(url: url, remote: !routed.isLocal)"))
        XCTAssertTrue(helper.contains("case .notRemoteLoopback:"))
        XCTAssertTrue(helper.contains("case .forward(let target):"))
        XCTAssertTrue(helper.contains("routed.openWorkspacePort(target.port, path: target.path, secure: target.secure)"))
        XCTAssertTrue(helper.contains("case .refused(let reason):"))
        XCTAssertTrue(helper.contains("reportSystemOpenRefusal(reason, hostID: routed.hostID, url: url)"))
    }
}

