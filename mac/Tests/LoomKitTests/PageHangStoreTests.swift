import Foundation
import XCTest
@testable import LoomKit

final class PageHangStoreTests: XCTestCase {
    private var dir: URL!
    private var store: PageHangStore!
    private let hostA = UUID(uuidString: "11111111-2222-4333-8444-555555555555")!
    private let hostB = UUID(uuidString: "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee")!
    private let t0 = Date(timeIntervalSince1970: 1_000_000)

    override func setUp() {
        super.setUp()
        dir = FileManager.default.temporaryDirectory.appendingPathComponent("loom-hangs-\(UUID().uuidString)", isDirectory: true)
        store = PageHangStore(directory: dir)
    }

    override func tearDown() {
        try? FileManager.default.removeItem(at: dir)
        super.tearDown()
    }

    private func record(_ id: String, ended: Bool = false, state: String? = "{\"editor\":true,\"browserPanes\":2}") -> PageHangStore.Record {
        let incident = PageWatchdog.Incident(id: id, startedAt: t0, lastAliveAt: t0.addingTimeInterval(-1),
                                             endedAt: ended ? t0.addingTimeInterval(14.5) : nil, recovered: ended, prompted: true, pageState: state)
        return .init(incident: incident,
                     window: .init(visible: true, key: true, occluded: false, webViewWidth: 1512, webViewHeight: 916, nativeBrowserViews: 1, scale: 2),
                     reloadedByUser: false, appVersion: "0.1.0-test")
    }

    func testARecordWrittenAtTheStartOfAHangSurvivesTheProcess() {
        XCTAssertTrue(store.save(record("open"), hostID: hostA))
        let again = PageHangStore(directory: dir) // a new launch
        let pending = again.pending(hostID: hostA)
        XCTAssertEqual(pending.map(\.incident.id), ["open"])
        XCTAssertNil(pending[0].incident.endedAt)
        XCTAssertEqual(pending[0].incident.pageState, "{\"editor\":true,\"browserPanes\":2}")
    }

    func testSavingTheSameIncidentAgainReplacesIt() {
        store.save(record("a"), hostID: hostA)
        store.save(record("a", ended: true), hostID: hostA)
        let all = store.pending(hostID: hostA)
        XCTAssertEqual(all.count, 1)
        XCTAssertTrue(all[0].incident.recovered)
        XCTAssertNotNil(all[0].incident.endedAt)
    }

    func testRecordsBelongToOneHostAndAreRemovedByAcknowledgement() {
        store.save(record("a"), hostID: hostA)
        store.save(record("b"), hostID: hostA)
        store.save(record("c"), hostID: hostB)
        XCTAssertEqual(store.pending(hostID: hostB).map(\.incident.id), ["c"])
        XCTAssertTrue(store.remove(ids: ["a"], hostID: hostA))
        XCTAssertEqual(store.pending(hostID: hostA).map(\.incident.id), ["b"])
        XCTAssertTrue(store.remove(ids: ["b"], hostID: hostA))
        XCTAssertTrue(store.pending(hostID: hostA).isEmpty)
        XCTAssertFalse(FileManager.default.fileExists(atPath: dir.appendingPathComponent("\(hostA.uuidString.lowercased()).json").path), "an empty list leaves no file")
        XCTAssertEqual(store.pending(hostID: hostB).count, 1)
    }

    /// N1: a removed host's page-hang records go with it, and only its own.
    func testDeleteForgetsOnlyThatHostsRecords() throws {
        XCTAssertTrue(store.save(record("a"), hostID: hostA))
        XCTAssertTrue(store.save(record("b"), hostID: hostB))
        try store.delete(hostID: hostA)
        XCTAssertTrue(store.pending(hostID: hostA).isEmpty)
        XCTAssertEqual(store.pending(hostID: hostB).map(\.incident.id), ["b"])
        XCTAssertNoThrow(try store.delete(hostID: hostA), "a missing file is already the desired state")
    }

    func testAnUnknownIdIsAHarmlessAcknowledgement() {        store.save(record("a"), hostID: hostA)
        XCTAssertTrue(store.remove(ids: ["nope"], hostID: hostA))
        XCTAssertEqual(store.pending(hostID: hostA).count, 1)
    }

    func testTheOldestRecordsGoFirstPastTheCap() {
        for i in 0..<(PageHangStore.maxRecords + 5) { store.save(record("r\(i)"), hostID: hostA) }
        let ids = store.pending(hostID: hostA).map(\.incident.id)
        XCTAssertEqual(ids.count, PageHangStore.maxRecords)
        XCTAssertEqual(ids.first, "r5")
        XCTAssertEqual(ids.last, "r\(PageHangStore.maxRecords + 4)")
    }

    func testAnUnreadableFileIsKeptAndNotReplaced() throws {
        // D68 (was: read as empty, replaced on the next save).
        try FileManager.default.createDirectory(at: dir, withIntermediateDirectories: true)
        let url = dir.appendingPathComponent("\(hostA.uuidString.lowercased()).json")
        try Data("not json".utf8).write(to: url)
        XCTAssertTrue(store.pending(hostID: hostA).isEmpty)
        XCTAssertFalse(store.save(record("a"), hostID: hostA))
        XCTAssertEqual(try Data(contentsOf: url), Data("not json".utf8))
    }

    func testFilesArePrivate() throws {
        store.save(record("a"), hostID: hostA)
        let file = dir.appendingPathComponent("\(hostA.uuidString.lowercased()).json").path
        let file0 = try FileManager.default.attributesOfItem(atPath: file)[.posixPermissions] as? Int
        let dir0 = try FileManager.default.attributesOfItem(atPath: dir.path)[.posixPermissions] as? Int
        XCTAssertEqual(file0, 0o600)
        XCTAssertEqual(dir0, 0o700)
    }

    func testTheReportsTheShellHandsThePage() throws {
        let json = PageHangStore.reportsJSON([record("done", ended: true), record("open")])
        let reports = try XCTUnwrap(JSONSerialization.jsonObject(with: Data(json.utf8)) as? [[String: Any]])
        XCTAssertEqual(reports.count, 2)
        let first = reports[0]
        XCTAssertEqual(first["id"] as? String, "done")
        XCTAssertEqual(first["recovered"] as? Bool, true)
        XCTAssertEqual(first["durationMs"] as? Int, 14500)
        XCTAssertEqual(first["startedAtMs"] as? Int64, 1_000_000_000)
        XCTAssertEqual(first["lastAliveAtMs"] as? Int64, 999_999_000)
        XCTAssertEqual((first["window"] as? [String: Any])?["nativeBrowserViews"] as? Int, 1)
        XCTAssertEqual(((first["window"] as? [String: Any])?["webView"] as? [String: Int])?["w"], 1512)
        XCTAssertEqual((first["pageState"] as? [String: Any])?["browserPanes"] as? Int, 2)
        XCTAssertEqual(first["appVersion"] as? String, "0.1.0-test")
        let open = reports[1]
        XCTAssertEqual(open["recovered"] as? Bool, false)
        XCTAssertNil(open["endedAtMs"], "an incident that never ended has no end and no duration")
        XCTAssertNil(open["durationMs"])
    }

    func testThePageStateThatIsNotAnObjectIsDropped() throws {
        let json = PageHangStore.reportsJSON([record("x", state: "not json")])
        let reports = try XCTUnwrap(JSONSerialization.jsonObject(with: Data(json.utf8)) as? [[String: Any]])
        XCTAssertNil(reports[0]["pageState"])
    }

    func testTheBridgeScriptCarriesTheReportsAsAnObject() {
        let script = NativeBridge.hangReports([record("a", ended: true)])
        XCTAssertTrue(script.contains("\"type\":\"hangReports\""))
        XCTAssertTrue(script.contains("\"reports\":[{"))
        XCTAssertFalse(script.contains("<"), "no raw angle brackets reach the page's script")
    }
}
