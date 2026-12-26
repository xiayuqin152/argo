import XCTest
@testable import LoomKit

final class BrowserActionTests: XCTestCase {
    func testTimeoutDefaultsAndClamps() {
        XCTAssertEqual(BrowserActionability.timeoutMs(nil), 5_000)
        XCTAssertEqual(BrowserActionability.timeoutMs(0), 0)
        XCTAssertEqual(BrowserActionability.timeoutMs(-3), 0)
        XCTAssertEqual(BrowserActionability.timeoutMs(1_200.4), 1_200)
        XCTAssertEqual(BrowserActionability.timeoutMs(9_999_999), 600_000)
        XCTAssertEqual(BrowserActionability.timeoutMs(.nan), 5_000)
    }

    func testBackoffFollowsPlaywright() {
        XCTAssertEqual((0..<7).map(BrowserActionability.wait(attempt:)), [0, 20, 100, 100, 500, 500, 500])
    }

    func testFailureNamesTheBlocker() {
        let covered = BrowserActionability.failure(op: "click", ref: "e12", tab: "t7", reason: "covered",
                                                   detail: "<div id=\"mask\"></div>", timeoutMs: 5_000)
        XCTAssertEqual(covered.code, "timeout")
        XCTAssertEqual(covered.message, "click @e12 无法执行（已等待 5 秒）：点击位置被 <div id=\"mask\"></div> 遮挡；下一步：argo-cli browser --tab t7 snapshot --viewport --max 80 查看遮挡；按页面状态处理后，重新 find/snapshot 获取当前 ref，再重试原操作")
        XCTAssertEqual(BrowserActionability.failure(op: "fill", ref: "f1e3", tab: "t7", reason: "readonly", detail: nil, timeoutMs: 1_500).message,
                       "fill @f1e3 无法执行（已等待 1.5 秒）：元素是只读的")
        XCTAssertEqual(BrowserActionability.failure(op: "click", ref: "e1", tab: "t7", reason: "not_stable", detail: nil, timeoutMs: 0).message,
                       "click @e1 无法执行（未等待）：元素还在移动（动画或布局未稳定）")
        XCTAssertEqual(BrowserActionability.reason("disabled", detail: nil), "元素处于禁用状态")
        XCTAssertEqual(BrowserActionability.reason("not_visible", detail: nil), "元素不可见")
        XCTAssertEqual(BrowserActionability.reason("covered", detail: "  "), "点击位置被其他元素遮挡")
    }

    func testVisibilityRecoveryStaysOnFailedTabAndRefreshesRefs() {
        for op in ["click", "hover", "fill", "select", "press", "drag", "drop", "upload"] {
            for code in ["covered", "outside_viewport", "not_visible"] {
                let failure = BrowserActionability.failure(op: op, ref: "f2e15", tab: "t7", reason: code,
                                                           detail: nil, timeoutMs: 0)
                XCTAssertEqual(failure.code, "timeout")
                XCTAssertTrue(failure.message.hasPrefix("\(op) @f2e15 无法执行（未等待）："))
                let hint = failure.message.components(separatedBy: "；下一步：").last ?? ""
                XCTAssertTrue(hint.hasPrefix("argo-cli browser --tab t7 snapshot"))
                XCTAssertTrue(hint.contains("重新 find/snapshot 获取当前 ref，再重试原操作"))
                XCTAssertFalse(hint.contains("@f2e15"), "old refs must not be suggested as retry targets")
                XCTAssertFalse(hint.contains("click"), "recovery must not change fill/hover/etc into clicks")
                if code == "outside_viewport" {
                    XCTAssertTrue(hint.contains("确认目标与滚动容器"))
                    XCTAssertTrue(hint.contains("同一 --tab 的 scroll 主动滚动"))
                    XCTAssertFalse(hint.contains("--viewport"), "the target is outside the viewport")
                } else {
                    XCTAssertTrue(hint.contains("--viewport"))
                    XCTAssertFalse(hint.contains("主动滚动"))
                }
            }
        }
    }

    func testRecoveryRedactsPageDetailAndKeepsErrorEnvelope() throws {
        let secret = "private-credential-123"
        let failure = BrowserActionability.failure(op: "click", ref: "e12", tab: "t7", reason: "covered",
                                                   detail: "<a href=\"https://a.test/?token=\(secret)\">mask</a>", timeoutMs: 5_000)
        XCTAssertFalse(failure.message.contains(secret))
        XCTAssertTrue(failure.message.contains("token=***"))
        let hint = try XCTUnwrap(failure.message.components(separatedBy: "；下一步：").last)
        XCTAssertFalse(hint.contains("href"))
        XCTAssertFalse(hint.contains("a.test"))
        let wire = try XCTUnwrap(BrowserFrames.decode(try XCTUnwrap(
            BrowserFrames.encode(BrowserFrames.error(4, epoch: "e_1", failure)))))
        XCTAssertEqual(Set(wire.keys), ["type", "id", "epoch", "ok", "error", "code"])
        XCTAssertEqual(wire["error"] as? String, failure.message)
        XCTAssertEqual(wire["code"] as? String, "timeout")
        XCTAssertEqual(wire["id"] as? Int, 4)
        XCTAssertEqual(wire["ok"] as? Bool, false)
    }

    func testActionOpsAcceptTimeoutAndPressRef() {
        for op in ["click", "hover", "fill", "select", "press"] {
            XCTAssertTrue(BrowserRequest.argKeys[op]?.contains("timeout") == true, op)
        }
        XCTAssertTrue(BrowserRequest.argKeys["press"]?.contains("ref") == true)
    }
}

final class BrowserFeedbackTests: XCTestCase {
    func testPageReportsNavigation() {
        let before = BrowserPageMark(url: "https://a.test/list", commits: 2)
        let same = BrowserFeedback.page(before: before, after: before, title: "列表", loading: false)
        XCTAssertEqual(same["navigated"] as? Bool, false)
        XCTAssertEqual(same["url"] as? String, "https://a.test/list")
        XCTAssertNil(same["loading"])
        let pushState = BrowserFeedback.page(before: before, after: BrowserPageMark(url: "https://a.test/list?page=2", commits: 2),
                                             title: "列表", loading: false)
        XCTAssertEqual(pushState["navigated"] as? Bool, true)
        let reload = BrowserFeedback.page(before: before, after: BrowserPageMark(url: "https://a.test/list", commits: 3),
                                          title: String(repeating: "长", count: 400), loading: true)
        XCTAssertEqual(reload["navigated"] as? Bool, true)
        XCTAssertEqual(reload["loading"] as? Bool, true)
        XCTAssertEqual((reload["title"] as? String)?.count, 300)
    }

    func testPageSaysWhetherANewDocumentCommittedAndItsStatus() {
        let before = BrowserPageMark(url: "https://a.test/list", commits: 2, status: 200)
        // WebKit shows the pending URL before the navigation is answered: a
        // changed URL without a commit is "navigated" but not "committed".
        let pending = BrowserFeedback.page(before: before, after: BrowserPageMark(url: "https://b.test/", commits: 2, status: nil),
                                           title: "旧标题", loading: true)
        XCTAssertEqual(pending["navigated"] as? Bool, true)
        XCTAssertNil(pending["committed"])
        XCTAssertNil(pending["status"])
        let notFound = BrowserFeedback.page(before: before, after: BrowserPageMark(url: "https://b.test/x", commits: 3, status: 404),
                                            title: "404", loading: false)
        XCTAssertEqual(notFound["committed"] as? Bool, true)
        XCTAssertEqual(notFound["status"] as? Int, 404)
        // A same-document change or an action that did not navigate reports neither.
        let click = BrowserFeedback.page(before: before, after: before, title: "列表", loading: false)
        XCTAssertNil(click["committed"])
        XCTAssertNil(click["status"])
        let noStatus = BrowserFeedback.page(before: before, after: BrowserPageMark(url: "about:blank", commits: 3),
                                            title: "", loading: false)
        XCTAssertEqual(noStatus["committed"] as? Bool, true)
        XCTAssertNil(noStatus["status"])
    }

    func testEffectMergesFramesCapsAndRedacts() {
        let mask: (String) -> String = { $0.replacingOccurrences(of: "hunter2", with: "***") }
        let main: [String: Any] = [
            "dialogs": ["opened": [["role": "dialog", "name": "新建任务", "text": "密码 hunter2",
                                    "fields": [["ref": "e3", "role": "textbox", "name": "名称", "required": true]],
                                    "buttons": [["ref": "e4", "name": "提交"]]]],
                        "closed": [["role": "dialog", "name": "提示"]]],
            "options": ["total": 3, "items": [["ref": "e9", "role": "option", "name": "流式"]]],
            "changed": [["ref": "e5", "role": "textbox", "name": "token hunter2", "value": "hunter2"]],
            "errors": [["ref": "e3", "role": "textbox", "name": "名称", "message": "必填"]],
            "buttons": [["ref": "e4", "name": "提交 hunter2"]],
        ]
        let frame: [String: Any] = [
            "options": ["total": 2, "items": [["ref": "f1e2", "role": "option", "name": "批处理"]]],
            "changed": (0..<8).map { ["ref": "f1e\($0)", "role": "textbox", "name": "n\($0)", "value": "v"] as [String: Any] },
            "errors": (0..<7).map { ["ref": "f1e\($0)", "role": "textbox", "name": "n\($0)", "message": "x"] as [String: Any] },
        ]
        let out = BrowserFeedback.effect([main, frame], redact: mask)
        let dialogs = out["dialogs"] as? [String: Any]
        let opened = (dialogs?["opened"] as? [[String: Any]])?.first
        XCTAssertEqual(opened?["text"] as? String, "密码 ***")
        XCTAssertEqual(((opened?["fields"] as? [[String: Any]])?.first)?["ref"] as? String, "e3", "refs stay as the page script issued them")
        XCTAssertEqual((dialogs?["closed"] as? [[String: Any]])?.count, 1)
        let options = out["options"] as? [String: Any]
        XCTAssertEqual(options?["total"] as? Int, 5)
        XCTAssertEqual((options?["items"] as? [[String: Any]])?.count, 2)
        let changed = out["changed"] as? [[String: Any]]
        XCTAssertEqual(changed?.count, 6)
        XCTAssertEqual(changed?.first?["name"] as? String, "token ***")
        XCTAssertEqual(changed?.first?["value"] as? String, "***")
        XCTAssertEqual((out["errors"] as? [[String: Any]])?.count, 5)
        XCTAssertEqual((out["buttons"] as? [[String: Any]])?.first?["name"] as? String, "提交 ***")
        XCTAssertTrue(BrowserFeedback.effect([[:], [:]], redact: mask).isEmpty)
        XCTAssertTrue(BrowserFeedback.effect([], redact: mask).isEmpty)
    }

    func testSnapshotOptions() {
        XCTAssertNil(BrowserFeedback.snapshotOptions([:]))
        XCTAssertEqual(BrowserFeedback.snapshotOptions(["snapshot": true])?["interactive"] as? Bool, true)
        XCTAssertEqual(BrowserFeedback.snapshotOptions(["diff": true])?["diff"] as? Bool, true)
        XCTAssertTrue(BrowserFeedback.ops.isSubset(of: BrowserRequest.mutating))
        for op in BrowserFeedback.ops {
            XCTAssertTrue(BrowserRequest.argKeys[op]?.contains("diff") == true, op)
        }
    }
}

final class BrowserFindArgsTests: XCTestCase {
    func testFindIsReadOnlyAndSnapshotTakesTokenOptions() {
        XCTAssertTrue(BrowserRequest.ops.contains("find"))
        XCTAssertFalse(BrowserRequest.mutating.contains("find"))
        XCTAssertEqual(BrowserRequest.argKeys["find"], ["role", "name", "text", "label", "placeholder", "testId", "exact", "limit", "root", "frame", "scroll", "scrollSteps", "timeout"])
        XCTAssertFalse(BrowserRequest(id: 1, op: "find", args: ["text": "客户"]).mutates)
        XCTAssertTrue(BrowserRequest(id: 1, op: "find", args: ["text": "客户", "scroll": true]).mutates)
        XCTAssertEqual(BrowserRequest.argKeys["snapshot"], ["interactive", "diff", "viewport", "max", "root", "timeout"])
    }
}
