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

    private func hello(build: Int, ptyd: Int = 1, commit: String = "old", version: String = "0.1.0") -> GatewayHello {
        GatewayHello(version: version, commit: commit, ptyd: ptyd, arch: "amd64", build: build)
    }

    /// FT138-01: the same comparison the relaunched app makes with the hello
    /// (UpgradePlan): what the reconnect does to each remote host's loomd.
    func testLoomdChangePerRemoteHost() {
        for (name, change, want) in [
            ("same build", AppUpdateLoomdChange.remote(hello: hello(build: 130, commit: "new", version: "0.2.0"), next: next, autoInstall: true), AppUpdateLoomdChange.unchanged),
            ("older Argo", .remote(hello: hello(build: 120), next: next, autoInstall: true), .upgrade(from: 120, to: 130)),
            ("ptyd protocol differs", .remote(hello: hello(build: 120, ptyd: 0), next: next, autoInstall: true), .ptyd(from: 0, to: 1)),
            ("auto upgrade off", .remote(hello: hello(build: 120, ptyd: 0), next: next, autoInstall: false), .autoOff),
            ("newer on the host", .remote(hello: hello(build: 140), next: next, autoInstall: true), .kept(running: 140)),
            ("package does not say", .remote(hello: hello(build: 120), next: nil, autoInstall: true), .unknown),
            ("local same", .local(current: next, next: next), .unchanged),
            ("local ptyd differs", .local(current: LoomdVersion(version: "0.1.0", commit: "old", ptyd: 0, build: 120), next: next), .ptyd(from: 0, to: 1)),
            ("local older", .local(current: LoomdVersion(version: "0.1.0", commit: "old", ptyd: 1, build: 120), next: next), .upgrade(from: 120, to: 130)),
        ] {
            XCTAssertEqual(change, want, name)
        }
    }

    func testLegacyFirstMigrationKeepsTheServiceAndNamesTheServerSteps() {
        for commit in ["fe55065f217e", "fe55065f217ec532c4a96b500cffcc9edc3f9f84"] {
            let old = hello(build: 4251, commit: commit, version: "1.0.15")
            for ptyd in [1, 2] {
                let next = LoomdVersion(version: "1.0.16", commit: "8ddda44123b9", ptyd: ptyd, build: 5000)
                let change = AppUpdateLoomdChange.remote(hello: old, next: next, autoInstall: true)
                XCTAssertFalse(change.replaces)
                XCTAssertFalse(change.interrupts)
                let hosts = [host(sg, "SG", [agent("resident")], change)]
                let text = AppUpdateImpact.text(hosts, now: now)
                let notice = LoomdSkew.notice(hello: old, manifest: Manifest(loomd: next, files: [:]))
                XCTAssertTrue(notice.map { text.contains($0.title) } ?? false, text)
                XCTAssertTrue(text.contains("「SG」") && text.contains("安装新版 Argo CLI"), text)
                XCTAssertTrue(text.contains("argo stop") && text.contains("argo serve --daemon"), text)
                XCTAssertFalse(text.contains("重连后会把") || text.contains("终端协议要换"), text)
                XCTAssertNil(AppUpdateIdleWatch(hosts: hosts, now: now))
                XCTAssertEqual(AppUpdateLoomdChange.remote(hello: old, next: next, autoInstall: false), .autoOff)
            }
        }
        let same = LoomdVersion(version: "1.0.15", commit: "fe55065f217ec532c4a96b500cffcc9edc3f9f84", ptyd: 1, build: 4251)
        XCTAssertEqual(AppUpdateLoomdChange.remote(hello: hello(build: 4251, commit: "fe55065f217e", version: "1.0.15"),
                                                  next: same, autoInstall: true), .unchanged)
    }

    /// The confirmation names the hosts whose terminals the reconnect ends
    /// first, then the hosts whose loomd it replaces, then the rest.
    func testConfirmationSaysWhatHappensOnEachHost() {
        let text = AppUpdateImpact.text([
            host(sg, "SG", [agent("a"), agent("b", "waiting")], .upgrade(from: 120, to: 130)),
            host(cn, "CN", [agent("c")], .ptyd(from: 1, to: 2)),
            host(local, "本地", local: true, [agent("d", "done")], .unchanged),
        ], now: now)
        let lines = text.components(separatedBy: "\n")
        XCTAssertEqual(lines.first, "「CN」的终端协议要换（v1 → v2）：重连升级 Argo 时会断开它上面的全部终端，其中 1 个 Agent 要在「全部续接」里接回来。")
        XCTAssertTrue(lines.contains("重连后会把「SG」的 Argo 从 build 120 换成 130（几秒，终端和 Agent 留在 ptyd 里）。"), text)
        XCTAssertTrue(lines.contains("其余远程上的 2 个 Agent（其中 1 个正在工作）在远程上继续运行，Argo 重启后自动重连。"), text)
        XCTAssertTrue(lines.contains("本地项目的 1 个 Agent 继续运行：退出 Argo 不会停止本地 Argo，新版自带的 Argo 和现在的一样。"), text)
        XCTAssertFalse(text.contains("不受影响"), "no blanket claim: \(text)")
    }

    func testConfirmationCasesThatChangeNothingOrCannotTell() {
        for (name, hosts, present, absent) in [
            ("nothing running, nothing changes", [host(sg, "SG", [])], ["现在没有正在运行的 Agent。"], ["argo"]),
            ("auto upgrade off", [host(sg, "SG", [agent("a")], .autoOff)], ["「SG」关闭了自动升级，Argo 不会被换。", "远程上的 1 个 Agent（其中 1 个正在工作）在远程上继续运行"], ["其余"]),
            ("newer on the host", [host(sg, "SG", [], .kept(running: 140))], ["「SG」上的 Argo（build 140）比新版自带的新，不会自动替换。"], []),
            ("package does not say", [host(sg, "SG", [agent("a")], .unknown)], ["发布包没有记录自带的 Argo 版本，无法判断「SG」的 Argo 会不会被换"], []),
            ("not connected", [host(sg, "SG", [agent("a")]), host(cn, "CN", nil, nil)], ["（未连接的远程没有计入）"], ["「CN」"]),
            ("local argo replaced", [host(local, "本地", local: true, [agent("a")], .upgrade(from: 120, to: 130))], ["新版打开本地项目时会把它换成 build 130、重启一次（几秒），终端和 Agent 留在 ptyd 里不中断。"], []),
            ("local terminals end", [host(local, "本地", local: true, [agent("a")], .ptyd(from: 1, to: 2))], ["本地的终端协议要换（v1 → v2）：新版打开本地项目时会断开本地的全部终端，其中 1 个 Agent 要在「全部续接」里接回来。"], ["本地项目的"]),
        ] as [(String, [AppUpdateAgentHost], [String], [String])] {
            let text = AppUpdateImpact.text(hosts, now: now)
            for p in present { XCTAssertTrue(text.contains(p), "\(name): missing \(p) in \(text)") }
            for a in absent { XCTAssertFalse(text.contains(a), "\(name): unexpected \(a) in \(text)") }
        }
    }

    /// FT146-02: only Agents the update would interrupt (a host whose ptyd
    /// changes) are waited for, and a run suspected stuck or looping for 10
    /// minutes does not count as working.
    func testTheReminderWaitsOnlyForAgentsTheUpdateInterrupts() throws {
        XCTAssertNil(AppUpdateIdleWatch(hosts: [host(sg, "SG", [agent("worker")], .upgrade(from: 120, to: 130)),
                                                host(local, "本地", local: true, [agent("w")], .unchanged)], now: now),
                     "nothing is interrupted: no reminder")
        XCTAssertNil(AppUpdateIdleWatch(hosts: [host(cn, "CN", [agent("loop", stuckFor: 30)], .ptyd(from: 1, to: 2))], now: now),
                     "a run stuck for 30 minutes is not working")
        let watch = try XCTUnwrap(AppUpdateIdleWatch(hosts: [
            host(cn, "CN", [agent("lead"), agent("young", stuckFor: 5)], .ptyd(from: 1, to: 2)),
            host(sg, "SG", [agent("resident worker")], .upgrade(from: 120, to: 130)),
        ], now: now))
        XCTAssertEqual(watch.remaining([host(cn, "CN", [agent("lead"), agent("young", stuckFor: 5)], .ptyd(from: 1, to: 2))], now: now),
                       ["「CN」lead（工作中）", "「CN」young（工作中）"])
        XCTAssertFalse(watch.isDue([host(cn, "CN", [agent("lead", "done"), agent("young", stuckFor: 5)], .ptyd(from: 1, to: 2))], now: now))
        XCTAssertTrue(watch.isDue([host(cn, "CN", [agent("lead", "done"), agent("young", stuckFor: 5)], .ptyd(from: 1, to: 2))],
                                  now: now.addingTimeInterval(5 * 60)), "the young suspicion reached 10 minutes")
        XCTAssertTrue(watch.isDue([host(cn, "CN", [agent("lead", "waiting")], .ptyd(from: 1, to: 2)),
                                   host(sg, "SG", [agent("resident worker")], .upgrade(from: 120, to: 130))], now: now),
                      "the resident worker on a host that is not interrupted does not block")
        XCTAssertFalse(watch.isDue([host(cn, "CN", nil, nil)], now: now), "offline is unknown, not idle")
        XCTAssertEqual(watch.remaining([host(cn, "CN", nil, nil)], now: now), ["「CN」未连接"])
        XCTAssertEqual(watch.remaining([], now: now), [], "a removed host absent from current must not deadlock the watch")
        XCTAssertTrue(watch.isDue([], now: now), "removing the only watched host makes the idle watch due")
        XCTAssertTrue(watch.isDue([host(cn, "CN", [agent("lead")], .unchanged)], now: now),
                      "another Mac already replaced CN's argo: nothing left to interrupt")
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
    /// The confirmation shows the per-host impact computed against the
    /// package's loomd; 「提醒我」 appears only when the update interrupts a
    /// busy Agent, arms the watch from the Agents at click time and installs
    /// nothing; the 「这次不升级」 checkbox turns automatic upgrade off for the
    /// named hosts; any later click on the offer clears a pending reminder.
    func testConfirmShowsImpactAndRemindArmsWithoutInstalling() throws {
        let source = try LoomSource.read("AppUpdateCenter.swift")
        let body = try LoomSource.slice(source,
                                        from: "func confirmAndInstall()", to: "private func runInstall(")
        XCTAssertTrue(body.contains("let hosts = agentHosts(next: next)"), body)
        XCTAssertTrue(body.contains("confirm(offer, impact: AppUpdateImpact.text(hosts), remind: AppUpdateIdleWatch(hosts: hosts) != nil,"), body)
        XCTAssertFalse(body.contains("keepRemoteLoomd("), body)
        let installBody = try LoomSource.slice(source, from: "private func runInstall(", to: "} catch {")
        let replaced = try XCTUnwrap(installBody.range(of: "AppUpdateInstaller.install("))
        let kept = try XCTUnwrap(installBody.range(of: "keepRemoteLoomd(skipRemote)"))
        let relaunch = try XCTUnwrap(installBody.range(of: "try scheduleRelaunch(currentApp)"))
        XCTAssertTrue(replaced.lowerBound < kept.lowerBound && kept.lowerBound < relaunch.lowerBound)
        let confirmBody = try LoomSource.slice(source, from: "case .remind:", to: "case .viewAll:")
        XCTAssertTrue(confirmBody.contains("ConfirmChoice(action: .remindWhenIdle, skipRemote: false)"), confirmBody)
        let clear = try XCTUnwrap(body.range(of: "idleWatch = nil\n        idleReady = false"))
        let ask = try XCTUnwrap(body.range(of: "let choice = confirm(offer"))
        XCTAssertTrue(clear.lowerBound < ask.lowerBound)
        let remind = try LoomSource.slice(body, from: "case .remindWhenIdle:", to: "return\n        }")
        XCTAssertTrue(remind.contains("idleWatch = AppUpdateIdleWatch(hosts: agentHosts(next: next))"), remind)
        XCTAssertTrue(remind.contains("flow.apply(.cancelled)"), remind)
        XCTAssertTrue(remind.contains("idleReady = idleWatch == nil") && remind.contains("if idleReady { announceIdle(offer) }"), remind)
        XCTAssertFalse(remind.contains("downloadStarted") || remind.contains("confirmed"), remind)
        let keep = try LoomSource.slice(LoomSource.read("AppUpdateCenter.swift"), from: "private func keepRemoteLoomd", to: "\n    }\n")
        XCTAssertTrue(keep.contains("host.autoInstall = false") && keep.contains("try HostStore.shared.save(host)"), keep)
    }

    /// While waiting, the menu row lists the Agents still waited for, and a
    /// click transitions into `.confirming` before asking 「现在更新 / 取消提醒 / 继续等」
    /// so `.common`-mode timer ticks cannot re-enter or drop 「现在更新」.
    func testWaitingRowListsWhoAndAsksFirst() throws {
        let source = try LoomSource.read("AppUpdateCenter.swift")
        let menu = try LoomSource.slice(source, from: "var menuStatus: MenuBarUpdate?", to: "case .confirming(let offer)")
        XCTAssertTrue(menu.contains("remaining: idleWatch.remaining(agentHosts(next: offer.manifest.remoteLoomd))"), menu)
        let body = try LoomSource.slice(source, from: "func confirmAndInstall()", to: "private func runInstall(")
        let start = try XCTUnwrap(body.range(of: "guard flow.apply(.confirmationStarted)"))
        let waiting = try XCTUnwrap(body.range(of: "switch askWhileWaiting(watch.remaining(agentHosts(next: offer.manifest.remoteLoomd)))"))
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
        let due = try XCTUnwrap(body.range(of: "guard watch.isDue(agentHosts(next: offer.manifest.remoteLoomd)) else { return }"))
        let clear = try XCTUnwrap(body.range(of: "idleWatch = nil"))
        let announce = try XCTUnwrap(body.range(of: "announceIdle(offer)"))
        XCTAssertTrue(due.lowerBound < clear.lowerBound && clear.lowerBound < announce.lowerBound, body)
        XCTAssertTrue(body.contains("case .available(let offer) = flow.phase"), body)
    }

    /// Agents come from the attention stream (unknown unless online); a
    /// remote host's loomd change from its live session's hello and its
    /// own auto-upgrade switch; the local one from the loomd this app carries.
    func testAgentHostsReadTheLiveSources() throws {
        let body = try LoomSource.slice(LoomSource.read("AppUpdateCenter.swift"), from: "private func agentHosts(next:", to: "private enum WaitingChoice")
        XCTAssertTrue(body.contains("attention?.online == true ? attention?.snapshot?.agents?.map(AppUpdateAgent.init) : nil"), body)
        XCTAssertTrue(body.contains("session.isOnline, let hello = session.gatewayHello"), body)
        XCTAssertTrue(body.contains(".remote(hello: hello, next: next, autoInstall: host.autoInstall)"), body)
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
    func testCheckboxAndWaitingTexts() {
        XCTAssertEqual(AppUpdateImpact.keepRemoteLabel(["SG", "CN"]),
                       "这次不升级「SG」、「CN」的 Argo（关闭自动升级，之后可在「管理远程…」里打开）")
        XCTAssertTrue(AppUpdateIdleWatch.waitingText(["「CN」lead（工作中）"]).hasPrefix("还在等 1 个 Agent：\n「CN」lead（工作中）"))
        XCTAssertTrue(AppUpdateLoomdChange.upgrade(from: 1, to: 2).replaces && AppUpdateLoomdChange.ptyd(from: 1, to: 2).replaces)
        XCTAssertFalse(AppUpdateLoomdChange.autoOff.replaces || AppUpdateLoomdChange.kept(running: 3).replaces || AppUpdateLoomdChange.unchanged.replaces)
    }

    /// The manifest field loomd writes (remoteLoomd) decodes into the
    /// version the comparison uses.
    func testManifestCarriesTheRemoteLoomd() throws {
        let json = #"{"arch":"arm64","build":"130","version":"0.2.0","size":1,"sha256":"\#(String(repeating: "c", count: 64))","publishedAt":"2026-11-06T12:00:00Z","file":"a.zip","remoteLoomd":{"version":"0.2.0","commit":"abc1234","ptyd":2,"build":130}}"#
        let m = try JSONDecoder().decode(AppUpdateManifest.self, from: Data(json.utf8))
        XCTAssertEqual(m.remoteLoomd, LoomdVersion(version: "0.2.0", commit: "abc1234", ptyd: 2, build: 130))
        XCTAssertNil(m.validate(arch: "arm64"))
        let bad = try JSONDecoder().decode(AppUpdateManifest.self, from: Data(json.replacingOccurrences(of: #""ptyd":2"#, with: #""ptyd":0"#).utf8))
        XCTAssertNotNil(bad.validate(arch: "arm64"))
    }
}
