import Foundation
import XCTest
@testable import LoomKit

/// FT45-03 / FT138-01 / FT146-02: what 「更新并重启」 does to running Agents
/// on each host, and the reminder for when the ones it would interrupt are
/// idle.
final class AppUpdateImpactTests: XCTestCase {
    private let sg = UUID(uuidString: "aaaaaaaa-0000-0000-0000-000000000001")!
    private let cn = UUID(uuidString: "bbbbbbbb-0000-0000-0000-000000000002")!
    private let local = UUID(uuidString: "cccccccc-0000-0000-0000-000000000003")!
    private let now = Date(timeIntervalSince1970: 1_800_000_000)
    private let next = LoomdVersion(version: "0.2.0", commit: "new", ptyd: 1, build: 130)

    private func agent(_ name: String, _ state: String = "working", stuckFor minutes: Double? = nil) -> AppUpdateAgent {
        AppUpdateAgent(name: name, state: state, stuckSince: minutes.map { now.addingTimeInterval(-$0 * 60) })
    }

    private func host(_ id: UUID, _ name: String, local: Bool = false, _ agents: [AppUpdateAgent]?,
                      _ loomd: AppUpdateLoomdChange? = .unchanged) -> AppUpdateAgentHost {
        AppUpdateAgentHost(id: id, name: name, isLocal: local, agents: agents, loomd: loomd)
    }

    func testOnlyLocalRuntimeChangesAreComputedFromThePackage() {
        let before = LoomdVersion(version: "0.1.0", commit: "old", ptyd: 1, build: 120)
        XCTAssertEqual(AppUpdateLoomdChange.local(current: next, next: next), .unchanged)
        XCTAssertEqual(AppUpdateLoomdChange.local(current: before, next: next), .upgrade(from: 120, to: 130))
        let protocolChange = LoomdVersion(version: "0.2.0", commit: "new", ptyd: 2, build: 130)
        XCTAssertEqual(AppUpdateLoomdChange.local(current: before, next: protocolChange), .ptyd(from: 1, to: 2))
        XCTAssertEqual(AppUpdateLoomdChange.local(current: nil, next: next), .unknown)
        XCTAssertEqual(AppUpdateLoomdChange.local(current: before, next: nil), .unknown)
    }

    func testRemoteAgentsStayOnlineAndDoNotBlockTheMacUpdate() {
        let hosts = [host(sg, "SG", [agent("lead")]), host(cn, "CN", nil)]
        XCTAssertNil(AppUpdateIdleWatch(hosts: hosts, now: now))
        let text = AppUpdateImpact.text(hosts)
        XCTAssertTrue(text.contains("远程服务版本保持不变"))
        XCTAssertTrue(text.contains("1 个 Agent 正在工作"))
        let risk = AppUpdateImpact.text([host(local, "本地", local: true, nil, .ptyd(from: 1, to: 2))])
        XCTAssertTrue(risk.contains("v1") && risk.contains("v2") && risk.contains("确认"))
    }

    func testTheReminderWaitsOnlyForAgentsTheUpdateInterrupts() throws {
        XCTAssertNil(AppUpdateIdleWatch(hosts: [host(sg, "SG", [agent("worker")], .upgrade(from: 120, to: 130)),
                                                host(local, "本地", local: true, [agent("w")], .unchanged)], now: now),
                     "nothing is interrupted: no reminder")
        XCTAssertNil(AppUpdateIdleWatch(hosts: [host(cn, "CN", local: true, [agent("loop", stuckFor: 30)], .ptyd(from: 1, to: 2))], now: now),
                     "a run stuck for 30 minutes is not working")
        let watch = try XCTUnwrap(AppUpdateIdleWatch(hosts: [
            host(cn, "CN", local: true, [agent("lead"), agent("young", stuckFor: 5)], .ptyd(from: 1, to: 2)),
            host(sg, "SG", [agent("resident worker")], .upgrade(from: 120, to: 130)),
        ], now: now))
        XCTAssertEqual(watch.remaining([host(cn, "CN", local: true, [agent("lead"), agent("young", stuckFor: 5)], .ptyd(from: 1, to: 2))], now: now),
                       ["「CN」lead（工作中）", "「CN」young（工作中）"])
        XCTAssertFalse(watch.isDue([host(cn, "CN", local: true, [agent("lead", "done"), agent("young", stuckFor: 5)], .ptyd(from: 1, to: 2))], now: now))
        XCTAssertTrue(watch.isDue([host(cn, "CN", local: true, [agent("lead", "done"), agent("young", stuckFor: 5)], .ptyd(from: 1, to: 2))],
                                  now: now.addingTimeInterval(5 * 60)), "the young suspicion reached 10 minutes")
        XCTAssertTrue(watch.isDue([host(cn, "CN", local: true, [agent("lead", "waiting")], .ptyd(from: 1, to: 2)),
                                   host(sg, "SG", [agent("resident worker")], .upgrade(from: 120, to: 130))], now: now),
                      "the resident worker on a host that is not interrupted does not block")
        XCTAssertFalse(watch.isDue([host(cn, "CN", local: true, nil, nil)], now: now), "offline is unknown, not idle")
        XCTAssertEqual(watch.remaining([host(cn, "CN", local: true, nil, nil)], now: now), ["「CN」未连接"])
        XCTAssertEqual(watch.remaining([], now: now), [], "a removed host absent from current must not deadlock the watch")
        XCTAssertTrue(watch.isDue([], now: now), "removing the only watched host makes the idle watch due")
        XCTAssertTrue(watch.isDue([host(cn, "CN", local: true, [agent("lead")], .unchanged)], now: now),
                      "same protocol again")
    }

    func testMenuRowsForTheReminder() {
        var state = MenuBarState(hosts: [], attentionCount: 0)
        func row() -> String? {
            state.menuEntries.compactMap { row -> MenuBarEntry? in
                if case .item(let entry) = row, entry.command == .updateNow { return entry }
                return nil
            }.first?.title
        }
        state.update = .awaitingIdle(build: "1214", host: "SG", remaining: ["「CN」lead（工作中）", "「CN」young（工作中）", "「CN」x（工作中）"])
        XCTAssertEqual(row(), "等 Agent 空闲后更新（还剩 3 个：「CN」lead、「CN」young…）")
        state.update = .awaitingIdle(build: "1214", host: "SG", remaining: ["「CN」lead（工作中）"])
        XCTAssertEqual(row(), "等 Agent 空闲后更新（还剩 1 个：「CN」lead）")
        state.update = .idleReady(build: "1214", host: "SG")
        XCTAssertEqual(row(), "Agent 都空闲了 · 更新到 build 1214")
    }

    func testPageNoticeIsAToastMessage() throws {
        let js = NativeBridge.appUpdateIdle("可以更新了 \"build\" 1214")
        XCTAssertTrue(js.contains(#""type":"appUpdateIdle""#), js)
        XCTAssertTrue(js.contains(#""message":"可以更新了 \"build\" 1214""#), js)
    }

    /// The attention snapshot's suspicion time, as loomd writes it.
    func testAgentsFromTheAttentionSnapshot() throws {
        let json = #"{"run":"r","terminal":"t","ws":"w","workspace":"W","title":"","label":"Claude Code","profile":"cc","state":"working","interrupted":false,"stateText":"","stateStartedAt":"2026-11-06T01:00:00Z","backgroundCommands":0,"stuckSince":"2026-11-06T01:05:04.881561922Z"}"#
        let a = try JSONDecoder().decode(AttentionAgent.self, from: Data(json.utf8))
        let agent = AppUpdateAgent(a)
        XCTAssertEqual(agent.name, "Claude Code")
        XCTAssertEqual(agent.stuckSince?.timeIntervalSince1970 ?? 0, 1_793_927_104.88, accuracy: 0.01)
        XCTAssertNil(AppUpdateAgent(try JSONDecoder().decode(AttentionAgent.self, from: Data(json.replacingOccurrences(of: #","stuckSince":"2026-11-06T01:05:04.881561922Z""#, with: "").utf8))).stuckSince)
    }
}

final class AppUpdateImpactWiringTests: XCTestCase {
    func testReminderArmsWithoutStartingInstallation() throws {
        let source = try LoomSource.read("AppUpdateCenter.swift")
        let body = try LoomSource.slice(source, from: "func confirmAndInstall()", to: "private func runInstall(")
        let remind = try LoomSource.slice(body, from: "case .remindWhenIdle:", to: "return\n        }")
        XCTAssertTrue(remind.contains("idleWatch = AppUpdateIdleWatch(hosts: agentHosts(next: next))"), remind)
        XCTAssertTrue(remind.contains("flow.apply(.cancelled)"), remind)
        XCTAssertFalse(remind.contains("downloadStarted") || remind.contains("confirmed"), remind)
    }

    /// While waiting, the menu row lists the Agents still waited for, and a
    /// click transitions into `.confirming` before asking 「现在更新 / 取消提醒 / 继续等」
    /// so `.common`-mode timer ticks cannot re-enter or drop 「现在更新」.
    func testWaitingRowListsWhoAndAsksFirst() throws {
        let source = try LoomSource.read("AppUpdateCenter.swift")
        let menu = try LoomSource.slice(source, from: "var menuStatus: MenuBarUpdate?", to: "case .confirming(let offer)")
        XCTAssertTrue(menu.contains("remaining: idleWatch.remaining(agentHosts(next: offer.manifest.localLoomd))"), menu)
        let body = try LoomSource.slice(source, from: "func confirmAndInstall()", to: "private func runInstall(")
        let start = try XCTUnwrap(body.range(of: "guard flow.apply(.confirmationStarted)"))
        let waiting = try XCTUnwrap(body.range(of: "switch askWhileWaiting(watch.remaining(agentHosts(next: offer.manifest.localLoomd)))"))
        let confirmCall = try XCTUnwrap(body.range(of: "let choice = confirm(offer"))
        XCTAssertTrue(start.lowerBound < waiting.lowerBound, "must enter .confirming before blocking modal")
        XCTAssertTrue(waiting.lowerBound < confirmCall.lowerBound, "askWhileWaiting must still run before confirm")
        let cancel = try LoomSource.slice(body, from: "case .cancelReminder:", to: "case .keepWaiting:")
        XCTAssertTrue(cancel.contains("idleWatch = nil") && cancel.contains("flow.apply(.cancelled)") && cancel.contains("return"), cancel)
        let keep = try LoomSource.slice(body, from: "case .keepWaiting:", to: "// Acting on the offer")
        XCTAssertTrue(keep.contains("flow.apply(.cancelled)") && keep.contains("onChange?()") && keep.contains("agentsChanged()") && keep.contains("return"), keep)
    }

    func testConfirmingStateBlocksReentryAndRevertsOnCancel() {
        var flow = AppUpdateFlow()
        let manifest = AppUpdateManifest(arch: "arm64", build: "130", version: "0.2.0", size: 1,
                                         sha256: String(repeating: "c", count: 64), publishedAt: "2026-11-06T12:00:00Z", file: "a.zip")
        let offer = AppUpdateOffer(hostID: UUID(), hostName: "dev", manifest: manifest)
        XCTAssertTrue(flow.apply(.checkStarted))
        XCTAssertTrue(flow.apply(.found(offer)))
        XCTAssertFalse(flow.busy)

        XCTAssertTrue(flow.apply(.confirmationStarted))
        XCTAssertTrue(flow.busy, "confirming blocks timer checks while waiting modal is open")
        XCTAssertFalse(flow.apply(.confirmationStarted), "duplicate menu click cannot re-enter while modal is open")
        XCTAssertFalse(flow.apply(.checkStarted), "background check cannot preempt confirming")

        XCTAssertTrue(flow.apply(.cancelled))
        XCTAssertFalse(flow.busy)
        XCTAssertEqual(flow.phase, .available(offer))
    }

    /// The watch is re-evaluated on every menu-bar refresh (Agent and
    /// connection changes) and fires once: it clears itself before it tells
    /// the menu and the pages.
    func testReminderFiresOnceFromTheMenuBarRefresh() throws {
        XCTAssertTrue(try LoomSource.read("MenuBarCenter.swift").contains("AppUpdateCenter.shared.agentsChanged()"))
        let body = try LoomSource.slice(LoomSource.read("AppUpdateCenter.swift"), from: "func agentsChanged()", to: "private func announceIdle")
        let due = try XCTUnwrap(body.range(of: "guard watch.isDue(agentHosts(next: offer.manifest.localLoomd)) else { return }"))
        let clear = try XCTUnwrap(body.range(of: "idleWatch = nil"))
        let announce = try XCTUnwrap(body.range(of: "announceIdle(offer)"))
        XCTAssertTrue(due.lowerBound < clear.lowerBound && clear.lowerBound < announce.lowerBound, body)
        XCTAssertTrue(body.contains("case .available(let offer) = flow.phase"), body)
    }

    func testAgentHostsReadTheLiveSources() throws {
        let body = try LoomSource.slice(LoomSource.read("AppUpdateCenter.swift"), from: "private func agentHosts(next:", to: "private enum WaitingChoice")
        XCTAssertTrue(body.contains("attention?.online == true ? attention?.snapshot?.agents?.map(AppUpdateAgent.init) : nil"), body)
        XCTAssertTrue(body.contains("loomd = .unchanged"), body)
        XCTAssertTrue(body.contains("loomd = .local(current: current, next: next)"), body)
    }

    func testIdleWatchTracksOfferKeyTicksForStuckCutoffAndAnnouncesOnce() throws {
        let source = try LoomSource.read("AppUpdateCenter.swift")
        let tick = try LoomSource.slice(source, from: "private func tick()", to: "private func onlineSessions")
        let tickAgents = try XCTUnwrap(tick.range(of: "agentsChanged()"))
        let tickGuard = try XCTUnwrap(tick.range(of: "guard signingResolved"))
        XCTAssertLessThan(tickAgents.lowerBound, tickGuard.lowerBound, "tick must re-evaluate idle watch for 10m stuck cutoff before check guards")

        let runCheck = try LoomSource.slice(source, from: "switch decision {", to: "guard intent.manual else { return }")
        XCTAssertTrue(runCheck.contains("if idleWatchOffer != IdleWatchOfferKey(best) { clearIdleWatch() }"), runCheck)
        XCTAssertTrue(runCheck.contains("if idleWatch != nil { agentsChanged() }"), runCheck)
        XCTAssertGreaterThanOrEqual(runCheck.components(separatedBy: "clearIdleWatch()").count - 1, 4,
                                    "offer change, conflict, rejected, and up-to-date must all clear stale idle watch:\n\(runCheck)")

        let announce = try LoomSource.slice(source, from: "private func announceIdle(_ offer: AppUpdateOffer)", to: "private func alert(_ message: String)")
        XCTAssertFalse(announce.contains("for session in HostSessionCenter.shared.all"),
                       "must not broadcast one toast per bound session:\n\(announce)")
        XCTAssertTrue(announce.contains("LoomWindowController.current?.pushAppUpdateIdle(js)"), announce)
    }
}

extension AppUpdateImpactTests {
    func testWaitingText() {
        XCTAssertTrue(AppUpdateIdleWatch.waitingText(["「CN」lead（工作中）"]).hasPrefix("还在等 1 个 Agent：\n「CN」lead（工作中）"))
    }

    /// The manifest field loomd writes (localLoomd) decodes into the
    /// version the comparison uses.
    func testManifestCarriesOnlyTheLocalLoomd() throws {
        let json = #"{"arch":"arm64","build":"130","version":"0.2.0","size":1,"sha256":"\#(String(repeating: "c", count: 64))","publishedAt":"2026-11-06T12:00:00Z","file":"a.zip","localLoomd":{"version":"0.2.0","commit":"abc1234","ptyd":2,"build":130}}"#
        let m = try JSONDecoder().decode(AppUpdateManifest.self, from: Data(json.utf8))
        XCTAssertEqual(m.localLoomd, LoomdVersion(version: "0.2.0", commit: "abc1234", ptyd: 2, build: 130))
        XCTAssertNil(m.validate(arch: "arm64"))
        let bad = try JSONDecoder().decode(AppUpdateManifest.self, from: Data(json.replacingOccurrences(of: #""ptyd":2"#, with: #""ptyd":0"#).utf8))
        XCTAssertNotNil(bad.validate(arch: "arm64"))
    }
}
