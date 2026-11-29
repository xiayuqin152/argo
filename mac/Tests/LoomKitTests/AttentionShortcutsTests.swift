import Foundation
import XCTest
@testable import LoomKit

/// FT125-03: the list, the reply rule and the argo://attention links that
/// Shortcuts / Spotlight / Raycast use without opening an Argo window.
final class AttentionShortcutsTests: XCTestCase {
    private let h1 = UUID(uuidString: "11111111-1111-1111-1111-111111111111")!
    private let h2 = UUID(uuidString: "22222222-2222-2222-2222-222222222222")!

    private func entry(_ run: String, host: UUID? = nil, agent: String = "", kind: String = "question", title: String = "", question: String = "用哪个方案？") -> AttentionEntry {
        AttentionEntry(host: host ?? h1, hostName: host == h2 ? "devbox-2" : "devbox", question: AttentionQuestion(
            run: run, terminal: "t-" + run, ws: "w", workspace: "支付", title: title, agent: agent, name: "主 Agent",
            kind: kind, question: question, questionID: "q-" + run + agent))
    }

    func testListNamesEachAgentOnceWithHostAndQuestion() {
        let long = String(repeating: "长", count: 200)
        let lines = AttentionShortcuts.lines([
            entry("a", title: "修登录"), entry("a", agent: "m1", title: "修登录", question: "第二问"),
            entry("b", host: h2, kind: "permission", question: "读\n  .env"), entry("c", question: long),
            entry("d", question: "  "),
        ], tags: { $0.question.run == "a" ? "main" : "" })
        XCTAssertEqual(lines.map(\.title), ["修登录 · main", "主 Agent", "主 Agent", "主 Agent"])
        XCTAssertEqual(lines.map(\.host), ["devbox", "devbox-2", "devbox", "devbox"])
        XCTAssertEqual(lines[0].question, "用哪个方案？", "a team's first question, not its second")
        XCTAssertEqual(lines[1].question, "读 .env")
        XCTAssertTrue(lines[1].permission)
        XCTAssertEqual(lines[2].question.count, AttentionShortcuts.questionMax)
        XCTAssertTrue(lines[2].question.hasSuffix("…"))
        XCTAssertEqual(lines[3].question, "问题内容见终端")

        let text = AttentionShortcuts.summary(lines, online: true)
        XCTAssertTrue(text.hasPrefix("4 个 Agent 在等你："), text)
        XCTAssertTrue(text.contains("2. 主 Agent · devbox-2 · 权限请求\n   读 .env"), text)
        XCTAssertEqual(AttentionShortcuts.summary([], online: true), "现在没有在等你的 Agent")
        XCTAssertEqual(AttentionShortcuts.summary(lines, online: false), "Argo 还没有连上远程，连接后再试")
    }

    func testPermissionPromptsAndEmptyMessagesAreNotSent() {
        XCTAssertNil(AttentionShortcuts.refusal(entry("a").question, text: "用方案 B"))
        XCTAssertNotNil(AttentionShortcuts.refusal(entry("a", kind: "permission").question, text: "1"))
        XCTAssertNotNil(AttentionShortcuts.refusal(entry("a", kind: "permission").question, text: "yes"))
        XCTAssertNotNil(AttentionShortcuts.refusal(entry("a").question, text: " \n "))
    }

    func testLinks() {
        func link(_ s: String) -> AttentionShortcuts.Link? { AttentionShortcuts.link(URL(string: s)!) }
        XCTAssertEqual(link("argo://attention"), .panel)
        XCTAssertEqual(link("ARGO://Attention/"), .panel)
        XCTAssertEqual(link("argo://attention/next"), .next)
        XCTAssertEqual(link("argo://attention/open?run=r1"), .open(run: "r1", host: nil))
        XCTAssertEqual(link("argo://attention/open?run=r1&host=\(h2.uuidString)"), .open(run: "r1", host: h2))
        XCTAssertEqual(link("argo://attention/reply?run=r1&text=%E7%94%A8%20B"), .reply(run: "r1", host: nil, text: "用 B"))
        // Refused: other schemes or paths, a missing run, a bad host, an
        // oversized reply.
        XCTAssertNil(link("https://attention/open?run=r1"))
        XCTAssertNil(link("argo://settings"))
        XCTAssertNil(link("argo://attention/send?run=r1&text=x"))
        XCTAssertNil(link("argo://attention/open"))
        XCTAssertNil(link("argo://attention/open?run=r1&host=nope"))
        let big = String(repeating: "x", count: AttentionShortcuts.replyMax + 1)
        XCTAssertNil(link("argo://attention/reply?run=r1&text=\(big)"))
        XCTAssertNotNil(link("argo://attention/reply?run=r1&text=\(big.dropLast())"))
    }

    /// BG237-01: a reply link never overwrites what the user already typed
    /// in the panel; it appends after it and says so. An empty link text or
    /// the same text again leaves the draft alone.
    func testReplyLinkKeepsTheUsersDraft() {
        let cases: [(draft: String?, text: String, want: String?, noted: Bool)] = [
            (nil, "用 B", "用 B", false),
            ("", "用 B", "用 B", false),
            (" \n", "用 B", "用 B", false),
            ("先别动，我", "用 B", "先别动，我\n用 B", true),
            ("用 B", "用 B", nil, false),
            ("先别动，我", "", nil, false),
            ("先别动，我", " \n ", nil, false),
            (nil, "", nil, false),
        ]
        for c in cases {
            let fill = AttentionShortcuts.fill(draft: c.draft, linkText: c.text)
            XCTAssertEqual(fill.draft, c.want, "\(String(describing: c.draft)) + \(c.text)")
            XCTAssertEqual(fill.note != nil, c.noted, "\(String(describing: c.draft)) + \(c.text)")
        }
    }

    func testLinkTargetNeverGuessesAHost() {
        let list = [entry("r1"), entry("r1", agent: "m1"), entry("r2", host: h2), entry("r2")]
        XCTAssertEqual(AttentionShortcuts.entry(run: "r1", host: nil, in: list)?.id, list[0].id)
        XCTAssertNil(AttentionShortcuts.entry(run: "r2", host: nil, in: list), "same run id on two hosts")
        XCTAssertEqual(AttentionShortcuts.entry(run: "r2", host: h2, in: list)?.host, h2)
        XCTAssertNil(AttentionShortcuts.entry(run: "r1", host: h2, in: list))
        XCTAssertNil(AttentionShortcuts.entry(run: "gone", host: nil, in: list))
    }
}
