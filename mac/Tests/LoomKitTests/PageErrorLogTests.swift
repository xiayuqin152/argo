import Foundation
import XCTest
@testable import LoomKit

/// FT27-02: the shell's page-errors.jsonl (PageErrorLog) and its 体检 row, plus the AppKit call
/// sites pinned by their source.
final class PageErrorLogTests: XCTestCase {
    private var dir: URL!
    private let host = UUID(uuidString: "11111111-2222-4333-8444-555555555555")!
    private let now = Date(timeIntervalSince1970: 2_000_000)
    private var nowMs: Int64 { Int64(now.timeIntervalSince1970 * 1000) }

    override func setUp() {
        super.setUp()
        dir = FileManager.default.temporaryDirectory.appendingPathComponent("loom-pageerrors-\(UUID().uuidString)", isDirectory: true)
    }

    override func tearDown() {
        try? FileManager.default.setAttributes([.posixPermissions: 0o700], ofItemAtPath: dir.path)
        try? FileManager.default.removeItem(at: dir)
        super.tearDown()
    }

    /// What pageerrors.js posts (web/dev/test/pageerrors.test.mjs pins the same key set).
    private func body(_ id: String, count: Int = 1, ago: Int64 = 0, message: String = "x is not a function") -> [String: Any] {
        ["id": id, "kind": "error", "name": "TypeError", "message": message, "stack": ["at f (/js/main.js:1:2)"],
         "build": "Argo 1", "view": "pane:terminal", "at": NSNumber(value: nowMs - ago), "lastAt": NSNumber(value: nowMs - ago), "count": NSNumber(value: count)]
    }

    private func entry(_ id: String, count: Int = 1, ago: Int64 = 0) -> PageErrorLog.Entry {
        PageErrorLog.entry(from: body(id, count: count, ago: ago), host: host, hostName: "SG")!
    }

    private func lines() throws -> [String] {
        try String(contentsOf: dir.appendingPathComponent(PageErrorLog.fileName), encoding: .utf8).split(separator: "\n").map(String.init)
    }

    func testThePageRecordIsBoundedAndTheHostIsTheWindowsOwn() throws {
        var raw = body("a", count: 0, message: String(repeating: "长", count: 900))
        raw["stack"] = Array(repeating: String(repeating: "s", count: 400), count: 30) + [42]
        raw["host"] = "not-this-one"
        let e = try XCTUnwrap(PageErrorLog.entry(from: raw, host: host, hostName: "SG"))
        XCTAssertEqual(e.message.count, 500)
        XCTAssertEqual(e.stack.count, 20)
        XCTAssertTrue(e.stack.allSatisfy { $0.count == 300 })
        XCTAssertEqual(e.count, 1)
        XCTAssertEqual(e.host, host.uuidString.lowercased())
        XCTAssertEqual(e.hostName, "SG")
        for (key, bad) in [("id", "" as Any), ("kind", "warning"), ("at", NSNumber(value: 0)), ("message", NSNumber(value: 1))] {
            var b = body("a"); b[key] = bad
            XCTAssertNil(PageErrorLog.entry(from: b, host: host, hostName: "SG"), key)
        }
    }

    func testTheFoldedCountReplacesTheFirstLineOfTheSameID() throws {
        let log = PageErrorLog(directory: dir)
        log.append(entry("a"))
        log.append(entry("b"))
        log.append(entry("a", count: 7))
        log.sync()
        XCTAssertEqual(try lines().count, 3, "append only")
        let byID = Dictionary(uniqueKeysWithValues: try log.entries().map { ($0.id, $0.count) })
        XCTAssertEqual(byID, ["a": 7, "b": 1])
    }

    /// A write the disk refuses is retried with the next one; nothing is lost, nothing doubled,
    /// no stray file is left.
    func testARefusedWriteIsRetriedWithTheNextOne() throws {
        try FileManager.default.createDirectory(at: dir, withIntermediateDirectories: true)
        try FileManager.default.setAttributes([.posixPermissions: 0o500], ofItemAtPath: dir.path)
        let log = PageErrorLog(directory: dir)
        log.append(entry("a"))
        log.sync()
        XCTAssertFalse(FileManager.default.fileExists(atPath: dir.appendingPathComponent(PageErrorLog.fileName).path))
        try FileManager.default.setAttributes([.posixPermissions: 0o700], ofItemAtPath: dir.path)
        log.append(entry("b"))
        log.sync()
        XCTAssertEqual(try lines().map { try JSONDecoder().decode(PageErrorLog.Entry.self, from: Data($0.utf8)).id }, ["a", "b"])
        XCTAssertEqual(try FileManager.default.contentsOfDirectory(atPath: dir.path), [PageErrorLog.fileName])
    }

    /// A line cut short (a crash or a full disk mid-write) stays one unreadable line; the next
    /// record starts on its own line.
    func testACutLineIsNotGluedToTheNextRecord() throws {
        try FileManager.default.createDirectory(at: dir, withIntermediateDirectories: true)
        try Data(#"{"id":"cut","kind":"err"#.utf8).write(to: dir.appendingPathComponent(PageErrorLog.fileName))
        let log = PageErrorLog(directory: dir)
        log.append(entry("b"))
        log.sync()
        XCTAssertEqual(try lines().count, 2)
        XCTAssertEqual(try log.entries().map(\.id), ["b"])
    }

    func testTheFileRotatesIntoOneOlderFile() throws {
        let one = try JSONEncoder().encode(entry("x")).count + 1
        let log = PageErrorLog(directory: dir, maxBytes: one * 3)
        for i in 0..<8 { log.append(entry("e\(i)")) }
        log.sync()
        XCTAssertEqual(Set(try FileManager.default.contentsOfDirectory(atPath: dir.path)), [PageErrorLog.fileName, PageErrorLog.rotatedName])
        let size = try XCTUnwrap(FileManager.default.attributesOfItem(atPath: dir.appendingPathComponent(PageErrorLog.fileName).path)[.size] as? NSNumber)
        XCTAssertLessThanOrEqual(size.intValue, one * 3)
        let ids = Set(try log.entries().map(\.id))
        XCTAssertTrue(ids.isSuperset(of: ["e5", "e6", "e7"]), "the newest survive: \(ids)")
        XCTAssertFalse(ids.contains("e0"), "the oldest went with the dropped file")
    }

    func testDoctorRowCountsTheLastHourAndFoldsTheNewestFive() throws {
        XCTAssertEqual(PageErrorLog.doctorCheck(.success([entry("old", ago: 3_700_000)]), now: now).status, .ok)
        var list = [entry("old", ago: 3_700_000)]
        for i in 0..<7 {
            let ago: Int64 = 1000 * Int64(7 - i)
            list.append(entry("e\(i)", count: i == 6 ? 4 : 1, ago: ago))
        }
        let check = PageErrorLog.doctorCheck(.success(list), now: now)
        XCTAssertEqual(check.status, .warn)
        XCTAssertTrue(check.detail.hasPrefix("最近 1 小时 7 条（共 10 次）；最新：TypeError: x is not a function"), check.detail)
        let more = try XCTUnwrap(check.more)
        let heads = more.split(separator: "\n").filter { !$0.hasPrefix(" ") }
        XCTAssertEqual(heads.count, 5)
        XCTAssertTrue(heads[0].contains(" ×4（至 "), String(heads[0]))
        XCTAssertTrue(more.contains("  SG · 视图 pane:terminal · build Argo 1\n    at f (/js/main.js:1:2)"))
        XCTAssertTrue(check.text.contains("\n    SG · 视图"), "复制报告 carries the folded entries, indented")
        struct Unreadable: Error {}
        XCTAssertEqual(PageErrorLog.doctorCheck(.failure(Unreadable()), now: now).status, .unknown, "unreadable is not 「没有」")
    }

    func testAnUnreadableFileIsAnErrorNotAnEmptyLog() throws {
        let log = PageErrorLog(directory: dir)
        log.append(entry("a"))
        log.sync()
        try FileManager.default.setAttributes([.posixPermissions: 0o000], ofItemAtPath: dir.appendingPathComponent(PageErrorLog.fileName).path)
        XCTAssertThrowsError(try log.entries())
    }

    func testLoomDoctorJSONStillDecodesWithoutMore() throws {
        let check = try JSONDecoder().decode(DoctorCheck.self, from: Data(#"{"id":"rg","label":"rg","status":"ok","detail":"ok"}"#.utf8))
        XCTAssertNil(check.more)
    }

    // MARK: AppKit call sites

    func testWindowStampsItsOwnHostAndDoctorShowsTheRow() throws {
        let window = try LoomSource.read("LoomWindow.swift")
        let handler = try LoomSource.slice(window, from: "case \"pageError\":", to: "case \"hangReportsAck\":")
        XCTAssertTrue(handler.contains("PageErrorLog.entry(from: error, host: hostID, hostName: session.displayName)"))
        XCTAssertTrue(handler.contains("PageErrorLog.shared.append(entry)"))
        let checks = try LoomSource.read("DoctorChecks.swift")
        XCTAssertTrue(checks.contains("await Task.detached { Result { try PageErrorLog.shared.entries() } }.value"), "read off the main thread")
        XCTAssertTrue(checks.contains("local.append(PageErrorLog.doctorCheck(pageErrors, now: Date()))"))
    }

    /// 「打开网页检查器」 writes the key the window reads, and a window built with it on gets the
    /// developer extras (B-06) before its web view exists.
    func testInspectorSwitchFeedsTheWindow() throws {
        let view = try LoomSource.read("DoctorView.swift")
        XCTAssertTrue(view.contains("@AppStorage(WebInspectorPreference.key) private var inspectable"))
        XCTAssertTrue(view.contains("Toggle(\"打开网页检查器\", isOn: $inspectable)"))
        let window = try LoomSource.read("LoomWindow.swift")
        let initBody = try LoomSource.slice(window, from: "init(session: HostSession) {", to: "func connect()")
        let extras = try XCTUnwrap(initBody.range(of: "if Self.inspectable { _ = BrowserInspector.enable(WebKitDeveloperExtras(preferences: config.preferences)) }"))
        let create = try XCTUnwrap(initBody.range(of: "webView = WKWebView(frame: .zero, configuration: config)"))
        XCTAssertLessThan(extras.lowerBound, create.lowerBound)
        XCTAssertTrue(initBody.contains("webView.isInspectable = Self.inspectable"))
        XCTAssertTrue(window.contains("return WebInspectorPreference.isOn()"))
        XCTAssertEqual(WebInspectorPreference.key, "loom.inspectable")
    }
}
