import Dispatch
import Foundation
import XCTest
@testable import LoomKit

/// D68 shell state: A2 samples (Fixtures/a2-state, written by A2's own page and
/// LoomKit) read back the same; newer data is read-only; damaged data is kept,
/// never silently replaced by defaults.
final class StateUpgradeTests: XCTestCase {
    private var dir: URL!
    private let host = UUID(uuidString: "6f1c2b3a-1d2e-4f50-8a9b-0c1d2e3f4a5b")!

    override func setUp() {
        super.setUp()
        dir = FileManager.default.temporaryDirectory.appendingPathComponent("loom-state-\(UUID().uuidString)", isDirectory: true)
        try? FileManager.default.createDirectory(at: dir, withIntermediateDirectories: true)
    }

    override func tearDown() {
        try? FileManager.default.removeItem(at: dir)
        super.tearDown()
    }

    private func fixture(_ name: String) throws -> Data {
        try Data(contentsOf: URL(fileURLWithPath: #filePath).deletingLastPathComponent()
            .appendingPathComponent("Fixtures/a2-state/\(name)"))
    }

    private func json(_ data: Data) throws -> [String: Any] {
        try XCTUnwrap(JSONSerialization.jsonObject(with: data) as? [String: Any])
    }

    private func canonical(_ value: Any) throws -> String {
        String(decoding: try JSONSerialization.data(withJSONObject: value, options: [.sortedKeys]), as: UTF8.self)
    }

    private func files(_ sub: String) -> [String] {
        (try? FileManager.default.contentsOfDirectory(atPath: dir.appendingPathComponent(sub).path))?.sorted() ?? []
    }

    // MARK: Layout mirror

    private func placeLayout(_ data: Data) throws -> (HostLayoutStore, URL) {
        let store = HostLayoutStore(directory: dir.appendingPathComponent("Layouts"), diagnostics: ShellDiagnostics())
        try FileManager.default.createDirectory(at: store.directory, withIntermediateDirectories: true)
        let url = store.directory.appendingPathComponent("\(host.uuidString.lowercased()).json")
        try data.write(to: url)
        return (store, url)
    }

    func testA2LayoutPreservesWorkingSetsAndDropsRetiredIDE() throws {
        let a2 = try fixture("shell-layout.json")
        let (store, _) = try placeLayout(a2)
        XCTAssertEqual(store.fileState(hostID: host), .current)
        let record = try XCTUnwrap(store.record(hostID: host))
        let a2Workspaces = try XCTUnwrap(try json(a2)["workspaces"] as? [String: Any])
        XCTAssertEqual(record["lastWs"] as? String, try json(a2)["lastWs"] as? String)
        // And it is what the A2 page had in localStorage for each workspace.
        let page = try json(try fixture("page.json"))
        let local = try XCTUnwrap(page["localStorage"] as? [String: String])
        let workspaces = try XCTUnwrap(record["workspaces"] as? [String: Any])
        for ws in ["ws-alpha", "ws-beta"] {
            let ui = try XCTUnwrap((workspaces[ws] as? [String: Any])?["ui"] as? [String: Any])
            let stored = try json(Data(try XCTUnwrap(local["loom.ws.\(ws)"]).utf8))
            let workspace = try XCTUnwrap(a2Workspaces[ws] as? [String: Any])
            var expected = try XCTUnwrap(workspace["ui"] as? [String: Any])
            expected.removeValue(forKey: "editorTabs")
            expected.removeValue(forKey: "codeHidden")
            var sizes = try XCTUnwrap(expected["sizes"] as? [String: Any])
            sizes.removeValue(forKey: "code")
            expected["sizes"] = sizes
            XCTAssertEqual(try canonical(ui), try canonical(expected))
            for key in ["ctx", "contexts", "collapsed", "sidebarHidden"] where stored[key] != nil && !(stored[key] is NSNull) {
                XCTAssertEqual(try canonical([key: try XCTUnwrap(ui[key])]), try canonical([key: try XCTUnwrap(stored[key])]), "\(ws).\(key)")
            }
        }
    }

    func testNewerLayoutFileIsReadOnly() throws {
        var newer = try json(try fixture("shell-layout.json"))
        newer["version"] = HostLayoutStore.version + 1
        newer["future"] = ["kept": true]
        let bytes = try JSONSerialization.data(withJSONObject: newer, options: [.sortedKeys])
        let (store, url) = try placeLayout(bytes)
        XCTAssertEqual(store.fileState(hostID: host), .newer)
        XCTAssertNil(store.record(hostID: host), "not read")
        XCTAssertEqual(store.bootstrapJSON(hostID: host), "null")
        let snap = try json(try fixture("shell-layout.json"))
        XCTAssertFalse(store.save(hostID: host, snapshot: snap), "never replaced")
        XCTAssertEqual(try Data(contentsOf: url), bytes)
        let script = HostLayoutBootstrap.script(hostID: host, hostLayouts: [:], hostsJSON: "[]", linksJSON: "{}", titlebarHeight: 28, titlebarLeftInset: 78,
                                                layoutState: store.fileState(hostID: host))
        XCTAssertTrue(script.contains("hostLayoutStatus:'newer'"))
    }

    func testDamagedLayoutFileIsMovedAsideBeforeAnythingReplacesIt() throws {
        let broken = Data("{\"version\":1,\"hostID\":".utf8)
        let (store, _) = try placeLayout(broken)
        XCTAssertNil(store.record(hostID: host))
        let aside = try XCTUnwrap(files("Layouts").first { $0.contains(".corrupt-") })
        XCTAssertEqual(try Data(contentsOf: store.directory.appendingPathComponent(aside)), broken, "original bytes kept")
        XCTAssertTrue(store.save(hostID: host, snapshot: try json(try fixture("shell-layout.json"))))
    }

    func testUnreadableWorkspaceAndOldIDEStateDoNotHideOtherWorkspaces() throws {
        var doc = try json(try fixture("shell-layout.json"))
        var workspaces = try XCTUnwrap(doc["workspaces"] as? [String: Any])
        workspaces["ws-broken"] = ["savedAt": "x", "ui": [:] as [String: Any]] as [String: Any]
        var alpha = try XCTUnwrap(workspaces["ws-alpha"] as? [String: Any])
        var ui = try XCTUnwrap(alpha["ui"] as? [String: Any])
        ui["editorTabs"] = ["tabs": "broken"]
        ui["codeFocused"] = true
        ui["codeFocusRestore"] = ["codeHidden": false, "sidebarHidden": true] as [String: Any]
        alpha["ui"] = ui
        workspaces["ws-alpha"] = alpha
        doc["workspaces"] = workspaces
        let (store, _) = try placeLayout(try JSONSerialization.data(withJSONObject: doc))
        let record = try XCTUnwrap(store.record(hostID: host))
        let got = try XCTUnwrap(record["workspaces"] as? [String: Any])
        XCTAssertEqual(Set(got.keys), ["ws-alpha", "ws-beta"])
        let gotUi = try XCTUnwrap((got["ws-alpha"] as? [String: Any])?["ui"] as? [String: Any])
        XCTAssertNil(gotUi["editorTabs"])
        XCTAssertNil(gotUi["codeFocused"])
        XCTAssertNil(gotUi["codeFocusRestore"])
        XCTAssertEqual(gotUi["ctx"] as? String, ui["ctx"] as? String)
    }

    // MARK: Page user state

    private func pageStore() -> HostPageStateStore {
        HostPageStateStore(directory: dir.appendingPathComponent("PageState"), diagnostics: ShellDiagnostics())
    }

    private func a2UserKeys() throws -> [String: String] {
        let local = try XCTUnwrap(try json(try fixture("page.json"))["localStorage"] as? [String: String])
        return local.filter { PageStateKeys.accepts($0.key) }
    }

    private func bootstrap(_ store: HostPageStateStore) throws -> [String: Any] {
        try json(Data(store.bootstrapJSON(hostID: host).utf8))
    }

    func testA2PageKeysSurviveAPortChangeThroughTheShell() throws {
        let keys = try a2UserKeys()
        XCTAssertEqual(keys.count, 13, "settings, sidebar folds, closed, restore, ＋ order, MRU, recents, review, notices")
        let store = pageStore()
        XCTAssertEqual(try bootstrap(store)["status"] as? String, "absent")
        // The first boot after the upgrade seeds every A2 user key.
        XCTAssertTrue(store.apply(hostID: host, writes: keys.map { ($0.key, $0.value, 1_762_300_000_000) }))
        // A new window (any port) gets the same bytes back.
        let injected = try bootstrap(pageStore())
        XCTAssertEqual(injected["status"] as? String, "ok")
        let got = try XCTUnwrap(injected["keys"] as? [String: [String: Any]])
        XCTAssertEqual(got.mapValues { $0["value"] as? String }, keys)
    }

    func testHostScopedPageKeysSurviveTheShellWithIdenticalWorkspaceIDs() throws {
        let a = host.uuidString.lowercased(), b = UUID().uuidString.lowercased()
        let keys = ["loom.closed.\(a).same": "[1]", "loom.closed.\(b).same": "[2]",
                    "loom.fork.recent.\(a)": "[\"A\"]", "loom.fork.recent.\(b)": "[\"B\"]"]
        let store = pageStore()
        XCTAssertTrue(store.apply(hostID: host, writes: keys.map { ($0.key, $0.value, 12) }))
        let injected = try bootstrap(pageStore())
        let got = try XCTUnwrap(injected["keys"] as? [String: [String: Any]])
        XCTAssertEqual(got.mapValues { $0["value"] as? String }, keys)
        XCTAssertFalse(PageStateKeys.accepts("loom.closed.\(a).bad/path"))
        XCTAssertFalse(PageStateKeys.accepts("loom.fork.recent.\(a).extra"))
    }

    func testNewerWinsPerKeyAndRemovalsStayRemoved() throws {
        let store = pageStore()
        XCTAssertTrue(store.apply(hostID: host, writes: [("loom.settings", "{\"termFont\":16}", 10), ("loom.restore.ws-a", "{}", 10)]))
        XCTAssertTrue(store.apply(hostID: host, writes: [("loom.settings", "{\"termFont\":12}", 5), ("loom.restore.ws-a", nil, 11)]))
        let e = store.entries(hostID: host)
        XCTAssertEqual(e["loom.settings"]?.value, "{\"termFont\":16}", "an older write does not undo a newer one")
        XCTAssertEqual(e["loom.restore.ws-a"]?.at, 11)
        XCTAssertNil(e["loom.restore.ws-a"]?.value ?? nil, "tombstone")
    }

    /// A full `loom.closed.<ws>` list (20 records of the A2 shape, ~5 KiB).
    private func fullClosedList() throws -> String {
        let local = try XCTUnwrap(try json(try fixture("page.json"))["localStorage"] as? [String: String])
        let one = try XCTUnwrap((try JSONSerialization.jsonObject(with: Data(try XCTUnwrap(local["loom.closed.ws-alpha"]).utf8)) as? [Any])?.first)
        return String(decoding: try JSONSerialization.data(withJSONObject: Array(repeating: one, count: 20)), as: UTF8.self)
    }

    func testBG1102AFullCopyKeepsAcceptingWritesByDroppingTheOldestWorkspaceKeys() throws {
        let store = pageStore()
        let closed = try fullClosedList()
        // A host used for a long time: 220 workspaces with a full closed list (> 1 MiB together).
        for batch in stride(from: 0, to: 220, by: 20) {
            _ = store.apply(hostID: host, writes: (batch..<batch + 20).map { ("loom.closed.ws-\($0)", closed, Int64(1_000 + $0)) })
        }
        XCTAssertTrue(store.apply(hostID: host, writes: [("loom.settings", "{\"termFont\":17}", 5_000)]), "a settings change is still written")
        let e = store.entries(hostID: host)
        XCTAssertEqual(e["loom.settings"]?.value, "{\"termFont\":17}")
        XCTAssertNotNil(e["loom.closed.ws-219"], "the most recent workspace is kept")
        XCTAssertNil(e["loom.closed.ws-0"]?.at, "the oldest workspace's list made room")
        XCTAssertLessThanOrEqual(try Data(contentsOf: store.fileURL(host)).count, HostPageStateStore.maxBytes)
    }

    func testBG1102TombstonesGoFirstAndExpire() throws {
        let store = pageStore()
        let day: Int64 = 86_400_000, now: Int64 = 100 * day
        // 999 keys: old tombstones and live workspace keys.
        var writes: [(key: String, value: String?, at: Int64)] = [("loom.settings", "{}", now)]
        for i in 0..<500 { writes.append(("loom.restore.ws-\(i)", nil, now - 2 * day + Int64(i))) }
        for i in 0..<498 { writes.append(("loom.closed.ws-\(i)", "[]", now - 3 * day + Int64(i))) }
        XCTAssertTrue(store.apply(hostID: host, writes: writes, now: now))
        XCTAssertTrue(store.apply(hostID: host, writes: [("loom.closed.ws-new1", "[]", now), ("loom.closed.ws-new2", "[]", now), ("loom.closed.ws-new3", "[]", now)], now: now))
        let e = store.entries(hostID: host)
        XCTAssertEqual(e.count, HostPageStateStore.maxKeys)
        XCTAssertNotNil(e["loom.closed.ws-0"], "live values outlive tombstones, even older ones")
        XCTAssertNil(e["loom.restore.ws-0"], "the oldest tombstones made room")
        XCTAssertNotNil(e["loom.closed.ws-new3"])
        // A tombstone only has to outlive stale copies for a while.
        XCTAssertTrue(store.apply(hostID: host, writes: [("loom.settings", "{}", now + 31 * day)], now: now + 31 * day))
        XCTAssertTrue(store.entries(hostID: host).values.allSatisfy { $0.value != nil }, "tombstones older than 30 days are gone")
    }

    func testPageStateRejectsUnlistedKeysAndBadValuesOneByOne() throws {
        let store = pageStore()
        XCTAssertFalse(store.apply(hostID: host, writes: [("loom.token", "\"x\"", 1), ("loom.settings", "{bad", 1), ("loom.ctxMru", "[]", 1),
                                                          ("loom.closed.bad/id", "[]", 1)]))
        XCTAssertEqual(Array(store.entries(hostID: host).keys), ["loom.ctxMru"], "the good write still applies")
        XCTAssertFalse(store.apply(hostID: host, writes: [("loom.settings", "\"" + String(repeating: "x", count: HostPageStateStore.maxValueBytes) + "\"", 2)]))
    }

    func testNewerPageStateFileIsReadOnlyAndUnknownEntriesAreKept() throws {
        let store = pageStore()
        try FileManager.default.createDirectory(at: store.directory, withIntermediateDirectories: true)
        let url = store.fileURL(host)
        let newer = Data("{\"version\":2,\"hostID\":\"\(host.uuidString.lowercased())\",\"keys\":{}}".utf8)
        try newer.write(to: url)
        XCTAssertEqual(store.state(hostID: host), .newer)
        XCTAssertEqual(try bootstrap(store)["status"] as? String, "newer")
        XCTAssertFalse(store.apply(hostID: host, writes: [("loom.settings", "{}", 1)]))
        XCTAssertEqual(try Data(contentsOf: url), newer)

        let current = Data("{\"version\":1,\"hostID\":\"\(host.uuidString.lowercased())\",\"extra\":7,\"keys\":{\"loom.future.key\":{\"at\":1,\"value\":\"1\"},\"loom.ctxMru\":{\"at\":\"bad\"}}}".utf8)
        try current.write(to: url)
        XCTAssertTrue(store.apply(hostID: host, writes: [("loom.settings", "{}", 3)]))
        let doc = try json(try Data(contentsOf: url))
        let keys = try XCTUnwrap(doc["keys"] as? [String: Any])
        XCTAssertNotNil(keys["loom.future.key"], "an entry this version does not know is kept")
        XCTAssertNotNil(keys["loom.ctxMru"])
        XCTAssertEqual(doc["extra"] as? Int, 7)
        XCTAssertEqual(Set(store.entries(hostID: host).keys), ["loom.settings"])
    }

    func testDamagedPageStateFileIsMovedAside() throws {
        let store = pageStore()
        try FileManager.default.createDirectory(at: store.directory, withIntermediateDirectories: true)
        let broken = Data("not json".utf8)
        try broken.write(to: store.fileURL(host))
        XCTAssertEqual(try bootstrap(store)["status"] as? String, "absent")
        let aside = try XCTUnwrap(files("PageState").first { $0.contains(".corrupt-") })
        XCTAssertEqual(try Data(contentsOf: store.directory.appendingPathComponent(aside)), broken)
        XCTAssertTrue(store.apply(hostID: host, writes: [("loom.settings", "{}", 1)]))
    }

    func testPageStateStoreStatCacheAndFastPathUnderBudget() throws {
        let store = pageStore()
        XCTAssertTrue(store.apply(hostID: host, writes: [("loom.settings", "{\"termFont\":14}", 10)]))
        XCTAssertEqual(store.compactions, 0, "under-budget apply skips per-key compaction")
        let readsAfterFirst = store.diskReads
        let hitsAfterFirst = store.cacheHits

        // Consecutive batches under budget hit the lstat-validated cache and stay on the fast serialization path.
        for i in 1...5 {
            XCTAssertTrue(store.apply(hostID: host, writes: [("loom.closed.ws-\(i)", "[]", Int64(10 + i))]))
        }
        XCTAssertEqual(store.diskReads, readsAfterFirst, "consecutive applies must hit lstat cache with zero disk reads")
        XCTAssertEqual(store.cacheHits, hitsAfterFirst + 5)
        XCTAssertEqual(store.compactions, 0)

        // External v2 replacement misses the cache and blocks overwrite.
        let newer = Data("{\"version\":2,\"hostID\":\"\(host.uuidString.lowercased())\",\"keys\":{}}".utf8)
        try newer.write(to: store.fileURL(host), options: [.atomic])
        XCTAssertFalse(store.apply(hostID: host, writes: [("loom.settings", "{\"termFont\":20}", 99)]))
        XCTAssertEqual(store.state(hostID: host), .newer)
    }

    func testPageStateStoreForgetCacheAndDelete() throws {
        let store = pageStore()
        let other = UUID()
        XCTAssertTrue(store.apply(hostID: host, writes: [("loom.settings", "{\"termFont\":15}", 10)]))
        XCTAssertTrue(store.apply(hostID: other, writes: [("loom.settings", "{\"termFont\":16}", 10)]))

        // Warm hit before forgetCache.
        let hitsBefore = store.cacheHits
        let readsBefore = store.diskReads
        XCTAssertEqual(store.entries(hostID: host)["loom.settings"]?.value, "{\"termFont\":15}")
        XCTAssertEqual(store.cacheHits, hitsBefore + 1)
        XCTAssertEqual(store.diskReads, readsBefore)

        // forgetCache evicts only that host's cached entry without touching disk or other hosts.
        store.forgetCache(hostID: host)
        let readsAfterForget = store.diskReads
        let hitsAfterForget = store.cacheHits
        XCTAssertEqual(store.entries(hostID: host)["loom.settings"]?.value, "{\"termFont\":15}")
        XCTAssertEqual(store.diskReads, readsAfterForget + 1, "forgetCache must evict cached entry")
        XCTAssertEqual(store.cacheHits, hitsAfterForget)
        XCTAssertEqual(store.entries(hostID: other)["loom.settings"]?.value, "{\"termFont\":16}")
        XCTAssertEqual(store.cacheHits, hitsAfterForget + 1, "other host stays cached")

        // delete removes only that host's file and clears its cache; deleting twice is harmless.
        try store.delete(hostID: host)
        XCTAssertFalse(FileManager.default.fileExists(atPath: store.fileURL(host).path))
        XCTAssertEqual(store.state(hostID: host), .absent)
        XCTAssertTrue(store.entries(hostID: host).isEmpty)
        try store.delete(hostID: host)
        XCTAssertEqual(store.entries(hostID: other)["loom.settings"]?.value, "{\"termFont\":16}", "other host is untouched")

        // Real I/O errors are propagated instead of swallowed.
        XCTAssertTrue(store.apply(hostID: host, writes: [("loom.settings", "{\"termFont\":17}", 20)]))
        try FileManager.default.setAttributes([.posixPermissions: 0o500], ofItemAtPath: store.directory.path)
        defer { try? FileManager.default.setAttributes([.posixPermissions: 0o700], ofItemAtPath: store.directory.path) }
        guard !FileManager.default.isWritableFile(atPath: store.directory.path) else {
            throw XCTSkip("目录仍可写（例如以 root 运行），无法构造删除失败")
        }
        XCTAssertThrowsError(try store.delete(hostID: host)) { error in
            XCTAssertEqual((error as NSError).domain, NSCocoaErrorDomain)
        }
    }

    func testWriterAppliesPageStateInOrderBeforeABarrier() throws {
        let layouts = HostLayoutStore(directory: dir.appendingPathComponent("Layouts"))
        let pages = pageStore()
        let failures = expectation(description: "page state failure")
        let queue = DispatchQueue(label: "test.writer")
        let writer = HostLayoutWriter(store: layouts, pageStates: pages, queue: queue, callbackQueue: .global(),
                                      onFailure: { XCTFail("layout failure") }, onPageStateFailure: { failures.fulfill() })
        writer.savePageState(hostID: host, key: "loom.settings", value: "{\"termFont\":15}", at: 1)
        writer.savePageState(hostID: host, key: "loom.token", value: "\"x\"", at: 1)
        let done = expectation(description: "barrier")
        writer.barrier { ok in XCTAssertTrue(ok); done.fulfill() }
        wait(for: [failures, done], timeout: 5)
        XCTAssertEqual(pages.entries(hostID: host)["loom.settings"]?.value, "{\"termFont\":15}")
    }

    func testBootstrapCarriesPageStateAndTheCapability() throws {
        XCTAssertTrue(ShellCapability.all.contains("page.state"))
        let store = pageStore()
        store.apply(hostID: host, writes: [("loom.settings", "{\"x\":\"</script>\"}", 4)])
        let script = HostLayoutBootstrap.script(hostID: host, hostLayouts: [:], hostsJSON: "[]", linksJSON: "{}", titlebarHeight: 28, titlebarLeftInset: 78,
                                                pageStateJSON: store.bootstrapJSON(hostID: host))
        XCTAssertTrue(script.contains("pageState:{"))
        XCTAssertFalse(script.contains("</script>"), "escaped for the JavaScript expression")
        XCTAssertFalse(script.contains("hostLayoutStatus:"))
        XCTAssertTrue(script.contains("hostLayoutStatuses:{}"), "read-only status is tracked per target host")
    }

    func testWindowWiresPageStateSaveAndBootstrap() throws {
        let window = try LoomSource.read("LoomWindow.swift")
        let handler = try LoomSource.slice(window, from: "case \"pageStateSave\":", to: "case \"layoutFlush\":")
        XCTAssertTrue(handler.contains("let id = UUID(uuidString: host), bound[id] != nil"))
        XCTAssertTrue(handler.contains("PageStateKeys.accepts(key)"))
        XCTAssertTrue(handler.contains("layoutWriter.savePageState(hostID: id"))
        let boot = try LoomSource.slice(window, from: "private func installBootstrapScript()", to: "injectionTime:")
        XCTAssertTrue(boot.contains("pageStateJSON: pageStateStore.bootstrapJSON(hostID: hostID)"))
        XCTAssertTrue(boot.contains("layoutStore.bootstrapBundle(hostIDs: saved)"))
        XCTAssertTrue(boot.contains("layoutState: layoutBundle.states[hostID] ?? layoutStore.fileState(hostID: hostID)"))
        XCTAssertTrue(window.contains("HostLayoutWriter(store: layoutStore, pageStates: pageStateStore"))
    }

    // MARK: MacCap policy

    private func defaults() -> UserDefaults {
        let name = "loom-state-\(UUID().uuidString)"
        let d = UserDefaults(suiteName: name)!
        d.removePersistentDomain(forName: name)
        return d
    }

    func testA2MacCapPolicyReadsBackTheSame() throws {
        let d = defaults()
        let store = MacCapPolicyStore(defaults: d, diagnostics: ShellDiagnostics())
        d.set(try fixture("maccap-policy.json"), forKey: MacCapPolicyStore.key(host))
        guard case .stored(let policy) = store.read(host) else { return XCTFail("A2 policy did not read") }
        XCTAssertTrue(policy.enabled)
        XCTAssertEqual(policy.fileRoots, ["~/work", "/Volumes/data"])
        XCTAssertEqual(policy.toolRules, [MacCapToolRule(path: "/usr/bin/xcrun", prefix: ["simctl"])])
        XCTAssertEqual(policy.grant(.files), .session)
        XCTAssertEqual(policy.grant(.clipboard), .ask)
        XCTAssertEqual(policy.grant(.browser), .always)
        XCTAssertTrue(store.write(policy, host: host))
        guard case .stored(let again) = store.read(host) else { return XCTFail() }
        XCTAssertEqual(again, policy)
    }

    func testUnreadableMacCapPolicyIsKeptReadOnlyUntilBackedUp() throws {
        let d = defaults()
        let notes = ShellDiagnostics()
        let store = MacCapPolicyStore(defaults: d, diagnostics: notes)
        let key = MacCapPolicyStore.key(host)
        let broken = Data("{\"enabled\":true,\"fileRoots\":7}".utf8)
        d.set(broken, forKey: key)
        XCTAssertEqual(store.read(host), .unreadable)
        XCTAssertEqual(notes.snapshot().count, 1)
        XCTAssertFalse(store.write(MacCapHostPolicy(), host: host), "the default never replaces the stored grants")
        XCTAssertEqual(d.data(forKey: key), broken)
        XCTAssertTrue(store.resetUnreadable(host))
        XCTAssertEqual(d.data(forKey: key + ".corrupt"), broken)
        XCTAssertEqual(store.read(host), .absent)
        XCTAssertTrue(store.write(MacCapHostPolicy(), host: host))
    }

    func testMacCapCenterUsesThePolicyStore() throws {
        let center = try LoomSource.read("MacCap/MacCapCenter.swift")
        XCTAssertFalse(center.contains("UserDefaults.standard.set(data"), "every write goes through MacCapPolicyStore")
        XCTAssertFalse(center.contains("try? JSONDecoder().decode(MacCapHostPolicy.self"))
        let unreadable = try LoomSource.slice(center, from: "case .unreadable:", to: "case .absent:")
        XCTAssertTrue(unreadable.contains("MacCapHostPolicy(enabled: false, unrestricted: false, allowAllTools: false)"), "damaged records stay closed even though new policies default on")
        XCTAssertTrue(unreadable.contains("unreadablePolicies.insert(host)"))
        let view = try LoomSource.read("MacCap/MacCapSettingsView.swift")
        XCTAssertTrue(view.contains("center.unreadablePolicies.contains(host.id)"))
        XCTAssertTrue(view.contains("center.resetUnreadablePolicy(host.id)"))
    }

    // MARK: Page hangs

    private func placeHangs(_ data: Data) throws -> (PageHangStore, URL, ShellDiagnostics) {
        let notes = ShellDiagnostics()
        let store = PageHangStore(directory: dir.appendingPathComponent("PageHangs"), diagnostics: notes)
        try FileManager.default.createDirectory(at: store.directory, withIntermediateDirectories: true)
        let url = store.directory.appendingPathComponent("\(host.uuidString.lowercased()).json")
        try data.write(to: url)
        return (store, url, notes)
    }

    private func incident(_ id: String) throws -> PageHangStore.Record {
        let d = JSONDecoder(); d.dateDecodingStrategy = .iso8601
        let inc = try d.decode(PageWatchdog.Incident.self, from: Data("{\"id\":\"\(id)\",\"startedAt\":\"2026-11-05T10:00:00Z\",\"recovered\":false,\"prompted\":false}".utf8))
        return .init(incident: inc, window: .init(visible: true, key: true, occluded: false, webViewWidth: 800, webViewHeight: 600, nativeBrowserViews: 0, scale: 2),
                     reloadedByUser: false, appVersion: "next")
    }

    func testA2PageHangsReadBackTheSame() throws {
        let a2 = try fixture("page-hangs.json")
        let (store, url, _) = try placeHangs(a2)
        let pending = store.pending(hostID: host)
        XCTAssertEqual(pending.map(\.incident.id), ["hang-1", "hang-2"])
        XCTAssertEqual(pending[0].incident.pageState, "{\"ws\":\"ws-alpha\"}")
        XCTAssertEqual(pending[0].window.webViewWidth, 1440)
        XCTAssertTrue(store.save(try incident("hang-3"), hostID: host))
        let all = try XCTUnwrap(JSONSerialization.jsonObject(with: Data(contentsOf: url)) as? [[String: Any]])
        let before = try XCTUnwrap(JSONSerialization.jsonObject(with: a2) as? [[String: Any]])
        XCTAssertEqual(try canonical(Array(all.prefix(2))), try canonical(before), "A2 records unchanged by the next save")
    }

    func testUnknownHangRecordsAreKeptAndAnUnreadableFileIsNotReplaced() throws {
        var list = try XCTUnwrap(JSONSerialization.jsonObject(with: try fixture("page-hangs.json")) as? [Any])
        let future: [String: Any] = ["incident": ["id": "hang-future", "startedAt": 17], "kind": "gpu"]
        list.append(future)
        let (store, url, notes) = try placeHangs(try JSONSerialization.data(withJSONObject: list))
        XCTAssertEqual(store.pending(hostID: host).map(\.incident.id), ["hang-1", "hang-2"])
        XCTAssertTrue(store.save(try incident("hang-3"), hostID: host))
        XCTAssertTrue(store.remove(ids: ["hang-1", "hang-2", "hang-3"], hostID: host))
        let left = try XCTUnwrap(JSONSerialization.jsonObject(with: Data(contentsOf: url)) as? [Any])
        XCTAssertEqual(try canonical(left), try canonical([future]), "the record this version cannot read is kept verbatim")
        XCTAssertFalse(notes.snapshot().isEmpty)

        let broken = Data("[{\"incident\":".utf8)
        try broken.write(to: url)
        XCTAssertEqual(store.pending(hostID: host), [])
        XCTAssertFalse(store.save(try incident("hang-4"), hostID: host), "an unreadable file is not replaced")
        XCTAssertFalse(store.remove(ids: ["x"], hostID: host))
        XCTAssertEqual(try Data(contentsOf: url), broken)
    }
}
