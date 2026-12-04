import Foundation
import XCTest
@testable import LoomKit

/// FT63-02: the overlay of a first remote connect says which step is slow,
/// how long it has waited, and what the tunnel's retries are doing.
final class ConnectProgressTests: XCTestCase {
    func testTheOverlayTextForEachState() {
        var p = ConnectProgress()
        p.begin(now: 0)
        p.step("正在连接 网关A…", now: 0)
        for (now, text) in [(2.9, "正在连接 网关A…"), (3.0, "正在连接 网关A…（已等待 3 秒）"), (7.6, "正在连接 网关A…（已等待 7 秒）")] {
            XCTAssertEqual(p.text(now: now), text, "\(now)")
        }
        // Attempt 1 is the first start, not a retry.
        p.tunnelStarting(attempt: 1, max: 3)
        XCTAssertEqual(p.text(now: 1), "正在连接 网关A…")
        p.tunnelExited(message: "dial tcp: i/o timeout", attempt: 1, max: 3)
        XCTAssertEqual(p.text(now: 4), "正在连接 网关A…（已等待 4 秒）\n与远程的连接断开（1/3），自动重连中…\ndial tcp: i/o timeout")
        p.tunnelStarting(attempt: 2, max: 3)
        XCTAssertEqual(p.text(now: 5), "正在连接 网关A…（已等待 5 秒）\n正在重新连接远程（2/3）…")
        // The hello arrived: the retry line goes, the step moves on.
        p.linkUp()
        p.step("正在打开 Argo…", now: 10)
        XCTAssertEqual(p.text(now: 11), "正在打开 Argo…")
        p.healthAttempt(1, during: "正在打开 Argo…")
        p.healthAttempt(5, during: "正在打开 Argo…")
        XCTAssertEqual(p.text(now: 12.5), "正在打开 Argo…", "health counts only after 3 s")
        XCTAssertEqual(p.text(now: 14), "正在打开 Argo…（已等待 4 秒，健康检查第 5 次）")
    }

    /// The upload's own progress moves the text, so no 「已等待」 is added; a
    /// stalled upload repeats the same text and the wait shows again.
    func testOnlyAnUnchangedStepCountsAsWaiting() {
        var p = ConnectProgress()
        p.begin(now: 0)
        p.step("正在上传 Argo（1.0 / 9.0 MB）", now: 0)
        p.step("正在上传 Argo（2.0 / 9.0 MB）", now: 2.5)
        XCTAssertEqual(p.text(now: 5), "正在上传 Argo（2.0 / 9.0 MB）")
        p.step("正在上传 Argo（2.0 / 9.0 MB）", now: 5)
        XCTAssertEqual(p.text(now: 6), "正在上传 Argo（2.0 / 9.0 MB）（已等待 3 秒）")
    }

    /// A health count reported after the step moved on belongs to the old
    /// step (callbacks hop threads); a new pass starts clean.
    func testLateHealthCountsAndANewPassAreIgnored() {
        var p = ConnectProgress()
        p.begin(now: 0)
        p.step("正在打开 Argo…", now: 0)
        p.healthAttempt(4, during: "正在打开 Argo…")
        p.step("正在读取访问口令…", now: 5)
        p.healthAttempt(5, during: "正在打开 Argo…")
        XCTAssertEqual(p.text(now: 9), "正在读取访问口令…（已等待 4 秒）")
        p.tunnelExited(message: "eof", attempt: 1, max: 3)
        p.end()
        XCTAssertFalse(p.active)
        p.begin(now: 20)
        p.step("正在连接 网关A…", now: 20)
        XCTAssertEqual(p.text(now: 21), "正在连接 网关A…")
    }

    /// Every probe of a real (refused) health wait is reported, in order.
    func testTheHealthWaitReportsEachProbe() async {
        final class Seen: @unchecked Sendable { let lock = NSLock(); var ks: [Int] = []
            func add(_ k: Int) { lock.lock(); ks.append(k); lock.unlock() } }
        let seen = Seen()
        let waited = await Health.waitDetailed(port: Ports.pick(excluding: []), token: "t", timeout: 1, onAttempt: seen.add)
        XCTAssertNil(waited.info)
        XCTAssertGreaterThan(waited.attempts, 1)
        XCTAssertEqual(seen.ks, Array(1...waited.attempts))
    }

    func testTheSessionRoutesFirstConnectProgressToTheOverlay() throws {
        let session = try LoomSource.read("HostSession.swift")
        let tunnel = try LoomSource.slice(session, from: "tunnel.onState = {", to: "tunnel.onHello = {")
        XCTAssertTrue(tunnel.contains("self.progress.tunnelStarting(attempt: attempt, max: max)"))
        XCTAssertTrue(tunnel.contains("self.progress.tunnelExited(message: message, attempt: attempt, max: max)"))
        XCTAssertEqual(tunnel.components(separatedBy: "self.renderProgress()").count - 1, 2, "both retry states reach the overlay")
        let hello = try LoomSource.slice(session, from: "tunnel.onHello = {", to: "tunnel.onRTT = {")
        XCTAssertTrue(hello.contains("self.progress.linkUp()"))
        let remote = try LoomSource.slice(session, from: "private func runRemote(", to: "private func runLocal(")
        XCTAssertTrue(remote.contains("Health.waitDetailed(port: ports.0, token: token, timeout: healthLimit, onAttempt:"))
        XCTAssertTrue(remote.contains("self?.progress.healthAttempt(k, during: opening)"), "each probe reaches the overlay")
        let show = try LoomSource.slice(session, from: "private func showStatus(", to: "// MARK: Dependents")
        XCTAssertTrue(show.contains("if busy, progress.active"), "busy steps of a pass go through the model")
        let connect = try LoomSource.slice(session, from: "private func connect(manual: Bool) {", to: "private func checkOpen(")
        XCTAssertTrue(connect.contains("progress.begin(now: Self.uptime())"))
        XCTAssertTrue(connect.contains("self.endProgress()"))
    }
}

/// FT63-03: after an Argo update the first connect shows the page on the
/// running loomd and uploads the new one behind it, unless the upload has to
/// ask first (ptyd protocol change, downgrade).
final class BackgroundUpgradeTests: XCTestCase {
    private func manifest(ptyd: Int = 2, build: Int = 1300) -> Manifest {
        Manifest(loomd: LoomdVersion(version: "0.3.0", commit: "new", ptyd: ptyd, build: build),
                 files: ["linux-amd64/argo": Manifest.File(sha256: String(repeating: "a", count: 64), size: 10)])
    }

    private func plan(running build: Int, ptyd: Int = 2, autoInstall: Bool = true) -> UpgradePlan {
        UpgradePlan(hello: GatewayHello(version: "0.2.0", commit: "old", ptyd: ptyd, arch: "amd64", build: build),
                    manifest: manifest(), autoInstall: autoInstall)
    }

    func testWhenTheUploadRuns() {
        for (name, p, window, want) in [
            ("same build", UpgradePlan(hello: GatewayHello(version: "0.3.0", commit: "new", ptyd: 2, arch: "amd64", build: 1300),
                                       manifest: manifest(), autoInstall: true), true, UpgradeTiming.none),
            ("auto install off", plan(running: 1200, autoInstall: false), true, .none),
            ("no window", plan(running: 1200), false, .deferToWindow),
            ("plain upgrade", plan(running: 1200), true, .afterPage),
            ("ptyd protocol change asks first", plan(running: 1200, ptyd: 1), true, .beforePage),
            ("downgrade asks first", plan(running: 1400), true, .beforePage),
            // IN-05: the same build from another commit is another Mac's push.
            ("same build, other commit asks first", UpgradePlan(hello: GatewayHello(version: "0.3.0", commit: "other", ptyd: 2, arch: "amd64", build: 1300),
                                                                manifest: manifest(), autoInstall: true), true, .beforePage),
        ] as [(String, UpgradePlan, Bool, UpgradeTiming)] {
            XCTAssertEqual(UpgradeTiming.decide(plan: p, hasWindow: window), want, name)
        }
    }

    func testTheTitleBarStripFollowsTheUpload() throws {
        var up = BackgroundUpgrade()
        XCTAssertNil(up.status)
        let t = try XCTUnwrap(up.start(detail: "0.2.0 → 0.3.0"))
        XCTAssertNil(up.start(detail: "again"), "one upload at a time")
        XCTAssertEqual(up.status, "正在后台升级远程上的 Argo（0.2.0 → 0.3.0）…\n终端和 Agent 照常可用，装好后页面会重新载入。")
        up.progress(t, sent: 3 * 1_048_576, size: 9 * 1_048_576)
        XCTAssertEqual(up.status?.components(separatedBy: "\n").first, "正在后台上传 Argo（3.0 / 9.0 MB）")
        up.progress(t, sent: 2 * 1_048_576, size: 9 * 1_048_576)
        XCTAssertEqual(up.status?.components(separatedBy: "\n").first, "正在后台上传 Argo（3.0 / 9.0 MB）", "a late, older count is dropped")
        up.uploaded(t)
        up.progress(t, sent: 9 * 1_048_576, size: 9 * 1_048_576)
        XCTAssertEqual(up.status?.components(separatedBy: "\n").first, "正在等待远程上的 Argo 重启…")
        up.finish(t)
        XCTAssertNil(up.status)
        XCTAssertFalse(up.running)
    }

    /// A failure half-way (or a new connection pass) leaves nothing behind:
    /// the strip clears, the next pass can upload again, and the old
    /// upload's late callbacks change nothing.
    func testAFailedOrReplacedUploadLeavesNoTrace() throws {
        var up = BackgroundUpgrade()
        let first = try XCTUnwrap(up.start(detail: "a"))
        up.progress(first, sent: 1, size: 9)
        up.finish(first)
        XCTAssertNil(up.status)
        let second = try XCTUnwrap(up.start(detail: "b"), "a retry starts after a failure")
        up.progress(first, sent: 8, size: 9)
        up.uploaded(first)
        up.finish(first)
        XCTAssertEqual(up.status?.components(separatedBy: "\n").first, "正在后台升级远程上的 Argo（b）…")
        up.cancel()
        XCTAssertNil(up.status)
        up.progress(second, sent: 5, size: 9)
        XCTAssertNil(up.status, "a cancelled upload's progress is dropped")
        XCTAssertNotNil(up.start(detail: "c"))
    }

    func testTheSessionUploadsAfterThePageAndStillAsksFirstWhenItMust() throws {
        let session = try LoomSource.read("HostSession.swift")
        let remote = try LoomSource.slice(session, from: "private func runRemote(", to: "private func runLocal(")
        XCTAssertTrue(remote.contains("switch UpgradeTiming.decide(plan: plan, hasWindow: tabs != nil)"))
        XCTAssertTrue(remote.contains("case .afterPage:\n                    afterPage = (file, url, bundle.manifest.loomd)"), "a plain upgrade waits for the page")
        let page = try XCTUnwrap(remote.range(of: "onPage?(ports.0, token)"))
        let after = try XCTUnwrap(remote.range(of: "startBackgroundUpgrade("))
        XCTAssertLessThan(page.lowerBound, after.lowerBound, "the page loads before the upload starts")
        let connect = try LoomSource.slice(session, from: "private func connect(manual: Bool) {", to: "private func checkOpen(")
        XCTAssertTrue(connect.contains("cancelBackgroundUpgrade()"), "a new pass drops the old upload")
        let window = try LoomSource.read("LoomWindow.swift")
        let callbacks = try LoomSource.slice(window, from: "private func installCallbacks(", to: "guard isPage else { return }")
        XCTAssertTrue(callbacks.contains("session.onBackgroundStatus = { [weak self] text in"))
        XCTAssertTrue(callbacks.contains("guard let self, !self.closed, self.pageLoaded else { return }"), "status updates and nil clears are routed per hostID, never dropped on focus switch")
        XCTAssertFalse(callbacks.contains("self.focusedHost == id"), "background upgrade status must not drop clears or updates when unfocused:\n\(callbacks)")
        XCTAssertTrue(callbacks.contains("if let text { self.showStatus(text, busy: true, retry: false, hostID: id) } else { self.clearPageStatus(hostID: id) }"))
        let changed = try LoomSource.slice(window, from: "private func sessionChanged(_ id: UUID)", to: "private func setFocusedHost(")
        XCTAssertFalse(changed.contains("clearPageStatus()") || changed.contains("showStatus("), "unrelated session changes leave the upload strip intact")
        // The page follows new server code through the shared reload gate (N3).
        XCTAssertTrue(window.contains("guard let self, self.pageRecovery.serverHello(hello), self.session.token != nil else { return }\n            self.reloadForServerCode()"))
    }
}

/// N3: a page that needs new server code (FT63-03's new hello, another Mac's
/// upgrade) reloads once the changed files are cached and the user is not
/// typing, and never later than the limit.
final class ReloadGateTests: XCTestCase {
    func testWhenThePageReloads() {
        let q = ReloadGate.quiet, p = ReloadGate.prefetchLimit, cap = ReloadGate.limit
        for (name, prefetched, lastInput, now, want) in [
            ("prefetch running", false, nil, 1, ReloadGate.Decision.wait(until: p)),
            ("prefetch done, idle", true, nil, 1, .reload),
            ("prefetch done, typed long ago", true, -5, 1, .reload),
            ("typing", true, 0.5, 1, .wait(until: 0.5 + q)),
            ("typing just before the limit", true, cap - 0.5, cap - 0.1, .wait(until: cap)),
            ("typing past the limit", true, cap, cap, .reload),
            ("prefetch past its own limit, idle", false, nil, p, .reload),
            ("prefetch past its own limit, typing", false, p - 1, p, .wait(until: p - 1 + q)),
        ] as [(String, Bool, Double?, Double, ReloadGate.Decision)] {
            var gate = ReloadGate()
            gate.needed(now: 0)
            if prefetched { gate.prefetchFinished() }
            XCTAssertEqual(gate.decide(now: now, lastInput: lastInput), want, name)
        }
    }

    /// The clock starts at the first hello that needs a reload; later ones
    /// do not push the limit out, and a navigation clears it.
    func testTheLimitCountsFromTheFirstRequest() {
        var gate = ReloadGate()
        XCTAssertEqual(gate.decide(now: 5, lastInput: 4.9), .idle)
        XCTAssertTrue(gate.needed(now: 0), "the first request starts the prefetch")
        gate.prefetchFinished()
        XCTAssertFalse(gate.needed(now: 15))
        XCTAssertEqual(gate.decide(now: ReloadGate.limit, lastInput: ReloadGate.limit - 0.1), .reload)
        gate.reset()
        XCTAssertEqual(gate.decide(now: 30, lastInput: nil), .idle)
        XCTAssertTrue(gate.needed(now: 30))
        XCTAssertEqual(gate.decide(now: 31, lastInput: nil), .wait(until: 30 + ReloadGate.prefetchLimit), "a new request prefetches again")
    }

    func testTheWindowReloadsThroughTheGate() throws {
        let window = try LoomSource.read("LoomWindow.swift")
        XCTAssertTrue(window.contains("guard let self, self.pageRecovery.serverHello(hello), self.session.token != nil else { return }\n            self.reloadForServerCode()"))
        let reload = try LoomSource.slice(window, from: "private func reloadForServerCode() {", to: "// MARK: Page watchdog")
        XCTAssertTrue(reload.contains("guard pageLoaded else { load(); return }"), "nothing on screen: no reason to wait")
        XCTAssertTrue(reload.contains("window.loom?.prefetchUpdate"))
        XCTAssertTrue(reload.contains("reloadGate.decide(now: Self.uptime(), lastInput: lastKeyInput)"))
        let load = try LoomSource.slice(window, from: "private func load() {", to: "// MARK: Page watchdog")
        XCTAssertTrue(load.contains("reloadGate.reset()"), "any navigation ends a waiting reload")
        XCTAssertFalse(load.contains("reloadIgnoringLocalCacheData"), "the reload reads the prefetched files from the cache")
        XCTAssertTrue(window.contains("if event.window === self?.window { self?.lastKeyInput = Self.uptime() }"))
    }
}
