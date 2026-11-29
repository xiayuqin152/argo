import Foundation
import XCTest
@testable import LoomKit

/// browser_ux: B-01 (a browser ask-user goes through the notification rules
/// and opens its tab), B-04 (action cues), B-06 (in-app Web Inspector switch).
final class BrowserAgentUXTests: XCTestCase {
    private let host = UUID(uuidString: "22222222-2222-2222-2222-222222222222")!

    private func agent(_ state: String) -> AttentionAgent {
        AttentionAgent(run: "run-1", terminal: "term-1", ws: "ws-1", workspace: "支付", title: "修复登录",
                       label: "Claude Code", profile: "claude", state: state, stateStartedAt: "2026-11-05T08:00:00Z")
    }

    private func browserQuestion(_ id: String, text: String = "等你在浏览器里操作：请完成登录") -> AttentionQuestion {
        AttentionQuestion(run: "run-1", terminal: "term-1", ws: "ws-1", workspace: "支付", title: "修复登录",
                          kind: "browser", question: text, options: [], questionID: id, tab: "t3")
    }

    private func posts(_ effects: [AgentNotificationEffect]) -> [AgentNotification] {
        effects.compactMap { if case .post(let n) = $0 { return n } else { return nil } }
    }

    private func withdrawn(_ effects: [AgentNotificationEffect]) -> [String] {
        effects.flatMap { if case .withdraw(let ids) = $0 { return ids } else { return [] } }
    }

    // MARK: B-01

    /// loomd's /api/attention entry for a browser ask-user (internal/server
    /// attentionQuestion: kind "browser", tab).
    func testSnapshotDecodesTheBrowserQuestionAndItsTab() throws {
        let json = #"{"waiting":[{"questionID":"browser-1","run":"run-1","terminal":"term-1","ws":"ws-1","workspace":"支付","title":"修复登录","agent":"","name":"","kind":"browser","question":"等你在浏览器里操作：请完成登录","options":[],"tab":"t3"}],"errors":0}"#
        let snapshot = try JSONDecoder().decode(AttentionSnapshot.self, from: Data(json.utf8))
        let q = try XCTUnwrap(snapshot.waiting.first)
        XCTAssertTrue(q.isBrowser)
        XCTAssertFalse(q.acceptsReply)
        XCTAssertTrue(AttentionNotice(host: host, question: q).replyActions.isEmpty, "the notice offers no reply actions")
        XCTAssertEqual(q.target(host: host), AttentionTarget(host: host, ws: "ws-1", run: "run-1", terminal: "term-1", tab: "t3"))
        // An ordinary question keeps the plain target, even if a tab slipped in.
        let plain = AttentionQuestion(run: "run-1", terminal: "term-1", ws: "ws-1", workspace: "", title: "",
                                      question: "继续？", questionID: "q", tab: "t3")
        XCTAssertNil(plain.target(host: host).tab)
        XCTAssertTrue(plain.acceptsReply)
    }

    /// A notification stored before `tab` existed still opens its Agent.
    func testTargetsRoundTripAndOldPayloadsDecode() throws {
        let target = AttentionTarget(host: host, ws: "ws-1", run: "run-1", terminal: "term-1", tab: "t3")
        XCTAssertEqual(try JSONDecoder().decode(AttentionTarget.self, from: JSONEncoder().encode(target)), target)
        let old = #"{"host":"22222222-2222-2222-2222-222222222222","ws":"ws-1","run":"run-1","terminal":"term-1"}"#
        let decoded = try JSONDecoder().decode(AttentionTarget.self, from: Data(old.utf8))
        XCTAssertNil(decoded.tab)
        XCTAssertEqual(decoded.id, target.id, "the cursor identity does not depend on the tab")
        XCTAssertNil(AttentionTarget(host: host, ws: "w", run: "r", terminal: "t", tab: "").tab)
    }

    /// No reply action can type into the terminal for a browser question,
    /// even through a category registered for it earlier.
    func testABrowserNoticeTakesNoReply() {
        let notice = AttentionNotice(host: host, question: browserQuestion("browser-1"))
        XCTAssertNil(notice.reply(action: AttentionNotice.replyAction, text: "好了"))
        XCTAssertNil(notice.reply(action: AttentionNotice.optionPrefix + "0", text: nil))
        XCTAssertEqual(notice.target.tab, "t3")
    }

    /// D54/D57/D58 unchanged: posted once with a fixed id while nobody looks,
    /// withdrawn when its tab is seen, replaced by the reminder (new identity).
    func testBrowserAskFollowsTheNotificationRules() {
        var n = AgentNotifier(host: host)
        let t0 = Date(timeIntervalSince1970: 1_800_000_000)
        _ = n.update([agent("working")], questions: [], visible: [], settings: .init(), now: t0)
        let first = n.update([agent("waiting")], questions: [browserQuestion("browser-1")], visible: [], settings: .init(), now: t0)
        let posted = posts(first)
        XCTAssertEqual(posted.count, 1)
        XCTAssertEqual(posted[0].title, "Claude Code 等你在浏览器里操作")
        XCTAssertEqual(posted[0].body, "支付 · 修复登录\n等你在浏览器里操作：请完成登录")
        XCTAssertEqual(posted[0].identifier, AttentionNotice.waitingIdentifier(host: host, run: "run-1", agent: "", questionID: "browser-1"))
        XCTAssertEqual(posted[0].target?.tab, "t3")
        XCTAssertEqual(posted[0].question?.tab, "t3")
        // The same snapshot again posts nothing.
        XCTAssertEqual(posts(n.update([agent("waiting")], questions: [browserQuestion("browser-1")], visible: [], settings: .init(), now: t0)), [])
        // The reminder: the first notice goes, the reminder comes.
        let reminder = n.update([agent("waiting")], questions: [browserQuestion("browser-1.remind", text: "还剩约 1 分钟，等你在浏览器里操作：请完成登录")],
                                visible: [], settings: .init(), now: t0)
        XCTAssertEqual(withdrawn(reminder), [posted[0].identifier])
        XCTAssertEqual(posts(reminder).map(\.body), ["支付 · 修复登录\n还剩约 1 分钟，等你在浏览器里操作：请完成登录"])
        // The page reports the run visible while its tab is on screen: withdrawn.
        let seen = n.update([agent("waiting")], questions: [browserQuestion("browser-1.remind")], visible: ["run-1"], settings: .init(), now: t0)
        XCTAssertEqual(withdrawn(seen), [AttentionNotice.waitingIdentifier(host: host, run: "run-1", agent: "", questionID: "browser-1.remind")])
        XCTAssertEqual(posts(seen), [])
        // FT132-01 ②: once the user completes it (the ask ends), the notice goes.
        var m = AgentNotifier(host: host)
        _ = m.update([agent("working")], questions: [], visible: [], settings: .init(), now: t0)
        _ = m.update([agent("waiting")], questions: [browserQuestion("browser-2")], visible: [], settings: .init(), now: t0)
        let answered = m.update([agent("working")], questions: [], visible: [], settings: .init(), now: t0)
        XCTAssertEqual(withdrawn(answered), [AttentionNotice.waitingIdentifier(host: host, run: "run-1", agent: "", questionID: "browser-2")])
    }

    func testBrowserAskRespectsTheNeedsYouSwitch() {
        var n = AgentNotifier(host: host)
        let t0 = Date(timeIntervalSince1970: 1_800_000_000)
        let off = AgentNotificationSettings(needsYou: false, done: true)
        _ = n.update([agent("working")], questions: [], visible: [], settings: off, now: t0)
        XCTAssertEqual(n.update([agent("waiting")], questions: [browserQuestion("browser-1")], visible: [], settings: off, now: t0), [])
    }

    // MARK: B-04

    func testCueLabelIsOneRedactedShortLine() {
        XCTAssertEqual(BrowserActionCue.label("  用户名 \n第二行"), "用户名")
        XCTAssertEqual(BrowserActionCue.label("token=abcdefg"), "token=***")
        let long = BrowserActionCue.label(String(repeating: "长", count: 60))
        XCTAssertEqual(long.count, BrowserActionCue.maxLabel)
        XCTAssertTrue(long.hasSuffix("…"))
        let event = BrowserActionCue.event(ws: "w", tab: "t1", op: "fill", target: "密码 password=hunter2")
        XCTAssertEqual(event["type"] as? String, "action")
        XCTAssertEqual(event["target"] as? String, "密码 password=***")
    }

    func testCueOutlinesEveryTargetedOpButKeepsTheClickRing() {
        for op in ["hover", "fill", "select", "press", "type", "scroll", "upload", "drag"] {
            XCTAssertTrue(BrowserActionCue.outlines(op), op)
        }
        for op in ["click", "goto", "snapshot", "eval"] { XCTAssertFalse(BrowserActionCue.outlines(op), op) }
    }

    func testCueRectFollowsZoomFlipAndStaysInThePane() throws {
        let bounds = CGRect(x: 0, y: 0, width: 800, height: 600)
        let css = CGRect(x: 10, y: 20, width: 100, height: 30)
        XCTAssertEqual(BrowserActionCue.viewRect(css, zoom: 1, bounds: bounds, flipped: true), CGRect(x: 8, y: 18, width: 104, height: 34))
        // WKWebView is not flipped: y counts from the bottom; zoom scales all.
        XCTAssertEqual(BrowserActionCue.viewRect(css, zoom: 2, bounds: bounds, flipped: false), CGRect(x: 18, y: 600 - 100 - 2, width: 204, height: 64))
        // Partly outside: clipped to the pane; wholly outside or empty: nothing.
        XCTAssertEqual(BrowserActionCue.viewRect(CGRect(x: -50, y: 0, width: 100, height: 10), zoom: 1, bounds: bounds, flipped: true),
                       CGRect(x: 0, y: 0, width: 52, height: 12))
        XCTAssertNil(BrowserActionCue.viewRect(CGRect(x: 0, y: 900, width: 10, height: 10), zoom: 1, bounds: bounds, flipped: true))
        XCTAssertNil(BrowserActionCue.viewRect(CGRect(x: 0, y: 0, width: 0, height: 10), zoom: 1, bounds: bounds, flipped: true))
        XCTAssertNil(BrowserActionCue.viewRect(css, zoom: 0, bounds: bounds, flipped: true))
        XCTAssertEqual(BrowserActionCue.edge(bounds), bounds.insetBy(dx: 1.5, dy: 1.5))
    }

    /// Only the latest cue of a tab may remove its outline: a fade that ends
    /// after a newer cue moved the outline leaves it on screen.
    func testOnlyTheLatestCueRemovesTheOutline() {
        var g = BrowserCueGenerations()
        let first = g.next("t1")
        let second = g.next("t1")
        let other = g.next("t2")
        XCTAssertFalse(g.isCurrent("t1", first))
        XCTAssertTrue(g.isCurrent("t1", second))
        XCTAssertTrue(g.isCurrent("t2", other))
        g.forget("t1")
        XCTAssertFalse(g.isCurrent("t1", second))
    }

    // MARK: B-06

    private final class FakePrefs: DeveloperExtrasSwitch {
        var available: Bool
        var takes: Bool
        var value = false
        var writes: [Bool] = []
        init(available: Bool, takes: Bool = true) { self.available = available; self.takes = takes }
        var isAvailable: Bool { available }
        var isEnabled: Bool? { available ? value : nil }
        func setEnabled(_ enabled: Bool) { writes.append(enabled); if takes { value = enabled } }
    }

    func testInspectorIsOnOnlyWhenThePreferenceTakes() {
        let ok = FakePrefs(available: true)
        XCTAssertEqual(BrowserInspector.enable(ok), .inApp)
        XCTAssertEqual(ok.writes, [true])
        let missing = FakePrefs(available: false)
        XCTAssertEqual(BrowserInspector.enable(missing), .unsupported)
        XCTAssertEqual(missing.writes, [], "a WebKit without the preference is never touched")
        XCTAssertEqual(BrowserInspector.enable(FakePrefs(available: true, takes: false)), .failed)
    }
}

/// B-11: a crashed tab on screen reloads at once; a hidden one when shown.
final class BrowserCrashActionTests: XCTestCase {
    func testCrashAction() {
        XCTAssertEqual(BrowserCrashAction.after(crash: true, visible: true), .reloadNow)
        XCTAssertEqual(BrowserCrashAction.after(crash: true, visible: false), .reloadWhenShown)
        XCTAssertEqual(BrowserCrashAction.after(crash: false, visible: true), .stop)
        XCTAssertEqual(BrowserCrashAction.after(crash: false, visible: false), .stop)
        // BG51-01: a hidden tab the Agent is using reloads at once too.
        XCTAssertEqual(BrowserCrashAction.after(crash: true, visible: false, agentUsing: true), .reloadNow)
        XCTAssertEqual(BrowserCrashAction.after(crash: false, visible: false, agentUsing: true), .stop)
    }

    /// BG51-01: the Agent hears about each crash once, on its next command.
    func testCrashNoteIsTakenOnce() {
        var notes = BrowserCrashNotes()
        XCTAssertFalse(notes.take("t1"))
        notes.note("t1")
        XCTAssertTrue(notes.take("t1"))
        XCTAssertFalse(notes.take("t1"))
        notes.note("t2"); notes.forget("t2")
        XCTAssertFalse(notes.take("t2"), "a closed tab has nothing to tell")
    }
}

/// B-02: `--until-url` finishes the request once a loaded page is under it.
final class BrowserUntilURLTests: XCTestCase {
    func testFinishesOnALoadedPageUnderThePrefix() throws {
        XCTAssertNil(BrowserUntilURL(prefix: nil, startURL: "https://sso/"))
        XCTAssertNil(BrowserUntilURL(prefix: "", startURL: "https://sso/"))
        var u = try XCTUnwrap(BrowserUntilURL(prefix: "https://app.example.com/console", startURL: "https://sso.example.com/login"))
        XCTAssertFalse(u.observe(url: "https://sso.example.com/login?step=2", loading: false))
        XCTAssertFalse(u.observe(url: "https://app.example.com/console/home", loading: true), "still loading (a redirect may pass through)")
        XCTAssertTrue(u.observe(url: "https://app.example.com/console/home", loading: false))
    }

    /// BG51-02: prefixes are URLs, not strings.
    func testPrefixComparesURLParts() {
        let rows: [(String, String, Bool)] = [
            ("https://sso.example.com.evil.io/", "https://sso.example.com", false),
            ("https://example.com/app/home", "https://Example.com/app", true),
            ("https://example.com:443/app", "https://example.com/app", true),
            ("http://example.com:8080/app", "http://example.com/app", false),
            ("https://example.com/application", "https://example.com/app", false),
            ("https://example.com/app/", "https://example.com/app/", true),
            ("https://example.com/%E6%8E%A7%E5%88%B6%E5%8F%B0/x", "https://example.com/控制台", true),
            ("https://example.com/app?tab=1&x=2", "https://example.com/app?tab=1", true),
            ("https://example.com/app?tab=2", "https://example.com/app?tab=1", false),
            // BG73-03: by query items, not text.
            ("https://example.com/app?a=10", "https://example.com/app?a=1", false),
            ("https://example.com/app?b=2&a=1", "https://example.com/app?a=1", true),
            ("http://example.com/app", "https://example.com/app", false),
            ("not a url", "https://example.com/", false),
        ]
        for (url, prefix, want) in rows {
            XCTAssertEqual(BrowserUntilURL.under(url, prefix: prefix), want, "\(url) under \(prefix)")
        }
    }

    /// Already on the target when the request starts (an in-place login):
    /// only a return after leaving it counts.
    func testStartingUnderThePrefixNeedsALeave() throws {
        var u = try XCTUnwrap(BrowserUntilURL(prefix: "https://app.example.com/", startURL: "https://app.example.com/dash"))
        XCTAssertFalse(u.observe(url: "https://app.example.com/dash", loading: false))
        XCTAssertFalse(u.observe(url: "https://sso.example.com/", loading: false))
        XCTAssertTrue(u.observe(url: "https://app.example.com/dash", loading: false))
    }
}
