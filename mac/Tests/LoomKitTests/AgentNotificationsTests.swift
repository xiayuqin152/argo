import Foundation
import XCTest
@testable import LoomKit

final class AgentNotificationsTests: XCTestCase {
    private let host = UUID(uuidString: "11111111-1111-1111-1111-111111111111")!
    private let t0 = Date(timeIntervalSince1970: 1_700_000_000)

    private func agent(_ state: String, run: String = "run-1", interrupted: Bool = false,
                       started: String = "2026-11-04T08:00:00Z", errorAt: String? = nil,
                       error: String? = nil, stateText: String = "", background: Int? = nil,
                       notify: String? = nil, budgetAt: String? = nil,
                       budgetText: String? = "已运行 31 分钟，超过 30 分钟预算") -> AttentionAgent {
        AttentionAgent(run: run, terminal: "term-1", ws: "ws-1", workspace: "支付", title: "修复登录",
                       label: "测试 CLI", profile: "fake", state: state, interrupted: interrupted,
                       stateText: stateText, stateStartedAt: started, errorAt: errorAt,
                       error: error, backgroundCommands: background, notify: notify,
                       budgetAt: budgetAt, budgetKind: budgetAt == nil ? nil : "minutes", budgetText: budgetText)
    }

    private func question(run: String = "run-1", id: String = "q1", agent: String = "") -> AttentionQuestion {
        AttentionQuestion(run: run, terminal: "term-1", ws: "ws-1", workspace: "支付", title: "修复登录",
                          agent: agent, question: "要不要继续？", options: ["继续", "停止"], questionID: id)
    }

    func testNewDecisionWaitingNotifiesOnceEvenWithoutEarlierRun() {
        var notifier = AgentNotifier(host: host)
        let decision = AttentionAgent(run: "debate:d1", terminal: "term-1", ws: "ws-1", workspace: "支付", title: "对抗审阅", state: "waiting", notifyNewWaiting: true)
        let q = question(run: decision.run)
        XCTAssertTrue(notifier.update([], questions: [], visible: [], settings: .init(), now: t0).isEmpty)
        XCTAssertEqual(posts(notifier.update([decision], questions: [q], visible: [], settings: .init(), now: t0)).count, 1)
        XCTAssertTrue(notifier.update([decision], questions: [q], visible: [], settings: .init(), now: t0).isEmpty)
        // Restart/reconnect starts with a baseline; old waiting work is history.
        var restarted = AgentNotifier(host: host)
        XCTAssertTrue(restarted.update([decision], questions: [q], visible: [], settings: .init(), now: t0).isEmpty)
        XCTAssertTrue(restarted.update([decision], questions: [q], visible: [], settings: .init(), now: t0).isEmpty)
    }

    func testNewDecisionWaitingSurvivesStaleSnapshotAndRespectsVisibilityAndFirstSnapshot() {
        let decision = AttentionAgent(run: "debate:d1", terminal: "term-1", ws: "ws-1", workspace: "支付", title: "对抗审阅",
                                      state: "waiting", notifyNewWaiting: true)
        let q = question(run: decision.run)

        // 1) A fresh: false snapshot after baseline must not poison handledWaiting (O1).
        var deferred = AgentNotifier(host: host)
        XCTAssertTrue(deferred.update([], questions: [], visible: [], settings: .init(), now: t0).isEmpty)
        XCTAssertTrue(deferred.update([decision], questions: [q], visible: [], settings: .init(), now: t0, fresh: false).isEmpty)
        XCTAssertEqual(posts(deferred.update([decision], questions: [q], visible: [], settings: .init(), now: t0, fresh: true)).count, 1)
        XCTAssertTrue(deferred.update([decision], questions: [q], visible: [], settings: .init(), now: t0, fresh: true).isEmpty)

        // 2) Viewing the run during the fresh: false snapshot acknowledges it so leaving does not remind.
        var viewed = AgentNotifier(host: host)
        XCTAssertTrue(viewed.update([], questions: [], visible: [], settings: .init(), now: t0).isEmpty)
        XCTAssertTrue(viewed.update([decision], questions: [q], visible: [decision.run], settings: .init(), now: t0, fresh: false).isEmpty)
        XCTAssertTrue(viewed.update([decision], questions: [q], visible: [], settings: .init(), now: t0, fresh: true).isEmpty)

        // 3) Pre-existing waiting work seen on firstSnapshot with fresh: false stays suppressed history.
        var restarted = AgentNotifier(host: host)
        XCTAssertTrue(restarted.update([decision], questions: [q], visible: [], settings: .init(), now: t0, fresh: false).isEmpty)
        XCTAssertTrue(restarted.update([decision], questions: [q], visible: [], settings: .init(), now: t0, fresh: true).isEmpty)
    }

    private func posts(_ effects: [AgentNotificationEffect]) -> [AgentNotification] {
        effects.compactMap { if case .post(let n) = $0 { return n } else { return nil } }
    }

    private func withdrawn(_ effects: [AgentNotificationEffect]) -> [String] {
        effects.flatMap { if case .withdraw(let ids) = $0 { return ids } else { return [] } }
    }

    private func fixture(_ name: String) throws -> Data {
        try Data(contentsOf: URL(fileURLWithPath: #filePath).deletingLastPathComponent()
            .appendingPathComponent("Fixtures/\(name)"))
    }

    @discardableResult
    private func update(_ notifier: inout AgentNotifier, _ agents: [AttentionAgent],
                        questions: [AttentionQuestion] = [], visible: Set<String> = [],
                        settings: AgentNotificationSettings = .init(), now: Date? = nil,
                        complete: Bool = true, unreadable: Set<String> = [],
                        fresh: Bool = true, visibleTerminals: Set<String> = []) -> [AgentNotificationEffect] {
        notifier.update(agents, questions: questions, visible: visible, settings: settings,
                        now: now ?? t0, complete: complete, unreadable: unreadable,
                        fresh: fresh, visibleTerminals: visibleTerminals)
    }

    func testFirstSightNeverNotifies() {
        var n = AgentNotifier(host: host)
        XCTAssertEqual(update(&n, [agent("waiting", run: "w")],
                              questions: [question(run: "w")]), [])
        XCTAssertEqual(update(&n, [agent("error", run: "e", errorAt: "e1", error: "boom")]), [])
        XCTAssertEqual(update(&n, [agent("done", run: "d")]), [])
        XCTAssertEqual(n.nextDeadline, nil, "a done seen for the first time is not a new completion")
    }

    func testHandStartedCLIUsesTerminalVisibilityAndOneWaitingNotification() {
        var n = AgentNotifier(host: host)
        let run = "unmanaged:term-1"
        let q = AttentionQuestion(run: run, terminal: "term-1", ws: "ws-1", workspace: "支付", title: "手动 Codex",
                                  question: "继续吗？", questionID: "manual-q", terminalOnly: "请在终端里回答")
        update(&n, [agent("working", run: run)], visibleTerminals: ["term-1"])
        XCTAssertTrue(posts(update(&n, [agent("waiting", run: run)], questions: [q], visibleTerminals: ["term-1"])).isEmpty)
        let notices = posts(update(&n, [agent("waiting", run: run)], questions: [q]))
        XCTAssertTrue(notices.isEmpty, "viewing acknowledges the manual CLI question")
        let next = AttentionQuestion(run: run, terminal: "term-1", ws: "ws-1", workspace: "Payments", title: "Manual Codex",
                                     question: "Continue?", questionID: "manual-q2", terminalOnly: "Answer in the terminal", unread: true)
        let fresh = posts(update(&n, [agent("waiting", run: run)], questions: [next]))
        XCTAssertEqual(fresh.count, 1)
        XCTAssertEqual(fresh.first?.target?.terminal, "term-1")
        XCTAssertEqual(fresh.first?.target?.run, run)
        XCTAssertTrue(posts(update(&n, [agent("waiting", run: run)], questions: [q])).isEmpty)
    }

    func testWaitingNotifiesOnceWhenTheRunStartsWaiting() {
        var n = AgentNotifier(host: host)
        update(&n, [agent("working")])
        let effects = update(&n, [agent("waiting")], questions: [question()])
        XCTAssertEqual(posts(effects).map(\.kind), [.waiting])
        XCTAssertEqual(posts(effects).first?.identifier, "loom.waiting.\(host.uuidString).run-1..q1")
        XCTAssertEqual(update(&n, [agent("waiting")], questions: [question()]), [], "the same question is one event")
    }

    func testDoneWaitsOnePointFiveSecondsAndIsCancelledByWorking() {
        var n = AgentNotifier(host: host)
        update(&n, [agent("working")])
        let scheduled = update(&n, [agent("done")], now: t0)
        XCTAssertEqual(posts(scheduled), [])
        XCTAssertEqual(n.nextDeadline, t0.addingTimeInterval(1.5))

        let cancelled = update(&n, [agent("working")], now: t0.addingTimeInterval(1.0))
        XCTAssertEqual(withdrawn(cancelled), [], "nothing was delivered yet")
        XCTAssertEqual(n.nextDeadline, nil)
        XCTAssertEqual(n.tick(now: t0.addingTimeInterval(3)), [])

        update(&n, [agent("done")], now: t0.addingTimeInterval(4))
        XCTAssertEqual(posts(n.tick(now: t0.addingTimeInterval(5))), [], "still inside the delay")
        let fired = n.tick(now: t0.addingTimeInterval(5.6))
        XCTAssertEqual(posts(fired).map(\.identifier), ["loom.done.\(host.uuidString).run-1"])
        XCTAssertEqual(posts(fired).first?.kind, .done)
        XCTAssertEqual(n.tick(now: t0.addingTimeInterval(9)), [], "one completion is one notification")
    }

    func testErrorNotifiesOncePerIdentityAndFollowsTheNeedsYouSwitch() {
        var n = AgentNotifier(host: host)
        update(&n, [agent("working")])
        let first = update(&n, [agent("error", errorAt: "e1", error: "额度用尽\n第二行", stateText: "额度用尽")])
        XCTAssertEqual(posts(first).map(\.kind), [.error])
        XCTAssertTrue(posts(first)[0].body.contains("额度用尽：额度用尽"), posts(first)[0].body)
        XCTAssertFalse(posts(first)[0].body.contains("第二行"), "only the failure's first line")

        XCTAssertEqual(update(&n, [agent("error", errorAt: "e1", error: "额度用尽")]), [], "same error, one notice")
        update(&n, [agent("working")])
        XCTAssertEqual(update(&n, [agent("error", errorAt: "e1", error: "额度用尽")]), [])

        update(&n, [agent("working")])
        let next = update(&n, [agent("error", errorAt: "e2", error: "断流")])
        XCTAssertEqual(posts(next).map(\.identifier), ["loom.error.\(host.uuidString).run-1"])
        XCTAssertEqual(posts(next).count, 1)

        // N-12: the first switch is 「需要你时通知（提问、出错）」; turning
        // it off silences errors even when completions stay on.
        update(&n, [agent("working")])
        let silenced = update(&n, [agent("error", errorAt: "e3", error: "boom")],
                              settings: .init(needsYou: false, done: true))
        XCTAssertEqual(posts(silenced), [])
    }

    func testQuestionSeenWhileWatchingStaysAcknowledgedWhenTheUserLeaves() {
        var n = AgentNotifier(host: host)
        update(&n, [agent("working")])
        XCTAssertEqual(update(&n, [agent("waiting")], questions: [question()], visible: ["run-1"]), [],
                       "not while the user is reading it")

        let left = update(&n, [agent("waiting")], questions: [question()], visible: [])
        XCTAssertTrue(posts(left).isEmpty, "the same viewed question must not remind after leaving")

        XCTAssertEqual(update(&n, [agent("waiting")], questions: [question()], visible: []), [],
                       "already acknowledged")
    }

    func testReadMarkersWithdrawOnlyTheirExactQuestionAndNewIDsRemind() {
        var n = AgentNotifier(host: host)
        update(&n, [agent("working")])
        let first = posts(update(&n, [agent("waiting")], questions: [question(id: "q1"), question(id: "q2", agent: "member")]))
        XCTAssertEqual(first.count, 2)
        let seen = AttentionQuestion(run: "run-1", terminal: "term-1", ws: "ws-1", workspace: "Payments", title: "Task",
                                     question: "Continue?", questionID: "q1", unread: false)
        let marked = update(&n, [agent("waiting")], questions: [seen, question(id: "q2", agent: "member")])
        XCTAssertEqual(withdrawn(marked), ["loom.waiting.\(host.uuidString).run-1..q1"])
        XCTAssertTrue(posts(marked).isEmpty)
        let next = posts(update(&n, [agent("waiting")], questions: [seen, question(id: "q3", agent: "member")]))
        XCTAssertEqual(next.count, 1)
        XCTAssertEqual(next.first?.question?.questionID, "q3")
    }

    func testVisibilityOnlyUpdateAcknowledgesTheCurrentQuestion() {
        var n = AgentNotifier(host: host)
        update(&n, [agent("working")])
        update(&n, [agent("waiting")], questions: [question()])
        _ = update(&n, [agent("waiting")], questions: [question()], visible: ["run-1"], fresh: false)
        XCTAssertTrue(posts(update(&n, [agent("waiting")], questions: [question()])).isEmpty)
        XCTAssertEqual(posts(update(&n, [agent("waiting")], questions: [question(id: "q2")])).count, 1)
    }

    func testDoneSeenWhileWatchingIsNotDeliveredAfterLeaving() {
        var n = AgentNotifier(host: host)
        update(&n, [agent("working")])
        update(&n, [agent("done")], visible: ["run-1"], now: t0)
        XCTAssertEqual(n.tick(now: t0.addingTimeInterval(2)), [], "still watched when the delay fires")
        update(&n, [agent("done")], visible: [], now: t0.addingTimeInterval(3))
        XCTAssertEqual(n.tick(now: t0.addingTimeInterval(5)), [], "a completion seen is never replayed")
    }

    func testWatchingWithdrawsAlreadyDeliveredNotices() {
        var n = AgentNotifier(host: host)
        update(&n, [agent("working")])
        let waiting = posts(update(&n, [agent("waiting")], questions: [question()]))
        XCTAssertEqual(waiting.count, 1)
        let gone = update(&n, [agent("waiting")], questions: [question()], visible: ["run-1"])
        XCTAssertEqual(withdrawn(gone), waiting.map(\.identifier))
    }

    func testLeavingAStateWithdrawsThatStatesNotice() {
        var n = AgentNotifier(host: host)
        update(&n, [agent("working")])
        let waiting = posts(update(&n, [agent("waiting")], questions: [question()]))
        let leftWaiting = update(&n, [agent("working")])
        XCTAssertEqual(withdrawn(leftWaiting), waiting.map(\.identifier), "answering withdraws the question and its buttons")

        update(&n, [agent("done")], now: t0)
        let done = posts(n.tick(now: t0.addingTimeInterval(2)))
        XCTAssertEqual(done.map(\.identifier), ["loom.done.\(host.uuidString).run-1"])
        let leftDone = update(&n, [agent("working")], now: t0.addingTimeInterval(3))
        XCTAssertEqual(withdrawn(leftDone), ["loom.done.\(host.uuidString).run-1"])
    }

    func testErrorAndDoneShareTheFixedIdentifiersPerRun() {
        var n = AgentNotifier(host: host)
        update(&n, [agent("working")])
        let e1 = posts(update(&n, [agent("error", errorAt: "e1", error: "x")]))
        update(&n, [agent("working")])
        let e2 = posts(update(&n, [agent("error", errorAt: "e2", error: "y")]))
        XCTAssertEqual(e1[0].identifier, e2[0].identifier, "one run keeps only its latest error notice")
    }

    func testEveryQuestionOfOneRunIsDeliveredWithItsOwnIdentity() {
        var n = AgentNotifier(host: host)
        update(&n, [agent("working")])
        let effects = update(&n, [agent("waiting")],
                             questions: [question(id: "q1"), question(id: "q2", agent: "child")])
        let ids = posts(effects).map(\.identifier)
        XCTAssertEqual(ids.count, 2)
        XCTAssertEqual(Set(ids).count, 2)
        XCTAssertTrue(ids[1].contains("child"))
    }

    func testAnsweredQuestionIsWithdrawnWhileTheRunKeepsWaiting() {
        var n = AgentNotifier(host: host)
        update(&n, [agent("working")])
        let posted = posts(update(&n, [agent("waiting")],
                                  questions: [question(id: "q1"), question(id: "q2", agent: "child")]))
        XCTAssertEqual(posted.count, 2)
        let effects = update(&n, [agent("waiting")], questions: [question(id: "q1")])
        XCTAssertEqual(withdrawn(effects), [posted[1].identifier],
                       "the answered question's notice and buttons go away")
        XCTAssertEqual(posts(effects), [], "the remaining question was already notified")
    }

    func testSwitchesSplitNeedsYouFromDoneAndKeepTheTerminalSignalWithDone() {
        var n = AgentNotifier(host: host)
        update(&n, [agent("working")])
        let waiting = update(&n, [agent("waiting")], questions: [question()],
                             settings: .init(needsYou: true, done: false))
        XCTAssertEqual(posts(waiting).map(\.kind), [.waiting])

        update(&n, [agent("working")])
        let done = update(&n, [agent("done")], settings: .init(needsYou: true, done: false))
        XCTAssertEqual(done, [])
        XCTAssertEqual(n.tick(now: t0.addingTimeInterval(2)), [])

        update(&n, [agent("working")])
        XCTAssertEqual(update(&n, [agent("waiting")], questions: [question(id: "q2")],
                              settings: .init(needsYou: false, done: true)), [])
    }

    // MARK: FT18-01: per-Agent levels

    /// loomd's notify.Personal reads the same table.
    func testLevelsApplyTheSharedTable() throws {
        let root = try XCTUnwrap(JSONSerialization.jsonObject(with: fixture("notify-levels.json")) as? [String: Any])
        let cases = try XCTUnwrap(root["cases"] as? [[String: Any]])
        XCTAssertEqual(cases.count, 16)
        for c in cases {
            let level = try XCTUnwrap(c["level"] as? String)
            let want = try XCTUnwrap(c["want"] as? [String: Bool])
            let host = AgentNotificationSettings(needsYou: try XCTUnwrap(c["needsYou"] as? Bool),
                                                 done: try XCTUnwrap(c["done"] as? Bool))
            XCTAssertEqual(host.applying(level.isEmpty ? nil : level),
                           AgentNotificationSettings(needsYou: want["needsYou"]!, done: want["done"]!), "\(c)")
        }
    }

    /// One snapshot, three runs: each run's done and question follow its own
    /// level, not the host's switches.
    func testEachRunFollowsItsOwnLevel() {
        var n = AgentNotifier(host: host)
        let runs: [(String, String?)] = [("follow", nil), ("all", "all"), ("needs", "needs")]
        let quiet = AgentNotificationSettings(needsYou: false, done: false)
        update(&n, runs.map { agent("working", run: $0.0, notify: $0.1) }, settings: quiet)
        update(&n, runs.map { agent("done", run: $0.0, notify: $0.1) }, settings: quiet)
        XCTAssertEqual(posts(n.tick(now: t0.addingTimeInterval(2))).map(\.identifier),
                       [AttentionNotice.doneIdentifier(host: host, run: "all")])
        update(&n, runs.map { agent("working", run: $0.0, notify: $0.1) }, settings: quiet)
        let asked = update(&n, runs.map { agent("waiting", run: $0.0, notify: $0.1) },
                           questions: runs.map { question(run: $0.0) }, settings: quiet)
        XCTAssertEqual(Set(posts(asked).compactMap(\.target?.run)), ["all", "needs"])
        // The other entries obey the level too.
        XCTAssertEqual(posts(n.externalNotice(.autoResumeStopped, agent: agent("error", run: "needs", notify: "needs"),
                                              identity: "e1", settings: quiet)).count, 1)
        // An SCM build the Agent submitted (FT108-01): its failure is a
        // "needs you" notice, its pass a "done" one.
        let needs = agent("working", run: "needs", notify: "needs")
        XCTAssertEqual(posts(n.scmBuild(agent: needs, build: "b1", ok: false, title: "t", body: "b", settings: quiet)).count, 1)
        XCTAssertEqual(posts(n.scmBuild(agent: needs, build: "b2", ok: true, title: "t", body: "b", settings: quiet)), [])
        let signal = TerminalSignalMessage(body: ["kind": "done", "terminal": "tu", "notify": "needs"])!
        var center = AgentNotificationCenter()
        XCTAssertEqual(center.terminalSignal(host: host, message: signal, visibleTerminals: [], settings: .init()), [])
    }

    // MARK: FT47-03: one notice for one upstream failure

    /// Six runs fail with the same first line inside 20 s (only request ids and
    /// times differ). The first two notify on their own; the third replaces
    /// both with one group notice, later ones update it without a sound, and
    /// the notification center ends with exactly one entry.
    func testSimultaneousSameErrorsBecomeOneNotice() {
        var n = AgentNotifier(host: host)
        let runs = (1...6).map { "run-\($0)" }
        update(&n, runs.map { agent("working", run: $0) })
        var shown = Set<String>()
        var effects: [AgentNotificationEffect] = []
        var failed: [AttentionAgent] = []
        for (i, _) in runs.enumerated() {
            failed = runs.prefix(i + 1).map { r in
                agent("error", run: r, errorAt: "2026-11-06T08:00:0\(runs.firstIndex(of: r)!)Z",
                      error: "503 Service Unavailable (request id 3f9a\(runs.firstIndex(of: r)!)c0de77aa) at 08:00:0\(runs.firstIndex(of: r)!)")
            } + runs.dropFirst(i + 1).map { agent("working", run: $0) }
            let step = update(&n, failed, now: t0.addingTimeInterval(Double(i) * 3))
            effects += step
            for e in step {
                switch e {
                case .post(let notice): shown.insert(notice.identifier)
                case .withdraw(let ids): shown.subtract(ids)
                }
            }
        }
        let group = AttentionNotice.errorGroupIdentifier(host: host, key: AgentNotifier.errorKey("503 Service Unavailable (request id 3f9a0c0de77aa) at 08:00:00"))
        XCTAssertEqual(shown, [group])
        let groupPosts = posts(effects).filter { $0.identifier == group }
        XCTAssertEqual(groupPosts.map(\.title), (3...6).map { "\($0) 个 Agent 同时出错" })
        XCTAssertEqual(groupPosts.map(\.silent), [false, true, true, true])
        XCTAssertEqual(groupPosts.first?.target?.view, "errors")
        XCTAssertTrue(groupPosts.last?.body.hasPrefix("503 Service Unavailable") == true)

        // Every run keeps its own error state: leaving error drops the run, the
        // last one out withdraws the group.
        var rest = failed
        for i in runs.indices {
            rest[i] = agent("working", run: runs[i])
            let out = withdrawn(update(&n, rest, now: t0.addingTimeInterval(30)))
            XCTAssertEqual(out.contains(group), i == runs.count - 1, "after \(i + 1) recovered")
        }
    }

    /// Different first lines, fewer than three runs, or a gap longer than the
    /// window keep one notice per run.
    func testUnrelatedOrSpreadOutErrorsStaySeparate() {
        var n = AgentNotifier(host: host)
        let runs = ["a", "b", "c", "d"]
        update(&n, runs.map { agent("working", run: $0) })
        let texts = ["503 Service Unavailable", "exit status 2", "503 Service Unavailable", "503 Service Unavailable"]
        let at: [TimeInterval] = [0, 1, 2, 40]
        var ids: [String] = []
        for i in runs.indices {
            let state = runs.indices.map { j in j <= i ? agent("error", run: runs[j], errorAt: "e\(j)", error: texts[j]) : agent("working", run: runs[j]) }
            ids += posts(update(&n, state, now: t0.addingTimeInterval(at[i]))).map(\.identifier)
        }
        XCTAssertEqual(ids, runs.map { AttentionNotice.errorIdentifier(host: host, run: $0) })
    }

    func testATargetIsDeliverableAsARunOrAsTheErrorsView() {
        XCTAssertTrue(AttentionTarget(host: host, ws: "w", run: "r", terminal: "t").deliverable)
        XCTAssertTrue(AttentionTarget(host: host, ws: "", run: "", terminal: "", view: AttentionTarget.errorsView).deliverable)
        XCTAssertFalse(AttentionTarget(host: host, ws: "w", run: "", terminal: "t").deliverable)
        XCTAssertFalse(AttentionTarget(host: host, ws: "", run: "", terminal: "", view: "other").deliverable)
        // FT56-03: a race notice names its comparison, not a run.
        XCTAssertTrue(AttentionTarget(host: host, ws: "w", run: "", terminal: "", race: "race-1").deliverable)
        XCTAssertFalse(AttentionTarget(host: host, ws: "w", run: "", terminal: "", race: "").deliverable)
    }

    func testErrorKeyDropsIdsAndTimesButKeepsStatusCodes() {
        XCTAssertEqual(AgentNotifier.errorKey("503 Service Unavailable (request id 3f9a0c0de77aa) at 2026-11-06T08:00:01Z"),
                       AgentNotifier.errorKey("503  Service Unavailable (request id 99aa00bb11cc) at 2026-11-06T08:00:29Z"))
        XCTAssertNotEqual(AgentNotifier.errorKey("HTTP 503"), AgentNotifier.errorKey("HTTP 529"))
        XCTAssertEqual(AgentNotifier.errorKey("req 6f1c2b7a-1d2e-4f00-9abc-0123456789ab failed 12:01:02"),
                       AgentNotifier.errorKey("req 0e0e0e0e-1111-2222-3333-444444444444 failed 23:59:59"))
        XCTAssertNil(AgentNotifier.errorKey("  \n "))
        // UTF-16 safety: CJK + surrogate-pair emoji before UUID/timestamp must not truncate.
        XCTAssertEqual(AgentNotifier.errorKey("⚠️ 接口超时 6f1c2b7a-1d2e-4f00-9abc-0123456789ab 发生在 2026-11-06T08:00:01Z"),
                       AgentNotifier.errorKey("⚠️ 接口超时 0e0e0e0e-1111-2222-3333-444444444444 发生在 2026-11-06T09:15:30Z"))
    }

    func testGroupedQuestionsAndLazyNameTagsAcrossMultipleRuns() {
        var n = AgentNotifier(host: host)
        let a1 = AttentionAgent(run: "r1", terminal: "t1", ws: "ws-1", workspace: "支付", title: "修复",
                                label: "Claude Code", profile: "claude", state: "working", context: "task:feat-a")
        let a2 = AttentionAgent(run: "r2", terminal: "t2", ws: "ws-1", workspace: "支付", title: "修复",
                                label: "Claude Code", profile: "claude", state: "working", context: "task:feat-b")
        update(&n, [a1, a2])

        let w1 = AttentionAgent(run: "r1", terminal: "t1", ws: "ws-1", workspace: "支付", title: "修复",
                                label: "Claude Code", profile: "claude", state: "waiting", context: "task:feat-a")
        let w2 = AttentionAgent(run: "r2", terminal: "t2", ws: "ws-1", workspace: "支付", title: "修复",
                                label: "Claude Code", profile: "claude", state: "waiting", context: "task:feat-b")
        let qs = [question(run: "r1", id: "q1"), question(run: "r2", id: "q2")]
        let posted = posts(update(&n, [w1, w2], questions: qs))
        XCTAssertEqual(posted.count, 2)
        XCTAssertTrue(posted.contains { $0.target?.run == "r1" && $0.body.contains("feat-a") })
        XCTAssertTrue(posted.contains { $0.target?.run == "r2" && $0.body.contains("feat-b") })

        // Answering only r1's question withdraws only r1 while r2 remains delivered.
        let withdrawOnlyR1 = update(&n, [w1, w2], questions: [question(run: "r2", id: "q2")])
        XCTAssertEqual(withdrawn(withdrawOnlyR1), ["loom.waiting.\(host.uuidString).r1..q1"])
    }

    func testAttentionAgentDecodesTheLevel() throws {
        let raw = #"{"run":"r","terminal":"t","ws":"w","workspace":"W","title":"T","profile":"p","state":"done","interrupted":false,"stateText":"","stateStartedAt":"","notify":"needs"}"#
        XCTAssertEqual(try JSONDecoder().decode(AttentionAgent.self, from: Data(raw.utf8)).notify, "needs")
    }

    func testBackgroundCountArrivingInsideTheDelayIsInTheDoneBody() {
        var n = AgentNotifier(host: host)
        update(&n, [agent("working")])
        update(&n, [agent("done", background: 0)], now: t0)
        // N-9: the count can arrive with a later same-state snapshot.
        update(&n, [agent("done", background: 2)], now: t0.addingTimeInterval(1))
        let noticed = posts(n.tick(now: t0.addingTimeInterval(2)))
        XCTAssertTrue(noticed[0].body.contains("后台还有 2 个命令在运行，完成后 Agent 可能会继续"), noticed[0].body)
        XCTAssertTrue(noticed[0].body.contains("支付 · 修复登录"), noticed[0].body)
    }

    func testHostsKeepSeparateIdentities() {
        var a = AgentNotifier(host: host)
        var b = AgentNotifier(host: UUID(uuidString: "22222222-2222-2222-2222-222222222222")!)
        a.update([agent("working")], questions: [], visible: [], settings: .init(), now: t0)
        b.update([agent("working")], questions: [], visible: [], settings: .init(), now: t0)
        let first = posts(a.update([agent("waiting")], questions: [question()], visible: [], settings: .init(), now: t0))
        let second = posts(b.update([agent("waiting")], questions: [question()], visible: [], settings: .init(), now: t0))
        XCTAssertNotEqual(first[0].identifier, second[0].identifier)
        XCTAssertNotEqual(first[0].host, second[0].host)
    }

    func testDisplayNameComesFromTheServerLabel() {
        var n = AgentNotifier(host: host)
        update(&n, [agent("working")])
        let posted = posts(update(&n, [agent("waiting")], questions: [question()]))
        XCTAssertEqual(posted[0].title, "测试 CLI 在等你回答")
    }

    /// FT62-02: a permission request is approved, not answered.
    func testAPermissionRequestIsTitledAsAnApproval() {
        var n = AgentNotifier(host: host)
        update(&n, [agent("working")])
        let ask = AttentionQuestion(run: "run-1", terminal: "term-1", ws: "ws-1", workspace: "支付", title: "修复登录",
                                    kind: "permission", question: "运行 go test", questionID: "p1")
        XCTAssertEqual(posts(update(&n, [agent("waiting")], questions: [ask])).map(\.title), ["测试 CLI 要你批准"])
    }

    // MARK: N-2: switches are per host and persistent

    func testSwitchesAreStoredPerHostAndSurviveARestart() {
        let suite = "loom.tests.\(UUID().uuidString)"
        let defaults = UserDefaults(suiteName: suite)!
        defer { defaults.removePersistentDomain(forName: suite) }
        let store = AgentNotificationSettingsStore(defaults: defaults)
        XCTAssertEqual(store.settings(for: host), .init(), "defaults are on")

        store.set(.init(needsYou: false, done: true), for: host)
        let other = UUID(uuidString: "22222222-2222-2222-2222-222222222222")!
        store.set(.init(needsYou: true, done: false), for: other)
        XCTAssertEqual(store.settings(for: host), .init(needsYou: false, done: true),
                       "one host's page cannot change another host's switches")
        XCTAssertEqual(store.settings(for: other), .init(needsYou: true, done: false))

        // A new store is the app after a restart: the values are still there.
        let restarted = AgentNotificationSettingsStore(defaults: UserDefaults(suiteName: suite)!)
        XCTAssertEqual(restarted.settings(for: host), .init(needsYou: false, done: true))

        store.remove(host: host)
        XCTAssertEqual(store.settings(for: host), .init(), "removing a host releases its switches")
    }

    func testSettingsStoreCachesReadsAndInvalidatesOnSetAndRemove() {
        let suite = "loom.tests.cache.\(UUID().uuidString)"
        let defaults = UserDefaults(suiteName: suite)!
        defer { defaults.removePersistentDomain(forName: suite) }
        let store = AgentNotificationSettingsStore(defaults: defaults)
        XCTAssertEqual(store.defaultsReads, 0)

        // First read populates memory cache; repeated reads perform zero UserDefaults reads.
        let first = store.settings(for: host)
        XCTAssertEqual(first, .init())
        XCTAssertEqual(store.defaultsReads, 1)
        for _ in 0..<10 {
            XCTAssertEqual(store.settings(for: host), first)
        }
        XCTAssertEqual(store.defaultsReads, 1)

        // set updates cache in-place with normalized volumes.
        let updated = AgentNotificationSettings(needsYou: false, done: false, asking: false, reply: false,
                                                needsYouSound: .glass, needsYouVolume: 150,
                                                doneSound: .ping, doneVolume: -5)
        store.set(updated, for: host)
        let readAfterSet = store.settings(for: host)
        XCTAssertEqual(readAfterSet.needsYouVolume, 100)
        XCTAssertEqual(readAfterSet.doneVolume, 0)
        XCTAssertFalse(readAfterSet.asking)
        XCTAssertEqual(store.defaultsReads, 1)

        // remove evicts cache entry so the next read reloads defaults.
        store.remove(host: host)
        XCTAssertEqual(store.settings(for: host), .init())
        XCTAssertEqual(store.defaultsReads, 2)
    }

    func testAttentionSnapshotEquatableDetectsIdenticalAndChangedSnapshots() throws {
        let json = Data(#"{"waiting":[],"errors":1,"upstream":{"text":"503"},"agents":[],"working":0}"#.utf8)
        let a = try JSONDecoder().decode(AttentionSnapshot.self, from: json)
        let b = try JSONDecoder().decode(AttentionSnapshot.self, from: json)
        XCTAssertEqual(a, b)
        let changed = try JSONDecoder().decode(
            AttentionSnapshot.self,
            from: Data(#"{"waiting":[],"errors":2,"upstream":{"text":"503"},"agents":[],"working":0}"#.utf8)
        )
        XCTAssertNotEqual(a, changed)
    }

    // MARK: N-1: host rebuilds keep the state machine

    func testRebuildDoesNotSwallowAnUnansweredQuestion() {
        var center = AgentNotificationCenter()
        // The page saw working before the host went away.
        center.update(host: host, agents: [agent("working")], questions: [], visible: [],
                      settings: .init(), now: t0)
        // loomd restarts / the user reconnects / 3/3 is exhausted and retried:
        // the host monitor is rebuilt, the center is not.
        let effects = center.update(host: host, agents: [agent("waiting")],
                                    questions: [question()], visible: [], settings: .init(), now: t0)
        XCTAssertEqual(posts(effects).map(\.kind), [.waiting],
                       "a question raised during the outage is not a first sight")
    }

    func testRebuildKeepsDeliveredIdsSoAnAnswerStillWithdraws() {
        var center = AgentNotificationCenter()
        center.update(host: host, agents: [agent("working")], questions: [], visible: [],
                      settings: .init(), now: t0)
        let posted = posts(center.update(host: host, agents: [agent("waiting")],
                                         questions: [question()], visible: [], settings: .init(), now: t0))
        XCTAssertEqual(posted.count, 1)
        // Rebuild, then the user answers in the terminal.
        center.update(host: host, agents: [agent("waiting")], questions: [question()], visible: [],
                      settings: .init(), now: t0.addingTimeInterval(1))
        let answered = center.update(host: host, agents: [agent("working")], questions: [], visible: [],
                                     settings: .init(), now: t0.addingTimeInterval(2))
        XCTAssertEqual(withdrawn(answered), posted.map(\.identifier))
    }

    func testRebuildAfterExhaustedStreamDoesNotRepeatANotifiedQuestion() {
        var center = AgentNotificationCenter()
        center.update(host: host, agents: [agent("working")], questions: [], visible: [],
                      settings: .init(), now: t0)
        let posted = posts(center.update(host: host, agents: [agent("waiting")],
                                         questions: [question()], visible: [], settings: .init(), now: t0))
        XCTAssertEqual(posted.count, 1)
        let rebuilt = center.update(host: host, agents: [agent("waiting")],
                                    questions: [question()], visible: [], settings: .init(),
                                    now: t0.addingTimeInterval(30))
        XCTAssertEqual(rebuilt, [], "a reconnect must not replay what was already delivered")
    }

    func testApplicationRestartStillDoesNotReplay() {
        var center = AgentNotificationCenter()
        XCTAssertEqual(center.update(host: host, agents: [agent("waiting")],
                                     questions: [question()], visible: [], settings: .init(), now: t0), [],
                       "a fresh app sees an existing question without notifying")
    }

    // MARK: N-4: deletion

    func testRunDeletionWithdrawsAndReleasesDeliveredNotices() {
        var n = AgentNotifier(host: host)
        update(&n, [agent("working")])
        let posted = posts(update(&n, [agent("waiting")], questions: [question()]))
        XCTAssertEqual(posted.count, 1)
        // One incomplete response (a run being read) is not a deletion.
        XCTAssertEqual(update(&n, [], complete: false), [])
        // The next complete response still has it: no withdrawal.
        XCTAssertEqual(update(&n, [agent("waiting")], questions: [question()]), [])
        // A complete snapshot that omits it and does not call it unreadable is
        // a deletion, immediately.
        let gone = update(&n, [])
        XCTAssertEqual(withdrawn(gone), posted.map(\.identifier))
        XCTAssertEqual(n.tick(now: t0.addingTimeInterval(9)), [])
    }

    func testUnreadableRunIsNotDeletedAndRecoversWithANormalTransition() {
        var n = AgentNotifier(host: host)
        update(&n, [agent("working")])
        let posted = posts(update(&n, [agent("waiting")], questions: [question()]))
        XCTAssertEqual(posted.count, 1)
        // Missing but explicitly unreadable: keep the run and its notice.
        XCTAssertEqual(update(&n, [], unreadable: ["run-1"]), [], "R2-1: an unreadable run is not deleted")
        // It recovers as waiting: the state was remembered, so a transition
        // from working would notify; while still waiting the already delivered
        // notice is not repeated.
        XCTAssertEqual(update(&n, [agent("waiting")], questions: [question()]), [])
        // A different run that became waiting while unreadable is delivered on
        // recovery rather than swallowed by a first sight.
        var other = AgentNotifier(host: host)
        update(&other, [agent("working", run: "r2")])
        XCTAssertEqual(update(&other, [], unreadable: ["r2"]), [])
        let recovered = update(&other, [agent("waiting", run: "r2")],
                               questions: [question(run: "r2")])
        XCTAssertEqual(posts(recovered).map(\.kind), [.waiting])
    }

    func testPresentErrorRunDoesNotDelayDeletingAnotherRun() {
        var n = AgentNotifier(host: host)
        update(&n, [agent("working", run: "gone"), agent("working", run: "err")])
        let posted = posts(update(&n, [agent("waiting", run: "gone")],
                                  questions: [question(run: "gone")]))
        XCTAssertEqual(posted.count, 1)
        // The remaining run is in error state; that must not look like an
        // unreadable run and delay the deletion (R2-1).
        let gone = update(&n, [agent("error", run: "err", errorAt: "e1")])
        XCTAssertEqual(withdrawn(gone), posted.map(\.identifier))
    }

    /// R4-2: the server's own snapshot shape (one run in error, another run's
    /// terminal deleted), pinned against the live JSON by the Go test
    /// TestAttentionErrorRunDoesNotMakeADeletedRunLookUnreadable.
    func testTheServersErrorRunSnapshotStillWithdrawsADeletedRunAtOnce() throws {
        struct Pair: Decodable { let before: AttentionSnapshot; let after: AttentionSnapshot }
        let pair = try JSONDecoder().decode(Pair.self, from: fixture("attention-error-and-deleted.json"))
        XCTAssertEqual(pair.after.errors, 1, "the error run is counted")
        XCTAssertEqual(pair.after.unreadable, [], "but it is not unreadable")

        var center = AgentNotificationCenter()
        center.update(host: host, agents: [agent("working", run: "run-error"), agent("working", run: "run-deleted")],
                      questions: [], visible: [], settings: .init(), now: t0)
        let delivered = posts(center.update(host: host, snapshot: pair.before, visible: [],
                                            settings: .init(), now: t0))
        XCTAssertEqual(delivered.map(\.kind).sorted { $0.rawValue < $1.rawValue }, [.error, .waiting])
        let waiting = try XCTUnwrap(delivered.first { $0.kind == .waiting })
        XCTAssertEqual(waiting.target?.run, "run-deleted")

        let after = center.update(host: host, snapshot: pair.after, visible: [], settings: .init(),
                                  now: t0.addingTimeInterval(1))
        XCTAssertEqual(withdrawn(after), [waiting.identifier],
                       "R2-1: the deleted run is withdrawn on this snapshot; the error run's notice stays")
    }

    // MARK: FT56-03 race notices

    /// The server's shape, pinned against live JSON by the Go test
    /// TestAttentionRaceSettlesOnceWithItsWorkspace.
    func testARaceThatSettlesPostsOneNoticeThatOpensItsComparison() throws {
        struct Pair: Decodable { let before: AttentionSnapshot; let after: AttentionSnapshot }
        let pair = try JSONDecoder().decode(Pair.self, from: fixture("attention-race.json"))
        var center = AgentNotificationCenter()
        XCTAssertEqual(center.update(host: host, snapshot: pair.before, visible: [], settings: .init(), now: t0), [])
        // A response requested before a visibility change does not consume it (O1).
        XCTAssertEqual(center.update(host: host, snapshot: pair.after, visible: [], settings: .init(), now: t0, fresh: false), [])
        let notice = try XCTUnwrap(posts(center.update(host: host, snapshot: pair.after, visible: [], settings: .init(), now: t0)).first)
        XCTAssertEqual(notice.kind, .done)
        XCTAssertEqual(notice.title, "同题对比 race-1：2 个都做完了，1 个检查通过")
        XCTAssertEqual(notice.body, "test · 可以对比了；检查：失败 1")
        XCTAssertEqual(notice.target, AttentionTarget(host: host, ws: "ws-1", run: "", terminal: "", race: "race-1"))
        XCTAssertEqual(center.update(host: host, snapshot: pair.after, visible: [], settings: .init(), now: t0), [], "once")
        // Picked (or aged out): the race leaves the list and its notice goes.
        var n = AgentNotifier(host: host)
        _ = n.updateRaces(pair.before.races!, settings: .init())
        let posted = posts(n.updateRaces(pair.after.races!, settings: .init()))
        XCTAssertEqual(withdrawn(n.updateRaces([], settings: .init())), posted.map(\.identifier))
    }

    /// BG137-01: loomd omits `races` until it has read the task records once;
    /// such a snapshot neither withdraws a delivered notice nor forgets a
    /// running race, so its end still notifies.
    func testASnapshotWithoutRacesKeepsTheRaceState() throws {
        struct Pair: Decodable { let before: AttentionSnapshot; let after: AttentionSnapshot }
        let pair = try JSONDecoder().decode(Pair.self, from: fixture("attention-race.json"))
        let unread = try JSONDecoder().decode(AttentionSnapshot.self,
            from: Data(#"{"waiting":[],"errors":0,"agents":[],"unreadable":[]}"#.utf8))
        XCTAssertNil(unread.races)
        var center = AgentNotificationCenter()
        _ = center.update(host: host, snapshot: pair.before, visible: [], settings: .init(), now: t0)
        XCTAssertEqual(center.update(host: host, snapshot: unread, visible: [], settings: .init(), now: t0), [])
        let notice = try XCTUnwrap(posts(center.update(host: host, snapshot: pair.after, visible: [], settings: .init(), now: t0)).first,
                                   "the running race was not forgotten")
        XCTAssertEqual(withdrawn(center.update(host: host, snapshot: unread, visible: [], settings: .init(), now: t0)), [],
                       "nothing is withdrawn while races are unknown")
        XCTAssertEqual(notice.target?.race, "race-1")
    }

    func testRaceNoticeRules() {
        let running = AttentionRace(id: "r", settled: false)
        let done = AttentionRace(id: "r", settled: true, title: "t")
        let failed = AttentionRace(id: "r", settled: true, failed: true, title: "t")
        let cases: [(String, [AttentionRace], AttentionRace, AgentNotificationSettings, AgentNotificationKind?)] = [
            ("first sight settled", [], done, .init(), nil),
            ("settles", [running], done, .init(), .done),
            ("done switch off", [running], done, .init(done: false), nil),
            ("nobody done: needs you", [running], failed, .init(done: false), .error),
            ("nobody done, needs-you off", [running], failed, .init(needsYou: false), nil),
        ]
        for (name, before, after, settings, want) in cases {
            var n = AgentNotifier(host: host)
            for race in before { _ = n.updateRaces([race], settings: settings) }
            XCTAssertEqual(posts(n.updateRaces([after], settings: settings)).map(\.kind), want.map { [$0] } ?? [], name)
        }
    }

    /// FT149-02: Claude background jobs in /api/attention, pinned by
    /// internal/server TestBackgroundWatchFeedsAttentionAcrossWorkspaces. A
    /// job seen working that starts waiting notifies like an Agent, but its
    /// question is attach-only; a later failure notifies as an error.
    func testABackgroundJobWaitingThenFailingNotifiesWithAnAttachOnlyQuestion() throws {
        struct Pair: Decodable { let blocked: AttentionSnapshot; let failed: AttentionSnapshot }
        let pair = try JSONDecoder().decode(Pair.self, from: fixture("attention-background.json"))
        var center = AgentNotificationCenter()
        center.update(host: host, agents: [agent("working", run: "bg-ask"), agent("working", run: "bg-run")],
                      questions: [], visible: [], settings: .init(), now: t0)
        let waiting = posts(center.update(host: host, snapshot: pair.blocked, visible: [], settings: .init(), now: t0))
        XCTAssertEqual(waiting.map(\.kind), [.waiting])
        let question = try XCTUnwrap(waiting.first?.question)
        XCTAssertTrue(question.isBackground, "answered by attaching, never by a reply action")
        XCTAssertFalse(question.acceptsReply, "the panel and the notice offer no reply (B-01 gate keeps FT149-02)")
        XCTAssertEqual(waiting.first?.target, AttentionTarget(host: host, ws: "ws-a", run: "bg-ask", terminal: "bg-ask"))
        let failed = center.update(host: host, snapshot: pair.failed, visible: [], settings: .init(), now: t0.addingTimeInterval(1))
        XCTAssertEqual(posts(failed).map(\.kind), [.error])
        XCTAssertEqual(withdrawn(failed), waiting.map(\.identifier))
    }

    func testRemovingAHostWithdrawsEverythingItDelivered() {
        var center = AgentNotificationCenter()
        center.update(host: host, agents: [agent("working")], questions: [], visible: [],
                      settings: .init(), now: t0)
        let posted = posts(center.update(host: host, agents: [agent("waiting")],
                                         questions: [question()], visible: [], settings: .init(), now: t0))
        let gone = center.remove(host: host)
        XCTAssertEqual(withdrawn(gone), posted.map(\.identifier))
        XCTAssertEqual(center.remove(host: host), [], "released once")
    }

    /// bughunt_mac M5: once a host is removed, a late tick has nothing to
    /// post; a done that fired before the removal is withdrawn by it.
    func testATickAfterRemovingAHostPostsNothing() {
        var center = AgentNotificationCenter()
        _ = center.update(host: host, agents: [agent("working")], questions: [], visible: [], settings: .init(), now: t0)
        _ = center.update(host: host, agents: [agent("done")], questions: [], visible: [], settings: .init(), now: t0)
        XCTAssertNotNil(center.nextDeadline(host: host), "a done is pending")
        XCTAssertEqual(center.remove(host: host), [])
        XCTAssertEqual(center.tick(host: host, now: t0.addingTimeInterval(9)), [])

        var fired = AgentNotificationCenter()
        _ = fired.update(host: host, agents: [agent("working")], questions: [], visible: [], settings: .init(), now: t0)
        _ = fired.update(host: host, agents: [agent("done")], questions: [], visible: [], settings: .init(), now: t0)
        let done = posts(fired.tick(host: host, now: t0.addingTimeInterval(2)))
        XCTAssertEqual(withdrawn(fired.remove(host: host)), done.map(\.identifier))
    }

    // MARK: N-6: page events through the shell

    func testAutoResumeStoppedUsesAFixedIdAndObeysVisibilityAndTheSwitch() {
        var center = AgentNotificationCenter()
        _ = center.update(host: host, agents: [agent("error", error: "额度用尽")], questions: [],
                          visible: [], settings: .init(), now: t0)
        let first = posts(center.externalNotice(host: host, kind: .autoResumeStopped,
                                                agent: agent("error", error: "额度用尽"),
                                                identity: "e1", settings: .init()))
        XCTAssertEqual(first.count, 1)
        XCTAssertEqual(first[0].identifier, "loom.notice.\(host.uuidString).run-1.autoResumeStopped")
        XCTAssertTrue(first[0].title.contains("自动续跑已停止"))

        // R2-3: the same event identity is not delivered twice, even after a
        // page reload reports it again.
        let again = posts(center.externalNotice(host: host, kind: .autoResumeStopped,
                                                agent: agent("error", error: "额度用尽"),
                                                identity: "e1", settings: .init()))
        XCTAssertEqual(again, [], "same event identity")
        let next = posts(center.externalNotice(host: host, kind: .autoResumeStopped,
                                               agent: agent("error", error: "额度用尽"),
                                               identity: "e2", settings: .init()))
        XCTAssertEqual(next.map(\.identifier), first.map(\.identifier), "one fixed id per run")

        // 「正看着不弹」 and the 「等你回答」 switch apply.
        XCTAssertEqual(center.externalNotice(host: host, kind: .autoResumeStopped,
                                             agent: agent("error"), identity: "e3",
                                             settings: .init(needsYou: false)), [])
        center.update(host: host, agents: [agent("error")], questions: [], visible: ["run-1"],
                      settings: .init(), now: t0.addingTimeInterval(1))
        XCTAssertEqual(center.externalNotice(host: host, kind: .autoResumeStopped,
                                             agent: agent("error"), identity: "e3",
                                             settings: .init()), [])
    }

    /// FT21-02: the stopped notice offers 「换 CLI 接着做…」; choosing it
    /// locates the run and asks the page to open the fork dialog. Other
    /// notices and a plain click only locate.
    func testAutoResumeStoppedOffersSwitchingTheCLI() throws {
        var center = AgentNotificationCenter()
        _ = center.update(host: host, agents: [agent("error")], questions: [], visible: [], settings: .init(), now: t0)
        let notice = try XCTUnwrap(posts(center.externalNotice(host: host, kind: .autoResumeStopped, agent: agent("error"),
                                                               identity: "e1", settings: .init())).first)
        XCTAssertTrue(notice.offersSwitchCLI)
        let target = try XCTUnwrap(notice.target)
        XCTAssertNil(target.action)
        XCTAssertEqual(target.responding(to: AgentNotification.switchCLIAction).action, AttentionTarget.forkAction)
        XCTAssertEqual(target.responding(to: "com.apple.UNNotificationDefaultActionIdentifier"), target)
        _ = center.update(host: host, agents: [agent("working")], questions: [], visible: [], settings: .init(), now: t0)
        let done = posts(center.update(host: host, agents: [agent("done")], questions: [], visible: [], settings: .init(),
                                       now: t0.addingTimeInterval(1)) + center.tick(host: host, now: t0.addingTimeInterval(5)))
        XCTAssertFalse(done.contains(where: \.offersSwitchCLI), "only the stopped notice offers it")
        // A target stored before the action existed still decodes.
        let legacy = #"{"host":"\#(host.uuidString)","ws":"w","run":"r","terminal":"t"}"#
        XCTAssertNil(try JSONDecoder().decode(AttentionTarget.self, from: Data(legacy.utf8)).action)
    }

    func testSeenExternalNoticeIsWithdrawn() {
        var center = AgentNotificationCenter()
        center.update(host: host, agents: [agent("error")], questions: [], visible: [],
                      settings: .init(), now: t0)
        let posted = posts(center.externalNotice(host: host, kind: .autoResumeStopped,
                                                 agent: agent("error"), identity: "e1", settings: .init()))
        let seen = center.update(host: host, agents: [agent("error")], questions: [],
                                 visible: ["run-1"], settings: .init(), now: t0.addingTimeInterval(1))
        XCTAssertEqual(withdrawn(seen), posted.map(\.identifier))
    }

    func testLeavingErrorWithdrawsTheAutoResumeStoppedNotice() {
        var center = AgentNotificationCenter()
        center.update(host: host, agents: [agent("working")], questions: [], visible: [],
                      settings: .init(), now: t0)
        center.update(host: host, agents: [agent("error", errorAt: "e1")], questions: [], visible: [],
                      settings: .init(), now: t0)
        let posted = posts(center.externalNotice(host: host, kind: .autoResumeStopped,
                                                 agent: agent("error", errorAt: "e1"),
                                                 identity: "e1", settings: .init()))
        XCTAssertEqual(posted.count, 1)
        let left = center.update(host: host, agents: [agent("working")], questions: [], visible: [],
                                 settings: .init(), now: t0.addingTimeInterval(1))
        XCTAssertTrue(withdrawn(left).contains(posted[0].identifier),
                      "leaving error withdraws the auto-resume notice")
    }

    // MARK: FT108-01: an SCM build the Agent submitted itself

    func testAgentSCMBuildNoticeFollowsTheAgentRules() {
        var center = AgentNotificationCenter()
        center.update(host: host, agents: [agent("working")], questions: [], visible: [], settings: .init(), now: t0)
        func notice(_ build: String, ok: Bool, _ settings: AgentNotificationSettings = .init()) -> [AgentNotification] {
            posts(center.scmBuild(host: host, agent: agent("working"), build: build, ok: ok,
                                  title: "SCM 编译失败", body: "ad/x · f · 1.0.0.1：error: x", settings: settings))
        }
        let failed = notice("b1", ok: false)
        XCTAssertEqual(failed.map(\.identifier), ["loom.scm.\(host.uuidString).run-1.b1"])
        XCTAssertEqual(failed.first?.kind, .error)
        XCTAssertEqual(failed.first?.body, "支付 · 修复登录\nad/x · f · 1.0.0.1：error: x")
        XCTAssertEqual(failed.first?.target?.run, "run-1")
        XCTAssertEqual(notice("b1", ok: false), [], "another window or a reload reports the same build")
        // A failure follows 「需要你时通知」, a success 「完成时通知」.
        XCTAssertEqual(notice("b2", ok: false, .init(needsYou: false)), [])
        XCTAssertEqual(notice("b3", ok: true, .init(done: false)), [])
        XCTAssertEqual(notice("b4", ok: true).first?.kind, .done)
        // The Agent's own state moving on keeps it; seeing the run withdraws it.
        let moved = center.update(host: host, agents: [agent("error", errorAt: "e1")], questions: [], visible: [],
                                  settings: .init(), now: t0.addingTimeInterval(1))
        let left = center.update(host: host, agents: [agent("working")], questions: [], visible: [],
                                 settings: .init(), now: t0.addingTimeInterval(2))
        XCTAssertFalse((withdrawn(moved) + withdrawn(left)).contains(failed[0].identifier))
        let seen = center.update(host: host, agents: [agent("working")], questions: [], visible: ["run-1"],
                                 settings: .init(), now: t0.addingTimeInterval(3))
        XCTAssertTrue(withdrawn(seen).contains(failed[0].identifier))
        XCTAssertEqual(notice("b5", ok: false), [], "正看着不弹")
    }

    // MARK: R2-5 / R2-6: release only after a fresh snapshot

    func testLeavingWithACachedWaitingSnapshotDoesNotFlashANotice() {
        var n = AgentNotifier(host: host)
        update(&n, [agent("working")])
        // The question arrives while the user is watching: suppressed.
        XCTAssertEqual(update(&n, [agent("waiting")], questions: [question()], visible: ["run-1"]), [])
        // A visibility-only evaluation still has the cached waiting snapshot.
        XCTAssertEqual(update(&n, [agent("waiting")], questions: [question()],
                              visible: [], fresh: false), [],
                       "R2-5: a cached snapshot must not release")
        // The fresh snapshot says the question was answered: nothing to send.
        XCTAssertEqual(update(&n, [agent("working")], visible: []), [])
    }

    func testViewedQuestionStaysAcknowledgedAfterAFreshSnapshot() {
        var n = AgentNotifier(host: host)
        update(&n, [agent("working")])
        update(&n, [agent("waiting")], questions: [question()], visible: ["run-1"])
        XCTAssertEqual(update(&n, [agent("waiting")], questions: [question()],
                              visible: [], fresh: false), [])
        let released = update(&n, [agent("waiting")], questions: [question()], visible: [])
        XCTAssertTrue(posts(released).isEmpty)
        XCTAssertEqual(posts(update(&n, [agent("waiting")], questions: [question(id: "q2")])).map(\.kind), [.waiting])
    }

    /// R4-4: the error counterpart of the cached waiting snapshot above.
    func testLeavingWithACachedErrorSnapshotDoesNotFlashANotice() {
        var n = AgentNotifier(host: host)
        update(&n, [agent("working")])
        // The error arrives while the user is watching: suppressed.
        XCTAssertEqual(update(&n, [agent("error", errorAt: "e1", error: "boom")], visible: ["run-1"]), [])
        // A visibility-only evaluation still has the cached error snapshot.
        XCTAssertEqual(update(&n, [agent("error", errorAt: "e1", error: "boom")],
                              visible: [], fresh: false), [],
                       "R2-6: a cached snapshot must not release the error")
        // The fresh snapshot says the user already continued it: nothing to send.
        XCTAssertEqual(update(&n, [agent("working")], visible: []), [])
        XCTAssertEqual(n.tick(now: t0.addingTimeInterval(9)), [])
    }

    func testErrorSeenWhileWatchingIsDeliveredAfterLeaving() {
        var n = AgentNotifier(host: host)
        update(&n, [agent("working")])
        XCTAssertEqual(update(&n, [agent("error", errorAt: "e1", error: "boom")],
                              visible: ["run-1"]), [], "suppressed while watching")
        XCTAssertEqual(update(&n, [agent("error", errorAt: "e1", error: "boom")],
                              visible: [], fresh: false), [], "cached snapshot")
        let released = update(&n, [agent("error", errorAt: "e1", error: "boom")], visible: [])
        XCTAssertEqual(posts(released).map(\.kind), [.error])
        XCTAssertEqual(update(&n, [agent("error", errorAt: "e1", error: "boom")], visible: []), [],
                       "the same error identity is delivered once")
    }

    // MARK: R2-2: plain terminal signals

    /// FT5-02: every entry that notifies gets its kind's presentation. Done
    /// (Agent or plain terminal) is passive and ranks lowest; waiting and
    /// error, including the auto-resume stop, stay active above it.
    func testOnlyCompletionsArePassiveAndTheyRankBelowWhatNeedsYou() {
        var n = AgentNotifier(host: host)
        update(&n, [agent("working", run: "w"), agent("working", run: "e"), agent("working", run: "d")])
        var notices = posts(update(&n, [agent("waiting", run: "w"), agent("error", run: "e", errorAt: "e1", error: "boom"),
                                        agent("done", run: "d")], questions: [question(run: "w")]))
        notices += posts(n.tick(now: t0.addingTimeInterval(2)))
        notices += posts(n.terminalSignal(.waiting, terminal: "tu", title: "", body: "", settings: .init()))
        notices += posts(n.terminalSignal(.done, terminal: "tu", title: "", body: "", settings: .init()))
        notices += posts(n.externalNotice(.autoResumeStopped, agent: agent("error", run: "e"), identity: "x", settings: .init()))
        let byID = Dictionary(uniqueKeysWithValues: notices.map { ($0.identifier, $0.kind.presentation) })
        let active = [
            "loom.waiting.\(host.uuidString).w..q1", "loom.error.\(host.uuidString).e",
            "loom.terminal.\(host.uuidString).tu.waiting", "loom.notice.\(host.uuidString).e.autoResumeStopped",
        ]
        let passive = ["loom.done.\(host.uuidString).d", "loom.terminal.\(host.uuidString).tu.done"]
        XCTAssertEqual(Set(byID.keys), Set(active + passive))
        for id in active { XCTAssertEqual(byID[id]?.passive, false, id) }
        for id in passive { XCTAssertEqual(byID[id]?.passive, true, id) }
        let done = AgentNotificationKind.done.presentation.relevance
        let error = AgentNotificationKind.error.presentation.relevance
        let waiting = AgentNotificationKind.waiting.presentation.relevance
        XCTAssertTrue(done < error && error <= waiting && waiting <= 1 && done >= 0, "\(done) \(error) \(waiting)")
    }

    func testTerminalSignalsFollowTheShellSwitchesAndVisibility() {
        var n = AgentNotifier(host: host)
        update(&n, [agent("working")])
        let waiting = posts(n.terminalSignal(.waiting, terminal: "tu", title: "X 在等你回答",
                                             body: "手动启动", settings: .init(needsYou: true, done: false)))
        XCTAssertEqual(waiting.map(\.identifier), ["loom.terminal.\(host.uuidString).tu.waiting"])
        XCTAssertNil(waiting[0].target, "a plain terminal has no Agent run to locate")

        // Seeing the terminal withdraws its notice.
        let seen = update(&n, [agent("working")], visibleTerminals: ["tu"])
        XCTAssertEqual(withdrawn(seen), waiting.map(\.identifier))

        // waiting belongs to 「等你回答」; done belongs to 「完成时」.
        XCTAssertEqual(n.terminalSignal(.waiting, terminal: "tu", title: "", body: "",
                                        settings: .init(needsYou: false, done: true)), [])
        XCTAssertEqual(n.terminalSignal(.done, terminal: "tu", title: "", body: "",
                                        settings: .init(needsYou: true, done: false)), [])
        update(&n, [agent("working")], visibleTerminals: [])
        let done = posts(n.terminalSignal(.done, terminal: "tu", title: "X 完成了", body: "手动启动",
                                          settings: .init(needsYou: true, done: true)))
        XCTAssertEqual(done.map(\.identifier), ["loom.terminal.\(host.uuidString).tu.done"])
    }

    /// R4-3: the exact messages the page posts (web/dev/test/termsignal.test.mjs
    /// builds them from the same fixture) become the shell's notices. A fresh
    /// center has seen no snapshot yet: a signal is still delivered (F1).
    func testThePagesTerminalSignalMessagesAreDeliveredByTheShell() throws {
        let root = try XCTUnwrap(JSONSerialization.jsonObject(with: fixture("terminal-signal.json")) as? [String: Any])
        let cases = try XCTUnwrap(root["cases"] as? [[String: Any]])
        XCTAssertEqual(cases.count, 3)
        for c in cases {
            let body = try XCTUnwrap(c["message"] as? [String: Any])
            let want = try XCTUnwrap(c["notice"] as? [String: String])
            XCTAssertEqual(body["type"] as? String, "terminalSignal")
            let message = try XCTUnwrap(TerminalSignalMessage(body: body), "\(body)")
            var center = AgentNotificationCenter()
            let notices = posts(center.terminalSignal(host: host, message: message, visibleTerminals: [],
                                                      settings: .init()))
            XCTAssertEqual(notices.count, 1, "before any snapshot: \(body)")
            let notice = try XCTUnwrap(notices.first)
            XCTAssertEqual(notice.identifier, want["identifier"]?.replacingOccurrences(of: "{host}", with: host.uuidString))
            XCTAssertEqual(notice.threadIdentifier, want["threadIdentifier"]?.replacingOccurrences(of: "{host}", with: host.uuidString))
            XCTAssertEqual(notice.kind.rawValue, want["kind"])
            XCTAssertEqual(notice.title, body["title"] as? String)
            XCTAssertEqual(notice.body, body["body"] as? String)
            XCTAssertEqual(notice.host, host)
            XCTAssertNil(notice.target)
            // The window's live report suppresses it before any snapshot says so.
            var watching = AgentNotificationCenter()
            XCTAssertEqual(watching.terminalSignal(host: host, message: message,
                                                   visibleTerminals: [message.terminal], settings: .init()), [])
        }
        XCTAssertNil(TerminalSignalMessage(body: ["type": "terminalSignal", "kind": "error", "terminal": "t"]))
        XCTAssertNil(TerminalSignalMessage(body: ["type": "terminalSignal", "kind": "done"]))
        let long = try XCTUnwrap(TerminalSignalMessage(body: ["kind": "done", "terminal": "t",
                                                              "body": String(repeating: "长", count: 1200)]))
        XCTAssertEqual(long.title, "终端")
        XCTAssertEqual(long.body.count, 1000)
    }

    // MARK: R2-4: the shell's switches win

    // MARK: budget guard

    // One notice per crossed threshold; raising the threshold produces a new
    // crossing (a new identity) and therefore a second notice. The first
    // sight of a run never replays an old notice, and a visible run shows the
    // pane chip instead until the user leaves.
    func testBudgetNoticePostsOncePerCrossing() {
        var n = AgentNotifier(host: host)
        update(&n, [agent("working", budgetAt: nil)])
        let first = posts(update(&n, [agent("working", budgetAt: "2026-11-04T08:30:00Z")]))
        XCTAssertEqual(first.map(\.kind), [.budget])
        XCTAssertEqual(first.first?.identifier, "loom.budget.\(host.uuidString).run-1.2026-11-04T08:30:00Z")
        XCTAssertEqual(first.first?.body, "已运行 31 分钟，超过 30 分钟预算")
        XCTAssertEqual(first.first?.target?.run, "run-1")
        XCTAssertTrue(first.first?.offersBudget == true)
        XCTAssertEqual(update(&n, [agent("working", budgetAt: "2026-11-04T08:30:00Z")]), [],
                       "the same crossing is one notice")
        let raised = posts(update(&n, [agent("working", budgetAt: "2026-11-04T09:30:00Z")]))
        XCTAssertEqual(raised.count, 1, "a raised threshold crossing notifies again")
    }

    func testBudgetNoticeSkipsFirstSightAndWaitsUntilTheRunIsNotVisible() {
        var n = AgentNotifier(host: host)
        XCTAssertEqual(update(&n, [agent("working", budgetAt: "2026-11-04T08:30:00Z")]), [],
                       "an old notice on first sight is history")
        XCTAssertEqual(update(&n, [agent("working", budgetAt: "2026-11-04T08:30:00Z")]), [],
                       "and it stays quiet")
        // A new crossing while the run is on screen: the pane chip is enough.
        XCTAssertEqual(update(&n, [agent("working", budgetAt: "2026-11-04T09:30:00Z")],
                              visible: ["run-1"]), [])
        let later = posts(update(&n, [agent("working", budgetAt: "2026-11-04T09:30:00Z")]))
        XCTAssertEqual(later.count, 1, "leaving while it still works delivers the notice")
    }

    func testBudgetNoticeFollowsTheNeedsYouSwitchAndLevel() {
        var muted = AgentNotifier(host: host)
        update(&muted, [agent("working")])
        XCTAssertEqual(update(&muted, [agent("working", budgetAt: "b1")],
                              settings: .init(needsYou: false)), [],
                       "the needs-you switch mutes a budget notice too")
        var perAgent = AgentNotifier(host: host)
        update(&perAgent, [agent("working", notify: "needs")])
        XCTAssertEqual(posts(update(&perAgent, [agent("working", notify: "needs", budgetAt: "b1")])).count, 1,
                       "只在需要我时通知 keeps blocking notices")
    }

    func testBudgetNoticeWithdrawsOnViewAdvanceClearExitDeleteHostRemovalWithoutTouchingSCMBuild() {
        let id1 = "loom.budget.\(host.uuidString).run-1.b1"
        let id2 = "loom.budget.\(host.uuidString).run-1.b2"

        // 1) Viewing the run withdraws the delivered budget notice.
        do {
            var n = AgentNotifier(host: host)
            update(&n, [agent("working")])
            XCTAssertEqual(posts(update(&n, [agent("working", budgetAt: "b1")])).map(\.identifier), [id1])
            let seen = update(&n, [agent("working", budgetAt: "b1")], visible: ["run-1"])
            XCTAssertEqual(withdrawn(seen), [id1], "viewing the run must withdraw its budget notice")
        }

        // 2) Advancing budgetAt withdraws old crossing and posts new crossing, leaving co-existing scmBuild untouched.
        do {
            var center = AgentNotificationCenter()
            _ = center.update(host: host, agents: [agent("working")], questions: [], visible: [], settings: .init(), now: t0)
            let scm = posts(center.scmBuild(host: host, agent: agent("working"), build: "scm-1", ok: false,
                                            title: "SCM 编译失败", body: "failed", settings: .init()))
            XCTAssertEqual(scm.map(\.identifier), ["loom.scm.\(host.uuidString).run-1.scm-1"])

            let e1 = center.update(host: host, agents: [agent("working", budgetAt: "b1")],
                                   questions: [], visible: [], settings: .init(), now: t0.addingTimeInterval(1))
            XCTAssertEqual(posts(e1).map(\.identifier), [id1])

            let e2 = center.update(host: host, agents: [agent("working", budgetAt: "b2")],
                                   questions: [], visible: [], settings: .init(), now: t0.addingTimeInterval(2))
            XCTAssertEqual(withdrawn(e2), [id1], "advancing budgetAt withdraws prior crossing only")
            XCTAssertEqual(posts(e2).map(\.identifier), [id2])

            // 3) Clearing budgetAt withdraws budget notice without touching scmBuild.
            let cleared = center.update(host: host, agents: [agent("working", budgetAt: nil)],
                                        questions: [], visible: [], settings: .init(), now: t0.addingTimeInterval(3))
            XCTAssertEqual(withdrawn(cleared), [id2], "clearing budgetAt withdraws only the budget notice")
            XCTAssertFalse(withdrawn(cleared).contains(scm[0].identifier), "budget withdrawal must not touch co-existing scmBuild notice")
        }

        // 4) Leaving working withdraws budget notice; re-entering working with same crossing does not re-post.
        do {
            var n = AgentNotifier(host: host)
            update(&n, [agent("working")])
            XCTAssertEqual(posts(update(&n, [agent("working", budgetAt: "b1")])).map(\.identifier), [id1])
            let leftWorking = update(&n, [agent("done", budgetAt: "b1")])
            XCTAssertEqual(withdrawn(leftWorking), [id1], "leaving working withdraws budget notice even if snapshot still carries budgetAt")
            let reentered = update(&n, [agent("working", budgetAt: "b1")])
            XCTAssertEqual(posts(reentered), [], "re-entering working with the same budget crossing must not re-post")
        }

        // 5) Run deletion withdraws delivered budget notice.
        do {
            var n = AgentNotifier(host: host)
            update(&n, [agent("working")])
            XCTAssertEqual(posts(update(&n, [agent("working", budgetAt: "b1")])).map(\.identifier), [id1])
            let deleted = update(&n, [])
            XCTAssertEqual(withdrawn(deleted), [id1], "deleting the run withdraws its budget notice")
        }

        // 6) Host removal withdraws delivered budget notice.
        do {
            var center = AgentNotificationCenter()
            _ = center.update(host: host, agents: [agent("working")], questions: [], visible: [], settings: .init(), now: t0)
            let posted = center.update(host: host, agents: [agent("working", budgetAt: "b1")],
                                       questions: [], visible: [], settings: .init(), now: t0.addingTimeInterval(1))
            XCTAssertEqual(posts(posted).map(\.identifier), [id1])
            let removed = center.remove(host: host)
            XCTAssertEqual(withdrawn(removed), [id1], "removing the host withdraws its budget notice")
        }
    }

    // MARK: Non-managed .done continuable & unmanaged visibleTerminals

    func testContinuableRejectsNonManagedAndNonRunDoneNotices() {
        func doneNotice(target: AttentionTarget?) -> AgentNotification {
            AgentNotification(identifier: "id", kind: .done, title: "完成了", body: "工作区 · 任务",
                              host: host, target: target, threadIdentifier: "t")
        }
        let managed = AttentionTarget(host: host, ws: "ws-1", run: "run-1", terminal: "term-1")
        XCTAssertTrue(doneNotice(target: managed).continuable)
        XCTAssertNotNil(AgentContinueNotice(doneNotice(target: managed)))

        for nonManaged in ["unmanaged:term-1", "external:ext-1", "background:bg-1", "debate:d-1", ""] {
            let t = AttentionTarget(host: host, ws: "ws-1", run: nonManaged, terminal: "term-1")
            XCTAssertFalse(doneNotice(target: t).continuable, "non-managed run '\(nonManaged)' must not be continuable")
            XCTAssertNil(AgentContinueNotice(doneNotice(target: t)))
        }
        let viewTarget = AttentionTarget(host: host, ws: "ws-1", run: "run-1", terminal: "term-1", view: AttentionTarget.sessionsView)
        XCTAssertFalse(doneNotice(target: viewTarget).continuable, "view targets must not be continuable")
        let raceTarget = AttentionTarget(host: host, ws: "ws-1", run: "run-1", terminal: "term-1", race: "race-1")
        XCTAssertFalse(doneNotice(target: raceTarget).continuable, "race targets must not be continuable")
        XCTAssertFalse(doneNotice(target: nil).continuable)

        var notifier = AgentNotifier(host: host)
        _ = notifier.updateRaces([AttentionRace(id: "r1", ws: "ws-1", workspace: "支付", settled: false)], settings: .init())
        let settled = posts(notifier.updateRaces([AttentionRace(id: "r1", ws: "ws-1", workspace: "支付", settled: true)], settings: .init()))
        XCTAssertEqual(settled.count, 1)
        XCTAssertFalse(settled[0].continuable, "a settled race completion has no managed run queue")
        XCTAssertNil(AgentContinueNotice(settled[0]))
    }

    func testUnmanagedDoneRespectsVisibleTerminalsInTickAndWithdrawal() {
        var n = AgentNotifier(host: host)
        let run = "unmanaged:term-1"

        // Suppressed in tick() when user is viewing term-1 via visibleTerminals.
        update(&n, [agent("working", run: run)], now: t0, visibleTerminals: ["term-1"])
        update(&n, [agent("done", run: run)], now: t0.addingTimeInterval(1), visibleTerminals: ["term-1"])
        XCTAssertEqual(posts(n.tick(now: t0.addingTimeInterval(3))), [],
                       "tick() must suppress unmanaged done while its terminal is visible")

        // Fires when not visible, then withdraws when terminal becomes visible.
        update(&n, [agent("working", run: run)], now: t0.addingTimeInterval(4), visibleTerminals: [])
        update(&n, [agent("done", run: run)], now: t0.addingTimeInterval(5), visibleTerminals: [])
        let posted = posts(n.tick(now: t0.addingTimeInterval(7)))
        XCTAssertEqual(posted.map(\.identifier), ["loom.done.\(host.uuidString).\(run)"])
        XCTAssertFalse(posted[0].continuable)

        let seen = update(&n, [agent("done", run: run)], now: t0.addingTimeInterval(8), visibleTerminals: ["term-1"])
        XCTAssertEqual(withdrawn(seen), ["loom.done.\(host.uuidString).\(run)"],
                       "viewing the unmanaged terminal withdraws its delivered done notice")
    }

    func testUnmanagedVisibleTerminalsWithdrawsNoticesLeavesErrorGroupAndSuppressesExternalAndSCM() {
        var n = AgentNotifier(host: host)
        let u1 = AttentionAgent(run: "unmanaged:term-a", terminal: "term-a", ws: "ws-1", workspace: "支付",
                                title: "手动 A", state: "working")
        let u2 = AttentionAgent(run: "unmanaged:term-b", terminal: "term-b", ws: "ws-1", workspace: "支付",
                                title: "手动 B", state: "working")
        let u3 = AttentionAgent(run: "unmanaged:term-c", terminal: "term-c", ws: "ws-1", workspace: "支付",
                                title: "手动 C", state: "working")
        update(&n, [u1, u2, u3], now: t0)

        let e1 = AttentionAgent(run: "unmanaged:term-a", terminal: "term-a", ws: "ws-1", workspace: "支付",
                                title: "手动 A", state: "error", errorAt: "e1", error: "upstream timeout")
        let e2 = AttentionAgent(run: "unmanaged:term-b", terminal: "term-b", ws: "ws-1", workspace: "支付",
                                title: "手动 B", state: "error", errorAt: "e2", error: "upstream timeout")
        let e3 = AttentionAgent(run: "unmanaged:term-c", terminal: "term-c", ws: "ws-1", workspace: "支付",
                                title: "手动 C", state: "error", errorAt: "e3", error: "upstream timeout")
        let grouped = update(&n, [e1, e2, e3], now: t0.addingTimeInterval(1))
        let groupID = try? XCTUnwrap(posts(grouped).last?.identifier)
        XCTAssertNotNil(groupID)

        // Viewing all three unmanaged terminals leaves the error group and withdraws the group notice.
        let cleared = update(&n, [e1, e2, e3], now: t0.addingTimeInterval(2), visibleTerminals: ["term-a", "term-b", "term-c"])
        XCTAssertTrue(withdrawn(cleared).contains(groupID ?? ""), "visibleTerminals removes unmanaged runs from error groups")

        // While term-a is visible, externalNotice and scmBuild are suppressed for unmanaged:term-a.
        XCTAssertEqual(n.externalNotice(.autoResumeStopped, agent: e1, identity: "ext-1", settings: .init()), [])
        XCTAssertEqual(n.scmBuild(agent: e1, build: "b1", ok: false, title: "SCM 失败", body: "err", settings: .init()), [])

        // Leaving term-a allows them through; viewing term-a withdraws them.
        update(&n, [e1], now: t0.addingTimeInterval(3), visibleTerminals: [])
        let extPosted = posts(n.externalNotice(.autoResumeStopped, agent: e1, identity: "ext-1", settings: .init()))
        let scmPosted = posts(n.scmBuild(agent: e1, build: "b1", ok: false, title: "SCM 失败", body: "err", settings: .init()))
        XCTAssertEqual(extPosted.count, 1)
        XCTAssertEqual(scmPosted.count, 1)

        let seenAgain = update(&n, [e1], now: t0.addingTimeInterval(4), visibleTerminals: ["term-a"])
        XCTAssertTrue(withdrawn(seenAgain).contains(extPosted[0].identifier))
        XCTAssertTrue(withdrawn(seenAgain).contains(scmPosted[0].identifier))

        // Empty terminal must never match an empty string in visibleTerminals.
        let emptyTerm = AttentionAgent(run: "unmanaged:", terminal: "", ws: "ws-1", workspace: "支付",
                                       title: "空终端", state: "working")
        update(&n, [emptyTerm], now: t0.addingTimeInterval(5), visibleTerminals: [""])
        let emptyDone = AttentionAgent(run: "unmanaged:", terminal: "", ws: "ws-1", workspace: "支付",
                                       title: "空终端", state: "done")
        update(&n, [emptyDone], now: t0.addingTimeInterval(6), visibleTerminals: [""])
        XCTAssertEqual(posts(n.tick(now: t0.addingTimeInterval(8))).count, 1)
    }

    // MARK: Update & relaunch stale/duplicate permission prompt suppression

    func testIncompleteStartupSnapshotsDoNotLatchBaselineOrBlastPreExistingPermissions() throws {
        var center = AgentNotificationCenter()
        let perm1 = AttentionQuestion(run: "run-1", terminal: "term-1", ws: "ws-1", workspace: "支付",
                                      title: "修复登录", kind: "permission", question: "运行 go test", questionID: "perm-1")
        let perm2 = AttentionQuestion(run: "run-2", terminal: "term-2", ws: "ws-1", workspace: "支付",
                                      title: "审阅", kind: "permission", question: "允许写入文件", questionID: "perm-2")
        let perm3 = AttentionQuestion(run: "run-3", terminal: "term-3", ws: "ws-1", workspace: "支付",
                                      title: "新任务", kind: "permission", question: "运行 swift test", questionID: "perm-3")
        let waitingRun1 = AttentionAgent(run: "run-1", terminal: "term-1", ws: "ws-1", workspace: "支付",
                                         title: "修复登录", label: "Claude Code", state: "waiting", notifyNewWaiting: true)
        let waitingRun2 = AttentionAgent(run: "run-2", terminal: "term-2", ws: "ws-1", workspace: "支付",
                                         title: "审阅", label: "Claude Code", state: "waiting", notifyNewWaiting: true)
        let waitingRun3 = AttentionAgent(run: "run-3", terminal: "term-3", ws: "ws-1", workspace: "支付",
                                         title: "新任务", label: "Claude Code", state: "waiting", notifyNewWaiting: true)

        // Snapshot #1: loading > 0 (incomplete) with empty agents must not latch baseline.
        let snap1 = AttentionSnapshot(waiting: [], errors: 0, agents: [], loading: 2, unreadable: [], races: nil, scanning: false, working: 0)
        XCTAssertFalse(snap1.isComplete)
        XCTAssertTrue(center.update(host: host, snapshot: snap1, visible: [], settings: .init(), now: t0).isEmpty)

        // Snapshot #2: scanning == true (still incomplete) introduces waitingRun1 without questions yet, and waitingRun2 with perm2.
        let snap2 = AttentionSnapshot(waiting: [perm2], errors: 0, agents: [waitingRun1, waitingRun2],
                                      loading: 0, unreadable: [], races: nil, scanning: true, working: 0)
        XCTAssertFalse(snap2.isComplete)
        XCTAssertTrue(center.update(host: host, snapshot: snap2, visible: [], settings: .init(), now: t0.addingTimeInterval(1)).isEmpty)

        // Snapshot #3: first fresh && complete snapshot finishes baseline seeding; pre-existing asks stay silent.
        let snap3 = AttentionSnapshot(waiting: [perm1, perm2], errors: 0, agents: [waitingRun1, waitingRun2],
                                      loading: 0, unreadable: [], races: nil, scanning: false, working: 0)
        XCTAssertTrue(snap3.isComplete)
        XCTAssertTrue(center.update(host: host, snapshot: snap3, visible: [], settings: .init(), now: t0.addingTimeInterval(2)).isEmpty)

        // Snapshot #4: after baseline latched, a genuinely new notifyNewWaiting permission ask notifies once.
        let snap4 = AttentionSnapshot(waiting: [perm1, perm2, perm3], errors: 0, agents: [waitingRun1, waitingRun2, waitingRun3],
                                      loading: 0, unreadable: [], races: nil, scanning: false, working: 0)
        let posted = posts(center.update(host: host, snapshot: snap4, visible: [], settings: .init(), now: t0.addingTimeInterval(3)))
        XCTAssertEqual(posted.map(\.title), ["Claude Code 要你批准"])
        XCTAssertEqual(posted.map { $0.question?.questionID }, ["perm-3"])
        XCTAssertTrue(center.update(host: host, snapshot: snap4, visible: [], settings: .init(), now: t0.addingTimeInterval(4)).isEmpty)
    }

    func testStaleWaitingAsksOlderThan30MinutesAreSuppressed() {
        let iso = ISO8601DateFormatter()
        let now = Date(timeIntervalSince1970: 1_760_000_000)
        let staleAt = iso.string(from: now.addingTimeInterval(-1801))
        let staleFracAt = iso.string(from: now.addingTimeInterval(-3600)).replacingOccurrences(of: "Z", with: ".123456789Z")
        let boundaryAt = iso.string(from: now.addingTimeInterval(-1800))
        let freshAt = iso.string(from: now.addingTimeInterval(-60))

        var n = AgentNotifier(host: host)
        // Complete baseline.
        XCTAssertTrue(update(&n, [agent("working", run: "run-work")], now: now).isEmpty)

        // 1) Stale notifyNewWaiting ask (> 1800s old, plain and fractional RFC 3339) is suppressed.
        let staleDecision = AttentionAgent(run: "debate:stale", terminal: "term-s", ws: "ws-1", workspace: "支付",
                                           title: "旧审批", label: "Claude Code", state: "waiting", notifyNewWaiting: true)
        let staleQ = AttentionQuestion(run: staleDecision.run, terminal: "term-s", ws: "ws-1", workspace: "支付",
                                       title: "旧审批", kind: "permission", question: "运行 rm", questionID: "stale-1", at: staleAt)
        XCTAssertTrue(posts(update(&n, [agent("working", run: "run-work"), staleDecision],
                                   questions: [staleQ], now: now)).isEmpty)

        // 2) Stale working -> waiting ask (> 1800s old with fractional seconds) is also suppressed.
        let staleWorkQ = AttentionQuestion(run: "run-work", terminal: "term-1", ws: "ws-1", workspace: "支付",
                                           title: "修复登录", kind: "permission", question: "旧权限", questionID: "stale-2", at: staleFracAt)
        XCTAssertTrue(posts(update(&n, [agent("waiting", run: "run-work"), staleDecision],
                                   questions: [staleWorkQ, staleQ], now: now)).isEmpty)

        // 3) Exactly 1800s (30 minutes) old is not older than 30 minutes and still notifies.
        let boundaryDecision = AttentionAgent(run: "debate:edge", terminal: "term-e", ws: "ws-1", workspace: "支付",
                                              title: "边界审批", label: "Claude Code", state: "waiting", notifyNewWaiting: true)
        let boundaryQ = AttentionQuestion(run: boundaryDecision.run, terminal: "term-e", ws: "ws-1", workspace: "支付",
                                          title: "边界审批", kind: "permission", question: "边界", questionID: "edge-1", at: boundaryAt)
        XCTAssertEqual(posts(update(&n, [agent("waiting", run: "run-work"), staleDecision, boundaryDecision],
                                    questions: [staleWorkQ, staleQ, boundaryQ], now: now)).map { $0.question?.questionID }, ["edge-1"])

        // 4) Fresh ask (60s old) and nil / Go-zero-time asks still notify.
        let freshDecision = AttentionAgent(run: "debate:fresh", terminal: "term-f", ws: "ws-1", workspace: "支付",
                                           title: "新审批", label: "Claude Code", state: "waiting", notifyNewWaiting: true)
        let freshQ = AttentionQuestion(run: freshDecision.run, terminal: "term-f", ws: "ws-1", workspace: "支付",
                                       title: "新审批", kind: "permission", question: "新权限", questionID: "fresh-1", at: freshAt)
        let zeroDecision = AttentionAgent(run: "debate:zero", terminal: "term-z", ws: "ws-1", workspace: "支付",
                                          title: "零时间", label: "Claude Code", state: "waiting", notifyNewWaiting: true)
        let zeroQ = AttentionQuestion(run: zeroDecision.run, terminal: "term-z", ws: "ws-1", workspace: "支付",
                                      title: "零时间", kind: "permission", question: "无时间戳", questionID: "zero-1",
                                      at: "0001-01-01T00:00:00Z")
        let freshPosted = posts(update(&n, [agent("waiting", run: "run-work"), staleDecision, boundaryDecision, freshDecision, zeroDecision],
                                       questions: [staleWorkQ, staleQ, boundaryQ, freshQ, zeroQ], now: now))
        XCTAssertEqual(Set(freshPosted.compactMap { $0.question?.questionID }), ["fresh-1", "zero-1"])
    }

    func testNotifiedWaitingQuestionStorePersistsBoundedPerHostLRUAndPreventsRePostAfterRelaunch() throws {
        let suite = "loom.tests.notified.\(UUID().uuidString)"
        let defaults = try XCTUnwrap(UserDefaults(suiteName: suite))
        defer { defaults.removePersistentDomain(forName: suite) }

        let hostA = host
        let hostB = UUID(uuidString: "22222222-2222-2222-2222-222222222222")!
        let store = NotifiedWaitingQuestionStore(defaults: defaults, prefix: "t.notified", limit: 3)

        // LRU eviction + MRU touch + caching + per-host isolation.
        XCTAssertEqual(store.defaultsReads, 0)
        XCTAssertFalse(store.contains("q1", for: hostA))
        XCTAssertEqual(store.defaultsReads, 1)
        store.record(["q1", "q2", "q3"], for: hostA)
        store.record("q1", for: hostA) // touch q1 -> MRU order becomes [q2, q3, q1]
        store.record("q4", for: hostA) // evicts q2 -> [q3, q1, q4]
        XCTAssertEqual(store.defaultsReads, 1, "cached after initial read")

        XCTAssertFalse(store.contains("q2", for: hostA))
        XCTAssertTrue(store.contains("q1", for: hostA))
        XCTAssertTrue(store.contains("q3", for: hostA))
        XCTAssertTrue(store.contains("q4", for: hostA))
        XCTAssertFalse(store.contains("q1", for: hostB), "hosts are isolated")
        store.record("q1", for: hostB)

        // Fresh store instance simulates app restart reading from UserDefaults.
        let reloaded = NotifiedWaitingQuestionStore(defaults: try XCTUnwrap(UserDefaults(suiteName: suite)), prefix: "t.notified", limit: 3)
        XCTAssertFalse(reloaded.contains("q2", for: hostA))
        XCTAssertTrue(reloaded.contains("q1", for: hostA))
        XCTAssertTrue(reloaded.contains("q3", for: hostA))
        XCTAssertTrue(reloaded.contains("q4", for: hostA))
        XCTAssertTrue(reloaded.contains("q1", for: hostB))

        reloaded.remove(host: hostA)
        XCTAssertFalse(reloaded.contains("q1", for: hostA))
        XCTAssertTrue(reloaded.contains("q1", for: hostB), "removing hostA keeps hostB")

        // Full update & relaunch flow: a permission prompt posted before update is never re-posted after relaunch.
        let now = Date(timeIntervalSince1970: 1_760_000_000)
        let recentAt = ISO8601DateFormatter().string(from: now.addingTimeInterval(-30))
        let prodStore = NotifiedWaitingQuestionStore(defaults: defaults, prefix: "t.relaunch")
        let perm1 = AttentionQuestion(run: "run-1", terminal: "term-1", ws: "ws-1", workspace: "支付",
                                      title: "修复登录", kind: "permission", question: "允许执行命令",
                                      questionID: "perm-relaunch-1", at: recentAt)
        var beforeUpdate = AgentNotificationCenter()
        XCTAssertTrue(beforeUpdate.update(host: hostA, agents: [agent("working")], questions: [],
                                          visible: [], settings: .init(), now: now, notifiedStore: prodStore).isEmpty)
        let initialPost = posts(beforeUpdate.update(host: hostA, agents: [agent("waiting")], questions: [perm1],
                                                    visible: [], settings: .init(), now: now, notifiedStore: prodStore))
        XCTAssertEqual(initialPost.map(\.title), ["测试 CLI 要你批准"])

        // Relaunch with a new center and a new store instance backed by the same UserDefaults.
        let afterStore = NotifiedWaitingQuestionStore(defaults: try XCTUnwrap(UserDefaults(suiteName: suite)), prefix: "t.relaunch")
        var afterUpdate = AgentNotificationCenter()
        // Baseline empty snapshot followed by a late notifyNewWaiting run carrying the already-posted questionID.
        XCTAssertTrue(afterUpdate.update(host: hostA, agents: [], questions: [],
                                         visible: [], settings: .init(), now: now.addingTimeInterval(10),
                                         notifiedStore: afterStore).isEmpty)
        let relaunchedAgent = AttentionAgent(run: "run-1", terminal: "term-1", ws: "ws-1", workspace: "支付",
                                             title: "修复登录", label: "测试 CLI", state: "waiting", notifyNewWaiting: true)
        XCTAssertTrue(posts(afterUpdate.update(host: hostA, agents: [relaunchedAgent], questions: [perm1],
                                               visible: [], settings: .init(), now: now.addingTimeInterval(11),
                                               notifiedStore: afterStore)).isEmpty,
                      "already-notified questionID must never re-post after app update & relaunch")

        // A genuinely brand-new questionID after relaunch still notifies.
        let perm2 = AttentionQuestion(run: "run-1", terminal: "term-1", ws: "ws-1", workspace: "支付",
                                      title: "修复登录", kind: "permission", question: "新的权限请求",
                                      questionID: "perm-relaunch-2", at: recentAt)
        let freshPost = posts(afterUpdate.update(host: hostA, agents: [relaunchedAgent], questions: [perm1, perm2],
                                                 visible: [], settings: .init(), now: now.addingTimeInterval(12),
                                                 notifiedStore: afterStore))
        XCTAssertEqual(freshPost.map { $0.question?.questionID }, ["perm-relaunch-2"])
    }

    func testDeliveredNotificationReconciliationIdentifiesStaleMacCapAsksAndHostWaiting() {
        let otherHost = UUID(uuidString: "22222222-2222-2222-2222-222222222222")!
        let activeQ = AttentionQuestion(run: "run-1", terminal: "term-1", ws: "ws-1", workspace: "支付",
                                        title: "修复登录", agent: "", kind: "permission", question: "批准？",
                                        questionID: "q-active", unread: true)
        let readQ = AttentionQuestion(run: "run-2", terminal: "term-2", ws: "ws-1", workspace: "支付",
                                      title: "已读", agent: "", kind: "permission", question: "已读",
                                      questionID: "q-read", unread: false)

        let activeID = AttentionNotice.waitingIdentifier(host: host, run: "run-1", agent: "", questionID: "q-active")
        let readID = AttentionNotice.waitingIdentifier(host: host, run: "run-2", agent: "", questionID: "q-read")
        let goneID = AttentionNotice.waitingIdentifier(host: host, run: "run-3", agent: "", questionID: "q-gone")
        let otherHostID = AttentionNotice.waitingIdentifier(host: otherHost, run: "run-9", agent: "", questionID: "q-other")
        let doneID = AttentionNotice.doneIdentifier(host: host, run: "run-1")
        let macAsk1 = "loom.maccap.ask.\(host.uuidString).42"
        let macAsk2 = "loom.maccap.ask.\(otherHost.uuidString).7"
        let delivered = [activeID, readID, goneID, otherHostID, doneID, macAsk1, macAsk2]

        XCTAssertEqual(AttentionNotice.staleDeliveredMacCapAskIdentifiers(delivered: delivered), [macAsk1, macAsk2])
        XCTAssertEqual(
            AttentionNotice.staleDeliveredWaitingIdentifiers(delivered: delivered, host: host, activeQuestions: [activeQ, readQ]),
            [readID, goneID]
        )
    }
}
