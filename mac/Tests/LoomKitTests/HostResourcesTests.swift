import Foundation
import XCTest
@testable import LoomKit

final class HostResourcesTests: XCTestCase {
    private func host(_ name: String, id: UUID) -> LoomHost {
        var host = LoomHost(name: name, address: "192.0.2.1", gatewayPort: 6779,
                            fingerprint: Base64URL.encode(Data(repeating: 1, count: 32)),
                            deviceID: "device-1")
        host.id = id
        return host
    }

    func testDecodesTheDaemonPayloadIncludingTheSharedProcessIndex() throws {
        let json = #"""
        {"host":"devbox","at":"2026-10-31T10:31:28.361470511Z",
         "load":{"one":17.12,"five":14.72,"fifteen":9.73,"cpus":64},
         "memory":{"totalBytes":270190366720,"usedBytes":24796250112,"availableBytes":245394116608,"usedPercent":9.2},
         "disk":{"path":"/","totalBytes":1082116702208,"usedBytes":366681415680,"availableBytes":671353454592,"usedPercent":35.3},
         "processes":[{"name":"argo","pid":100,"rssBytes":18096128,"processCount":1,"running":true},
                      {"name":"ptyd","pid":0,"rssBytes":0,"processCount":0,"running":false},
                      {"name":"vscode","pid":300,"rssBytes":500000000,"processCount":5,"running":true}],
         "index":{"sharedProcess":true,"rssBytes":null,"roots":2,"files":12,"symbols":345,
                  "estimatedBytes":34567,"estimate":"索引运行在 Argo 进程内，/proc 无法单列它的真实 RSS。"}}
        """#
        let s = try JSONDecoder().decode(HostResourceSnapshot.self, from: Data(json.utf8))
        XCTAssertEqual(s.host, "devbox")
        XCTAssertEqual(s.load?.one, 17.12)
        XCTAssertEqual(s.load?.cpus, 64)
        XCTAssertEqual(s.memory?.usedPercent, 9.2)
        XCTAssertEqual(s.disk?.path, "/")
        XCTAssertEqual(s.processes?.count, 3)
        XCTAssertEqual(s.processes?[2].processCount, 5)
        XCTAssertEqual(s.processes?[1].running, false)
        XCTAssertEqual(s.index?.sharedProcess, true)
        XCTAssertNil(s.index?.rssBytes, "the index shares Argo's process; it has no isolated RSS")
        XCTAssertEqual(s.index?.roots, 2)
        XCTAssertEqual(s.index?.files, 12)
        XCTAssertEqual(s.index?.symbols, 345)
        XCTAssertEqual(s.index?.estimatedBytes, 34567)
        XCTAssertTrue(s.index?.estimate?.contains("Argo") ?? false)
    }

    func testEntriesFollowSavedHostOrderAndKeepFailedReadsConnected() {
        let a = UUID(), b = UUID(), c = UUID()
        let hosts = [host("主开发机", id: a), host("SP 看板机", id: b), host("SG 开发机", id: c)]
        let snap = HostResourceSnapshot(host: "sg", load: .init(one: 1.5))
        let entries = HostResourcesPayload.entries(
            hosts: hosts,
            connected: [c, a], // B has no open window
            snapshots: [c: snap], // A's read failed
            current: c)
        XCTAssertEqual(entries.map(\.name), ["主开发机", "SG 开发机"], "saved order, only connected hosts")
        XCTAssertEqual(entries.map(\.current), [false, true])
        XCTAssertTrue(entries[0].connected)
        XCTAssertNil(entries[0].resources, "a failed read is connected but unknown")
        XCTAssertEqual(entries[1].resources?.load?.one, 1.5)
        XCTAssertEqual(Set(entries.map(\.connected)), [true])
    }

    func testResourceHostIDsMatchTheDirectoryAndWebRoutingFixture() throws {
        let url = URL(fileURLWithPath: #filePath).deletingLastPathComponent().appendingPathComponent("Fixtures/host-resource-routing.json")
        let fixture = try XCTUnwrap(JSONSerialization.jsonObject(with: Data(contentsOf: url)) as? [String: Any])
        let localID = try XCTUnwrap(UUID(uuidString: try XCTUnwrap(fixture["pageHostID"] as? String)))
        let remoteID = try XCTUnwrap(UUID(uuidString: try XCTUnwrap(fixture["remoteHostID"] as? String)))
        var local = LoomHost.local(); local.id = localID
        let remote = host("开发机", id: remoteID)
        let entries = HostResourcesPayload.entries(hosts: [local, remote], connected: [localID, remoteID], snapshots: [:], current: localID)
        let actual = try JSONSerialization.jsonObject(with: JSONEncoder().encode(entries))
        XCTAssertEqual(try JSONSerialization.data(withJSONObject: actual, options: .sortedKeys),
                       try JSONSerialization.data(withJSONObject: try XCTUnwrap(fixture["resources"]), options: .sortedKeys))
        let directoryIDs = [localID, remoteID].map {
            NativeHostRow(id: $0, name: "", kind: .local, state: .online).json["id"] as? String
        }
        XCTAssertEqual(entries.map(\.id), directoryIDs.compactMap { $0 }, "resource choices must resolve in the actual native host directory")
    }

    func testNativeBridgeCarriesTheOrderedRows() throws {
        let a = UUID()
        let entry = HostResourceEntry(id: a.uuidString, name: "主开发机", current: true,
                                      connected: true, resources: HostResourceSnapshot(host: "devbox"))
        let script = NativeBridge.hostResources([entry])
        XCTAssertTrue(script.contains("\"type\":\"hostResources\""), script)
        XCTAssertTrue(script.contains("\"name\":\"主开发机\""), script)
        XCTAssertTrue(script.contains("\"current\":true"), script)
        XCTAssertTrue(script.contains("\"local\":null"), "a missing local sample is explicit null: \(script)")
        XCTAssertTrue(script.contains("n.hostResources=m.hosts"), script)
        XCTAssertTrue(script.contains("n.localResources=m.local"), script)
        XCTAssertTrue(script.contains("loom:native"), script)
    }

    /// The page shows 「负载 26/64」 from the pushed rows; the shell must not
    /// drop the core count while it re-encodes each host's snapshot (OR-027).
    func testNativeBridgeKeepsTheLoadCoreCount() throws {
        let entry = HostResourceEntry(id: UUID().uuidString, name: "主开发机", current: true, connected: true,
                                      resources: HostResourceSnapshot(host: "devbox", load: .init(one: 26, cpus: 64)))
        let script = NativeBridge.hostResources([entry])
        XCTAssertTrue(script.contains("\"cpus\":64"), script)
    }

    func testNativeBridgeCarriesTheLocalSample() throws {
        let local = LocalResourceSnapshot(
            cpu: .init(percent: 12.5),
            memory: .init(totalBytes: 16_000, availableBytes: 10_000, usedBytes: 6_000, usedPercent: 37.5),
            argo: .init(pid: 4242, cpuPercent: 2.5, rssBytes: 123_456))
        let script = NativeBridge.hostResources([], local: local)
        XCTAssertTrue(script.contains("\"local\":{"), script)
        XCTAssertTrue(script.contains("\"percent\":12.5"), script)
        XCTAssertTrue(script.contains("\"usedBytes\":6000"), script)
        XCTAssertTrue(script.contains("\"rssBytes\":123456"), script)
        XCTAssertTrue(script.contains("n.localResources=m.local"), script)
    }
}

/// The Mac shell reads each host through its own tunnel port and Bearer
/// token; this checks the request and the decode against a local stand-in.
final class HostResourceFetchTests: XCTestCase {
    var server: LocalHTTPFixture?
    var port = 0
    let token = String(repeating: "a", count: 64)
    let body = #"""
    {"host":"devbox","load":{"one":1.5,"five":1.0,"fifteen":0.5},
     "memory":{"totalBytes":1024,"usedBytes":512,"availableBytes":512,"usedPercent":50},
     "disk":{"path":"/","totalBytes":2048,"usedBytes":1024,"availableBytes":1024,"usedPercent":50},
     "processes":[{"name":"argo","pid":1,"rssBytes":1024,"processCount":1,"running":true}],
     "index":{"sharedProcess":true,"rssBytes":null,"roots":1,"files":2,"symbols":3,
              "estimatedBytes":400,"estimate":"index shares Argo's process"}}
    """#

    override func setUpWithError() throws {
        try XCTSkipIf((try? Fixture.run("/bin/sh", ["-c", "command -v python3"])) == nil, "needs python3")
        port = Ports.pick(excluding: [])
        let server = try LocalHTTPFixture(port: port, script: """
        import sys
        stage = sys.argv[-2]
        def mark(text):
            with open(stage, "a") as f: f.write(text + "\\n")
        mark("script-entry")
        import http.server, socketserver
        mark("import-http.server")
        import json
        mark("import-json")
        body = sys.argv[3].encode()
        class H(http.server.BaseHTTPRequestHandler):
            def log_message(self, *a): pass
            def do_GET(self):
                auth = self.headers.get("Authorization") == "Bearer " + sys.argv[2]
                with open(sys.argv[-3], "a") as f:
                    f.write("%s auth=%s\\n" % (self.path, "ok" if auth else "bad"))
                metrics = self.path.startswith("/api/host/metrics") or self.path.startswith("/api/host/processes")
                ok = (self.path == "/api/host/resources" or metrics) and auth
                if not ok:
                    self.send_response(401); self.end_headers(); return
                out = json.dumps({"host": "devbox", "path": self.path, "futureField": 7}).encode() if metrics else body
                self.send_response(200); self.send_header("Content-Length", str(len(out))); self.end_headers(); self.wfile.write(out)
        class Server(http.server.ThreadingHTTPServer):
            def server_bind(self):
                socketserver.TCPServer.server_bind(self)
                self.server_name = self.server_address[0]
                self.server_port = self.server_address[1]
        mark("class-defined")
        mark("before-bind")
        server = Server(("127.0.0.1", int(sys.argv[1])), H)
        mark("bound")
        open(sys.argv[-1], "w").write("ready")
        mark("serving")
        server.serve_forever()
        """, arguments: [token, body], secret: token)
        self.server = server
        do { try server.waitReady() }
        catch { server.stop(); throw error }
    }

    override func tearDown() {
        server?.stop()
        server = nil
    }

    func testFetchesOneHostWithItsOwnToken() async throws {
        let got = await HostResourceSnapshot.fetch(port: port, token: token)
        if got == nil {
            let before = server?.evidence() ?? "fixture missing"
            let direct = await LocalHTTPFixture.httpDiagnostic(
                port: port, path: "/api/host/resources", token: token)
            XCTFail("HostResourceSnapshot.fetch returned nil. \(direct)\nFixture before diagnostic:\n\(before)\nFixture after diagnostic:\n\(server?.evidence() ?? "fixture missing")")
        }
        let s = try XCTUnwrap(got)
        XCTAssertEqual(s.host, "devbox")
        XCTAssertEqual(s.load?.one, 1.5)
        XCTAssertEqual(s.index?.roots, 1)
        XCTAssertNil(s.index?.rssBytes)
        let wrong = await HostResourceSnapshot.fetch(port: port, token: String(repeating: "b", count: 64))
        XCTAssertNil(wrong, "401 is not a resource reading")
    }

    func testFetchesMetricsWithSinceAndKeepsTheBodyAsIs() async throws {
        let first = await HostMetrics.fetch(port: port, token: token, since: 0)
        let all = try XCTUnwrap(first)
        let a = try XCTUnwrap(JSONSerialization.jsonObject(with: all) as? [String: Any])
        XCTAssertEqual(a["path"] as? String, "/api/host/metrics", "no since: the whole history")
        XCTAssertEqual(a["futureField"] as? Int, 7)
        let later = await HostMetrics.fetch(port: port, token: token, since: 1762387200000)
        let tail = try XCTUnwrap(later)
        let b = try XCTUnwrap(JSONSerialization.jsonObject(with: tail) as? [String: Any])
        XCTAssertEqual(b["path"] as? String, "/api/host/metrics?since=1762387200000")
        let buckets = await HostMetrics.fetch(port: port, token: token, since: 1762387200000, step: 300)
        let c = try XCTUnwrap(JSONSerialization.jsonObject(with: try XCTUnwrap(buckets)) as? [String: Any])
        XCTAssertEqual(c["path"] as? String, "/api/host/metrics?since=1762387200000&step=300", "FT25-01 long ranges reach other hosts too")
        let wrong = await HostMetrics.fetch(port: port, token: String(repeating: "b", count: 64), since: 0)
        XCTAssertNil(wrong, "401 is not a reading")
        let procs = await HostMetrics.fetch(port: port, token: token, what: "processes", since: 5)
        let p = try XCTUnwrap(JSONSerialization.jsonObject(with: try XCTUnwrap(procs)) as? [String: Any])
        XCTAssertEqual(p["path"] as? String, "/api/host/processes", "since belongs to metrics only")
        // /api/host/resources is a real route the fixture answers: only the
        // list keeps the relay from reading it.
        let other = await HostMetrics.fetch(port: port, token: token, what: "resources", since: 0)
        XCTAssertNil(other, "anything outside the list is never requested")
        XCTAssertEqual(HostMetrics.paths.keys.sorted(), ["metrics", "processes", "tps"])
    }
}

/// U164 / D71: the CPU reading in the aggregated rows and the relay of
/// another host's machine metrics to the page.
final class HostMetricsBridgeTests: XCTestCase {

    func testEveryDiskSurvivesTheShellsDecodeAndReencode() throws {
        let json = #"{"disk":{"path":"/srv/data","usedPercent":99.9,"users":["2 个仓库"],"low":true},"disks":[{"path":"/srv/data","usedPercent":99.9,"users":["2 个仓库"],"low":true},{"path":"/","usedPercent":73,"users":["状态目录"]}],"diskProblems":["仓库 /gone：no such file"]}"#
        let s = try JSONDecoder().decode(HostResourceSnapshot.self, from: Data(json.utf8))
        let again = try XCTUnwrap(JSONSerialization.jsonObject(with: JSONEncoder().encode(s)) as? [String: Any])
        let disks = try XCTUnwrap(again["disks"] as? [[String: Any]])
        XCTAssertEqual(disks.map { $0["path"] as? String }, ["/srv/data", "/"])
        XCTAssertEqual(disks[0]["users"] as? [String], ["2 个仓库"])
        XCTAssertEqual(disks[0]["low"] as? Bool, true)
        XCTAssertEqual((again["disk"] as? [String: Any])?["low"] as? Bool, true)
        XCTAssertEqual(again["diskProblems"] as? [String], ["仓库 /gone：no such file"])
    }

    func testLevelsSurviveTheShellsDecodeAndReencode() throws {
        let json = #"{"host":"devbox","levels":{"cpu":{"warn":75,"bad":90},"mem":{"warn":50,"bad":95},"disk":{"warn":85,"bad":95},"maxLoad":0.7,"error":"tasks.maxMem 无效"}}"#
        let s = try JSONDecoder().decode(HostResourceSnapshot.self, from: Data(json.utf8))
        let again = try XCTUnwrap(JSONSerialization.jsonObject(with: JSONEncoder().encode(s)) as? [String: Any])
        let levels = try XCTUnwrap(again["levels"] as? [String: Any])
        XCTAssertEqual((levels["mem"] as? [String: Any])?["warn"] as? Double, 50, "the 偏高 line reaches the page of every host")
        XCTAssertEqual((levels["cpu"] as? [String: Any])?["bad"] as? Double, 90)
        XCTAssertEqual(levels["maxLoad"] as? Double, 0.7)
        XCTAssertEqual(levels["error"] as? String, "tasks.maxMem 无效")
    }

    func testTheLocalHostIsListedWithoutASnapshot() throws {
        var remote = LoomHost(name: "主开发机", address: "192.0.2.1", gatewayPort: 6779,
                              fingerprint: Base64URL.encode(Data(repeating: 1, count: 32)), deviceID: "device-1")
        remote.id = UUID()
        let local = LoomHost.local()
        let snap = HostResourceSnapshot(host: "x", cpu: .init(percent: 5))
        let entries = HostResourcesPayload.entries(hosts: [local, remote], connected: [local.id, remote.id],
                                                   snapshots: [local.id: snap, remote.id: snap], current: remote.id)
        XCTAssertEqual(entries.map(\.local), [true, false])
        XCTAssertNil(entries[0].resources, "the Mac's numbers are the local sample, never a /proc-style row")
        XCTAssertEqual(entries[1].resources?.cpu?.percent, 5)
        let json = try XCTUnwrap(JSONSerialization.jsonObject(with: JSONEncoder().encode(entries)) as? [[String: Any]])
        XCTAssertEqual(json.map { $0["local"] as? Bool }, [true, false], "the page sees which row is the Mac")
    }

    func testCPUAndCoresSurviveTheShellsDecodeAndReencode() throws {
        // The shell decodes each host's snapshot and encodes it again for the
        // page; a field the struct lacks would silently vanish there.
        let json = #"{"host":"devbox","load":{"one":26,"five":20,"fifteen":18,"cpus":64},"cpu":{"percent":23.4,"iowait":1.2,"spanSec":30}}"#
        let s = try JSONDecoder().decode(HostResourceSnapshot.self, from: Data(json.utf8))
        XCTAssertEqual(s.load?.cpus, 64)
        XCTAssertEqual(s.cpu?.percent, 23.4)
        let again = try XCTUnwrap(JSONSerialization.jsonObject(with: JSONEncoder().encode(s)) as? [String: Any])
        let cpu = try XCTUnwrap(again["cpu"] as? [String: Any])
        XCTAssertEqual(cpu["percent"] as? Double, 23.4)
        XCTAssertEqual(cpu["iowait"] as? Double, 1.2)
        XCTAssertEqual((again["load"] as? [String: Any])?["cpus"] as? Int, 64)
        // A Darwin loomd has no I/O wait; an older one no cpu at all.
        let darwin = try JSONDecoder().decode(HostResourceSnapshot.self, from: Data(#"{"cpu":{"percent":5,"iowait":null,"spanSec":30}}"#.utf8))
        XCTAssertNil(darwin.cpu?.iowait)
        XCTAssertNil(try JSONDecoder().decode(HostResourceSnapshot.self, from: Data("{}".utf8)).cpu)
    }

    /// The JSON argument of a NativeBridge script.
    private func message(_ script: String) throws -> [String: Any] {
        let start = try XCTUnwrap(script.range(of: "})(", options: .backwards))
        let end = try XCTUnwrap(script.range(of: ");", options: .backwards))
        let arg = String(script[start.upperBound..<end.lowerBound])
        return try XCTUnwrap(JSONSerialization.jsonObject(with: Data(arg.utf8)) as? [String: Any])
    }

    func testHostMetricsBridgePassesLoomdsObjectThroughUnchanged() throws {
        let body = #"{"host":"sg</script>","cpus":64,"current":{"cpu":12.5,"later":"x y"},"history":[],"futureField":7}"#
        let script = NativeBridge.hostMetrics(host: "B6F4E1D2-0000-4000-8000-000000000001", json: Data(body.utf8))
        XCTAssertFalse(script.contains("</script>"), "markup cannot close the script it is embedded in")
        let m = try message(script)
        XCTAssertEqual(m["type"] as? String, "hostMetrics")
        XCTAssertEqual(m["what"] as? String, "metrics")
        XCTAssertEqual(m["host"] as? String, "B6F4E1D2-0000-4000-8000-000000000001")
        XCTAssertTrue(m["error"] is NSNull)
        let metrics = try XCTUnwrap(m["metrics"] as? [String: Any])
        XCTAssertEqual(metrics["host"] as? String, "sg</script>")
        XCTAssertEqual(metrics["futureField"] as? Int, 7, "fields the shell does not know reach the page")
        XCTAssertEqual((metrics["current"] as? [String: Any])?["cpu"] as? Double, 12.5)
    }

    // BG46-01: another host's processes and metrics reach this page as
    // numbers only: no workspace, project, task, Agent or terminal names, no
    // paths or host names. Timestamps and the fixed enums the page needs stay.
    func testAnotherHostsReadCarriesNumbersOnly() throws {
        let body = #"""
        {"host":"devbox","at":"2026-11-06T02:00:00Z","spanSec":5,"cpus":64,"unsupported":["browser","Agent 标题"],
         "total":{"id":"total","name":"合计","cpu":101,"rss":1024,"processes":12},
         "workspaces":[{"id":"ws1","name":"前端","project":"2026-11-06","cpu":90,"rss":512,"processes":4,
           "items":[{"kind":"agent","id":"t2","name":"Claude 修 bug","cpu":80,"rss":400,"processes":2},
                    {"kind":"<script>","name":"x","cpu":null,"rss":1,"processes":1}]}],
         "current":{"at":"2026-11-06T02:00:05Z","cpu":23.4,"top":[{"name":"loom/fix-xxx · go test","cpu":41}]},
         "disks":[{"path":"/srv/data","users":["2 个仓库"],"low":true,"usedPercent":99.9}],
         "levels":{"cpu":{"warn":75,"bad":90},"error":"/home/u/.config/loom/config.json 坏了"}}
        """#
        let other = try XCTUnwrap(HostMetrics.relayBody(Data(body.utf8), own: false))
        let text = String(decoding: other, as: UTF8.self)
        // "2026-11-06" looks like a timestamp but sits under `project`.
        for leak in ["devbox", "前端", "2026-11-06\"", "Claude", "修 bug", "fix-xxx", "/srv/data", "2 个仓库", "合计", "ws1", "t2", "config.json", "<script>", "Agent 标题"] {
            XCTAssertFalse(text.contains(leak), "\(leak) leaked: \(text)")
        }
        let o = try XCTUnwrap(JSONSerialization.jsonObject(with: other) as? [String: Any])
        XCTAssertEqual(o["at"] as? String, "2026-11-06T02:00:00Z")
        XCTAssertEqual(o["unsupported"] as? [String], ["browser"], "only the known field names")
        let ws = try XCTUnwrap((o["workspaces"] as? [[String: Any]])?.first)
        XCTAssertEqual(ws["cpu"] as? Double, 90)
        XCTAssertEqual(ws["processes"] as? Int, 4)
        let items = try XCTUnwrap(ws["items"] as? [[String: Any]])
        XCTAssertEqual(items.map { $0["kind"] as? String }, ["agent", nil], "kind only from the fixed set")
        XCTAssertTrue(items[1]["cpu"] is NSNull, "null stays null")
        XCTAssertEqual(((o["disks"] as? [[String: Any]])?.first?["low"]) as? Bool, true)
        XCTAssertEqual((((o["current"] as? [String: Any])?["top"] as? [[String: Any]])?.first?["cpu"]) as? Int, 41)
        XCTAssertEqual(((o["levels"] as? [String: Any])?["cpu"] as? [String: Any])?["warn"] as? Int, 75)

        // This window's own host: unchanged.
        let own = try XCTUnwrap(HostMetrics.relayBody(Data(body.utf8), own: true))
        XCTAssertEqual(try JSONSerialization.jsonObject(with: own) as? NSDictionary, try JSONSerialization.jsonObject(with: Data(body.utf8)) as? NSDictionary)
        XCTAssertNil(HostMetrics.relayBody(Data("[1]".utf8), own: false), "a non-object is never embedded")
        XCTAssertNil(HostMetrics.relayBody(nil, own: true))
    }

    func testHostMetricsBridgeNeverEmbedsANonObject() throws {
        for bad in ["[1,2]", "\"text\"", "not json", ""] {
            let m = try message(NativeBridge.hostMetrics(host: "h", json: Data(bad.utf8)))
            XCTAssertTrue(m["metrics"] is NSNull, bad)
            XCTAssertEqual(m["error"] as? String, "这台主机没有返回机器数据")
        }
        let success = try message(NativeBridge.hostMetrics(host: "h", what: "processes", requestID: "second", json: Data("{}".utf8)))
        XCTAssertEqual(success["requestID"] as? String, "second")
        XCTAssertEqual(success["what"] as? String, "processes")
        let missing = try message(NativeBridge.hostMetrics(host: "h", requestID: "first", json: nil, error: "这台主机没有连接"))
        XCTAssertEqual(missing["error"] as? String, "这台主机没有连接")
        XCTAssertEqual(missing["requestID"] as? String, "first")
    }

    func testTheWindowRelaysMetricsOnlyThroughThatHostsOwnTunnel() throws {
        let text = try LoomSource.read("LoomWindow.swift")
        let relay = try LoomSource.slice(text, from: "case \"hostMetrics\":", to: "case \"showConnections\":")
        XCTAssertTrue(relay.contains("HostSessionCenter.shared.all.first(where: { $0.hostID == uuid })?.metricsRequest"),
                      "the token and port come from the asked host's own session, the local runtime included (U165)")
        let session = try LoomSource.read("HostSession.swift")
        let request = try LoomSource.slice(session, from: "var metricsRequest:", to: "var resourceRequest:")
        XCTAssertTrue(request.contains("core.state == .online"), "only an online session is asked")
        XCTAssertFalse(request.contains("kind == .remote"), "the Mac's own argo is a monitor host too")
        XCTAssertTrue(relay.contains("HostMetrics.fetch(port: request.port, token: request.token, what: what, since: since, step: step)"))
        XCTAssertTrue(relay.contains("HostMetrics.relayBody(data, own: uuid == self.focusedHost)"), "BG46-01: numbers only unless it is the host currently shown in the shared window")
        XCTAssertTrue(relay.contains("evaluate(NativeBridge.hostMetrics(host: id, what: what, requestID: requestID, json: body))"))
        XCTAssertTrue(relay.contains("evaluate(NativeBridge.hostMetrics(host: id, what: what, requestID: requestID, json: nil, error:"), "an unknown host is answered, so the page does not wait for its timeout")
        XCTAssertTrue(relay.contains("guard HostMetrics.paths[what] != nil"), "only listed reads are relayed")
        XCTAssertFalse(relay.contains("Timer"), "the page owns the cadence; the shell never polls")
    }
}
