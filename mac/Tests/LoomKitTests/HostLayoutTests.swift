import Dispatch
import Foundation
import XCTest
@testable import LoomKit

final class HostLayoutTests: XCTestCase {
    private var dir: URL!
    private var store: HostLayoutStore!
    private let hostA = UUID(uuidString: "11111111-2222-4333-8444-555555555555")!
    private let hostB = UUID(uuidString: "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee")!

    override func setUp() {
        super.setUp()
        dir = FileManager.default.temporaryDirectory.appendingPathComponent("loom-layout-\(UUID().uuidString)", isDirectory: true)
        store = HostLayoutStore(directory: dir)
    }

    override func tearDown() {
        try? FileManager.default.removeItem(at: dir)
        super.tearDown()
    }

    private func snapshot(host: UUID, savedAt: Int = 100, ctx: String = "root:/a") -> [String: Any] {
        let tree: [String: Any] = [
            "d": "h", "r": 0.63,
            "a": ["k": "terminal", "id": "t1"] as [String: Any],
            "b": ["k": "browser", "id": "b1"] as [String: Any],
        ]
        let tab: [String: Any] = ["id": "tab-a", "focus": "terminal:t1", "tree": tree]
        let context: [String: Any] = [
            "tabs": [tab],
            "active": "tab-a",
        ]
        let ui: [String: Any] = [
            "ctx": ctx,
            "contexts": [ctx: context] as [String: Any],
            "sizes": ["sidebar": 300, "code": 0.4] as [String: Any],
            "codeHidden": true,
        ]
        return [
            "version": 1,
            "hostID": host.uuidString.lowercased(),
            "savedAt": savedAt,
            "lastWs": "w1",
            "workspaces": ["w1": ["savedAt": savedAt, "ui": ui] as [String: Any]] as [String: Any],
        ]
    }

    private func value(_ record: [String: Any]?, _ path: [String]) -> Any? {
        var cur: Any? = record
        for key in path {
            guard let map = cur as? [String: Any] else { return nil }
            cur = map[key]
        }
        return cur
    }

    func testRoundTripIsHostScopedAndPortIndependent() throws {
        XCTAssertNil(store.record(hostID: hostA), "first upgrade starts with no native record")
        XCTAssertTrue(store.save(hostID: hostA, snapshot: snapshot(host: hostA)))
        // A new local port is an origin change; the stable host id still finds it.
        let loaded = try XCTUnwrap(store.record(hostID: hostA))
        XCTAssertEqual(value(loaded, ["workspaces", "w1", "ui", "ctx"]) as? String, "root:/a")
        XCTAssertNil(store.record(hostID: hostB), "another host never sees host A's layout")
    }

    func testFileGroupAndFloatingTerminalSurvivePortChangesWithoutEditorStateOrContent() throws {
        var raw = snapshot(host: hostA)
        let files: [[String: Any]] = [["path": "/a/x.go", "buffer": "draft"], ["path": "/a/y.go"]]
        let group: [String: Any] = ["k": "file", "id": "w1@root:/a", "ws": "w1", "files": files, "current": "/a/y.go"]
        let context: [String: Any] = ["tabs": [["id": "code", "tree": group]], "active": "code"]
        let floating: [String: Any] = [
            "hostID": hostA.uuidString, "ws": "w1", "ctx": "root:/a", "id": "t1", "collapsed": false,
            "rect": ["x": 15, "y": 42, "width": 540, "height": 400, "extra": 1], "session": "unsaved",
        ]
        let ui: [String: Any] = [
            "ctx": "root:/a", "contexts": ["root:/a": context], "editorState": 3, "floatingTerminal": floating,
            "editorTabs": ["window": "old-ide"], "codeHidden": true, "sizes": ["code": 0.4, "sidebar": 280],
        ]
        raw["workspaces"] = ["w1": ["savedAt": 200, "ui": ui]]
        XCTAssertTrue(store.save(hostID: hostA, snapshot: raw))
        let loaded = try XCTUnwrap(store.record(hostID: hostA))
        let prefix = ["workspaces", "w1", "ui"]
        let tabs = try XCTUnwrap(value(loaded, prefix + ["contexts", "root:/a", "tabs"]) as? [[String: Any]])
        let tree = try XCTUnwrap(tabs.first?["tree"] as? [String: Any])
        XCTAssertEqual(tree["current"] as? String, "/a/y.go")
        XCTAssertEqual((tree["files"] as? [[String: Any]])?.compactMap { $0["path"] as? String }, ["/a/x.go", "/a/y.go"])
        XCTAssertEqual(value(loaded, prefix + ["editorState"]) as? Int, 3)
        XCTAssertEqual(value(loaded, prefix + ["floatingTerminal", "id"]) as? String, "t1")
        XCTAssertEqual(value(loaded, prefix + ["floatingTerminal", "rect", "width"]) as? Double, 540)
        XCTAssertNil(value(loaded, prefix + ["sizes", "code"]))
        let text = String(decoding: try JSONSerialization.data(withJSONObject: loaded), as: UTF8.self)
        for key in ["old-ide", "draft", "unsaved", "codeHidden", "extra"] { XCTAssertFalse(text.contains(key)) }
    }

    func testSecondHostHasItsOwnFile() throws {
        XCTAssertTrue(store.save(hostID: hostA, snapshot: snapshot(host: hostA, ctx: "root:/a")))
        var b = snapshot(host: hostB, ctx: "root:/b")
        b["workspaces"] = ["w2": ["savedAt": 100, "ui": ["ctx": "root:/b", "contexts": [String: Any]()]]]
        XCTAssertTrue(store.save(hostID: hostB, snapshot: b))
        XCTAssertEqual(value(store.record(hostID: hostA), ["workspaces", "w1", "ui", "ctx"]) as? String, "root:/a")
        XCTAssertEqual(value(store.record(hostID: hostB), ["workspaces", "w2", "ui", "ctx"]) as? String, "root:/b")
    }

    func testSanitizerKeepsPaneKindsButDropsSecrets() throws {
        var raw = snapshot(host: hostA)
        var ui = (value(raw, ["workspaces", "w1", "ui"]) as! [String: Any])
        ui["token"] = "secret-token"
        ui["output"] = "terminal bytes"
        var ctx = (value(ui, ["contexts", "root:/a"]) as! [String: Any])
        ctx["transcript"] = ["hello"]
        ui["contexts"] = ["root:/a": ctx]
        raw["workspaces"] = ["w1": ["savedAt": 100, "ui": ui]]
        XCTAssertTrue(store.save(hostID: hostA, snapshot: raw))
        let loaded = try XCTUnwrap(store.record(hostID: hostA))
        let encoded = try JSONSerialization.data(withJSONObject: loaded)
        let text = String(data: encoded, encoding: .utf8)!
        XCTAssertFalse(text.contains("secret-token"))
        XCTAssertFalse(text.contains("terminal bytes"))
        XCTAssertFalse(text.contains("transcript"))
        let tabs = value(loaded, ["workspaces", "w1", "ui", "contexts", "root:/a", "tabs"]) as? [[String: Any]]
        let tree = tabs?.first?["tree"] as? [String: Any]
        let browser = tree?["b"] as? [String: Any]
        XCTAssertEqual(browser?["k"] as? String, "browser")
        XCTAssertEqual(tree?["r"] as? Double, 0.63, "split ratios keep their numeric JSON type")
    }

    func testMalformedOrOversizedSaveLeavesLastGoodRecord() throws {
        XCTAssertTrue(store.save(hostID: hostA, snapshot: snapshot(host: hostA, ctx: "root:/good")))
        var bad = snapshot(host: hostA, ctx: "root:/bad")
        bad["hostID"] = hostB.uuidString.lowercased()
        XCTAssertFalse(store.save(hostID: hostA, snapshot: bad))
        XCTAssertEqual(value(store.record(hostID: hostA), ["workspaces", "w1", "ui", "ctx"]) as? String, "root:/good")

        var tooMany = snapshot(host: hostA)
        var workspaces: [String: Any] = [:]
        for i in 0..<(HostLayoutStore.maxWorkspaces + 1) {
            workspaces["w\(i)"] = ["savedAt": 1, "ui": ["ctx": "root:/\(i)", "contexts": [String: Any]()]]
        }
        tooMany["workspaces"] = workspaces
        XCTAssertFalse(store.save(hostID: hostA, snapshot: tooMany))
        XCTAssertEqual(value(store.record(hostID: hostA), ["workspaces", "w1", "ui", "ctx"]) as? String, "root:/good")
    }

    func testBridgeRejectsIframesAndOtherOrigins() {
        XCTAssertTrue(LayoutBridgePolicy.accepts(isMainFrame: true, scheme: "http", host: "127.0.0.1", originPort: 3430, localPort: 3430))
        XCTAssertFalse(LayoutBridgePolicy.accepts(isMainFrame: false, scheme: "http", host: "127.0.0.1", originPort: 3430, localPort: 3430))
        XCTAssertFalse(LayoutBridgePolicy.accepts(isMainFrame: true, scheme: "http", host: "localhost", originPort: 3430, localPort: 3430))
        XCTAssertFalse(LayoutBridgePolicy.accepts(isMainFrame: true, scheme: "http", host: "127.0.0.1", originPort: 3431, localPort: 3430))
        XCTAssertFalse(LayoutBridgePolicy.accepts(isMainFrame: true, scheme: "https", host: "127.0.0.1", originPort: 3430, localPort: 3430))
        XCTAssertFalse(LayoutBridgePolicy.accepts(isMainFrame: true, scheme: "http", host: "127.0.0.1", originPort: nil, localPort: 3430))
    }

    func testBootstrapCarriesHostIdentityAndEscapesJSON() throws {
        let hostile = snapshot(host: hostA, ctx: "root:/</script><script>alert(1)</script>")
        XCTAssertTrue(store.save(hostID: hostA, snapshot: hostile))
        let json = store.bootstrapJSON(hostID: hostA)
        XCTAssertTrue(json.contains(hostA.uuidString.lowercased()))
        // Foundation may serialize the slash as `\/`, so do not pin the test
        // to one spelling of `\u003c/script`. The security property is that no
        // raw `<` survives, and the JSON still decodes to the original string.
        XCTAssertFalse(json.contains("<"))
        XCTAssertFalse(json.contains("</script>"))
        XCTAssertTrue(json.contains("\\u003c"))
        let object = try JSONSerialization.jsonObject(with: Data(json.utf8))
        let decoded = try XCTUnwrap(object as? [String: Any])
        XCTAssertEqual(value(decoded, ["workspaces", "w1", "ui", "ctx"]) as? String, "root:/</script><script>alert(1)</script>")
        let script = HostLayoutBootstrap.script(hostID: hostA, hostLayouts: [hostA: json], hostsJSON: "[]", linksJSON: "{}",
                                                titlebarHeight: 28, titlebarLeftInset: 78)
        XCTAssertTrue(script.hasPrefix("/* loom-host-layout-bootstrap */"), "bootstrap has a stable marker so reconnect can replace only it")
        XCTAssertTrue(script.contains("hostID:'\(hostA.uuidString.lowercased())'"))
        XCTAssertTrue(script.contains("hostLayouts:{'\(hostA.uuidString.lowercased())':{"))
        XCTAssertFalse(script.contains("</script>"))
    }

    /// D49 S-2: the shell object the page reads (`window.loom.shell`) is
    /// injected before page scripts, with this app's build and every native
    /// capability name the page gates on.
    func testBootstrapInjectsTheShellBuildAndCapabilities() {
        let hostA = UUID()
        let script = HostLayoutBootstrap.script(hostID: hostA, hostLayouts: [:], hostsJSON: "[]", linksJSON: "{}",
                                                titlebarHeight: 28, titlebarLeftInset: 78,
                                                build: 1264, caps: ShellCapability.all)
        XCTAssertTrue(script.contains("window.loom=window.loom||{};"), script)
        XCTAssertTrue(script.contains("window.loom.shell=Object.freeze({build:1264,caps:["), script)
        for cap in ["browser.find", "browser.zoom", "browser.history", "app.update", "layout.patch"] {
            XCTAssertTrue(script.contains("\"\(cap)\""), cap)
        }
        // A bare Xcode run has no build; 0 is the contract's "unknown".
        XCTAssertTrue(HostLayoutBootstrap.script(hostID: hostA, hostLayouts: [:], hostsJSON: "[]", linksJSON: "{}",
                                                 titlebarHeight: 0, titlebarLeftInset: 0).contains("build:0"))
    }

    /// One window shows every saved host, so the page starts with each host's
    /// mirror, the hosts the shell knows and their links.
    func testBootstrapCarriesEveryHostLayoutAndTheShellsHostList() throws {
        XCTAssertTrue(store.save(hostID: hostA, snapshot: snapshot(host: hostA, ctx: "local")))
        XCTAssertTrue(store.save(hostID: hostB, snapshot: snapshot(host: hostB, ctx: "remote")))
        let layouts = store.bootstrapJSONs(hostIDs: [hostA, hostB, UUID()])
        XCTAssertEqual(Set(layouts.keys), [hostA, hostB], "a host without a record has no entry")
        let hosts = NativeBridge.hostsJSON([
            NativeHostRow(id: hostA, name: "本机", kind: .local, state: .online),
            NativeHostRow(id: hostB, name: "SG", kind: .remote, state: .connecting),
        ])
        let links = NativeBridge.linksJSON([NativeLinkSnapshot(hostID: hostB, state: .unknown, attempt: 1, rtt: 40)])
        let script = HostLayoutBootstrap.script(hostID: hostA, hostLayouts: layouts, hostsJSON: hosts, linksJSON: links,
                                                titlebarHeight: 28, titlebarLeftInset: 78)
        // The script is a JavaScript expression: run it and read what the page would see.
        let probe = "var window={};var document={documentElement:{classList:{add:function(){}}}};\(script)"
        let node = ["/usr/bin/node", "/usr/local/bin/node"].first(where: FileManager.default.isExecutableFile(atPath:))
        guard let node else { return }
        let out = try Fixture.run(node, ["-e", probe + ";console.log(JSON.stringify(window.loomNative))"])
        let native = try XCTUnwrap(try JSONSerialization.jsonObject(with: Data(out.utf8)) as? [String: Any])
        XCTAssertEqual(native["hostID"] as? String, hostA.uuidString.lowercased())
        XCTAssertEqual(Set((native["hostLayouts"] as? [String: Any] ?? [:]).keys),
                       [hostA.uuidString.lowercased(), hostB.uuidString.lowercased()])
        XCTAssertEqual((native["hosts"] as? [[String: Any]])?.map { $0["state"] as? String }, ["online", "connecting"])
        let link = (native["links"] as? [String: [String: Any]])?[hostB.uuidString.lowercased()]
        XCTAssertEqual(link?["rtt"] as? Int, 40)
        XCTAssertEqual(link?["connection"] as? String, "unknown")
        XCTAssertNil(native["hostLayout"], "the single-host mirror is gone")
    }

    func testBootstrapCarriesReadOnlyStateForEachHost() throws {
        let script = HostLayoutBootstrap.script(hostID: hostA, hostLayouts: [:], hostsJSON: "[]", linksJSON: "{}",
                                                titlebarHeight: 28, titlebarLeftInset: 78,
                                                layoutState: .current, layoutStates: [hostA: .current, hostB: .newer])
        let probe = "var window={};var document={documentElement:{classList:{add:function(){}}}};\(script)"
        let node = ["/usr/bin/node", "/usr/local/bin/node"].first(where: FileManager.default.isExecutableFile(atPath:))
        guard let node else { return }
        let out = try Fixture.run(node, ["-e", probe + ";console.log(JSON.stringify(window.loomNative.hostLayoutStatuses))"])
        let statuses = try XCTUnwrap(try JSONSerialization.jsonObject(with: Data(out.utf8)) as? [String: String])
        XCTAssertEqual(statuses, [hostB.uuidString.lowercased(): "newer"])
        XCTAssertFalse(script.contains("hostLayoutStatus:'newer'"), "a different host must not mark the page host newer")
    }

    func testBootstrapBundleCollectsCurrentAbsentAndNewerInOnePass() throws {
        let hostAbsent = UUID(uuidString: "33333333-4444-4555-8666-777777777777")!
        XCTAssertTrue(store.save(hostID: hostA, snapshot: snapshot(host: hostA, ctx: "root:/a")))
        var newerDoc = snapshot(host: hostB, ctx: "root:/b")
        newerDoc["version"] = HostLayoutStore.version + 1
        let newerURL = dir.appendingPathComponent("\(hostB.uuidString.lowercased()).json")
        try JSONSerialization.data(withJSONObject: newerDoc, options: [.sortedKeys]).write(to: newerURL)

        let bundle = store.bootstrapBundle(hostIDs: [hostA, hostAbsent, hostB, hostA])
        XCTAssertEqual(bundle.states[hostA], .current)
        XCTAssertEqual(bundle.states[hostAbsent], .absent)
        XCTAssertEqual(bundle.states[hostB], .newer)
        XCTAssertEqual(Set(bundle.layouts.keys), [hostA])
        XCTAssertEqual(bundle.layouts[hostA], store.bootstrapJSON(hostID: hostA))
        XCTAssertEqual(store.bootstrapJSONs(hostIDs: [hostA, hostAbsent, hostB]), bundle.layouts)
    }

    /// F9: deleting a saved host also drops its layout, and only its layout.
    func testDeleteForgetsOnlyThatHostsLayout() throws {
        XCTAssertTrue(store.save(hostID: hostA, snapshot: snapshot(host: hostA)))
        XCTAssertTrue(store.save(hostID: hostB, snapshot: snapshot(host: hostB)))
        try store.delete(hostID: hostA)
        XCTAssertNil(store.record(hostID: hostA))
        XCTAssertNotNil(store.record(hostID: hostB), "another host's layout is untouched")
        try store.delete(hostID: hostA)
        XCTAssertNil(store.record(hostID: hostA), "deleting twice is harmless")
    }

    /// N4: only a missing file is ignored; a real I/O failure reaches the caller.
    func testDeleteReportsErrorsOtherThanMissingFile() throws {
        XCTAssertTrue(store.save(hostID: hostA, snapshot: snapshot(host: hostA)))
        try FileManager.default.setAttributes([.posixPermissions: 0o500], ofItemAtPath: dir.path)
        defer { try? FileManager.default.setAttributes([.posixPermissions: 0o700], ofItemAtPath: dir.path) }
        guard !FileManager.default.isWritableFile(atPath: dir.path) else {
            throw XCTSkip("目录仍可写（例如以 root 运行），无法构造删除失败")
        }
        XCTAssertThrowsError(try store.delete(hostID: hostA),
                             "a permission error must not look like success") { error in
            let nsError = error as NSError
            XCTAssertEqual(nsError.domain, NSCocoaErrorDomain)
        }
    }

    func testConcurrentReadWriteBootstrapAndDeleteAreSynchronizedWithoutDeadlock() throws {
        let store: HostLayoutStore = self.store
        let hosts = [hostA, hostB, UUID()]
        let snapA = snapshot(host: hosts[0], savedAt: 100, ctx: "root:/a")
        let snapB = snapshot(host: hosts[1], savedAt: 200, ctx: "root:/b")
        let snapC = snapshot(host: hosts[2], savedAt: 300, ctx: "root:/c")
        XCTAssertTrue(store.save(hostID: hosts[0], snapshot: snapA))
        XCTAssertTrue(store.save(hostID: hosts[1], snapshot: snapB))
        XCTAssertTrue(store.save(hostID: hosts[2], snapshot: snapC))

        // Stress all public entrypoints across concurrent worker queues to ensure
        // NSLock protects diskReads and file operations without re-entrant deadlock.
        let group = DispatchGroup()
        let queue = DispatchQueue(label: "host-layout-store-stress", attributes: .concurrent)
        for worker in 0..<6 {
            group.enter()
            queue.async {
                defer { group.leave() }
                for iter in 0..<40 {
                    let target = hosts[(worker + iter) % hosts.count]
                    switch (worker + iter) % 6 {
                    case 0:
                        let snap = [
                            "version": 1,
                            "hostID": target.uuidString.lowercased(),
                            "savedAt": 100 + iter,
                            "workspaces": ["w1": ["savedAt": 100 + iter, "ui": ["ctx": "root:/\(worker)-\(iter)", "contexts": [String: Any]()]] as [String: Any]] as [String: Any],
                        ] as [String: Any]
                        _ = store.save(hostID: target, snapshot: snap)
                    case 1:
                        _ = store.record(hostID: target)
                    case 2:
                        _ = store.fileState(hostID: target)
                    case 3:
                        _ = store.bootstrapJSON(hostID: target)
                    case 4:
                        let bundle = store.bootstrapBundle(hostIDs: hosts)
                        XCTAssertEqual(bundle.states.count, hosts.count)
                        _ = store.bootstrapJSONs(hostIDs: hosts)
                    default:
                        try? store.delete(hostID: target)
                    }
                    _ = store.diskReads
                }
            }
        }
        XCTAssertEqual(group.wait(timeout: .now() + 15), .success, "HostLayoutStore methods must not deadlock under concurrent access")
        XCTAssertGreaterThan(store.diskReads, 0)

        // After stress finishes, saving and reading back succeeds cleanly.
        XCTAssertTrue(store.save(hostID: hostA, snapshot: snapA))
        XCTAssertEqual(value(store.record(hostID: hostA), ["workspaces", "w1", "ui", "ctx"]) as? String, "root:/a")
        let bundle = store.bootstrapBundle(hostIDs: [hostA])
        XCTAssertEqual(bundle.states[hostA], .current)
        XCTAssertNotNil(bundle.layouts[hostA])
    }

    /// Mac checklist V03: every capability the page gates on (web/js/bridge.js
    /// SHELL_CAP) is one this shell announces. A name missing here makes the
    /// page show 「升级到新版本」 instead of the feature (agent.notify: the two
    /// notification switches) on the very build that has it.
    func testTheShellAnnouncesEveryCapabilityThePageGatesOn() throws {
        let repo = URL(fileURLWithPath: #filePath).deletingLastPathComponent().deletingLastPathComponent()
            .deletingLastPathComponent().deletingLastPathComponent()
        let bridge = try String(contentsOf: repo.appendingPathComponent("web/js/bridge.js"), encoding: .utf8)
        let table = try LoomSource.slice(bridge, from: "export const SHELL_CAP = Object.freeze({", to: "});")
        let names = try NSRegularExpression(pattern: #":\s*'([a-z][a-z.]*)'"#)
            .matches(in: table, range: NSRange(table.startIndex..., in: table))
            .compactMap { Range($0.range(at: 1), in: table).map { String(table[$0]) } }
        XCTAssertTrue(names.contains("agent.notify"), "parsed the page's table: \(names)")
        for name in names { XCTAssertTrue(ShellCapability.all.contains(name), "the page gates on \(name), the shell never announces it") }
    }
}

final class LayoutFlushCoordinatorTests: XCTestCase {
    func testAckCompletesEveryJoinedWaiterExactlyOnce() {
        let coordinator = LayoutFlushCoordinator(timeout: 5, queue: DispatchQueue(label: "layout-flush-ack"))
        var results: [Bool] = []
        let first = expectation(description: "first")
        let second = expectation(description: "second")
        let id = coordinator.begin { ok in results.append(ok); first.fulfill() }
        XCTAssertNotNil(id)
        XCTAssertNil(coordinator.begin { ok in results.append(ok); second.fulfill() }, "a second caller joins the active flush")
        XCTAssertTrue(coordinator.ack(id!, ok: true))
        wait(for: [first, second], timeout: 1)
        XCTAssertEqual(results, [true, true])
        XCTAssertFalse(coordinator.ack(id!, ok: true), "a duplicate ack is ignored")
        XCTAssertFalse(coordinator.isActive)
    }

    func testMissingAckTimesOutBoundedAndReturnsFalse() {
        let coordinator = LayoutFlushCoordinator(timeout: 0.05, queue: DispatchQueue(label: "layout-flush-timeout"))
        var result: Bool?
        let done = expectation(description: "timeout")
        let id = coordinator.begin { ok in result = ok; done.fulfill() }
        XCTAssertNotNil(id)
        wait(for: [done], timeout: 1)
        XCTAssertEqual(result, false)
        XCTAssertFalse(coordinator.isActive)
        XCTAssertFalse(coordinator.ack(id!, ok: true), "a late ack after timeout is ignored")
    }
}
