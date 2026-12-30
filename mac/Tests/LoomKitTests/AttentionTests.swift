import Foundation
import XCTest
@testable import LoomKit

final class AttentionTests: XCTestCase {
    private let host = UUID(uuidString: "11111111-1111-1111-1111-111111111111")!
    private let other = UUID(uuidString: "22222222-2222-2222-2222-222222222222")!

    private func question(_ run: String = "same-run", agent: String = "", options: [String] = ["保留", "重试", "稍后", "第四项"], id: String? = "native-question-1") -> AttentionQuestion {
        AttentionQuestion(run: run, terminal: "terminal", ws: "workspace", workspace: "工作区", title: "任务",
                          agent: agent, question: "第一行\n" + String(repeating: "问题原文", count: 500), options: options, questionID: id)
    }

    func testViewedQuestionsLeaveReminderCountsAndQueueButRemainAnswerable() throws {
        let data = Data(#"{"waiting":[{"questionID":"q1","run":"r","terminal":"t","ws":"w","workspace":"Work","title":"Task","agent":"","name":"","kind":"question","question":"Continue?","options":[],"unread":false}],"errors":0,"agents":[{"run":"r","terminal":"t","ws":"w","workspace":"Work","title":"Task","profile":"fake","state":"waiting","interrupted":false,"stateText":"Waiting","stateStartedAt":"2026-11-13T03:00:00Z","unread":false}]}"#.utf8)
        let snapshot = try JSONDecoder().decode(AttentionSnapshot.self, from: data)
        XCTAssertEqual(snapshot.needsYouRuns(asking: true), 0)
        XCTAssertEqual(snapshot.waiting.count, 1)
        XCTAssertTrue(snapshot.waiting[0].acceptsReply)
        XCTAssertFalse(snapshot.waiting[0].needsReminder)
        let now = ISO8601DateFormatter().date(from: "2026-11-13T03:01:00Z")!
        XCTAssertTrue(AttentionQueue.order([(host, true, snapshot.agents ?? [])], now: now).isEmpty)
    }

    func testNotificationRoundTripKeepsTheHostAndOriginalQuestion() throws {
        let notice = AttentionNotice(host: host, question: question())
        let decoded = try JSONDecoder().decode(AttentionNotice.self, from: JSONEncoder().encode(notice))
        XCTAssertEqual(decoded.target, AttentionTarget(host: host, ws: "workspace", run: "same-run", terminal: "terminal"))
        XCTAssertEqual(decoded.question, question())
        XCTAssertNotEqual(decoded.target, question().target(host: other), "equal run ids on different hosts stay separate")
    }

    func testTextReplyPreservesNewlinesAndChoiceUsesThatNotificationsOptions() {
        let notice = AttentionNotice(host: host, question: question())
        XCTAssertEqual(notice.reply(action: AttentionNotice.replyAction, text: "  回复\n第二行  "), "  回复\n第二行  ")
        XCTAssertEqual(notice.reply(action: AttentionNotice.optionPrefix + "1", text: nil), "重试")
        XCTAssertNil(notice.reply(action: AttentionNotice.replyAction, text: " \n "))
        XCTAssertNil(notice.reply(action: AttentionNotice.optionPrefix + "-1", text: nil))
        XCTAssertNil(notice.reply(action: AttentionNotice.optionPrefix + "99", text: nil))
        XCTAssertNil(notice.reply(action: "unknown", text: "do not send"))
        XCTAssertEqual(notice.question.options.count, 4, "the menu panel keeps options beyond the notification action limit")
    }

    /// BG1-21: a question the host marks terminal-only (permission,
    /// multiSelect, Codex approvals, queued dialogs) offers no reply action
    /// and turns no action into a reply; others keep reply + three choices.
    func testTerminalOnlyQuestionOffersNoReply() throws {
        let open = AttentionNotice(host: host, question: question())
        XCTAssertEqual(open.replyActions.map(\.id), [AttentionNotice.replyAction] + (0..<3).map { AttentionNotice.optionPrefix + String($0) })
        XCTAssertEqual(open.replyActions.map(\.title), ["回复…", "保留", "重试", "稍后"])
        let data = try JSONSerialization.data(withJSONObject: ["waiting": [[
            "questionID": "q", "run": "r", "terminal": "t", "ws": "w", "workspace": "工作区", "title": "任务", "agent": "", "name": "",
            "kind": "permission", "question": "运行 rm", "options": [] as [String], "terminalOnly": "这是权限请求，不接受远程回答：请在终端里批准或拒绝",
        ]], "errors": 0])
        let blocked = try XCTUnwrap(JSONDecoder().decode(AttentionSnapshot.self, from: data).waiting.first)
        XCTAssertEqual(blocked.terminalOnly, "这是权限请求，不接受远程回答：请在终端里批准或拒绝", "the host's reason is decoded")
        let notice = try JSONDecoder().decode(AttentionNotice.self, from: JSONEncoder().encode(AttentionNotice(host: host, question: blocked)))
        XCTAssertTrue(notice.replyActions.isEmpty)
        XCTAssertNil(notice.reply(action: AttentionNotice.replyAction, text: "不要"), "an older notification's action cannot reply either")
        XCTAssertNil(question().terminalOnly, "a snapshot without the key stays answerable")
        // FT62-02: a permission takes no reply even from a host that sends no terminalOnly.
        let permission = AttentionQuestion(run: "r", terminal: "t", ws: "w", workspace: "", title: "", kind: "permission", question: "运行 rm", options: ["Yes"])
        XCTAssertTrue(AttentionNotice(host: host, question: permission).replyActions.isEmpty)
    }

    /// FT76-02: the notification body lists the choices it offers with the
    /// note under each (140 characters a line, the notification-summary
    /// rule); choices without notes add no lines.
    func testNotificationBodyListsOptionNotes() throws {
        let data = try JSONSerialization.data(withJSONObject: ["waiting": [[
            "questionID": "q", "run": "r", "terminal": "t", "ws": "w", "workspace": "工作区", "title": "任务", "agent": "", "name": "",
            "kind": "question", "question": "超时怎么办？", "options": ["重试", "降级", "报错", "第四项"],
            "optionNotes": ["再请求一次", "", String(repeating: "长", count: 200), "不在通知里"],
        ]], "errors": 0])
        let q = try XCTUnwrap(JSONDecoder().decode(AttentionSnapshot.self, from: data).waiting.first)
        XCTAssertEqual(q.optionNotes?[0], "再请求一次")
        let lines = AttentionNotice(host: host, question: q).optionLines
        XCTAssertEqual(lines.count, 2, "only choices with a note, only the three the notification offers")
        guard lines.count == 2 else { return }
        XCTAssertEqual(lines[0], "1. 重试：再请求一次")
        XCTAssertTrue(lines[1].hasPrefix("3. 报错：长") && lines[1].count == 140 && lines[1].hasSuffix("…"))
        XCTAssertTrue(AttentionNotice(host: host, question: question()).optionLines.isEmpty, "a snapshot without notes")
    }

    // D81: the shell's cross-host queue is the page's rule (shared fixture,
    // web/dev/test/attention.test.mjs reads the same file per host).
    func testQueueOrdersEveryHostByKindThenWaitingTime() throws {
        struct Row: Decodable { let host, ws, run, terminal, state, at: String; let unread, stuck: Bool?; let asking: String? }
        struct Fixture: Decodable { let now: String; let hosts: [String]; let agents: [Row]; let order: [String] }
        let url = URL(fileURLWithPath: #filePath).deletingLastPathComponent().appendingPathComponent("Fixtures/attention-queue.json")
        let f = try JSONDecoder().decode(Fixture.self, from: Data(contentsOf: url))
        let ids = Dictionary(uniqueKeysWithValues: f.hosts.map { ($0, UUID()) })
        let hosts = f.hosts.map { name in
            (host: ids[name]!, asking: true, agents: f.agents.filter { $0.host == name }.map {
                AttentionAgent(run: $0.run, terminal: $0.terminal, ws: $0.ws, workspace: $0.ws, title: "", state: $0.state,
                               stateStartedAt: $0.at, asking: $0.asking, stuckSince: $0.stuck == true ? $0.at : nil, unread: $0.unread)
            })
        }
        let now = try XCTUnwrap(ISO8601DateFormatter().date(from: f.now))
        XCTAssertEqual(AttentionQueue.order(hosts, now: now).map(\.run), f.order)
    }

    func testQueueFieldsDecodeAndOldLoomdRanksOnlyWaitingAndError() throws {
        let json = #"[{"run":"r","terminal":"t","ws":"w","workspace":"W","title":"","profile":"","state":"working","interrupted":false,"stateText":"","stateStartedAt":"2026-11-06T09:00:00.123456789Z","unread":false,"stuckSince":"2026-11-06T09:30:00Z"},"#
            + #"{"run":"o","terminal":"t2","ws":"w","workspace":"W","title":"","profile":"","state":"done","interrupted":false,"stateText":"","stateStartedAt":"2026-11-06T09:59:00Z"}]"#
        let agents = try JSONDecoder().decode([AttentionAgent].self, from: Data(json.utf8))
        let now = ISO8601DateFormatter().date(from: "2026-11-06T10:00:00Z")!
        XCTAssertEqual(agents.map { AttentionQueue.rank($0, now: now) }, [2, 0], "stuck from the snapshot; no unread field ranks nothing")
    }

    func testCursorStartsAfterTheShownAgentElseTheLastJumpAndWraps() {
        let t = { (h: UUID, run: String) in AttentionTarget(host: h, ws: "w", run: run, terminal: "t-" + run) }
        let q = [t(host, "a"), t(other, "b"), t(host, "c")]
        var cursor = AttentionCursor()
        XCTAssertEqual(cursor.next(q)?.run, "a")
        XCTAssertEqual(cursor.next(q)?.run, "b")
        XCTAssertEqual(cursor.next(q, current: q[2].id)?.run, "a", "the page's shown Agent wins over the last jump, and wraps")
        XCTAssertEqual(cursor.next(q, current: "\(other.uuidString)/gone")?.run, "b", "an unknown shown Agent falls back to the last jump")
        XCTAssertEqual(cursor.next([q[2]])?.run, "c", "the last jump left the queue: start at the top")
        XCTAssertNil(cursor.next([]))
    }

    // FT62-04: report the answered question once; with nothing left the next
    // ⌃⌥Space goes back to the App the walk started from; a decline forgets.
    func testReturnReportsTheAnsweredQuestionOnceThenTheFirstApp() {
        let t = { (run: String) in AttentionTarget(host: self.host, ws: "w", run: run, terminal: "t-" + run) }
        let feishu = AttentionReturn.App(bundleID: "com.electron.lark", name: "飞书")
        var r = AttentionReturn()
        r.jumped(to: t("a"), waiting: true, from: feishu)
        let live: Set<UUID> = [host]
        XCTAssertNil(r.handled([t("a"), t("b")], live: live), "still waiting")
        XCTAssertNil(r.takeApp([]), "not while a question is watched")
        r.jumped(to: t("b"), waiting: true, from: nil)
        XCTAssertNil(r.handled([], live: []), "its host went offline: not an answer")
        XCTAssertEqual(r.handled([t("a")], live: live), t("b"))
        XCTAssertNil(r.handled([t("a")], live: live), "reported once")
        XCTAssertNil(r.takeApp([t("a")]), "something is left")
        XCTAssertEqual(r.takeApp([]), feishu, "the walk's first App, kept across Argo-started jumps")
        XCTAssertNil(r.takeApp([]))
        r.jumped(to: t("c"), waiting: false, from: feishu)
        XCTAssertNil(r.handled([], live: live), "a finished-unseen or error target is not watched")
        r.declined()
        XCTAssertNil(r.takeApp([]), "the user moved on")
    }

    func testNativeReplyRequestUsesOnlyTheBoundLoopbackHostAndDeliveryAPI() throws {
        let client = AttentionClient(port: 45678, token: "test-secret")
        defer { client.close() }
        let request = try client.replyRequest(question(agent: "child"), text: "回复\n第二行")
        XCTAssertEqual(request.url?.absoluteString, "http://127.0.0.1:45678/api/agents/same-run/reply")
        XCTAssertEqual(request.httpMethod, "POST")
        XCTAssertEqual(request.value(forHTTPHeaderField: "Authorization"), "Bearer test-secret")
        XCTAssertEqual(request.value(forHTTPHeaderField: "Origin"), "http://127.0.0.1:45678")
        let data = try XCTUnwrap(request.httpBody)
        let body = try XCTUnwrap(JSONSerialization.jsonObject(with: data) as? [String: Any])
        XCTAssertEqual(body["terminal"] as? String, "terminal")
        XCTAssertEqual(body["text"] as? String, "回复\n第二行")
        XCTAssertEqual(body["questionID"] as? String, "native-question-1")
        XCTAssertEqual(body["agent"] as? String, "child")
        XCTAssertNil(body["followUp"])
        let finished = AttentionQuestion(run: "same-run", terminal: "terminal", ws: "ws", workspace: "W", title: "Q",
                                         question: "确认？", questionID: "native-question-1", followUp: true)
        XCTAssertTrue(finished.acceptsReply)
        XCTAssertEqual(finished.followUpHint, "本轮已结束，回复将作为新消息发送。")
        let next = try client.replyRequest(finished, text: "继续")
        let fields = try XCTUnwrap(JSONSerialization.jsonObject(with: XCTUnwrap(next.httpBody)) as? [String: Any])
        XCTAssertEqual(fields["followUp"] as? Bool, true)
        XCTAssertNil(body["submit"], "waiting replies never enter the ordinary queue")
        XCTAssertNil(body["host"], "host selection is the established tunnel, never request data")
    }

    func testOldNoticeAndNextQuestionHaveSeparateDraftAndFailureKeys() throws {
        let q1 = question(id: "q1")
        let q2 = question(id: "q2")
        let old = AttentionEntry(host: host, hostName: "A", question: q1)
        let next = AttentionEntry(host: host, hostName: "A", question: q2)
        XCTAssertNotEqual(old.id, next.id, "old text, failures and send state cannot migrate to Q2")
        let notice = try JSONDecoder().decode(AttentionNotice.self, from: JSONEncoder().encode(AttentionNotice(host: host, question: q1)))
        let client = AttentionClient(port: 45678, token: "test-secret")
        defer { client.close() }
        for answer in [notice.reply(action: AttentionNotice.replyAction, text: "Q1 的文字")!, notice.reply(action: AttentionNotice.optionPrefix + "1", text: nil)!] {
            let request = try client.replyRequest(notice.question, text: answer)
            let body = try XCTUnwrap(JSONSerialization.jsonObject(with: XCTUnwrap(request.httpBody)) as? [String: Any])
            XCTAssertEqual(body["questionID"] as? String, "q1", "text and option actions both retain Q1")
            XCTAssertEqual(body["text"] as? String, answer)
        }
        let legacy = AttentionNotice(host: host, question: question(id: nil))
        let legacyNotice = try JSONDecoder().decode(AttentionNotice.self, from: JSONEncoder().encode(legacy))
        XCTAssertEqual(legacyNotice.reply(action: AttentionNotice.replyAction, text: "保留旧文字"), "保留旧文字")
        XCTAssertThrowsError(try client.replyRequest(legacyNotice.question, text: "保留旧文字"))
    }

    func testSnapshotPreservesMultipleWaitingMembersAndErrorCount() throws {
        let data = try JSONSerialization.data(withJSONObject: [
            "waiting": [question(), question(agent: "child")].map { q in
                try! JSONSerialization.jsonObject(with: JSONEncoder().encode(q))
            }, "errors": 2,
        ])
        let snapshot = try JSONDecoder().decode(AttentionSnapshot.self, from: data)
        XCTAssertEqual(snapshot.waiting.count, 2)
        XCTAssertEqual(snapshot.errors, 2)
        XCTAssertEqual(snapshot.waiting[1].agent, "child")
    }

    /// OR-029 wiring: this is the exact JSON AttentionHost decodes, so the
    /// shell's completion notice can name the background commands.
    func testSnapshotDecodesBackgroundCommands() throws {
        let data = try JSONSerialization.data(withJSONObject: [
            "waiting": [], "errors": 0, "loading": 0,
            "agents": [[
                "run": "run-1", "terminal": "term-1", "ws": "ws-1", "workspace": "支付",
                "title": "修复登录", "label": "Claude Code", "profile": "claude",
                "state": "done", "interrupted": false, "stateText": "回合结束 · 后台 2 个命令运行中",
                "stateStartedAt": "2026-11-04T08:00:00Z", "backgroundCommands": 2,
            ]],
        ])
        let snapshot = try JSONDecoder().decode(AttentionSnapshot.self, from: data)
        XCTAssertEqual(snapshot.agents?.first?.backgroundCommands, 2)
        XCTAssertEqual(snapshot.agents?.first?.label, "Claude Code")
        XCTAssertEqual(snapshot.agents?.first?.state, "done")
    }

    func testTargetHeldAcrossAPageReloadIsDeliveredToTheNewDocument() {
        let target = AttentionTarget(host: host, ws: "workspace", run: "same-run", terminal: "terminal")
        var delivery = AttentionDelivery()

        // Before the first ready: held, not lost.
        XCTAssertNil(delivery.deliver(target))
        XCTAssertEqual(delivery.ready(), target)

        // A ready page takes it immediately, exactly once.
        XCTAssertEqual(delivery.deliver(target), target)
        XCTAssertNil(delivery.ready(), "a second ready has nothing to replay")

        // C1-07: a click during the reload window waits for the new document.
        delivery.suspend()
        XCTAssertNil(delivery.deliver(target), "the outgoing document must not consume the target")
        XCTAssertEqual(delivery.ready(), target)

        // Two clicks while loading: the newest target wins, and only once.
        delivery.suspend()
        let newer = AttentionTarget(host: other, ws: "workspace", run: "other-run", terminal: "terminal")
        XCTAssertNil(delivery.deliver(target))
        XCTAssertNil(delivery.deliver(newer))
        XCTAssertEqual(delivery.ready(), newer)
        XCTAssertNil(delivery.ready())
    }

    func testParseRFC3339HandlesOffsetsFractionsLeapYearsAndCutoff() throws {
        // Cutoff is strictly greater than 2000-01-01T00:00:00Z in UTC.
        XCTAssertNil(AttentionQueue.parseRFC3339("2000-01-01T00:00:00Z", keepFraction: false))
        XCTAssertNil(AttentionQueue.parseRFC3339("2000-01-01T00:00:00.500Z", keepFraction: true))
        XCTAssertNil(AttentionQueue.parseRFC3339("2000-01-01T08:00:00+08:00", keepFraction: false))
        let afterCutoff = try XCTUnwrap(AttentionQueue.parseRFC3339("1999-12-31T23:59:59-01:00", keepFraction: false))
        XCTAssertEqual(afterCutoff.timeIntervalSince1970, 946_688_399, accuracy: 1e-6)

        // Offset signs (+ subtracts, - adds) and lowercase t/z plus compact offsets.
        let utc = try XCTUnwrap(AttentionQueue.parseRFC3339("2026-11-06T02:02:07Z", keepFraction: false))
        let plus8 = try XCTUnwrap(AttentionQueue.parseRFC3339("2026-11-06t10:02:07+08:00", keepFraction: false))
        let plus8Compact = try XCTUnwrap(AttentionQueue.parseRFC3339("2026-11-06T10:02:07+0800", keepFraction: false))
        let minus5 = try XCTUnwrap(AttentionQueue.parseRFC3339("2026-11-05T21:02:07-05:00", keepFraction: false))
        XCTAssertEqual(plus8, utc)
        XCTAssertEqual(plus8Compact, utc)
        XCTAssertEqual(minus5, utc)

        // Leap years and invalid calendar bounds / syntax.
        XCTAssertNotNil(AttentionQueue.parseRFC3339("2024-02-29T12:00:00z", keepFraction: false))
        XCTAssertNil(AttentionQueue.parseRFC3339("2025-02-29T12:00:00Z", keepFraction: false))
        XCTAssertNil(AttentionQueue.parseRFC3339("2100-02-29T12:00:00Z", keepFraction: false))
        XCTAssertNil(AttentionQueue.parseRFC3339("2026-04-31T00:00:00Z", keepFraction: false))
        XCTAssertNil(AttentionQueue.parseRFC3339("2026-13-01T00:00:00Z", keepFraction: false))
        XCTAssertNil(AttentionQueue.parseRFC3339("2026-11-06T24:00:00Z", keepFraction: false))
        XCTAssertNil(AttentionQueue.parseRFC3339("2026-11-06T10:00:00.Z", keepFraction: true))
        XCTAssertNil(AttentionQueue.parseRFC3339("2026-11-06T10:00:00Zextra", keepFraction: false))
        XCTAssertNil(AttentionQueue.parseRFC3339("2026-11-06 10:00:00Z", keepFraction: false))
    }
}
