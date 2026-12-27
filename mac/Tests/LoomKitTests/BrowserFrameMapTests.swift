import Foundation
import XCTest
@testable import LoomKit

final class BrowserFrameMapTests: XCTestCase {
    /// main > A [0] (remote) > B [0,1] (remote) > local [0,1,0] > C [0,1,0,2] (remote)
    @MainActor private func tree() -> BrowserFrameMap {
        let m = BrowserFrameMap()
        m.report(token: "main", isMain: true, url: "https://shop.example/", path: [], width: 1000, height: 700)
        m.report(token: "a", isMain: false, url: "https://shop.example/same", path: [0], width: 600, height: 300)
        m.report(token: "b", isMain: false, url: "https://sso.example.com/login?ticket=x", path: [0, 1], width: 500, height: 200)
        m.report(token: "c", isMain: false, url: "https://shop.example/deep", path: [0, 1, 0, 2], width: 300, height: 60)
        return m
    }

    @MainActor func testNamesAreHandedOutOnceAndRefsRouteToTheirDocument() async throws {
        let m = tree()
        XCTAssertEqual(m.liveFrames.map(\.id), [1, 2, 3])
        XCTAssertEqual(try m.route("e12").target, .main)
        let (t, ref) = try m.route("@f2e15")
        XCTAssertEqual(ref, "f2e15")
        XCTAssertEqual(t, BrowserFrameTarget(token: "b", check: "b", key: "", prefix: "f2"))
        XCTAssertEqual(try m.route("ref=f3e1").target.token, "c")
        XCTAssertThrowsError(try m.route("f9e1")) { XCTAssertEqual(($0 as? BrowserError)?.message, "找不到 f9e1：先执行 snapshot 或 find（没有 frame f9）") }
        XCTAssertThrowsError(try m.route("xyz")) { XCTAssertEqual(($0 as? BrowserError)?.code, "usage") }
        XCTAssertThrowsError(try m.route("f1")) { XCTAssertEqual(($0 as? BrowserError)?.code, "usage") }
        XCTAssertEqual(try m.frame(named: "f1").token, "a")
        XCTAssertThrowsError(try m.frame(named: "main")) { XCTAssertEqual(($0 as? BrowserError)?.message, "--frame 应为 f2 这样的 frame 名：main") }

        // A reloaded frame is a new document with a new name; the old name
        // still routes to the old token, so the call fails its token check.
        m.gone(token: "b")
        XCTAssertEqual(m.report(token: "b2", isMain: false, url: "https://sso.example.com/login", path: [0, 1], width: 500, height: 200), 4)
        XCTAssertEqual(try m.route("f2e15").target.check, "b")
        XCTAssertEqual(m.doc(atPath: "0.1")?.token, "b2")
        // bfcache: a known document reporting again keeps its name
        XCTAssertEqual(m.report(token: "a", isMain: false, url: "https://shop.example/same", path: [0], width: 600, height: 300), 1)

        // A new main document ends the others; names keep counting.
        m.report(token: "main2", isMain: true, url: "https://shop.example/next", path: [], width: 1000, height: 700)
        XCTAssertTrue(m.liveFrames.isEmpty)
        XCTAssertEqual(m.report(token: "d", isMain: false, url: "https://x.example/", path: [0], width: 10, height: 10), 5)
    }

    @MainActor func testLocalFramesAreNamedPerOwnerDocument() async throws {
        let m = tree()
        let k1 = m.local(of: .main, key: "k1")
        XCTAssertEqual(k1, BrowserFrameTarget(token: nil, check: "main", key: "k1", prefix: "f4"))
        XCTAssertEqual(m.local(of: .main, key: "k1"), k1)
        let inB = m.local(of: m.target(m.docs["b"]!), key: "k1")
        XCTAssertEqual(inB, BrowserFrameTarget(token: "b", check: "b", key: "k1", prefix: "f5"))
        XCTAssertEqual(try m.route("f4e3").target, k1)
        XCTAssertEqual(try m.route("f5e3").target, inB)
        // the next main document's k1 is another frame
        m.report(token: "main2", isMain: true, url: "https://shop.example/next", path: [], width: 1000, height: 700)
        XCTAssertEqual(m.local(of: .main, key: "k1").prefix, "f6")
        XCTAssertEqual(try m.route("f4e3").target.check, "main", "old local refs keep the old document's token")
    }

    @MainActor func testOwnersAndLevelsFollowTheLongestLivePathPrefix() async throws {
        let m = tree()
        let c = m.docs["c"]!
        let o = try XCTUnwrap(m.owner(of: c))
        XCTAssertEqual(o.owner.token, "b")
        XCTAssertEqual(o.rel, [0], "through B's local frame")
        XCTAssertEqual(o.slot, 2)
        let levels = try XCTUnwrap(m.levels(to: c))
        XCTAssertEqual(levels.map(\.owner.token), [nil, "a", "b"])
        XCTAssertEqual(levels.map(\.rel), [[], [], [0]])
        XCTAssertEqual(levels.map(\.slot), [0, 1, 2])
        XCTAssertEqual(levels.map(\.child.token), ["a", "b", "c"])
        // with B gone, C's owner is A (B's iframe content is unreachable)
        m.markDead(token: "b")
        XCTAssertEqual(m.owner(of: c)?.owner.token, "a")
        XCTAssertEqual(m.owner(of: c)?.rel, [1, 0])
        XCTAssertEqual(m.remotePaths(), ["0", "0.1.0.2"])
        var unknown = c
        unknown.path = nil
        XCTAssertNil(m.levels(to: unknown))
    }

    @MainActor func testAffineMapsThroughScaledFrames() async throws {
        // scale(0.5) frame: content box 400×200 at (10, 20) for an 800×400 viewport
        let outer = BrowserFrameAffine(content: CGRect(x: 10, y: 20, width: 400, height: 200), childWidth: 800, childHeight: 400)
        XCTAssertEqual(outer, BrowserFrameAffine(ox: 10, oy: 20, kx: 0.5, ky: 0.5))
        // scale(2) frame inside it
        let inner = BrowserFrameAffine(content: CGRect(x: 100, y: 50, width: 400, height: 200), childWidth: 200, childHeight: 100)
        let both = outer.then(inner)
        XCTAssertEqual(both.apply(CGPoint(x: 10, y: 10)), outer.apply(inner.apply(CGPoint(x: 10, y: 10))))
        XCTAssertEqual(both.apply(CGPoint(x: 10, y: 10)), CGPoint(x: 10 + (100 + 20) * 0.5, y: 20 + (50 + 20) * 0.5))
        XCTAssertEqual(both.kx, 1)
        let r = CGRect(x: 5, y: 6, width: 30, height: 40)
        XCTAssertEqual(both.invert(both.apply(r)), r)
        XCTAssertEqual(outer.invert(CGPoint(x: 10, y: 20)), .zero)
        XCTAssertEqual(BrowserFrameAffine(content: CGRect(x: 1, y: 2, width: 30, height: 40), childWidth: 0, childHeight: 0).kx, 1)
    }

    @MainActor func testLabelsAndStaleMessages() async throws {
        XCTAssertEqual(BrowserFrameMap.label(id: 2, url: "https://sso.example.com/login?ticket=abc#x"), "[frame f2 https://sso.example.com/login]")
        XCTAssertEqual(BrowserFrameMap.label(id: 3, url: "http://127.0.0.1:8080/a/b"), "[frame f3 http://127.0.0.1:8080/a/b]")
        XCTAssertEqual(BrowserFrameMap.label(id: 4, url: "about:srcdoc"), "[frame f4 about:srcdoc]")
        XCTAssertEqual(BrowserFrameMap.label(id: 5, url: "data:text/html,<b>secret</b>"), "[frame f5 data:]")
        XCTAssertEqual(BrowserFrameMap.label(id: 6, url: "https://x.example/" + String(repeating: "a", count: 200)).count, "[frame f6 ]".count + 120)
        XCTAssertEqual(BrowserFrameMap.staleError(ref: "f2e15", .reloaded, main: false).message, "@f2e15 所在的 iframe 已重新加载，请重新 snapshot")
        XCTAssertEqual(BrowserFrameMap.staleError(ref: "f2e15", .removed, main: false).message, "@f2e15 所在的 iframe 已移除，请重新 snapshot")
        XCTAssertEqual(BrowserFrameMap.staleError(ref: "f4e1", .reloaded, main: true).message, "@f4e1 所在的页面已跳转或重新加载，请重新 snapshot")
        XCTAssertEqual(BrowserFrameMap.blocked(noScripts: true), "[frame 不可访问：sandbox 未允许脚本]")
    }

    @MainActor func testPlaceholdersParseDefensively() async throws {
        let p = BrowserFrameLines.parse(["lines": ["- iframe [ref=e1]", "- button"], "near": ["e1"],
                                         "frames": [["line": 0, "indent": "  ", "kind": "remote", "path": "0"],
                                                    ["line": 7, "kind": "local"], ["kind": "local"]]])
        XCTAssertEqual(p?.frames, [.init(line: 0, indent: "  ", kind: "remote", path: "0")])
        XCTAssertEqual(p?.near, ["e1"])
        XCTAssertNil(BrowserFrameLines.parse(["frames": []]))
    }

    @MainActor func testSnapshotSplicesFramesBelowTheirIframeLines() async throws {
        let m = tree()
        m.markDead(token: "c")
        var calls: [String] = []
        let pages: [String: BrowserFrameLines] = [
            "main|": BrowserFrameLines(lines: ["- generic [ref=e1]:", "  - button \"顶层\" [ref=e2]", "  - iframe \"同源\" [ref=e3]", "  - iframe [ref=e4]", "  - iframe \"编辑器\" [ref=e5]"],
                                       frames: [.init(line: 2, indent: "  ", kind: "remote", path: "0"),
                                                .init(line: 3, indent: "  ", kind: "blocked", noScripts: true),
                                                .init(line: 4, indent: "  ", kind: "local", key: "k1", url: "https://shop.example/")],
                                       near: ["e1", "e2", "e5"]),
            "a|": BrowserFrameLines(lines: ["- paragraph [ref=f1e1]: 同源内容", "- iframe \"登录\" [ref=f1e2]"],
                                    frames: [.init(line: 1, indent: "", kind: "remote", path: "0.1")], near: ["f1e1", "f1e2"]),
            "b|": BrowserFrameLines(lines: ["- button \"登录\" [ref=f2e1]", "- iframe [ref=f2e2]"],
                                    frames: [.init(line: 1, indent: "", kind: "remote", path: "0.1.0.2")], near: ["f2e1"]),
            "main|k1": BrowserFrameLines(lines: ["- button \"本地\" [ref=f4e1]"], frames: [], near: ["f4e1"]),
        ]
        let out = try await BrowserFrameCompose.snapshot(map: m, start: .main, root: nil, viewport: true) { t, root in
            let k = (t.token ?? "main") + "|" + t.key
            calls.append(k + "|" + t.prefix + "|" + (root ?? ""))
            return pages[k]!
        }
        XCTAssertEqual(out.lines.joined(separator: "\n"), """
        - generic [ref=e1]:
          - button "顶层" [ref=e2]
          - iframe "同源" [ref=e3] [frame f1 https://shop.example/same]:
            - paragraph [ref=f1e1]: 同源内容
            - iframe "登录" [ref=f1e2] [frame f2 https://sso.example.com/login]:
              - button "登录" [ref=f2e1]
              - iframe [ref=f2e2] [frame 不可访问：跨源 frame 的脚本未就绪]
          - iframe [ref=e4] [frame 不可访问：sandbox 未允许脚本]
          - iframe "编辑器" [ref=e5] [frame f4 https://shop.example/]:
            - button "本地" [ref=f4e1]
        """)
        XCTAssertEqual(calls, ["main|||", "a||f1|", "b||f2|", "main|k1|f4|"])
        // e3 (the 同源 iframe) is not near the viewport: its frames' refs are not either
        XCTAssertEqual(out.near, ["e1", "e2", "e5", "f4e1"])
        let all = try await BrowserFrameCompose.snapshot(map: m, start: .main, root: nil, viewport: false) { t, _ in pages[(t.token ?? "main") + "|" + t.key]! }
        XCTAssertTrue(all.near.contains("f2e1"))
    }

    @MainActor func testSnapshotMarksAFrameThatFailsAndRethrowsUsage() async throws {
        let m = tree()
        let main = BrowserFrameLines(lines: ["- iframe [ref=e1]"], frames: [.init(line: 0, indent: "", kind: "remote", path: "0")])
        let failing = try await BrowserFrameCompose.snapshot(map: m, start: .main, root: nil, viewport: false) { t, _ in
            if t.isMain { return main }
            throw BrowserFrameStale.removed
        }
        XCTAssertEqual(failing.lines, ["- iframe [ref=e1] [frame f1 https://shop.example/same] [读取失败：frame 已变化]"])
        do {
            _ = try await BrowserFrameCompose.snapshot(map: m, start: .main, root: "e9", viewport: false) { _, _ in
                throw BrowserError.badArgs("@e9 不在这个 frame 里")
            }
            XCTFail("usage must fail the snapshot")
        } catch let e as BrowserError {
            XCTAssertEqual(e.code, "usage")
        }
    }

    @MainActor func testPruneEvictsLowestIDDeadDocsAndHonorsBFCacheRevival() async {
        let m = BrowserFrameMap()
        m.report(token: "main", isMain: true, url: "https://a.example/", path: [], width: 1000, height: 700)

        // Create keepDead + 20 subframes; keep "sub-1" (lowest id) and "sub-5" revived/live,
        // and kill the rest in reverse order to verify min-heap evicts by lowest id, not death order.
        let total = BrowserFrameMap.keepDead + 20
        for i in 1...total {
            m.report(token: "sub-\(i)", isMain: false, url: "https://a.example/\(i)", path: [i], width: 100, height: 100)
        }
        // Repeated bfCache death/revival cycles on sub-1 before final state.
        for _ in 0..<25 {
            m.gone(token: "sub-1")
            m.report(token: "sub-1", isMain: false, url: "https://a.example/1", path: [1], width: 100, height: 100)
        }
        // Mark sub-2...sub-total dead in reverse order (sub-1 stays live!).
        for i in stride(from: total, through: 2, by: -1) {
            m.gone(token: "sub-\(i)")
        }
        // Revive sub-5 via bfCache before prune runs.
        m.report(token: "sub-5", isMain: false, url: "https://a.example/5", path: [5], width: 100, height: 100)
        // Now dead non-main count is total - 2 = keepDead + 18, so prune must evict the 18 lowest-id dead docs:
        // sub-2, sub-3, sub-4, sub-6 ... sub-20.
        XCTAssertNotNil(m.docs["main"], "main doc is never evicted")
        XCTAssertNotNil(m.docs["sub-1"], "live revived doc is not evicted")
        XCTAssertTrue(m.docs["sub-1"]?.alive == true)
        XCTAssertNotNil(m.docs["sub-5"], "revived doc is not evicted")
        XCTAssertTrue(m.docs["sub-5"]?.alive == true)
        for evicted in [2, 3, 4, 6, 7, 20] {
            XCTAssertNil(m.docs["sub-\(evicted)"], "sub-\(evicted) should be evicted by lowest id")
        }
        XCTAssertNotNil(m.docs["sub-21"], "sub-21 is the oldest surviving dead doc")
        XCTAssertNotNil(m.docs["sub-\(total)"], "newest dead doc survives")
        let deadRemaining = m.docs.values.filter { !$0.alive && !$0.isMain }.count
        XCTAssertEqual(deadRemaining, BrowserFrameMap.keepDead)
    }

    @MainActor func testOwnerAndDocAtPathTieBreakingAndMainPrecedence() async throws {
        let m = BrowserFrameMap()
        m.report(token: "main", isMain: true, url: "https://a.example/", path: [], width: 1000, height: 700)
        // Subframe with empty path [] must never beat main as owner of [0].
        m.report(token: "emptySub", isMain: false, url: "https://a.example/empty", path: [], width: 100, height: 100)
        // Two live subframes at the same path [0]: lowest id ("first") must win in both doc(atPath:) and owner(of:).
        let idFirst = m.report(token: "first", isMain: false, url: "https://a.example/1", path: [0], width: 100, height: 100)
        let idSecond = m.report(token: "second", isMain: false, url: "https://a.example/2", path: [0], width: 100, height: 100)
        XCTAssertLessThan(idFirst, idSecond)
        m.report(token: "child", isMain: false, url: "https://a.example/child", path: [0, 1], width: 50, height: 50)

        XCTAssertEqual(m.doc(atPath: "0")?.token, "first")
        let firstOwner = try XCTUnwrap(m.owner(of: m.docs["first"]!))
        XCTAssertEqual(firstOwner.owner.token, "main", "main beats empty-path subframe")
        XCTAssertEqual(firstOwner.rel, [])
        XCTAssertEqual(firstOwner.slot, 0)

        let childOwner = try XCTUnwrap(m.owner(of: m.docs["child"]!))
        XCTAssertEqual(childOwner.owner.token, "first", "lowest-id subframe wins on equal path length")
        XCTAssertEqual(childOwner.rel, [])
        XCTAssertEqual(childOwner.slot, 1)
    }

    @MainActor func testPathMatchesAndRefParsersAndExtractIframeRef() async {
        // pathMatches canonical acceptance and rejection
        XCTAssertTrue(BrowserFrameMap.pathMatches([], key: ""))
        XCTAssertFalse(BrowserFrameMap.pathMatches([], key: "0"))
        XCTAssertFalse(BrowserFrameMap.pathMatches([0], key: ""))
        XCTAssertTrue(BrowserFrameMap.pathMatches([0], key: "0"))
        XCTAssertTrue(BrowserFrameMap.pathMatches([0, 1, 0, 2], key: "0.1.0.2"))
        XCTAssertTrue(BrowserFrameMap.pathMatches([Int.max], key: String(Int.max)))
        XCTAssertTrue(BrowserFrameMap.pathMatches([Int.min], key: String(Int.min)))
        for bad in ["00", "+0", " 0", "-0", "0.", "0..1", "0.01", "0 ", "9223372036854775808", "-9223372036854775809"] {
            XCTAssertFalse(BrowserFrameMap.pathMatches([0], key: bad), bad)
        }
        XCTAssertFalse(BrowserFrameMap.pathMatches([0, 1], key: "0.01"))
        XCTAssertFalse(BrowserFrameMap.pathMatches([Int.max], key: "9223372036854775808"))
        XCTAssertFalse(BrowserFrameMap.pathMatches([Int.min], key: "-9223372036854775809"))

        // parseRouteRef
        XCTAssertEqual(BrowserFrameMap.parseRouteRef("e12"), .some(.none))
        XCTAssertEqual(BrowserFrameMap.parseRouteRef("e123456789"), .some(.none))
        XCTAssertEqual(BrowserFrameMap.parseRouteRef("f3e12"), .some(.some(3)))
        XCTAssertEqual(BrowserFrameMap.parseRouteRef("f999999e1"), .some(.some(999_999)))
        for bad in ["", "e", "fe1", "f1e", "f1", "e1\n", "f1e1\n", "f1000000e1", "e1234567890", "e1\u{0301}"] {
            XCTAssertEqual(BrowserFrameMap.parseRouteRef(bad), .none, bad)
        }

        // parseFrameName
        XCTAssertEqual(BrowserFrameMap.parseFrameName("f0"), 0)
        XCTAssertEqual(BrowserFrameMap.parseFrameName("f2"), 2)
        XCTAssertEqual(BrowserFrameMap.parseFrameName("f999999"), 999_999)
        for bad in ["", "f", "main", "F1", "f1\n", "f1000000", "f1e2"] {
            XCTAssertNil(BrowserFrameMap.parseFrameName(bad), bad)
        }

        // extractIframeRef
        XCTAssertEqual(BrowserFrameCompose.extractIframeRef("- iframe \"登录\" [ref=e3]"), "e3")
        XCTAssertEqual(BrowserFrameCompose.extractIframeRef("[ref=] [ref=e3]"), "e3")
        XCTAssertEqual(BrowserFrameCompose.extractIframeRef("[[ref=e3]"), "e3")
        XCTAssertEqual(BrowserFrameCompose.extractIframeRef("[r[ref=f2e9]"), "f2e9")
        XCTAssertNil(BrowserFrameCompose.extractIframeRef("[ref=]"))
        XCTAssertNil(BrowserFrameCompose.extractIframeRef("[ref=e3"))
        XCTAssertNil(BrowserFrameCompose.extractIframeRef("- iframe"))
    }

    func testHasTextOnlyCatchesBrowserFrameStaleAndChecksPermissions() throws {
        let frames = try LoomSource.read("BrowserPageFrames.swift")
        let hasText = try LoomSource.slice(frames, from: "func hasText(_ text: String) async throws -> Bool {", to: "func elementBox(ref raw: String)")
        XCTAssertFalse(hasText.contains("try?"), "hasText must not swallow controlRevoked, takenOver, cancelled, timeout, or JS errors")
        XCTAssertTrue(hasText.contains("if try await agent(t, \"return __loomAgent.hasText(text, key)\", [\"text\": text, \"key\": t.key]) as? Bool == true"))
        let staleCatch = try LoomSource.slice(hasText, from: "catch is BrowserFrameStale {", to: "return false")
        XCTAssertTrue(staleCatch.contains("try check()"))
        XCTAssertTrue(staleCatch.contains("continue"))
    }
}
