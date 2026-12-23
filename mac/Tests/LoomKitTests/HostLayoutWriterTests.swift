import Dispatch
import Foundation
import XCTest
@testable import LoomKit

/// perf_audit M6: the page saves its layout on every sidebar click and sash drag.
/// Only the saved workspace's record travels (`merge`), and the shell validates,
/// merges, encodes and writes it off the main thread, with the flush barrier
/// keeping its meaning: when it completes, every save sent before it is on disk.
final class HostLayoutWriterTests: XCTestCase {
    private var dir: URL!
    private var store: HostLayoutStore!
    private let host = UUID(uuidString: "11111111-2222-4333-8444-555555555555")!
    private let other = UUID(uuidString: "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee")!
    private let writerQueue = DispatchQueue(label: "test.layout.writer")
    private let callbacks = DispatchQueue(label: "test.layout.callbacks")

    override func setUp() {
        super.setUp()
        dir = FileManager.default.temporaryDirectory.appendingPathComponent("loom-layout-writer-\(UUID().uuidString)", isDirectory: true)
        store = HostLayoutStore(directory: dir)
    }

    override func tearDown() {
        try? FileManager.default.removeItem(at: dir)
        super.tearDown()
    }

    private func ui(_ ctx: String, hidden: Bool = false) -> [String: Any] {
        let tab: [String: Any] = ["id": "tab-1", "focus": "terminal:t1",
                                  "tree": ["k": "terminal", "id": "t1"] as [String: Any]]
        return ["ctx": ctx, "contexts": [ctx: ["tabs": [tab], "active": "tab-1"] as [String: Any]] as [String: Any],
                "sizes": ["sidebar": 260] as [String: Any], "sidebarHidden": hidden]
    }

    private func snapshot(_ workspaces: [String: (at: Int, ui: [String: Any])], host: UUID? = nil,
                          savedAt: Int = 100, lastWs: String? = "w1") -> [String: Any] {
        var out: [String: Any] = [
            "version": 1, "hostID": (host ?? self.host).uuidString.lowercased(), "savedAt": savedAt,
            "workspaces": workspaces.mapValues { ["savedAt": $0.at, "ui": $0.ui] as [String: Any] } as [String: Any],
        ]
        if let lastWs { out["lastWs"] = lastWs }
        return out
    }

    private func writer(failures: XCTestExpectation? = nil, queue: DispatchQueue? = nil) -> HostLayoutWriter {
        HostLayoutWriter(store: store, queue: queue ?? writerQueue, callbackQueue: callbacks) { failures?.fulfill() }
    }

    /// Waits for the barrier and hands back what it reported.
    private func flush(_ writer: HostLayoutWriter) -> Bool {
        let done = expectation(description: "barrier")
        var reported = false
        writer.barrier { ok in reported = ok; done.fulfill() }
        wait(for: [done], timeout: 10)
        return reported
    }

    private func record(_ host: UUID? = nil) -> [String: Any]? { store.record(hostID: host ?? self.host) }

    private func workspaces(_ record: [String: Any]?) -> [String: [String: Any]] {
        (record?["workspaces"] as? [String: Any])?.compactMapValues { $0 as? [String: Any] } ?? [:]
    }

    private func ctx(_ record: [String: Any]?, _ ws: String) -> String? {
        (workspaces(record)[ws]?["ui"] as? [String: Any])?["ctx"] as? String
    }

    // MARK: merge

    func testAMergeSaveReplacesOnlyTheWorkspacesItCarries() {
        let w = writer()
        w.save(hostID: host, snapshot: snapshot(["w1": (10, ui("root:/a")), "w2": (20, ui("root:/b")), "w3": (30, ui("root:/c"))], savedAt: 30), merge: true)
        XCTAssertTrue(flush(w))
        XCTAssertEqual(Set(workspaces(record()).keys), ["w1", "w2", "w3"])

        w.save(hostID: host, snapshot: snapshot(["w2": (40, ui("root:/b2", hidden: true))], savedAt: 40, lastWs: "w2"), merge: true)
        XCTAssertTrue(flush(w))
        let r = record()
        XCTAssertEqual(ctx(r, "w1"), "root:/a", "an untouched workspace keeps its record")
        XCTAssertEqual(ctx(r, "w3"), "root:/c")
        XCTAssertEqual(ctx(r, "w2"), "root:/b2")
        XCTAssertEqual((workspaces(r)["w2"]?["ui"] as? [String: Any])?["sidebarHidden"] as? Bool, true)
        XCTAssertEqual(workspaces(r)["w2"]?["savedAt"] as? Int, 40)
        XCTAssertEqual(r?["lastWs"] as? String, "w2")
        XCTAssertEqual(r?["savedAt"] as? Int, 40)
    }

    func testAMergeSaveWithoutALastWorkspaceKeepsTheStoredOne() {
        let w = writer()
        w.save(hostID: host, snapshot: snapshot(["w1": (10, ui("root:/a"))], lastWs: "w1"), merge: true)
        w.save(hostID: host, snapshot: snapshot(["w2": (20, ui("root:/b"))], lastWs: nil), merge: true)
        XCTAssertTrue(flush(w))
        XCTAssertEqual(record()?["lastWs"] as? String, "w1")
    }

    func testASaveWithoutMergeStillReplacesTheWholeSnapshot() {
        // What a page that does not know `layout.patch` sends: its complete set.
        let w = writer()
        w.save(hostID: host, snapshot: snapshot(["w1": (10, ui("root:/a")), "w2": (20, ui("root:/b"))]), merge: true)
        w.save(hostID: host, snapshot: snapshot(["w2": (30, ui("root:/b2"))]), merge: false)
        XCTAssertTrue(flush(w))
        XCTAssertEqual(Set(workspaces(record()).keys), ["w2"])
        XCTAssertEqual(ctx(record(), "w2"), "root:/b2")
    }

    func testSavesApplyInTheOrderTheyWereReceived() {
        let w = writer()
        w.save(hostID: host, snapshot: snapshot(["w1": (10, ui("root:/a"))]), merge: false)
        w.save(hostID: host, snapshot: snapshot(["w2": (20, ui("root:/b"))]), merge: true)
        XCTAssertTrue(flush(w))
        XCTAssertEqual(Set(workspaces(record()).keys), ["w1", "w2"], "a whole snapshot, then a merge")

        w.save(hostID: host, snapshot: snapshot(["w3": (30, ui("root:/c"))]), merge: true)
        w.save(hostID: host, snapshot: snapshot(["w9": (40, ui("root:/z"))]), merge: false)
        XCTAssertTrue(flush(w))
        XCTAssertEqual(Set(workspaces(record()).keys), ["w9"], "a merge, then a whole snapshot: the later one wins")
    }

    func testTwoHostsKeepTheirOwnFiles() {
        let w = writer()
        w.save(hostID: host, snapshot: snapshot(["w1": (10, ui("root:/a"))]), merge: true)
        w.save(hostID: other, snapshot: snapshot(["w1": (10, ui("root:/other"))], host: other), merge: true)
        XCTAssertTrue(flush(w))
        XCTAssertEqual(ctx(record(host), "w1"), "root:/a")
        XCTAssertEqual(ctx(record(other), "w1"), "root:/other")
    }

    func testAMergeOntoAMissingOrCorruptFileStartsFromTheSave() throws {
        let w = writer()
        w.save(hostID: host, snapshot: snapshot(["w1": (10, ui("root:/a"))]), merge: true)
        XCTAssertTrue(flush(w))
        XCTAssertEqual(Set(workspaces(record()).keys), ["w1"], "no file yet")

        let file = dir.appendingPathComponent("\(host.uuidString.lowercased()).json")
        try Data("{ not json".utf8).write(to: file)
        w.save(hostID: host, snapshot: snapshot(["w2": (20, ui("root:/b"))]), merge: true)
        XCTAssertTrue(flush(w))
        XCTAssertEqual(Set(workspaces(record()).keys), ["w2"], "a corrupt file is replaced, never half-merged")
    }

    // MARK: the flush barrier

    func testASaveNeverWaitsForTheDisk() {
        // The writer's queue is stuck; save() must still return at once, and the
        // barrier must not complete until the queue runs.
        let gate = DispatchSemaphore(value: 0)
        writerQueue.async { gate.wait() }
        let w = writer()
        let started = Date()
        for i in 0..<200 { w.save(hostID: host, snapshot: snapshot(["w\(i)": (i, ui("root:/\(i)"))]), merge: true) }
        XCTAssertLessThan(Date().timeIntervalSince(started), 1.0, "200 saves queue without touching the disk")
        XCTAssertNil(record(), "nothing has been written while the queue is stuck")
        let done = expectation(description: "barrier")
        var reported: Bool?
        w.barrier { reported = $0; done.fulfill() }
        callbacks.sync {}
        XCTAssertNil(reported, "the barrier waits for the writes before it")
        gate.signal()
        wait(for: [done], timeout: 10)
        XCTAssertEqual(reported, true)
        XCTAssertEqual(workspaces(record()).count, 200)
    }

    func testSavingManyWorkspacesThenFlushingLeavesTheSnapshotComplete() {
        // Quit right after a burst of saves: the barrier is the last thing the page sends.
        let w = writer()
        let seed = Dictionary(uniqueKeysWithValues: (0..<60).map { ("w\($0)", (at: 1, ui: ui("root:/old/\($0)"))) })
        w.save(hostID: host, snapshot: snapshot(seed, savedAt: 1), merge: true)
        for round in 1...5 {
            for i in 0..<60 where i % 3 == round % 3 {
                w.save(hostID: host, snapshot: snapshot(["w\(i)": (round * 100 + i, ui("root:/r\(round)/\(i)"))], savedAt: round * 100 + i, lastWs: "w\(i)"), merge: true)
            }
        }
        let done = expectation(description: "barrier")
        var onDisk: [String: Any]?
        var ok = false
        w.barrier { reported in ok = reported; onDisk = self.record(); done.fulfill() }
        wait(for: [done], timeout: 10)
        XCTAssertTrue(ok)
        XCTAssertEqual(workspaces(onDisk).count, 60, "every workspace is in the snapshot the barrier saw")
        // The last round that touched each workspace is the one on disk.
        for i in 0..<60 {
            let last = (1...5).filter { $0 % 3 == i % 3 }.max()
            XCTAssertEqual(ctx(onDisk, "w\(i)"), last.map { "root:/r\($0)/\(i)" } ?? "root:/old/\(i)", "w\(i)")
        }
        XCTAssertEqual(onDisk?["lastWs"] as? String, "w59", "the last save named w59")
    }

    func testABacklogIsOneWrite() {
        let gate = DispatchSemaphore(value: 0)
        writerQueue.async { gate.wait() }
        let w = writer()
        for i in 0..<100 { w.save(hostID: host, snapshot: snapshot(["w\(i % 10)": (i, ui("root:/\(i)"))], savedAt: i), merge: true) }
        let done = expectation(description: "barrier")
        var writes = -1
        w.barrier { _ in writes = w.writes; done.fulfill() }
        gate.signal()
        wait(for: [done], timeout: 10)
        XCTAssertEqual(writes, 1, "100 queued saves cost one write")
        XCTAssertEqual(workspaces(record()).count, 10)
        XCTAssertEqual(ctx(record(), "w0"), "root:/90")
    }

    // MARK: validation and failure

    func testARejectedSaveKeepsTheFileAndTheBarrierReportsIt() {
        let failed = expectation(description: "the page is told")
        failed.expectedFulfillmentCount = 3
        let w = writer(failures: failed)
        w.save(hostID: host, snapshot: snapshot(["w1": (10, ui("root:/a"))]), merge: true)
        XCTAssertTrue(flush(w))
        let good = record()

        w.save(hostID: host, snapshot: snapshot(["w1": (20, ui("root:/evil"))], host: other), merge: true)          // another host's
        XCTAssertFalse(flush(w), "the barrier reports the failed save")
        w.save(hostID: host, snapshot: snapshot(["bad/id": (20, ui("root:/evil"))]), merge: true)                    // not a workspace id
        XCTAssertFalse(flush(w))
        w.save(hostID: host, snapshot: ["version": 2, "hostID": host.uuidString, "savedAt": 1, "workspaces": [:] as [String: Any]], merge: false)  // wrong version
        XCTAssertFalse(flush(w))
        wait(for: [failed], timeout: 10)
        XCTAssertEqual(NSDictionary(dictionary: record() ?? [:]), NSDictionary(dictionary: good ?? [:]), "the stored layout is untouched")

        w.save(hostID: host, snapshot: snapshot(["w2": (30, ui("root:/b"))]), merge: true)
        XCTAssertFalse(flush(w), "an unrelated merge cannot clear rejected saves")
        w.save(hostID: host, snapshot: record()!, merge: false)
        XCTAssertTrue(flush(w), "a successful replacement clears the failures")
        XCTAssertEqual(Set(workspaces(record()).keys), ["w1", "w2"])
    }

    func testAMergeThatWouldHoldTooManyWorkspacesIsRefused() {
        let failed = expectation(description: "the page is told")
        let w = writer(failures: failed)
        let full = Dictionary(uniqueKeysWithValues: (0..<HostLayoutStore.maxWorkspaces).map { ("w\($0)", (at: 1, ui: ["ctx": "r", "contexts": [String: Any]()] as [String: Any])) })
        w.save(hostID: host, snapshot: snapshot(full), merge: true)
        XCTAssertTrue(flush(w))
        w.save(hostID: host, snapshot: snapshot(["one-too-many": (2, ui("root:/x"))]), merge: true)
        XCTAssertFalse(flush(w))
        wait(for: [failed], timeout: 10)
        XCTAssertEqual(workspaces(record()).count, HostLayoutStore.maxWorkspaces)
        XCTAssertNil(workspaces(record())["one-too-many"])
        // Replacing an existing workspace at the limit is not "one too many".
        w.save(hostID: host, snapshot: snapshot(["w5": (3, ui("root:/y"))]), merge: true)
        XCTAssertFalse(flush(w), "the rejected workspace remains unsaved")
        XCTAssertEqual(ctx(record(), "w5"), "root:/y")
        w.save(hostID: host, snapshot: record()!, merge: false)
        XCTAssertTrue(flush(w))
    }

    func testAMergedSnapshotOverTheByteLimitIsRefusedAndTheOldFileStays() {
        let failed = expectation(description: "the page is told")
        let w = writer(failures: failed)
        // Each workspace carries ~40 KB of layout (strings stay under the 8 KB sanitizer limit).
        func big(_ n: Int) -> [String: Any] {
            let ids = (0..<8).map { _ in String(repeating: "x", count: 5000) + "\(n)" }
            return ["ctx": "root:/big", "contexts": ["root:/big": ["tabs": [[String: Any]](), "pad": ids] as [String: Any]] as [String: Any]]
        }
        for n in 0..<24 { w.save(hostID: host, snapshot: snapshot(["w\(n)": (n, big(n))]), merge: true) }
        XCTAssertTrue(flush(w))
        let good = record()
        XCTAssertLessThanOrEqual((try? Data(contentsOf: dir.appendingPathComponent("\(host.uuidString.lowercased()).json")).count) ?? .max, HostLayoutStore.maxBytes)
        // One backlog, so the drain folds all of it into a single snapshot and writes once.
        let gate = DispatchSemaphore(value: 0)
        writerQueue.async { gate.wait() }
        for n in 24..<48 { w.save(hostID: host, snapshot: snapshot(["w\(n)": (n, big(n))]), merge: true) }
        gate.signal()
        XCTAssertFalse(flush(w), "past 1 MiB the write is refused")
        wait(for: [failed], timeout: 10)
        XCTAssertEqual(NSDictionary(dictionary: record() ?? [:]), NSDictionary(dictionary: good ?? [:]))
    }

    func testTheMergeKeepsTheSanitizerRules() {
        let w = writer()
        var u = ui("root:/a")
        u["token"] = "secret"
        var contexts = u["contexts"] as! [String: Any]
        contexts["root:/a"] = ["tabs": [[String: Any]](), "scrollback": "private output", "active": NSNull()] as [String: Any]
        u["contexts"] = contexts
        w.save(hostID: host, snapshot: snapshot(["w1": (10, u)]), merge: true)
        XCTAssertTrue(flush(w))
        let text = String(decoding: (try? Data(contentsOf: dir.appendingPathComponent("\(host.uuidString.lowercased()).json"))) ?? Data(), as: UTF8.self)
        XCTAssertFalse(text.contains("private output"))
        XCTAssertFalse(text.contains("secret"))
        XCTAssertEqual(ctx(record(), "w1"), "root:/a", "the layout itself is kept")
    }
    func testFailureOnOneHostIsNotClearedByAnotherHostsSuccess() {
        let w = writer()
        w.save(hostID: host, snapshot: snapshot(["w1": (1, ui("root:/wrong"))], host: other), merge: false)
        w.save(hostID: other, snapshot: snapshot(["w1": (2, ui("root:/other"))], host: other), merge: false)
        XCTAssertFalse(flush(w), "B succeeding cannot acknowledge A's rejected write")
        XCTAssertNil(record(host))
        XCTAssertEqual(ctx(record(other), "w1"), "root:/other")
        w.save(hostID: host, snapshot: snapshot(["w1": (3, ui("root:/fixed"))]), merge: false)
        XCTAssertTrue(flush(w), "only a successful retry for A clears A's failure")
    }

    func testRejectedReplacementDoesNotDiscardAnEarlierQueuedMerge() {
        let gate = DispatchSemaphore(value: 0)
        writerQueue.async { gate.wait() }
        let w = writer()
        w.save(hostID: host, snapshot: snapshot(["w1": (1, ui("root:/kept"))]), merge: true)
        w.save(hostID: host, snapshot: snapshot(["w1": (2, ui("root:/invalid"))], host: other), merge: false)
        gate.signal()
        XCTAssertFalse(flush(w))
        XCTAssertEqual(ctx(record(), "w1"), "root:/kept", "the valid earlier save survives")
    }

    func testAnotherWorkspaceCannotClearAFailedSaveOnTheSameHost() {
        let w = writer()
        w.save(hostID: host, snapshot: snapshot(["w1": (1, ui("root:/invalid"))], host: other), merge: true)
        w.save(hostID: host, snapshot: snapshot(["w2": (2, ui("root:/good"))]), merge: true)
        XCTAssertFalse(flush(w), "w2 does not repair w1's rejected save")
        XCTAssertEqual(ctx(record(), "w2"), "root:/good")
        w.save(hostID: host, snapshot: snapshot(["w1": (3, ui("root:/retry"))]), merge: true)
        XCTAssertTrue(flush(w), "the failed workspace was successfully retried")
    }

    // MARK: lstat-validated snapshot cache

    private func hits(_ writer: HostLayoutWriter) -> Int {
        writerQueue.sync { writer.cacheHits }
    }

    func testSequentialMergesHitCacheAndReplacementInvalidatesIt() {
        let w = writer()
        w.save(hostID: host, snapshot: snapshot(["w1": (10, ui("root:/a"))], savedAt: 10), merge: true)
        XCTAssertTrue(flush(w))
        XCTAssertEqual(hits(w), 0, "first save has no cached file yet")

        w.save(hostID: host, snapshot: snapshot(["w2": (20, ui("root:/b"))], savedAt: 20), merge: true)
        XCTAssertTrue(flush(w))
        XCTAssertEqual(hits(w), 1)

        w.save(hostID: host, snapshot: snapshot(["w3": (30, ui("root:/c"))], savedAt: 30), merge: true)
        XCTAssertTrue(flush(w))
        XCTAssertEqual(hits(w), 2)
        XCTAssertEqual(Set(workspaces(record()).keys), ["w1", "w2", "w3"])

        // Full replacement clears the cached draft so the next merge reads the replacement from disk.
        w.save(hostID: host, snapshot: snapshot(["w9": (40, ui("root:/z"))], savedAt: 40), merge: false)
        XCTAssertTrue(flush(w))
        w.save(hostID: host, snapshot: snapshot(["w10": (50, ui("root:/y"))], savedAt: 50), merge: true)
        XCTAssertTrue(flush(w))
        XCTAssertEqual(hits(w), 2, "merge after merge==false must miss cache")
        XCTAssertEqual(Set(workspaces(record()).keys), ["w9", "w10"])
    }

    func testExternalFileChangesInvalidateSnapshotCache() throws {
        let w = writer()
        let file = store.fileURL(host)

        func seed() {
            w.save(hostID: host, snapshot: snapshot(["w1": (10, ui("root:/a"))], savedAt: 10), merge: true)
            XCTAssertTrue(flush(w))
            w.save(hostID: host, snapshot: snapshot(["w2": (20, ui("root:/b"))], savedAt: 20), merge: true)
            XCTAssertTrue(flush(w))
        }

        // 1. External rewrite with different content
        seed()
        let beforeRewrite = hits(w)
        XCTAssertTrue(store.save(hostID: host, snapshot: snapshot(["ext": (30, ui("root:/ext"))], savedAt: 30)))
        w.save(hostID: host, snapshot: snapshot(["w3": (40, ui("root:/c"))], savedAt: 40), merge: true)
        XCTAssertTrue(flush(w))
        XCTAssertEqual(hits(w), beforeRewrite, "external rewrite must miss cache")
        XCTAssertEqual(Set(workspaces(record()).keys), ["ext", "w3"])

        // 2. External truncate
        let beforeTruncate = hits(w)
        try Data().write(to: file)
        w.save(hostID: host, snapshot: snapshot(["w4": (50, ui("root:/d"))], savedAt: 50), merge: true)
        XCTAssertTrue(flush(w))
        XCTAssertEqual(hits(w), beforeTruncate, "external truncate must miss cache")
        XCTAssertEqual(Set(workspaces(record()).keys), ["w4"])

        // 3. External delete
        let beforeDelete = hits(w)
        try FileManager.default.removeItem(at: file)
        w.save(hostID: host, snapshot: snapshot(["w5": (60, ui("root:/e"))], savedAt: 60), merge: true)
        XCTAssertTrue(flush(w))
        XCTAssertEqual(hits(w), beforeDelete, "external delete must miss cache")
        XCTAssertEqual(Set(workspaces(record()).keys), ["w5"])

        // 4. External chmod
        let beforeChmod = hits(w)
        try FileManager.default.setAttributes([.posixPermissions: 0o644], ofItemAtPath: file.path)
        w.save(hostID: host, snapshot: snapshot(["w6": (70, ui("root:/f"))], savedAt: 70), merge: true)
        XCTAssertTrue(flush(w))
        XCTAssertEqual(hits(w), beforeChmod, "external chmod must miss cache")
        XCTAssertEqual(Set(workspaces(record()).keys), ["w5", "w6"])

        // 5. External symlink replacement
        let beforeSymlink = hits(w)
        let target = dir.appendingPathComponent("real-target.json")
        let targetData = try JSONSerialization.data(withJSONObject: snapshot(["sym": (80, ui("root:/sym"))], savedAt: 80))
        try targetData.write(to: target)
        try FileManager.default.removeItem(at: file)
        try FileManager.default.createSymbolicLink(at: file, withDestinationURL: target)
        w.save(hostID: host, snapshot: snapshot(["w7": (90, ui("root:/g"))], savedAt: 90), merge: true)
        XCTAssertTrue(flush(w))
        XCTAssertEqual(hits(w), beforeSymlink, "symlink must fail S_IFREG lstat check and miss cache")
        XCTAssertEqual(Set(workspaces(record()).keys), ["sym", "w7"])
    }

    func testInBatchMaxWorkspacesRejectionPreservesEarlierQueuedMerges() {
        let failed = expectation(description: "the page is told")
        let w = writer(failures: failed)
        let gate = DispatchSemaphore(value: 0)
        writerQueue.async { gate.wait() }
        // Queue maxWorkspaces valid merges followed by one-too-many in the same batch.
        for i in 0..<HostLayoutStore.maxWorkspaces {
            w.save(hostID: host, snapshot: snapshot(["w\(i)": (i + 1, ui("root:/\(i)"))], savedAt: i + 1), merge: true)
        }
        w.save(hostID: host, snapshot: snapshot(["overflow": (999, ui("root:/over"))], savedAt: 999), merge: true)
        gate.signal()
        XCTAssertFalse(flush(w), "overflow merge must be rejected")
        wait(for: [failed], timeout: 10)
        let r = record()
        XCTAssertEqual(workspaces(r).count, HostLayoutStore.maxWorkspaces, "earlier valid merges in the same batch survive")
        XCTAssertNil(workspaces(r)["overflow"])
        XCTAssertEqual(ctx(r, "w0"), "root:/0")
        XCTAssertEqual(ctx(r, "w\(HostLayoutStore.maxWorkspaces - 1)"), "root:/\(HostLayoutStore.maxWorkspaces - 1)")
    }

    func testWriteFailureInvalidatesCacheAndPreservesNewerFile() throws {
        let failed = expectation(description: "write failure reported")
        let w = writer(failures: failed)
        w.save(hostID: host, snapshot: snapshot(["w1": (10, ui("root:/a"))], savedAt: 10), merge: true)
        XCTAssertTrue(flush(w))
        w.save(hostID: host, snapshot: snapshot(["w2": (20, ui("root:/b"))], savedAt: 20), merge: true)
        XCTAssertTrue(flush(w))
        XCTAssertEqual(hits(w), 1)

        // Replace file with a newer schema version (D68 protection).
        let newerData = try JSONSerialization.data(withJSONObject: ["version": HostLayoutStore.version + 1, "hostID": host.uuidString.lowercased(), "savedAt": 999, "workspaces": [String: Any]()])
        try newerData.write(to: store.fileURL(host), options: [.atomic])
        let beforeFail = hits(w)
        w.save(hostID: host, snapshot: snapshot(["w3": (30, ui("root:/c"))], savedAt: 30), merge: true)
        XCTAssertFalse(flush(w), "newer file must never be overwritten")
        wait(for: [failed], timeout: 10)
        XCTAssertEqual(hits(w), beforeFail)
        XCTAssertEqual(store.fileState(hostID: host), .newer)

        // After newer file is removed, cache must stay invalidated so the next save starts cleanly.
        try FileManager.default.removeItem(at: store.fileURL(host))
        w.save(hostID: host, snapshot: snapshot(["w3": (40, ui("root:/fresh"))], savedAt: 40), merge: true)
        XCTAssertTrue(flush(w))
        XCTAssertEqual(hits(w), beforeFail)
        XCTAssertEqual(Set(workspaces(record()).keys), ["w3"])
        XCTAssertEqual(ctx(record(), "w3"), "root:/fresh")
    }

    func testConsecutiveMergeFlushesSkipFullDiskReadsWhileExternalNewerBlocksWrite() throws {
        let failed = expectation(description: "newer file blocks write")
        let w = writer(failures: failed)
        w.save(hostID: host, snapshot: snapshot(["w1": (10, ui("root:/a"))], savedAt: 10), merge: true)
        XCTAssertTrue(flush(w))
        let readsAfterFirst = writerQueue.sync { store.diskReads }

        // Consecutive merge flushes should hit the lstat cache in both HostLayoutWriter and HostLayoutStore.write.
        for i in 2...5 {
            w.save(hostID: host, snapshot: snapshot(["w\(i)": (i * 10, ui("root:/\(i)"))], savedAt: i * 10), merge: true)
            XCTAssertTrue(flush(w))
        }
        let readsAfterCached = writerQueue.sync { store.diskReads }
        XCTAssertEqual(readsAfterCached, readsAfterFirst, "lstat-validated merge writes must perform zero full disk reads")
        XCTAssertEqual(hits(w), 4)

        // An externally written v2 file invalidates the stat and still blocks overwrite.
        let newerData = try JSONSerialization.data(withJSONObject: [
            "version": HostLayoutStore.version + 1,
            "hostID": host.uuidString.lowercased(),
            "savedAt": 999,
            "workspaces": [String: Any](),
        ])
        try newerData.write(to: store.fileURL(host), options: [.atomic])
        w.save(hostID: host, snapshot: snapshot(["w6": (60, ui("root:/6"))], savedAt: 60), merge: true)
        XCTAssertFalse(flush(w))
        wait(for: [failed], timeout: 10)
        XCTAssertEqual(store.fileState(hostID: host), .newer)
    }

    // MARK: host deletion synchronization and barrier cleanup

    func testForgetAndSerializedDeleteRetireQueuedSavesWithoutResurrection() throws {
        let pageDir = dir.appendingPathComponent("PageState", isDirectory: true)
        let pageStates = HostPageStateStore(directory: pageDir)
        let w = HostLayoutWriter(store: store, pageStates: pageStates, queue: writerQueue, callbackQueue: callbacks,
                                 onFailure: { XCTFail("retired host saves must not trigger layout failure") },
                                 onPageStateFailure: { XCTFail("retired host pageState saves must not trigger failure") })
        // Seed initial files for both hosts.
        w.save(hostID: host, snapshot: snapshot(["w1": (10, ui("root:/initial"))], savedAt: 10), merge: true)
        w.save(hostID: other, snapshot: snapshot(["w1": (10, ui("root:/other0"))], host: other, savedAt: 10), merge: true)
        XCTAssertTrue(flush(w))
        let writesBeforeDelete = writerQueue.sync { w.writes }

        // Block the writer queue, enqueue saves (including an invalid save and pageState) for the deleted host plus a save for `other`.
        let gate = DispatchSemaphore(value: 0)
        writerQueue.async { gate.wait() }
        w.save(hostID: host, snapshot: snapshot(["w2": (20, ui("root:/late"))], savedAt: 20), merge: true)
        w.save(hostID: host, snapshot: snapshot(["bad/id": (25, ui("root:/bad"))], savedAt: 25), merge: true)
        w.save(hostID: host, snapshot: snapshot(["w3": (30, ui("root:/replace"))], savedAt: 30), merge: false)
        w.savePageState(hostID: host, key: "loom.settings", value: "{\"termFont\":16}", at: 30)
        w.save(hostID: other, snapshot: snapshot(["w2": (40, ui("root:/other2"))], host: other, savedAt: 40), merge: true)

        // Unbind calls forget(hostID:) while the saves are still queued, then HostStore.delete serializes file removal on the queue.
        w.forget(hostID: host)
        gate.signal()
        try HostLayoutWriter.delete(hostID: host, from: store, queue: writerQueue)

        XCTAssertTrue(flush(w), "barrier must succeed cleanly after deleted host is forgotten")
        XCTAssertFalse(FileManager.default.fileExists(atPath: store.fileURL(host).path), "queued saves must not resurrect deleted layout file")
        XCTAssertNil(record(host))
        XCTAssertTrue(pageStates.entries(hostID: host).isEmpty, "queued pageState writes for deleted host are retired")
        XCTAssertEqual(writerQueue.sync { w.writes }, writesBeforeDelete + 1, "only other host wrote to disk")
        XCTAssertEqual(ctx(record(other), "w2"), "root:/other2", "other host layout is preserved")
    }

    func testDeleteSynchronizesWithInFlightDrainWithoutResurrectingFile() throws {
        let w = writer()
        let gate = DispatchSemaphore(value: 0)
        writerQueue.async { gate.wait() }
        // Queue saves on `w` WITHOUT calling forget before the drain starts, simulating a second writer or already-running drain.
        w.save(hostID: host, snapshot: snapshot(["w1": (10, ui("root:/inflight"))], savedAt: 10), merge: true)
        w.save(hostID: other, snapshot: snapshot(["w1": (10, ui("root:/other"))], host: other, savedAt: 10), merge: true)

        gate.signal()
        try HostLayoutWriter.delete(hostID: host, from: store, queue: writerQueue)
        XCTAssertTrue(flush(w))
        XCTAssertFalse(FileManager.default.fileExists(atPath: store.fileURL(host).path),
                       "serialized delete must remove any file written by an in-flight drain without resurrection")
        XCTAssertEqual(ctx(record(other), "w1"), "root:/other")

        // Instance delete(hostID:) also clears queued saves, cached draft, and on-disk file atomically on queue.
        w.save(hostID: host, snapshot: snapshot(["w1": (20, ui("root:/again"))], savedAt: 20), merge: true)
        XCTAssertTrue(flush(w))
        let beforeDeleteHits = hits(w)
        try w.delete(hostID: host)
        XCTAssertFalse(FileManager.default.fileExists(atPath: store.fileURL(host).path))
        // Writing again after delete must miss cache (cached draft was cleared).
        w.save(hostID: host, snapshot: snapshot(["w2": (30, ui("root:/fresh"))], savedAt: 30), merge: true)
        XCTAssertTrue(flush(w))
        XCTAssertEqual(hits(w), beforeDeleteHits, "delete must clear cached snapshot")
        XCTAssertEqual(Set(workspaces(record(host)).keys), ["w2"])
    }

    func testForgetClearsDeletedHostFailuresWithoutClearingOtherHosts() throws {
        let w = writer()
        // Record failures on both `host` and `other`.
        w.save(hostID: host, snapshot: snapshot(["w1": (1, ui("root:/bad"))], host: other), merge: false)
        w.save(hostID: other, snapshot: snapshot(["w1": (1, ui("root:/bad"))], host: host), merge: false)
        XCTAssertFalse(flush(w))

        // Deleting `host` clears only `host`'s failure; `other`'s failure still keeps barrier false.
        try w.delete(hostID: host)
        XCTAssertFalse(flush(w), "forgetting one host must not clear another host's failure")

        // Once `other` succeeds, barrier recovers to true even though `host` never saves again.
        w.save(hostID: other, snapshot: snapshot(["w1": (2, ui("root:/good"))], host: other), merge: false)
        XCTAssertTrue(flush(w), "deleted host failure must not poison barrier")

        // Also verify a barrier already queued before forget(hostID:) is not poisoned by a deleted host's prior failure.
        w.save(hostID: host, snapshot: snapshot(["w1": (3, ui("root:/bad2"))], host: other), merge: true)
        XCTAssertFalse(flush(w))
        let gate = DispatchSemaphore(value: 0)
        writerQueue.async { gate.wait() }
        w.save(hostID: host, snapshot: snapshot(["w1": (4, ui("root:/would-fix"))]), merge: true)
        let barrierDone = expectation(description: "queued barrier")
        var barrierOK = false
        w.barrier { ok in barrierOK = ok; barrierDone.fulfill() }
        w.forget(hostID: host)
        gate.signal()
        wait(for: [barrierDone], timeout: 10)
        XCTAssertTrue(barrierOK, "forgetting a host before a queued barrier clears its prior failure")
        XCTAssertFalse(FileManager.default.fileExists(atPath: store.fileURL(host).path))
    }

    func testDeletePropagatesRealIOErrorsWithoutPoisoningBarrier() throws {
        let w = writer()
        w.save(hostID: host, snapshot: snapshot(["w1": (10, ui("root:/a"))], savedAt: 10), merge: true)
        XCTAssertTrue(flush(w))
        // Also record a failure for `host` before attempting delete.
        w.save(hostID: host, snapshot: snapshot(["w1": (11, ui("root:/bad"))], host: other), merge: true)
        XCTAssertFalse(flush(w))

        try FileManager.default.setAttributes([.posixPermissions: 0o500], ofItemAtPath: dir.path)
        defer { try? FileManager.default.setAttributes([.posixPermissions: 0o700], ofItemAtPath: dir.path) }
        guard !FileManager.default.isWritableFile(atPath: dir.path) else {
            throw XCTSkip("目录仍可写（例如以 root 运行），无法构造删除失败")
        }
        XCTAssertThrowsError(try w.delete(hostID: host))
        XCTAssertTrue(flush(w), "retiring the deleted host clears its failure state even if unlink fails")
    }

    func testForgetEvictsPageStateCacheAndDeleteRemovesPageStateFile() throws {
        let pageDir = dir.appendingPathComponent("PageState", isDirectory: true)
        let pageStates = HostPageStateStore(directory: pageDir)
        let w = HostLayoutWriter(store: store, pageStates: pageStates, queue: writerQueue, callbackQueue: callbacks,
                                 onFailure: { XCTFail("unexpected layout failure") },
                                 onPageStateFailure: { XCTFail("unexpected page state failure") })

        w.save(hostID: host, snapshot: snapshot(["w1": (10, ui("root:/a"))], savedAt: 10), merge: true)
        w.savePageState(hostID: host, key: "loom.settings", value: "{\"termFont\":15}", at: 10)
        w.savePageState(hostID: other, key: "loom.settings", value: "{\"termFont\":16}", at: 10)
        XCTAssertTrue(flush(w))
        XCTAssertTrue(FileManager.default.fileExists(atPath: pageStates.fileURL(host).path))

        // Calling forget(hostID:) evicts only `host` from HostPageStateStore.cache.
        let readsBefore = pageStates.diskReads
        let hitsBefore = pageStates.cacheHits
        w.forget(hostID: host)
        XCTAssertTrue(flush(w))
        XCTAssertEqual(pageStates.entries(hostID: host)["loom.settings"]?.value, "{\"termFont\":15}")
        XCTAssertEqual(pageStates.diskReads, readsBefore + 1, "forget(hostID:) must evict host from HostPageStateStore cache")
        XCTAssertEqual(pageStates.cacheHits, hitsBefore)
        XCTAssertEqual(pageStates.entries(hostID: other)["loom.settings"]?.value, "{\"termFont\":16}")
        XCTAssertEqual(pageStates.cacheHits, hitsBefore + 1, "other host remains cached")

        // Static deletePageState serializes deletion on the writer queue and removes PageState/<host>.json.
        try HostLayoutWriter.deletePageState(hostID: host, from: pageStates, queue: writerQueue)
        XCTAssertFalse(FileManager.default.fileExists(atPath: pageStates.fileURL(host).path))
        XCTAssertEqual(pageStates.state(hostID: host), .absent)
        XCTAssertEqual(pageStates.entries(hostID: other)["loom.settings"]?.value, "{\"termFont\":16}")

        // Instance delete(hostID:) removes both Layouts/<host>.json and PageState/<host>.json.
        w.save(hostID: host, snapshot: snapshot(["w2": (20, ui("root:/b"))], savedAt: 20), merge: true)
        w.savePageState(hostID: host, key: "loom.settings", value: "{\"termFont\":17}", at: 20)
        XCTAssertTrue(flush(w))
        XCTAssertTrue(FileManager.default.fileExists(atPath: store.fileURL(host).path))
        XCTAssertTrue(FileManager.default.fileExists(atPath: pageStates.fileURL(host).path))

        try w.delete(hostID: host)
        XCTAssertFalse(FileManager.default.fileExists(atPath: store.fileURL(host).path))
        XCTAssertFalse(FileManager.default.fileExists(atPath: pageStates.fileURL(host).path))
        XCTAssertEqual(pageStates.state(hostID: host), .absent)
        XCTAssertTrue(FileManager.default.fileExists(atPath: pageStates.fileURL(other).path))
    }

}
