import Foundation
import XCTest
@testable import LoomKit
#if canImport(FoundationNetworking)
import FoundationNetworking
#endif

final class LinkMonitorTests: XCTestCase {
    func testLiveOnHelloUnknownWhenTheControlStreamDrops() {
        var m = LinkMonitor()
        XCTAssertEqual(m.state, .unknown)
        XCTAssertTrue(m.controlUp())
        XCTAssertEqual(m.state, .live)
        XCTAssertFalse(m.controlUp(), "a second hello changes nothing")
        XCTAssertTrue(m.controlDown())
        XCTAssertEqual(m.state, .unknown)
        XCTAssertFalse(m.controlDown())
    }
}

final class NativeBridgeTests: XCTestCase {
    private let alpha = UUID(uuidString: "AAAAAAAA-0000-4000-8000-000000000001")!
    private let beta = UUID(uuidString: "BBBBBBBB-0000-4000-8000-000000000002")!

    func testMessages() {
        let id = alpha.uuidString.lowercased()
        XCTAssertTrue(NativeBridge.connection(.unknown, hostID: alpha).contains(#"({"exhausted":false,"hostID":"\#(id)","max":3,"state":"unknown","type":"connection"})"#),
                      "a connection message always names its host")
        XCTAssertTrue(NativeBridge.connection(.live, hostID: alpha).contains(#""state":"live""#))
        let detail = NativeBridge.connection(.unknown, hostID: alpha, attempt: 2, max: 3, exhausted: false, message: "gateway down")
        XCTAssertTrue(detail.contains(#""attempt":2"#))
        XCTAssertTrue(detail.contains(#""max":3"#))
        XCTAssertTrue(detail.contains(#""exhausted":false"#))
        XCTAssertTrue(detail.contains(#""message":"gateway down""#))
        let stopped = NativeBridge.connection(.unknown, hostID: alpha, attempt: 3, max: 3, exhausted: true, message: "自动重连已停止")
        XCTAssertTrue(stopped.contains(#""exhausted":true"#))
        XCTAssertTrue(NativeBridge.rtt(42, hostID: alpha).contains(#"({"hostID":"\#(id)","ms":42,"type":"rtt"})"#))
        XCTAssertTrue(NativeBridge.rtt(-5, hostID: alpha).contains(#""ms":0"#))
        XCTAssertTrue(NativeBridge.rtt(1, hostID: alpha).contains(#"new CustomEvent("loom:native""#))
        XCTAssertTrue(NativeBridge.windowFocus(true).contains(#"{"type":"windowFocus","key":true}"#))
        XCTAssertTrue(NativeBridge.windowFocus(false).contains(#"{"type":"windowFocus","key":false}"#))

        // S-3/K-10: the bar gets the short direction; the full sentence is the
        // tooltip. K-3 also tells the page whether a 「降级…」 entry applies.
        let mismatch = NativeBridge.loomdMismatch(LoomdMismatchNotice(
            short: "开发机上的 Argo 较新",
            title: "开发机上的 Argo（build 1300）比这台 Argo 自带的（build 1264）新，请把这台 Mac 上的 Argo 升级到新版本",
            isDowngrade: true), hostID: alpha)
        XCTAssertTrue(mismatch.contains(#""type":"loomdMismatch""#), mismatch)
        XCTAssertTrue(mismatch.contains(#""hostID":"\#(id)""#), mismatch)
        XCTAssertTrue(mismatch.contains(#""short":"开发机上的 Argo 较新""#), mismatch)
        XCTAssertTrue(mismatch.contains(#""downgrade":true"#), mismatch)
        XCTAssertTrue(mismatch.contains(#"d.mismatch=m.short"#), mismatch)
        XCTAssertTrue(mismatch.contains(#"d.mismatchDowngrade=!!m.downgrade"#), mismatch)
        XCTAssertTrue(NativeBridge.loomdMismatch(nil, hostID: alpha).contains(#""text":null"#))
        XCTAssertTrue(mismatch.contains(#""replace":false"#), mismatch)
        // IN-05: the same build from another commit enables 「替换…」.
        let replace = NativeBridge.loomdMismatch(LoomdMismatchNotice(
            short: "Argo 来自另一个提交", title: "t", isDowngrade: false, isReplace: true), hostID: alpha)
        XCTAssertTrue(replace.contains(#""replace":true"#) && replace.contains(#""downgrade":false"#), replace)
        XCTAssertTrue(replace.contains(#"d.mismatchReplace=!!m.replace"#), replace)

        let snapshot = NativeBridge.perfSnapshot(
            id: 7, window: CGSize(width: 1512, height: 944), content: CGSize(width: 1512, height: 916),
            webView: CGSize(width: 1440.4, height: 900), scale: 2, screen: CGSize(width: 1512, height: 982),
            key: true, occluded: false)
        XCTAssertTrue(snapshot.contains(#"{"content":{"h":916,"w":1512},"id":7,"key":true,"occluded":false,"scale":2,"screen":{"h":982,"w":1512},"type":"perfSnapshot","webView":{"h":900,"w":1440},"window":{"h":944,"w":1512}}"#), snapshot)
        let diagnosed = NativeBridge.perfSnapshot(
            id: 8, window: .zero, content: .zero, webView: .zero, scale: 1, screen: nil,
            key: false, occluded: true, diagnostics: ["本机偏好 x 解码失败，原值已备份到 x.corrupt"])
        XCTAssertTrue(diagnosed.contains(#""diagnostics":[""#), diagnosed)
        XCTAssertFalse(NativeBridge.perfSnapshot(id: 1, window: .zero, content: .zero, webView: .zero,
                                                 scale: 1, screen: nil, key: false, occluded: true).contains("screen"))
    }

    func testHostsFocusAndSettingsMessages() {
        let rows = [
            NativeHostRow(id: alpha, name: "本机", kind: .local, state: .online),
            NativeHostRow(id: beta, name: "SG 开发机", kind: .remote, state: .offline,
                          message: "gateway down", attempt: 1, max: 3, address: "192.0.2.5:6779"),
        ]
        let hosts = NativeBridge.hosts(rows)
        XCTAssertTrue(hosts.contains(#""state":"online""#))
        XCTAssertTrue(hosts.contains(#""state":"offline""#))
        XCTAssertTrue(hosts.contains(#""attempt":1"#))
        XCTAssertTrue(hosts.contains(#""address":"192.0.2.5:6779""#))
        XCTAssertTrue(hosts.contains(#""kind":"remote""#))
        let focus = NativeBridge.focusHost(beta, ws: "w1")
        XCTAssertTrue(focus.contains(#""type":"focusHost""#))
        XCTAssertTrue(focus.contains(#""hostID":"\#(beta.uuidString.lowercased())""#))
        XCTAssertTrue(focus.contains(#""ws":"w1""#))
        XCTAssertFalse(NativeBridge.focusHost(beta).contains(#""ws""#))
        XCTAssertTrue(NativeBridge.openSettings("hosts").contains(#""section":"hosts""#))
        // A host name is data: it can neither close the script nor split a line.
        let hostile = NativeBridge.hosts([NativeHostRow(id: beta, name: "</script>\u{2028}x", kind: .remote, state: .online)])
        XCTAssertFalse(hostile.contains("</script>"))
        XCTAssertFalse(hostile.contains("\u{2028}"))
    }


    /// The script really runs and dispatches the event (node stands in for the page).
    func testShellStatusScriptCarriesTheOverlayTextOrClearsIt() {
        let shown = NativeBridge.shellStatus("自动重连已停止（3/3）。\n原因", busy: false, retry: true)
        XCTAssertTrue(shown.contains(#""type":"shellStatus""#), shown)
        XCTAssertTrue(shown.contains(#""retry":true"#), shown)
        XCTAssertTrue(shown.contains(#""busy":false"#), shown)
        XCTAssertTrue(shown.contains("自动重连已停止") && shown.contains("。\\n原因"), shown)
        XCTAssertFalse(shown.contains(#""hostID""#), "hostID is omitted when nil:\n\(shown)")
        let cleared = NativeBridge.shellStatus(nil)
        XCTAssertTrue(cleared.contains(#""text":null"#), cleared)
        XCTAssertFalse(cleared.contains(#""hostID""#), cleared)

        let remoteShown = NativeBridge.shellStatus("正在后台升级远程上的 Argo…", busy: true, retry: false, hostID: beta)
        XCTAssertTrue(remoteShown.contains(#""hostID":"\#(beta.uuidString.lowercased())""#), remoteShown)
        XCTAssertTrue(remoteShown.contains(#""busy":true"#), remoteShown)
        let remoteCleared = NativeBridge.shellStatus(nil, hostID: beta)
        XCTAssertTrue(remoteCleared.contains(#""text":null"#), remoteCleared)
        XCTAssertTrue(remoteCleared.contains(#""hostID":"\#(beta.uuidString.lowercased())""#), remoteCleared)
    }

    private func node() throws -> String {
        guard let node = ["/usr/bin/node", "/usr/local/bin/node"].first(where: FileManager.default.isExecutableFile(atPath:))
            ?? (try? Fixture.run("/bin/sh", ["-c", "command -v node"]))?.trimmingCharacters(in: .whitespacesAndNewlines),
            !node.isEmpty else { throw XCTSkip("node not installed") }
        return node
    }

    /// The script really runs and dispatches the event (node stands in for the page).
    func testDetailedConnectionScriptPublishesRecoveryFieldsPerHost() throws {
        let page = """
        var window={addEventListener:function(){},dispatchEvent:function(){}};
        function CustomEvent(t,o){this.type=t;this.detail=o.detail}
        \(NativeBridge.connection(.unknown, hostID: alpha, attempt: 2, max: 3, exhausted: false, message: "gateway down"))
        \(NativeBridge.connection(.live, hostID: beta))
        console.log(JSON.stringify(window.loomNative.links))
        """
        let out = try Fixture.run(try node(), ["-e", page]).trimmingCharacters(in: .whitespacesAndNewlines)
        let data = try XCTUnwrap(try JSONSerialization.jsonObject(with: Data(out.utf8)) as? [String: [String: Any]])
        let a = try XCTUnwrap(data[alpha.uuidString.lowercased()])
        XCTAssertEqual(a["connection"] as? String, "unknown")
        XCTAssertEqual(a["attempt"] as? Int, 2)
        XCTAssertEqual(a["exhausted"] as? Bool, false)
        XCTAssertEqual(a["message"] as? String, "gateway down")
        XCTAssertEqual(try XCTUnwrap(data[beta.uuidString.lowercased()])["connection"] as? String, "live",
                       "one host's link never overwrites another's")
    }

    func testScriptRunsInJavaScript() throws {
        let page = """
        var got=[];var window={addEventListener:function(){},dispatchEvent:function(e){got.push(e.detail)}};
        function CustomEvent(t,o){this.type=t;this.detail=o.detail}
        \(NativeBridge.connection(.unknown, hostID: alpha))
        \(NativeBridge.rtt(17, hostID: alpha))
        \(NativeBridge.rtt(90, hostID: beta))
        \(NativeBridge.connection(.live, hostID: alpha))
        \(NativeBridge.hosts([NativeHostRow(id: beta, name: "B", kind: .remote, state: .deferred)]))
        console.log(JSON.stringify({types:got.map(function(m){return m.type+(m.hostID?":"+m.hostID.slice(0,2):"")}),links:window.loomNative.links,hosts:window.loomNative.hosts}))
        """
        let out = try Fixture.run(try node(), ["-e", page])
        let data = try XCTUnwrap(try JSONSerialization.jsonObject(with: Data(out.utf8)) as? [String: Any])
        XCTAssertEqual(data["types"] as? [String], ["connection:aa", "rtt:aa", "rtt:bb", "connection:aa", "hosts"])
        let links = try XCTUnwrap(data["links"] as? [String: [String: Any]])
        let a = try XCTUnwrap(links[alpha.uuidString.lowercased()])
        XCTAssertEqual(a["connection"] as? String, "live")
        XCTAssertEqual(a["rtt"] as? Int, 17, "a later connection message keeps the host's rtt")
        XCTAssertEqual(try XCTUnwrap(links[beta.uuidString.lowercased()])["rtt"] as? Int, 90)
        let hosts = try XCTUnwrap(data["hosts"] as? [[String: Any]])
        XCTAssertEqual(hosts.first?["state"] as? String, "deferred")
    }
}

final class HealthTests: XCTestCase {
    var server: LocalHTTPFixture?
    var extraServers: [LocalHTTPFixture] = []
    var port = 0
    let token = String(repeating: "a", count: 64)

    override func setUpWithError() throws {
        try XCTSkipIf((try? Fixture.run("/bin/sh", ["-c", "command -v python3"])) == nil, "needs python3")
        port = Ports.pick(excluding: [])
        try Data().write(to: mode)
        let server = try LocalHTTPFixture(port: port, script: """
        import sys
        stage = sys.argv[-2]
        def mark(text):
            with open(stage, "a") as f: f.write(text + "\\n")
        mark("script-entry")
        import http.server, socketserver
        mark("import-http.server")
        import json, time
        mark("import-json-time")
        class H(http.server.BaseHTTPRequestHandler):
            def log_message(self, *a): pass
            def do_GET(self):
                auth = self.headers.get("Authorization") == "Bearer " + sys.argv[2]
                with open(sys.argv[-3], "a") as f:
                    f.write("%s auth=%s\\n" % (self.path, "ok" if auth else "bad"))
                if self.path != "/api/health" or not auth:
                    self.send_response(401); self.end_headers(); return
                m = open(sys.argv[3]).read()
                if m.startswith("redirect:"):
                    self.send_response(302)
                    self.send_header("Location", m[len("redirect:"):])
                    self.send_header("Content-Length", "0")
                    self.end_headers()
                    return
                if m == "slow": time.sleep(2)
                body = json.dumps({"version": "0.2.0", "capabilities": ["health.capabilities", "rg.install"],
                    "vscode": False, "rg": False, "installations": {"vscode": {"state": m or "downloading", "error": "upstream unavailable"}}}).encode()
                self.send_response(200); self.send_header("Content-Length", str(len(body))); self.end_headers(); self.wfile.write(body)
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
        """, arguments: [token, mode.path], secret: token)
        self.server = server
        do { try server.waitReady() }
        catch { server.stop(); throw error }
    }

    lazy var mode: URL = FileManager.default.temporaryDirectory.appendingPathComponent("loomkit-health-\(UUID().uuidString)")

    override func tearDown() {
        for extra in extraServers { extra.stop() }
        extraServers.removeAll()
        server?.stop()
        server = nil
        try? FileManager.default.removeItem(at: mode)
    }

    func testProbeMeasuresRoundTripAndReadsCapabilities() async throws {
        let r = await Health.probe(port: port, token: token)
        if r == nil {
            let before = server?.evidence() ?? "fixture missing"
            let direct = await LocalHTTPFixture.httpDiagnostic(port: port, path: "/api/health", token: token)
            XCTFail("Health.probe returned nil. \(direct)\nFixture before diagnostic:\n\(before)\nFixture after diagnostic:\n\(server?.evidence() ?? "fixture missing")")
        }
        XCTAssertEqual(r?.info.version, "0.2.0")
        XCTAssertTrue(r?.info.has("rg.install") ?? false)
        XCTAssertFalse(r?.info.has("nope") ?? true)
        XCTAssertLessThan(r?.ms ?? 9999, 2000)
        let wrong = await Health.probe(port: port, token: String(repeating: "b", count: 64))
        XCTAssertNil(wrong, "401 is not healthy")
    }

    func testProbeTimesOut() async throws {
        try Data("slow".utf8).write(to: mode)
        let started = Date()
        let r = await Health.probe(port: port, token: token, timeout: 0.5)
        XCTAssertNil(r)
        XCTAssertLessThan(Date().timeIntervalSince(started), 1.8)
    }

    func testAFailedProbeSaysWhy() async throws {
        let refused = await Health.probeResult(port: port, token: String(repeating: "b", count: 64))
        guard case .failure(let f401) = refused else { return XCTFail("401 is not healthy") }
        XCTAssertTrue(f401.reason.contains("401"), f401.reason)
        XCTAssertTrue(f401.reason.contains("访问口令"), "a refused token is the one failure the user can act on: \(f401.reason)")

        try Data("slow".utf8).write(to: mode)
        let slow = await Health.probeResult(port: port, token: token, timeout: 0.5)
        guard case .failure(let stalled) = slow else { return XCTFail("a stalled reply is not healthy") }
        XCTAssertTrue(stalled.reason.contains("秒内没有回应"), stalled.reason)

        let nobody = await Health.probeResult(port: Ports.pick(excluding: [port]), token: token, timeout: 1)
        guard case .failure(let down) = nobody else { return XCTFail("nothing listens there") }
        XCTAssertFalse(down.reason.isEmpty)
        XCTAssertNotEqual(down.reason, f401.reason)
    }

    func testWaitKeepsTheAttemptCountAndTheLastReason() async throws {
        let started = Date()
        let waited = await Health.waitDetailed(port: port, token: String(repeating: "b", count: 64), timeout: 1)
        XCTAssertNil(waited.info)
        XCTAssertGreaterThanOrEqual(waited.attempts, 2, "it keeps polling until the deadline")
        XCTAssertTrue(waited.lastFailure?.contains("401") ?? false, waited.lastFailure ?? "nil")
        XCTAssertLessThan(Date().timeIntervalSince(started), 2.5)
        let ok = await Health.waitDetailed(port: port, token: token, timeout: 3)
        XCTAssertNotNil(ok.info)
        XCTAssertEqual(ok.attempts, 1)
        XCTAssertNil(ok.lastFailure)
    }

    func testWorkspaceReadinessDoesNotWaitForOptionalDependencies() async throws {
        for state in ["downloading", "installing", "failed"] {
            try Data(state.utf8).write(to: mode)
            let started = Date()
            let ready = await Health.wait(port: port, token: token, timeout: 1)
            XCTAssertNotNil(ready, "HTTP readiness must open the workspace even when installation is \(state)")
            XCTAssertEqual(ready?.vscode, false)
            XCTAssertEqual(ready?.rg, false)
            XCTAssertLessThan(Date().timeIntervalSince(started), 1.8)
        }
    }

    func testProbeRefusesRedirectsWithoutLeakingTokenToTarget() async throws {
        XCTAssertFalse(Health.session.configuration.httpShouldSetCookies)
        let targetPort = Ports.pick(excluding: [port])
        let target = try await MainActor.run {
            try LocalHTTPFixture(port: targetPort, script: """
            import http.server, signal, socketserver, sys
            if hasattr(signal, "pthread_sigmask"):
                signal.pthread_sigmask(signal.SIG_UNBLOCK, {signal.SIGTERM, signal.SIGINT})
            class H(http.server.BaseHTTPRequestHandler):
                def log_message(self, *a): pass
                def do_GET(self):
                    with open(sys.argv[-3], "a") as f:
                        f.write("HIT %s auth=%s\\n" % (self.path, self.headers.get("Authorization") or ""))
                    body = b'{"version":"9.9.9"}'
                    self.send_response(200); self.send_header("Content-Length", str(len(body))); self.end_headers(); self.wfile.write(body)
            class Server(http.server.ThreadingHTTPServer):
                def server_bind(self):
                    socketserver.TCPServer.server_bind(self)
                    self.server_name = self.server_address[0]
                    self.server_port = self.server_address[1]
            server = Server(("127.0.0.1", int(sys.argv[1])), H)
            open(sys.argv[-1], "w").write("ready")
            server.serve_forever()
            """, arguments: [], secret: token)
        }
        extraServers.append(target)
        try target.waitReady()

        try Data("redirect:http://127.0.0.1:\(targetPort)/redirect-secret-probe".utf8).write(to: mode)
        let result = await Health.probeResult(port: port, token: token, timeout: 2)
        guard case .failure(let failure) = result else {
            return XCTFail("302 redirect must be refused, not followed")
        }
        XCTAssertEqual(failure.reason, "HTTP 302")
        XCTAssertFalse(target.evidence().contains("HIT /redirect-secret-probe"),
                       "redirect target must receive zero redirected requests:\n\(target.evidence())")
        XCTAssertFalse(target.evidence().contains("<redacted-token>"),
                       "Bearer token must never leak to redirect target:\n\(target.evidence())")
    }
}

enum Fixture {
    static func run(_ path: String, _ args: [String]) throws -> String {
        let p = Process()
        p.executableURL = URL(fileURLWithPath: path)
        p.arguments = args
        let out = Pipe()
        p.standardOutput = out
        try p.run()
        let data = out.fileHandleForReading.readDataToEndOfFile()
        p.waitUntilExit()
        guard p.terminationStatus == 0 else { throw LoomError.message("\(path) failed") }
        return String(decoding: data, as: UTF8.self)
    }
}

/// Owned Python HTTP fixture with a real listener-ready handshake, bounded
/// request/lifecycle evidence, and redaction of the test token.
final class LocalHTTPFixture {
    enum StartError: LocalizedError {
        case notReady(String)
        var errorDescription: String? {
            switch self { case .notReady(let text): return "local HTTP fixture not ready: \(text)" }
        }
    }

    let port: Int
    let process: Process
    private let root: URL
    private let marker: URL
    private let requestLog: URL
    private let stageLog: URL
    private let serverLog: URL
    private let secret: String
    private let logHandle: FileHandle
    private var stopped = false

    init(port: Int, script: String, arguments: [String], secret: String) throws {
        self.port = port
        self.secret = secret
        let root = FileManager.default.temporaryDirectory
            .appendingPathComponent("loomkit-http-\(UUID().uuidString)", isDirectory: true)
        try FileManager.default.createDirectory(at: root, withIntermediateDirectories: true)
        self.root = root
        marker = root.appendingPathComponent("ready")
        requestLog = root.appendingPathComponent("requests")
        stageLog = root.appendingPathComponent("stages")
        serverLog = root.appendingPathComponent("server.log")
        guard FileManager.default.createFile(atPath: serverLog.path, contents: nil) else {
            throw StartError.notReady("could not create \(serverLog.path)")
        }
        logHandle = try FileHandle(forWritingTo: serverLog)

        let p = Process()
        p.executableURL = URL(fileURLWithPath: "/usr/bin/env")
        p.arguments = ["python3", "-u", "-c", script, String(port)] + arguments
            + [requestLog.path, stageLog.path, marker.path]
        p.standardOutput = logHandle
        p.standardError = logHandle
        try p.run()
        process = p
    }

    func waitReady(timeout: TimeInterval = 5) throws {
        let deadline = Date().addingTimeInterval(timeout)
        while Date() < deadline {
            if FileManager.default.fileExists(atPath: marker.path) { return }
            if !process.isRunning {
                throw StartError.notReady("process exited with \(process.terminationStatus)\n\(evidence())")
            }
            usleep(20_000)
        }
        throw StartError.notReady("no ready marker within \(timeout)s\n\(evidence())")
    }

    func evidence() -> String {
        let state = process.isRunning
            ? "process=running"
            : "process=exited status=\(process.terminationStatus)"
        let requests = text(requestLog)
        let stages = text(stageLog)
        let log = text(serverLog)
        return [
            "port=\(port)", state,
            "requests=\(requests.isEmpty ? "<none>" : "\n\(requests)")",
            "stages=\(stages.isEmpty ? "<none>" : "\n\(stages)")",
            "server log=\(log.isEmpty ? "<empty>" : "\n\(log)")",
        ].joined(separator: "\n")
    }

    func stop() {
        guard !stopped else { return }
        stopped = true
        if process.isRunning {
            process.terminate()
            process.waitUntilExit()
        }
        try? logHandle.close()
        try? FileManager.default.removeItem(at: root)
    }

    /// Runs the same production session once after a failure so the next CI
    /// log distinguishes an HTTP/status failure from a URLSession/network
    /// failure. The token is never printed.
    static func httpDiagnostic(port: Int, path: String, token: String) async -> String {
        guard let url = URL(string: "http://127.0.0.1:\(port)\(path)") else {
            return "direct URLSession skipped: invalid URL"
        }
        var request = URLRequest(url: url, cachePolicy: .reloadIgnoringLocalCacheData,
                                 timeoutInterval: 1)
        request.setValue("Bearer \(token)", forHTTPHeaderField: "Authorization")
        do {
            let (data, response) = try await Health.session.data(for: request)
            let status = (response as? HTTPURLResponse)?.statusCode ?? -1
            return "direct URLSession status=\(status) bytes=\(data.count)"
        } catch {
            let error = error as NSError
            return "direct URLSession error domain=\(error.domain) code=\(error.code): \(error.localizedDescription)"
        }
    }

    private func text(_ url: URL, limit: Int = 8192) -> String {
        guard let data = try? Data(contentsOf: url), !data.isEmpty else { return "" }
        let raw = String(decoding: data.prefix(limit), as: UTF8.self)
        return raw.replacingOccurrences(of: secret, with: "<redacted-token>")
    }
}
