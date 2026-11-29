import Foundation
import XCTest
@testable import LoomKit

final class WorkspacePageRecoveryTests: XCTestCase {
    private func local(_ build: Int) throws -> LocalRuntimeEndpoint {
        let doc: [String: Any] = [
            "schema": 1,
            "serve": ["running": true, "verified": true, "pid": 100, "port": 34302,
                      "start": "s1", "mode": "local", "bound": "127.0.0.1:34302",
                      "version": "1.0.5", "commit": "same", "build": build],
            "supervisor": ["running": false, "verified": false],
            "ptyd": ["running": true, "verified": true, "pid": 101],
        ]
        let status = try JSONDecoder().decode(LoomdStatus.self, from: JSONSerialization.data(withJSONObject: doc))
        return LocalRuntimeEndpoint(port: 34302, token: "unchanged", status: status,
                                    health: Health.Info(capabilities: ["serve.local"]), version: "1.0.5", commit: "same")
    }

    func testLocalDaemonNewBuildRefreshesDespiteUnchangedPortAndToken() throws {
        var page = WorkspacePageRecovery()
        XCTAssertFalse(page.localEndpoint(try local(3707)))
        page.navigationStarted(); page.didLoad()
        XCTAssertFalse(page.localEndpoint(try local(3707)))
        XCTAssertTrue(page.localEndpoint(try local(3708)))
        page.navigationStarted(); page.didLoad()
        XCTAssertFalse(page.localEndpoint(try local(3708)), "one refresh preserves subsequent drafts")
        XCTAssertTrue(page.localEndpoint(try local(3707)), "a rollback also changes web code")
    }

    func testLocalBuildChangeDuringNavigationIsReconciledAfterLoad() throws {
        var page = WorkspacePageRecovery()
        _ = page.localEndpoint(try local(3707))
        page.navigationStarted()
        XCTAssertFalse(page.localEndpoint(try local(3708)))
        page.didLoad()
        XCTAssertTrue(page.reloadPending)
        page.navigationStarted(); page.didLoad()
        XCTAssertFalse(page.reloadPending)
    }

    func testLocalConnectionAndProbesBothPublishTheEndpointToTheWindow() throws {
        let session = try LoomSource.read("HostSession.swift")
        XCTAssertEqual(session.components(separatedBy: "onLocalEndpoint?(endpoint)").count - 1, 2)
        let window = try LoomSource.read("LoomWindow.swift")
        let callback = try LoomSource.slice(window, from: "session.onLocalEndpoint =", to: "session.onTransportNotice =")
        XCTAssertTrue(callback.contains("pageRecovery.localEndpoint(endpoint)"))
    }

    private func hello(_ commit: String, version: String = "0.1.0", build: Int? = nil) -> GatewayHello {
        GatewayHello(version: version, commit: commit, ptyd: 1, arch: "amd64", build: build)
    }

    func testSameCommitNewBuildReloadsOnceAfterBackgroundUpgrade() {
        var page = WorkspacePageRecovery()
        _ = page.serverHello(hello("1eaecba9226a", build: 3699))
        page.navigationStarted(); page.didLoad()
        page.connecting()
        XCTAssertTrue(page.serverHello(hello("1eaecba9226a", build: 3700)), "same-commit builds can contain different web code")
        XCTAssertEqual(page.afterConnect(credentialChanged: false), .navigate)
        page.navigationStarted()
        XCTAssertFalse(page.serverHello(hello("1eaecba9226a", build: 3700)))
        page.didLoad()
        XCTAssertEqual(page.afterConnect(credentialChanged: false), .keep)
        XCTAssertFalse(page.serverHello(hello("1eaecba9226a", build: 3700)), "unchanged build must preserve the page and drafts")
        XCTAssertTrue(page.serverHello(hello("1eaecba9226a", build: 3699)), "a rollback also changes page code")
    }

    func testBuildChangeDuringNavigationRequiresTheNewPage() {
        var page = WorkspacePageRecovery()
        _ = page.serverHello(hello("same", build: 3699))
        page.navigationStarted()
        XCTAssertFalse(page.serverHello(hello("same", build: 3700)), "finish the in-flight navigation first")
        page.didLoad()
        XCTAssertTrue(page.reloadPending, "the completed page still came from build 3699")
        page.navigationStarted(); page.didLoad()
        XCTAssertFalse(page.reloadPending)
        XCTAssertFalse(page.serverHello(hello("same", build: 3700)))
    }

    func testUnnumberedBuildUsesTheGatewayZeroContract() {
        var page = WorkspacePageRecovery()
        _ = page.serverHello(hello("same"))
        page.navigationStarted(); page.didLoad()
        XCTAssertFalse(page.serverHello(hello("same", build: 0)))
        XCTAssertTrue(page.serverHello(hello("same", build: 1)))
    }

    func testServerCommitChangeAfterReconnectReloadsTheLoadedPage() {
        var page = WorkspacePageRecovery()
        XCTAssertFalse(page.serverHello(hello("old")))
        page.navigationStarted(); page.didLoad()
        XCTAssertFalse(page.serverHello(hello("old")), "same code keeps the page and drafts")
        XCTAssertTrue(page.serverHello(hello("new")), "a new commit must load new web code")
        XCTAssertTrue(page.reloadPending)
        page.navigationStarted()
        XCTAssertFalse(page.serverHello(hello("new")), "do not restart an in-flight navigation")
        page.didLoad()
        XCTAssertFalse(page.serverHello(hello("new")))
        XCTAssertTrue(page.serverHello(hello("new", version: "0.2.0")))
    }

    func testCommitChangeDuringNavigationCannotMarkOldCodeAsCurrent() {
        var page = WorkspacePageRecovery()
        _ = page.serverHello(hello("old"))
        page.navigationStarted()
        XCTAssertFalse(page.serverHello(hello("new")))
        page.didLoad()
        XCTAssertTrue(page.reloadPending, "finishing the old request still requires a fresh navigation")
        page.navigationStarted(); page.didLoad()
        XCTAssertFalse(page.reloadPending)
    }

    func testNewHelloDoesNotReviveARendererCrashStorm() {
        var page = WorkspacePageRecovery()
        _ = page.serverHello(hello("old"))
        let start = Date(timeIntervalSince1970: 100)
        for i in 0..<3 { page.didLoad(); _ = page.rendererTerminated(now: start.addingTimeInterval(Double(i))) }
        XCTAssertFalse(page.rendererTerminated(now: start.addingTimeInterval(3)))
        XCTAssertFalse(page.serverHello(hello("new")))
        XCTAssertFalse(page.reloadPending)
    }

    func testRendererCrashDuringDisconnectLoadsAfterSameCredentialReturns() {
        var page = WorkspacePageRecovery()
        page.didLoad()
        XCTAssertFalse(page.shouldLoadAfterRecovery(credentialChanged: false), "healthy page keeps drafts")
        XCTAssertTrue(page.rendererTerminated())
        XCTAssertFalse(page.loaded)
        // load() may not run without a token, or navigation may fail offline.
        page.navigationFailed()
        XCTAssertTrue(page.shouldLoadAfterRecovery(credentialChanged: false))
        XCTAssertTrue(page.shouldLoadAfterRecovery(credentialChanged: true))
        page.didLoad()
        XCTAssertFalse(page.reloadPending)
        XCTAssertFalse(page.shouldLoadAfterRecovery(credentialChanged: false))
        XCTAssertTrue(page.shouldLoadAfterRecovery(credentialChanged: true), "a changed cookie needs reauthentication")
    }

    // MAC-04: what a connect pass (wake after 3/3, manual reconnect) does
    // with the page once it has a verified port and token. BG1-14: while the
    // hello's own navigation runs, the old document is neither kept nor
    // reloaded again; didFinish of the new one takes over.
    func testAfterAConnectPassThePageIsKeptReloadedOrLeftToItsNavigation() {
        typealias Setup = (inout WorkspacePageRecovery) -> Void
        let loaded: Setup = { _ = $0.serverHello(self.hello("c1")); $0.navigationStarted(); $0.didLoad(); $0.connecting() }
        let cases: [(String, Setup, Bool, WorkspacePageRecovery.ConnectOutcome)] = [
            ("first connect", { _ in }, true, .navigate),
            ("page never loaded", { $0.navigationStarted(); $0.navigationFailed(); $0.connecting() }, false, .navigate),
            ("same cookie, same code", { loaded(&$0); _ = $0.serverHello(self.hello("c1")) }, false, .keep),
            ("new port or token", loaded, true, .navigate),
            ("new code, hello already navigating", { loaded(&$0); _ = $0.serverHello(self.hello("c2")); $0.navigationStarted() }, false, .waitForNavigation),
            ("new code navigating with the old token", { loaded(&$0); _ = $0.serverHello(self.hello("c2")); $0.navigationStarted() }, true, .navigate),
        ]
        for (name, setup, changed, want) in cases {
            var page = WorkspacePageRecovery()
            setup(&page)
            XCTAssertEqual(page.afterConnect(credentialChanged: changed), want, name)
        }
        var page = WorkspacePageRecovery()
        loaded(&page)
        XCTAssertTrue(page.loaded, "the old page stays readable during the pass")
    }

    func testCrashStormStaysStoppedAcrossTransportRecoveryUntilManualConnect() {
        var page = WorkspacePageRecovery()
        let start = Date(timeIntervalSince1970: 100)
        for i in 0..<3 {
            page.didLoad()
            XCTAssertTrue(page.rendererTerminated(now: start.addingTimeInterval(Double(i))))
        }
        XCTAssertFalse(page.rendererTerminated(now: start.addingTimeInterval(3)))
        XCTAssertFalse(page.shouldLoadAfterRecovery(credentialChanged: false))
        XCTAssertFalse(page.shouldLoadAfterRecovery(credentialChanged: true), "transport changes must not bypass crash limiting")
        page.connecting()
        XCTAssertFalse(page.reloadPending)
        XCTAssertTrue(page.rendererTerminated(now: start.addingTimeInterval(4)))
    }
}
