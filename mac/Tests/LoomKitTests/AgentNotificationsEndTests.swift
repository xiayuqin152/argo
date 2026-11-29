import Foundation
import XCTest
@testable import LoomKit

/// FT74-01 (a CLI that ended without the user) and FT79-01 (a turn that ended
/// with a question) in the shell's notification rules.
final class AgentNotificationsEndTests: XCTestCase {
    private let host = UUID(uuidString: "22222222-2222-2222-2222-222222222222")!
    private let t0 = Date(timeIntervalSince1970: 1_700_000_000)

    private func agent(_ state: String, run: String = "run-1", terminal: String = "term-1",
                       interrupted: Bool = false, errorAt: String? = nil, end: String? = nil,
                       endText: String? = nil, unseen: Bool? = nil, asking: String? = nil, code: Int? = nil) -> AttentionAgent {
        AttentionAgent(run: run, terminal: terminal, ws: "ws-1", workspace: "支付", title: "修复登录",
                       label: "测试 CLI", profile: "fake", state: state, interrupted: interrupted,
                       stateStartedAt: "2026-11-06T08:00:00Z", errorAt: errorAt,
                       endReason: end, endText: endText ?? end.map { "原因 \($0)" }, endUnseen: unseen, asking: asking,
                       exitCode: code)
    }

    private func posts(_ effects: [AgentNotificationEffect]) -> [AgentNotification] {
        effects.compactMap { if case .post(let n) = $0 { return n } else { return nil } }
    }

    private func withdrawn(_ effects: [AgentNotificationEffect]) -> [String] {
        effects.flatMap { if case .withdraw(let ids) = $0 { return ids } else { return [] } }
    }

    @discardableResult
    private func update(_ n: inout AgentNotifier, _ agents: [AttentionAgent], visible: Set<String> = [],
                        settings: AgentNotificationSettings = .init(), at: TimeInterval = 0) -> [AgentNotificationEffect] {
        n.update(agents, questions: [], visible: visible, settings: settings, now: t0.addingTimeInterval(at))
    }

    // MARK: FT74-01

    /// A killed CLI's run turns error and gets an end reason in one snapshot:
    /// one 「意外退出了」 with the reason and 「可以续接」, not 「出错了」. The same
    /// snapshot again posts nothing; the relaunch withdraws it.
    func testAKilledCLINotifiesOnceAsAnUnexpectedExit() {
        var n = AgentNotifier(host: host)
        update(&n, [agent("working")])
        let killed = agent("error", errorAt: "e1", end: "signal:9", endText: "Agent 进程被信号 9（SIGKILL）结束；当时可用内存 3%", unseen: true)
        let posted = posts(update(&n, [killed], at: 1))
        XCTAssertEqual(posted.map(\.title), ["测试 CLI 意外退出了"])
        let notice = posted[0]
        XCTAssertEqual(notice.identifier, AttentionNotice.exitIdentifier(host: host, run: "run-1"))
        XCTAssertEqual(notice.body, "支付 · 修复登录\nAgent 进程被信号 9（SIGKILL）结束；当时可用内存 3%\n可以续接")
        XCTAssertEqual(notice.kind, .error)
        XCTAssertEqual(notice.target, AttentionTarget(host: host, ws: "ws-1", run: "run-1", terminal: "term-1"))
        XCTAssertEqual(update(&n, [killed], at: 2), [])
        XCTAssertEqual(withdrawn(update(&n, [agent("working")], at: 3)), [notice.identifier], "a relaunch withdraws it")
    }

    /// The process ending is what counts: an idle run killed at its prompt
    /// (state stays done) notifies too, an exit-0 crash as well.
    func testAnIdleRunThatEndsNotifiesWithoutAStateChange() {
        var n = AgentNotifier(host: host)
        update(&n, [agent("done"), agent("working", run: "run-2")])
        let effects = update(&n, [agent("done", end: "oom", unseen: true),
                                  agent("done", run: "run-2", interrupted: true, end: "exit", unseen: true, code: 1)], at: 1)
        XCTAssertEqual(posts(effects).map(\.identifier).sorted(),
                       ["run-1", "run-2"].map { AttentionNotice.exitIdentifier(host: host, run: $0) })
    }

    /// The user's own Esc (no end), closing the tab, a ptyd restart (the
    /// restore bar owns it) and a bare hangup say nothing; so does an exit
    /// the user is watching, or the 「需要你时通知」 switch off. BG105-01: a CLI that
    /// exits 0 (/exit, Ctrl+D, a one-shot Agent that finished) ended normally.
    func testEndsTheUserCausedOrSawStaySilent() {
        for code in [0, nil] as [Int?] {
            var n = AgentNotifier(host: host)
            update(&n, [agent("working")])
            XCTAssertEqual(posts(update(&n, [agent("done", interrupted: true, end: "exit", unseen: true, code: code)], at: 1)), [], "exit \(String(describing: code))")
            XCTAssertFalse(agent("done", end: "exit", code: code).unexpectedEnd)
        }
        for end in [nil, "user_close", "ptyd_restart", "hangup"] as [String?] {
            var n = AgentNotifier(host: host)
            update(&n, [agent("working")])
            update(&n, [agent("done", interrupted: true, end: end)], at: 1)
            XCTAssertEqual(n.tick(now: t0.addingTimeInterval(5)), [], "\(end ?? "Esc")")
        }
        var watched = AgentNotifier(host: host)
        update(&watched, [agent("working")])
        XCTAssertEqual(update(&watched, [agent("error", errorAt: "e", end: "signal:9")], visible: ["run-1"], at: 1), [])
        XCTAssertEqual(update(&watched, [agent("error", errorAt: "e", end: "signal:9")], at: 2), [], "seen when it happened")
        var off = AgentNotifier(host: host)
        update(&off, [agent("working")])
        XCTAssertEqual(update(&off, [agent("error", errorAt: "e", end: "signal:9")], settings: .init(needsYou: false), at: 1), [])
    }

    /// FT47-03's rule: three runs ending the same way within 20 s are one
    /// notice that opens the overview on the ended Agents; later ones update
    /// it without a sound.
    func testSimultaneousExitsBecomeOneNotice() {
        var n = AgentNotifier(host: host)
        let runs = ["a", "b", "c", "d"]
        update(&n, runs.map { agent("working", run: $0) })
        var shown = Set<String>()
        var all: [AgentNotification] = []
        for i in runs.indices {
            let state = runs.indices.map { j in
                j <= i ? agent("error", run: runs[j], errorAt: "e\(j)", end: "oom", endText: "内存不足，被系统结束（信号 9）；当时可用内存 \(j + 1)%")
                       : agent("working", run: runs[j])
            }
            for e in update(&n, state, at: Double(i) * 3) {
                switch e {
                case .post(let notice): shown.insert(notice.identifier); all.append(notice)
                case .withdraw(let ids): shown.subtract(ids)
                }
            }
        }
        let groups = all.filter { $0.title.hasSuffix("意外退出了") && $0.title.contains("个 Agent") }
        XCTAssertEqual(groups.map(\.title), ["3 个 Agent 意外退出了", "4 个 Agent 意外退出了"])
        XCTAssertEqual(groups.map(\.silent), [false, true])
        XCTAssertEqual(shown.count, 1)
        XCTAssertEqual(groups.last?.target?.view, AttentionTarget.exitedView)
        XCTAssertTrue(groups.last?.body.hasPrefix("内存不足，被系统结束（信号 9）\n") == true, groups.last?.body ?? "")
        XCTAssertTrue(groups.last?.body.hasSuffix("可以续接") == true)
    }

    /// A run lost on another ptyd has no terminal here: 「失联了」, and the
    /// click opens the workspace's session library, where it can be forked.
    func testALostRunPointsAtTheSessionLibrary() throws {
        var n = AgentNotifier(host: host)
        update(&n, [agent("working")])
        let lost = agent("working", terminal: "", end: "ptyd_lost", unseen: true)
        let notice = try XCTUnwrap(posts(update(&n, [lost], at: 1)).first)
        XCTAssertEqual(notice.title, "测试 CLI 与 Argo 失联了")
        XCTAssertTrue(notice.body.hasSuffix("可以在历史会话里分叉接着做"))
        XCTAssertEqual(notice.target, AttentionTarget(host: host, ws: "ws-1", run: "run-1", terminal: "", view: AttentionTarget.sessionsView))
        XCTAssertTrue(notice.target?.deliverable == true)
    }

    /// While loomd still scans the new ptyd for lost runs, a run missing from
    /// the snapshot is not deleted: its notices stay, and it can still come
    /// back as lost and be told so.
    func testAScanningSnapshotDoesNotForgetMissingRuns() throws {
        var center = AgentNotificationCenter()
        let json = { (agents: String, scanning: Bool) in
            Data(#"{"waiting":[],"errors":0,"agents":[\#(agents)],"unreadable":[],"scanning":\#(scanning)}"#.utf8)
        }
        let working = #"{"run":"run-1","terminal":"term-1","ws":"ws-1","workspace":"支付","title":"修复登录","label":"测试 CLI","profile":"fake","state":"working","interrupted":false,"stateText":"","stateStartedAt":"2026-11-06T08:00:00Z"}"#
        let lost = #"{"run":"run-1","terminal":"","ws":"ws-1","workspace":"支付","title":"修复登录","label":"测试 CLI","profile":"fake","state":"working","interrupted":false,"stateText":"","stateStartedAt":"2026-11-06T08:00:00Z","endReason":"ptyd_lost","endText":"x","endUnseen":true}"#
        let decode = { try JSONDecoder().decode(AttentionSnapshot.self, from: $0) }
        center.update(host: host, snapshot: try decode(json(working, false)), visible: [], settings: .init(), now: t0)
        XCTAssertEqual(center.update(host: host, snapshot: try decode(json("", true)), visible: [], settings: .init(), now: t0), [])
        let posted = posts(center.update(host: host, snapshot: try decode(json(lost, false)), visible: [], settings: .init(), now: t0))
        XCTAssertEqual(posted.map(\.title), ["测试 CLI 与 Argo 失联了"], "still known: told as lost, not a first sight")
    }

    // MARK: FT79-01

    /// A turn that ends with a question is 「在问你」 at once, in place of
    /// 「完成了」, under the 「需要你时通知」 switch and its sub-switch. Seeing the run
    /// or a new turn (asking gone) withdraws it.
    func testAQuestionAtTheEndOfATurnIsANeedsYouNotice() throws {
        var n = AgentNotifier(host: host)
        update(&n, [agent("working")])
        let asked = agent("done", asking: "要我 push 吗？")
        let notice = try XCTUnwrap(posts(update(&n, [asked], at: 1)).first)
        XCTAssertEqual(notice.title, "测试 CLI 在问你")
        XCTAssertEqual(notice.body, "支付 · 修复登录\n要我 push 吗？")
        XCTAssertEqual(notice.kind, .waiting)
        XCTAssertNil(notice.question, "no reply buttons: there is no native question to answer")
        XCTAssertEqual(n.tick(now: t0.addingTimeInterval(5)), [], "no 「完成了」 on top")
        XCTAssertEqual(update(&n, [asked], at: 6), [])
        XCTAssertEqual(withdrawn(update(&n, [agent("done")], at: 7)), [notice.identifier], "seen: asking cleared")

        // Sub-switch off: an ordinary completion.
        var off = AgentNotifier(host: host)
        update(&off, [agent("working")])
        XCTAssertEqual(update(&off, [asked], settings: .init(asking: false), at: 1), [])
        XCTAssertEqual(posts(off.tick(now: t0.addingTimeInterval(5))).map(\.title), ["测试 CLI 完成了"])
        // 「需要你时通知」 off: no question notice, the completion follows its own switch.
        var quiet = AgentNotifier(host: host)
        update(&quiet, [agent("working")])
        XCTAssertEqual(update(&quiet, [asked], settings: .init(needsYou: false, done: false), at: 1), [])
        XCTAssertEqual(quiet.tick(now: t0.addingTimeInterval(5)), [])
        // Watching when it ends: nothing.
        var watched = AgentNotifier(host: host)
        update(&watched, [agent("working")])
        XCTAssertEqual(update(&watched, [asked], visible: ["run-1"], at: 1), [])
    }

    /// The Dock badge counts runs that need the user: questions, turns ending
    /// with a question (when the sub-switch is on) and unseen unexpected
    /// ends that are not errors already (errors are counted on their own).
    func testTheBadgeCountsAskingAndUnseenUnexpectedEnds() throws {
        let data = try Data(contentsOf: URL(fileURLWithPath: #filePath).deletingLastPathComponent()
            .appendingPathComponent("Fixtures/attention-asking-and-killed.json"))
        struct Pair: Decodable { let previous: AttentionSnapshot; let snapshot: AttentionSnapshot }
        let pair = try JSONDecoder().decode(Pair.self, from: data)
        XCTAssertEqual(pair.snapshot.needsYouRuns(asking: true), 1, "asking; the killed run is an error, counted in errors")
        XCTAssertEqual(pair.snapshot.needsYouRuns(asking: false), 0)
        XCTAssertEqual(pair.snapshot.errors, 1)
        let idle = AttentionSnapshot(waiting: [], errors: 0, agents: [agent("done", end: "exit", unseen: true, code: 2),
                                                                     agent("done", run: "run-2", end: "exit", unseen: false, code: 2),
                                                                     agent("done", run: "run-4", end: "exit", unseen: true, code: 0),
                                                                     agent("done", run: "run-3", end: "user_close", unseen: true)],
                                     loading: nil, unreadable: [], races: nil, working: nil)
        XCTAssertEqual(idle.needsYouRuns(asking: true), 1, "only the unseen unexpected end")

        // The server's own snapshot posts both notices and no 「出错了」.
        var center = AgentNotificationCenter()
        center.update(host: host, snapshot: pair.previous, visible: [], settings: .init(), now: t0)
        let posted = posts(center.update(host: host, snapshot: pair.snapshot, visible: [], settings: .init(), now: t0))
        XCTAssertEqual(posted.map(\.title).sorted(), ["Fake CC 在问你", "Fake CC 意外退出了"])
    }

    // MARK: FT99-02

    /// A turn that agreed to come back (loomd's wakeAt) is not 「完成了」:
    /// no notice when it ends, and none if the time arrives within the 1.5 s
    /// done delay (the transcript is read after the Stop hook). The first
    /// snapshot's shape is the live JSON of TestAWakeupTurnIsDoneButNotCounted.
    func testAWakeupTurnSendsNoCompletion() throws {
        let json = #"{"run":"run-1","terminal":"term-1","ws":"ws-1","workspace":"支付","title":"修复登录","label":"测试 CLI","profile":"fake","state":"done","interrupted":false,"stateText":"已完成","stateStartedAt":"2026-11-06T08:00:00Z","backgroundCommands":0,"wakeAt":"2026-11-06T08:25:20.123Z"}"#
        let waking = try JSONDecoder().decode(AttentionAgent.self, from: Data(json.utf8))
        XCTAssertEqual(waking.wakeAt, "2026-11-06T08:25:20.123Z")
        var n = AgentNotifier(host: host)
        update(&n, [agent("working")])
        XCTAssertEqual(update(&n, [waking], at: 1), [])
        XCTAssertEqual(n.tick(now: t0.addingTimeInterval(5)), [], "no 「完成了」")
        var late = AgentNotifier(host: host)
        update(&late, [agent("working")])
        update(&late, [agent("done")], at: 1)
        update(&late, [waking], at: 1.5)
        XCTAssertEqual(late.tick(now: t0.addingTimeInterval(5)), [], "the time arrived inside the done delay")
        var plain = AgentNotifier(host: host)
        update(&plain, [agent("working")])
        update(&plain, [agent("done")], at: 1)
        XCTAssertEqual(posts(plain.tick(now: t0.addingTimeInterval(5))).map(\.title), ["测试 CLI 完成了"])
    }

    /// BG118-01: loomd drops wakeAt once the CLI exits (a -p worker that
    /// scheduled a wakeup and ended). If that happens after the done delay
    /// already held the notice back, the 「完成了」 is sent then; a new turn
    /// in between sends nothing.
    func testAWakeupThatCannotHappenStillCompletes() {
        let waking = AttentionAgent(run: "run-1", terminal: "term-1", ws: "ws-1", workspace: "支付", title: "修复登录",
                                    label: "测试 CLI", profile: "fake", state: "done", stateStartedAt: "2026-11-06T08:00:00Z",
                                    wakeAt: "2026-11-06T08:25:00Z")
        var n = AgentNotifier(host: host)
        update(&n, [agent("working")])
        update(&n, [waking], at: 1)
        XCTAssertEqual(n.tick(now: t0.addingTimeInterval(5)), [])
        XCTAssertEqual(posts(update(&n, [agent("done", end: "exit", code: 0)], at: 6)).map(\.title), ["测试 CLI 完成了"])
        XCTAssertEqual(update(&n, [agent("done", end: "exit", code: 0)], at: 7), [], "once")
        var busy = AgentNotifier(host: host)
        update(&busy, [agent("working")])
        update(&busy, [waking], at: 1)
        _ = busy.tick(now: t0.addingTimeInterval(5))
        update(&busy, [agent("working")], at: 6)
        XCTAssertEqual(posts(update(&busy, [agent("done")], at: 7)), [], "a new turn: its own done delay")
        XCTAssertEqual(posts(busy.tick(now: t0.addingTimeInterval(9))).map(\.title), ["测试 CLI 完成了"])
    }

    // MARK: FT74-02

    /// 「完成了」 says what was done: loomd's lastReply on the second line,
    /// under the 「完成时通知」 sub-switch (on by default). The reply of the
    /// latest snapshot wins when it arrives inside the done delay.
    func testACompletionQuotesTheLastReply() {
        let done = { (reply: String?) in
            AttentionAgent(run: "run-1", terminal: "term-1", ws: "ws-1", workspace: "支付", title: "修复登录",
                           label: "测试 CLI", profile: "fake", state: "done", stateStartedAt: "2026-11-06T08:00:00Z", lastReply: reply)
        }
        var n = AgentNotifier(host: host)
        update(&n, [agent("working")])
        update(&n, [done(nil)], at: 1)
        update(&n, [done("修好了登录超时，测试全过。")], at: 1.2)
        XCTAssertEqual(posts(n.tick(now: t0.addingTimeInterval(5))).map(\.body), ["支付 · 修复登录\n修好了登录超时，测试全过。"])
        var off = AgentNotifier(host: host)
        update(&off, [agent("working")])
        update(&off, [done("修好了")], settings: .init(reply: false), at: 1)
        XCTAssertEqual(posts(off.tick(now: t0.addingTimeInterval(5))).map(\.body), ["支付 · 修复登录"])
    }

    /// The sub-switch is stored per host next to the two others, on by
    /// default, and a per-Agent level keeps it.
    func testTheAskingSwitchIsStoredAndKeptByLevels() throws {
        let defaults = try XCTUnwrap(UserDefaults(suiteName: "loom-test-\(UUID().uuidString)"))
        let store = AgentNotificationSettingsStore(defaults: defaults, prefix: "t")
        XCTAssertTrue(store.settings(for: host).asking)
        XCTAssertTrue(store.settings(for: host).reply)
        store.set(.init(needsYou: true, done: false, asking: false, reply: false), for: host)
        XCTAssertEqual(store.settings(for: host), .init(needsYou: true, done: false, asking: false, reply: false))
        XCTAssertFalse(AgentNotificationSettings(reply: false).applying("all").reply)
        XCTAssertFalse(AgentNotificationSettings(asking: false).applying("all").asking)
        XCTAssertFalse(AgentNotificationSettings(asking: false).applying("needs").asking)
    }

    /// Sounds and volumes persist with the switches. Per-Agent levels change
    /// only whether a class notifies, never which sound the user selected.
    func testSoundPreferencesAreStoredAndKeptByLevels() throws {
        let suite = "loom-test-\(UUID().uuidString)"
        let defaults = try XCTUnwrap(UserDefaults(suiteName: suite))
        defer { defaults.removePersistentDomain(forName: suite) }
        let store = AgentNotificationSettingsStore(defaults: defaults, prefix: "t")
        XCTAssertEqual(store.settings(for: host).sound(for: .waiting).sound, .systemDefault)
        XCTAssertEqual(store.settings(for: host).sound(for: .done).sound, .none)

        let chosen = AgentNotificationSettings(needsYou: false, done: true, asking: false, reply: false,
                                               needsYouSound: .hero, needsYouVolume: 65,
                                               doneSound: .submarine, doneVolume: 25)
        store.set(chosen, for: host)
        XCTAssertEqual(AgentNotificationSettingsStore(defaults: defaults, prefix: "t").settings(for: host), chosen)
        XCTAssertEqual(chosen.sound(for: .error).sound, .hero)
        XCTAssertEqual(chosen.sound(for: .error).volume, 65)
        XCTAssertEqual(chosen.sound(for: .done).sound, .submarine)
        XCTAssertEqual(chosen.sound(for: .done).volume, 25)
        for level in ["all", "needs"] {
            let applied = chosen.applying(level)
            XCTAssertEqual(applied.sound(for: .waiting).sound, .hero)
            XCTAssertEqual(applied.sound(for: .done).sound, .submarine)
            XCTAssertEqual(applied.needsYouVolume, 65)
            XCTAssertEqual(applied.doneVolume, 25)
        }
        store.remove(host: host)
        XCTAssertEqual(store.settings(for: host), .init())

        XCTAssertEqual(AgentNotificationSettings(needsYouVolume: -1, doneVolume: 101).needsYouVolume, 0)
        XCTAssertEqual(AgentNotificationSettings(needsYouVolume: -1, doneVolume: 101).doneVolume, 100)
        XCTAssertEqual(Set(AgentNotificationSound.allCases).count, 7)
        XCTAssertEqual(AgentNotificationSound.hero.soundName, "Hero")
        XCTAssertNil(AgentNotificationSound.none.soundName)
    }
}
