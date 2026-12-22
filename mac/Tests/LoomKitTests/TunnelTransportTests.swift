#if canImport(Network)
import Foundation
import Network
import XCTest
@testable import LoomKit

/// Mac-only checks for the transport options and for what a rebuilt control
/// stream does to the data streams that existed at the drop. Linux has no
/// Network.framework, so this class is compiled only where it can run.
final class TunnelTransportTests: XCTestCase {
    // MARK: Transport options

    func testGatewayStreamsNoticeDeadConnectionsInAboutAMinute() {
        let tcp = GatewayTLS.tcpOptions()
        XCTAssertTrue(tcp.noDelay)
        XCTAssertTrue(tcp.enableKeepalive)
        XCTAssertEqual(tcp.keepaliveIdle, 30)
        XCTAssertEqual(tcp.keepaliveInterval, 10)
        XCTAssertEqual(tcp.keepaliveCount, 3)
        XCTAssertEqual(tcp.connectionDropTime, 30)
    }

    func testLoopbackListenersDisableNagle() {
        XCTAssertTrue(LoopbackListener.tcpOptions().noDelay)
        let params = LoopbackListener.parameters(port: 12345)
        let tcp = params.defaultProtocolStack.transportProtocol as? NWProtocolTCP.Options
        XCTAssertEqual(tcp?.noDelay, true)
        XCTAssertEqual(params.requiredInterfaceType, .loopback)
        XCTAssertTrue(params.allowLocalEndpointReuse)
    }

    func testTheTunnelLeavesOneOfTheSixteenSlotsForControl() {
        XCTAssertEqual(Tunnel.maxDirectOpens, LocalStreamLimits.directOpens)
        XCTAssertEqual(LocalStreamLimits.directOpens, 11)
        XCTAssertLessThan(LocalStreamLimits.directOpens + LocalStreamLimits.warmOpens,
                          LocalStreamLimits.unauthenticatedPerAddress,
                          "one slot stays for control, token, upgrade and pair")
    }

    // MARK: Control rebuild (F1)

    /// Only streams that existed at the drop and stayed silent are closed:
    /// - an idle keep-alive stream is closed;
    /// - one that moved bytes after the drop is kept (an upload has no remote
    ///   bytes until the response, so both directions count);
    /// - one opened after the drop is kept even before the new hello;
    /// - a request after the rebuild opens a fresh stream.
    func testAReconnectClosesOnlyIdleStreamsFromTheDrop() throws {
        let gateway = try Gateway()
        let host = LoomHost(name: "Test", address: "127.0.0.1", gatewayPort: gateway.port,
                            fingerprint: gateway.fingerprint, deviceID: "test")
        let tunnel = Tunnel(host: host, localPort: try XCTUnwrap(Ports.bind(0)),
                            token: String(repeating: "a", count: 64))
        defer { tunnel.stop(); gateway.stop() }
        tunnel.start()

        let hello = expectation(description: "first hello")
        Task {
            do { _ = try await tunnel.waitHello(timeout: 8); hello.fulfill() } catch { XCTFail("\(error)") }
        }
        wait(for: [hello], timeout: 10)

        let idle = connect(to: tunnel.localPort)
        defer { idle.cancel() }
        idle.send(content: Data("GET / HTTP/1.1\r\nHost: x\r\n\r\n".utf8), completion: .contentProcessed { _ in })
        XCTAssertTrue(gateway.wait(for: "http-1.open", timeout: 8))
        XCTAssertTrue(gateway.wait(for: "http-1.req", timeout: 8))
        let active = connect(to: tunnel.localPort)
        defer { active.cancel() }
        active.send(content: Data("GET / HTTP/1.1\r\nHost: x\r\n\r\n".utf8), completion: .contentProcessed { _ in })
        XCTAssertTrue(gateway.wait(for: "http-2.open", timeout: 8))
        XCTAssertTrue(gateway.wait(for: "http-2.req", timeout: 8))

        gateway.dropControl()
        // The new control is held at the gateway before its hello, so the
        // test can act inside the drop→hello window.
        XCTAssertTrue(gateway.wait(for: "control-2", timeout: 15))
        // This stream exists while the control is down: it is not suspect.
        let duringDrop = connect(to: tunnel.localPort)
        defer { duringDrop.cancel() }
        duringDrop.send(content: Data("GET / HTTP/1.1\r\nHost: x\r\n\r\n".utf8), completion: .contentProcessed { _ in })
        XCTAssertTrue(gateway.wait(for: "http-3.open", timeout: 8))

        // The second old stream moves bytes after the drop: the path works.
        active.send(content: Data("POST_DROP_ACTIVITY".utf8), completion: .contentProcessed { _ in })
        XCTAssertTrue(gateway.wait(for: "http-2.moved", timeout: 8))

        gateway.releaseControl2()
        XCTAssertTrue(gateway.wait(for: "hello-2", timeout: 10), "the new control said hello")
        XCTAssertTrue(gateway.wait(for: "http-1.closed", timeout: 10),
                      "an idle stream from the drop is closed")
        XCTAssertFalse(gateway.wait(for: "http-2.closed", timeout: 1),
                       "a stream that moved bytes after the drop is kept")
        XCTAssertFalse(gateway.wait(for: "http-3.closed", timeout: 1),
                       "a stream opened after the drop is kept")

        let after = connect(to: tunnel.localPort)
        defer { after.cancel() }
        after.send(content: Data("GET / HTTP/1.1\r\nHost: x\r\n\r\n".utf8), completion: .contentProcessed { _ in })
        XCTAssertTrue(gateway.wait(for: "http-4.open", timeout: 8),
                      "the rebuilt tunnel still opens fresh streams")
    }

    // MARK: Page reserve (F2)

    /// Twelve SOCKS CONNECTs whose gateway dial never answers may not fill the
    /// gate: the page's HTTP stream must still open immediately.
    func testPageHTTPOpensWhileTwelveSOCKSCONNECTsHang() throws {
        let gateway = try Gateway()
        let host = LoomHost(name: "Test", address: "127.0.0.1", gatewayPort: gateway.port,
                            fingerprint: gateway.fingerprint, deviceID: "test")
        let tunnel = Tunnel(host: host, localPort: try XCTUnwrap(Ports.bind(0)),
                            socksPort: try XCTUnwrap(Ports.bind(0)),
                            token: String(repeating: "a", count: 64))
        defer { tunnel.stop(); gateway.stop() }
        tunnel.start()
        let hello = expectation(description: "first hello")
        Task {
            do { _ = try await tunnel.waitHello(timeout: 8); hello.fulfill() } catch { XCTFail("\(error)") }
        }
        wait(for: [hello], timeout: 10)

        var socks: [NWConnection] = []
        defer { for conn in socks { conn.cancel() } }
        for _ in 0..<12 {
            socks.append(socksConnect(to: tunnel.socksPort, host: "example.com", port: 80))
        }
        XCTAssertTrue(gateway.wait(for: "connect-7.open", timeout: 8),
                      "the auxiliary limit is reached")
        XCTAssertFalse(gateway.wait(for: "connect-8.open", timeout: 0.5),
                       "the eighth CONNECT waits instead of taking the page reserve")

        let page = connect(to: tunnel.localPort)
        defer { page.cancel() }
        page.send(content: Data("GET / HTTP/1.1\r\nHost: x\r\n\r\n".utf8), completion: .contentProcessed { _ in })
        XCTAssertTrue(gateway.wait(for: "http-1.open", timeout: 3),
                      "page HTTP opens at once even with 12 CONNECTs held")
        gateway.releaseConnects()
    }

    // MARK: Token open vs control drop

    /// Dropping the control stream while `loomdToken` is in flight must cancel
    /// the pending `StreamOpener` promptly and fail with a retryable
    /// `GatewayError` rather than `CancellationError`, so `HostSession.runRemote`
    /// tears down the pass instead of leaving a zombie live tunnel behind.
    func testControlDropFailsInFlightLoomdTokenPromptlyWithGatewayError() throws {
        final class OutcomeBox: @unchecked Sendable {
            private let lock = NSLock()
            private var value: (error: Error?, finishedAt: TimeInterval) = (nil, .greatestFiniteMagnitude)
            func set(_ error: Error?, at now: TimeInterval) {
                lock.lock()
                value = (error, now)
                lock.unlock()
            }
            func get() -> (error: Error?, finishedAt: TimeInterval) {
                lock.lock()
                defer { lock.unlock() }
                return value
            }
        }

        let gateway = try Gateway()
        let host = LoomHost(name: "Test", address: "127.0.0.1", gatewayPort: gateway.port,
                            fingerprint: gateway.fingerprint, deviceID: "test")
        let tunnel = Tunnel(host: host, localPort: try XCTUnwrap(Ports.bind(0)),
                            token: String(repeating: "a", count: 64))
        defer { gateway.releaseToken(); tunnel.stop(); gateway.stop() }
        tunnel.start()

        let hello = expectation(description: "first hello")
        Task {
            do { _ = try await tunnel.waitHello(timeout: 8); hello.fulfill() } catch { XCTFail("\(error)") }
        }
        wait(for: [hello], timeout: 10)

        let tokenFailed = expectation(description: "loomdToken fails after control drop")
        let outcome = OutcomeBox()
        Task {
            do {
                _ = try await tunnel.loomdToken(timeout: 8)
                XCTFail("loomdToken must fail when control drops mid-open")
            } catch {
                outcome.set(error, at: MonotonicClock.now())
            }
            tokenFailed.fulfill()
        }

        XCTAssertTrue(gateway.wait(for: "token-1.open", timeout: 5), "token stream reached the gateway")
        let dropAt = MonotonicClock.now()
        gateway.dropControl()

        wait(for: [tokenFailed], timeout: 4)
        let result = outcome.get()
        XCTAssertLessThan(result.finishedAt - dropAt, 4,
                          "dropControl must abort pendingOpeners promptly instead of waiting for the 8 s opener timeout")
        let error = try XCTUnwrap(result.error)
        XCTAssertFalse(error is CancellationError,
                       "transient control drop must not throw CancellationError: \(error)")
        guard case .network = error as? GatewayError else {
            return XCTFail("expected retryable GatewayError.network, got \(error)")
        }
        XCTAssertTrue(RecoveryFailure.isRetryable(error))
    }

    /// Task cancellation and explicit `tunnel.stop()` must still abort an
    /// in-flight `loomdToken` promptly with `CancellationError`.
    func testTaskCancelAndTunnelStopStillThrowCancellationErrorFromLoomdToken() throws {
        final class ErrorBox: @unchecked Sendable {
            private let lock = NSLock()
            private var value: Error?
            func set(_ error: Error?) {
                lock.lock()
                value = error
                lock.unlock()
            }
            func get() -> Error? {
                lock.lock()
                defer { lock.unlock() }
                return value
            }
        }

        let gateway = try Gateway()
        let host = LoomHost(name: "Test", address: "127.0.0.1", gatewayPort: gateway.port,
                            fingerprint: gateway.fingerprint, deviceID: "test")
        let tunnel = Tunnel(host: host, localPort: try XCTUnwrap(Ports.bind(0)),
                            token: String(repeating: "a", count: 64))
        defer { gateway.releaseToken(); tunnel.stop(); gateway.stop() }
        tunnel.start()

        let hello = expectation(description: "first hello")
        Task {
            do { _ = try await tunnel.waitHello(timeout: 8); hello.fulfill() } catch { XCTFail("\(error)") }
        }
        wait(for: [hello], timeout: 10)

        let cancelled = expectation(description: "task-cancelled loomdToken")
        let cancelOutcome = ErrorBox()
        let tokenTask = Task {
            do {
                _ = try await tunnel.loomdToken(timeout: 8)
                XCTFail("cancelled loomdToken must throw CancellationError")
            } catch {
                cancelOutcome.set(error)
            }
            cancelled.fulfill()
        }
        XCTAssertTrue(gateway.wait(for: "token-1.open", timeout: 5))
        tokenTask.cancel()
        wait(for: [cancelled], timeout: 4)
        XCTAssertTrue(cancelOutcome.get() is CancellationError,
                      "task cancellation must throw CancellationError, got \(String(describing: cancelOutcome.get()))")

        let stopped = expectation(description: "tunnel-stopped loomdToken")
        let stopOutcome = ErrorBox()
        Task {
            do {
                _ = try await tunnel.loomdToken(timeout: 8)
                XCTFail("stopped tunnel loomdToken must throw CancellationError")
            } catch {
                stopOutcome.set(error)
            }
            stopped.fulfill()
        }
        XCTAssertTrue(gateway.wait(for: "token-2.open", timeout: 5))
        tunnel.stop()
        wait(for: [stopped], timeout: 4)
        XCTAssertTrue(stopOutcome.get() is CancellationError,
                      "tunnel.stop() must throw CancellationError, got \(String(describing: stopOutcome.get()))")
    }

    // MARK: Fixture

    private func connect(to port: Int) -> NWConnection {
        let queue = DispatchQueue(label: "loom.test.transport")
        let conn = NWConnection(host: .ipv4(.loopback), port: NWEndpoint.Port(rawValue: UInt16(port))!, using: .tcp)
        let ready = expectation(description: "local connection ready")
        conn.stateUpdateHandler = { state in
            switch state {
            case .ready: conn.stateUpdateHandler = nil; ready.fulfill()
            case .failed(let error): XCTFail("\(error)"); ready.fulfill()
            default: break
            }
        }
        conn.start(queue: queue)
        wait(for: [ready], timeout: 5)
        return conn
    }

    /// Sends a SOCKS5 greeting and CONNECT to the tunnel's SOCKS listener in
    /// one write; the handshake parses both. The caller keeps the connection.
    private func socksConnect(to port: Int, host: String, port remotePort: UInt16) -> NWConnection {
        let conn = connect(to: port)
        let hostBytes = Data(host.utf8)
        var request = Data([5, 1, 0, 3, UInt8(hostBytes.count)])
        request.append(hostBytes)
        request.append(contentsOf: [UInt8(remotePort >> 8), UInt8(remotePort & 0xFF)])
        conn.send(content: Data([5, 1, 0]) + request, completion: .contentProcessed { _ in })
        return conn
    }

    private final class Gateway {
        let root: URL
        private let process: Process
        let port: Int
        let fingerprint: String

        init() throws {
            root = FileManager.default.temporaryDirectory.appendingPathComponent(UUID().uuidString)
            try FileManager.default.createDirectory(at: root, withIntermediateDirectories: true)
            process = Process()
            process.executableURL = URL(fileURLWithPath: "/usr/bin/env")
            process.arguments = ["python3", "-u", "-c", Self.script, root.path]
            let log = root.appendingPathComponent("fixture.log")
            _ = FileManager.default.createFile(atPath: log.path, contents: nil)
            let output = try FileHandle(forWritingTo: log)
            process.standardOutput = output
            process.standardError = output
            try process.run()
            let info = root.appendingPathComponent("listen.json")
            let end = Date().addingTimeInterval(8)
            while !FileManager.default.fileExists(atPath: info.path) && Date() < end {
                Thread.sleep(forTimeInterval: 0.02)
            }
            guard let data = try? Data(contentsOf: info),
                  let object = try JSONSerialization.jsonObject(with: data) as? [String: Any],
                  let port = object["port"] as? Int,
                  let fingerprint = object["fingerprint"] as? String else {
                throw LoomError.message("测试网关未启动：\((try? String(contentsOf: log)) ?? "")")
            }
            self.port = port
            self.fingerprint = fingerprint
        }

        /// One marker file per event: `control-N`, `hello-N`, `http-N.open`,
        /// `http-N.closed`, `connect-N.open`, `connect-N.closed`.
        func wait(for marker: String, timeout: TimeInterval) -> Bool {
            let path = root.appendingPathComponent(marker).path
            let end = Date().addingTimeInterval(timeout)
            while Date() < end {
                if FileManager.default.fileExists(atPath: path) { return true }
                Thread.sleep(forTimeInterval: 0.02)
            }
            return false
        }

        /// The first control fixture waits for this file and then hangs up.
        func dropControl() {
            create("drop")
        }

        /// The second control fixture waits for this file before saying hello.
        func releaseControl2() {
            create("release-2")
        }

        /// Lets every held `connect` stream finish dialing.
        func releaseConnects() {
            create("connect-release")
        }

        /// Lets every held `token` stream send its reply.
        func releaseToken() {
            create("token-release")
        }

        private func create(_ name: String) {
            FileManager.default.createFile(atPath: root.appendingPathComponent(name).path, contents: Data())
        }

        func stop() {
            if process.isRunning { process.terminate(); process.waitUntilExit() }
            try? FileManager.default.removeItem(at: root)
        }

        private static let script = #"""
import base64,hashlib,json,pathlib,socket,ssl,subprocess,sys,threading,time
root=pathlib.Path(sys.argv[1])
subprocess.run(['openssl','req','-x509','-newkey','rsa:2048','-nodes','-keyout',str(root/'key.pem'),'-out',str(root/'cert.pem'),'-subj','/CN=localhost','-days','1'],check=True,stdout=subprocess.DEVNULL,stderr=subprocess.DEVNULL)
ctx=ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER);ctx.minimum_version=ctx.maximum_version=ssl.TLSVersion.TLSv1_3
ctx.load_cert_chain(root/'cert.pem',root/'key.pem')
listener=socket.socket();listener.bind(('127.0.0.1',0));listener.listen()
der=ssl.PEM_cert_to_DER_cert((root/'cert.pem').read_text())
fp=base64.urlsafe_b64encode(hashlib.sha256(der).digest()).decode().rstrip('=')
(root/'listen.json').write_text(json.dumps({'port':listener.getsockname()[1],'fingerprint':fp}))
lock=threading.Lock();counts={'control':0,'http':0,'connect':0,'token':0}
hello=b'{"ok":true}\n{"type":"hello","proto":1,"version":"test","commit":"test","ptyd":2,"arch":"amd64","capabilities":[]}\n'
def take(kind):
 with lock:
  counts[kind]+=1;return counts[kind]
def marker(name):
 (root/name).write_text('')
def serve(raw):
 try:
  with ctx.wrap_socket(raw,server_side=True) as conn:
   conn.settimeout(30)
   header=b''
   while not header.endswith(b'\n'):header+=conn.recv(1)
   obj=json.loads(header)
   if obj['op']=='control':
    n=take('control');marker(f'control-{n}')
    if n==1:
     conn.sendall(hello);marker(f'hello-{n}')
     end=time.time()+20
     while not (root/'drop').exists() and time.time()<end:time.sleep(0.02)
     return
    if n==2:
     end=time.time()+8
     while not (root/'release-2').exists() and time.time()<end:time.sleep(0.02)
    conn.sendall(hello);marker(f'hello-{n}')
    while conn.recv(4096):pass
   elif obj['op']=='http':
    n=take('http');marker(f'http-{n}.open')
    conn.sendall(b'{"ok":true}\n')
    buf=b''
    while True:
     chunk=conn.recv(4096)
     if not chunk:break
     buf+=chunk
     if b'\r\n\r\n' in buf:marker(f'http-{n}.req')
     if b'POST_DROP_ACTIVITY' in buf:marker(f'http-{n}.moved')
    marker(f'http-{n}.closed')
   elif obj['op']=='connect':
    n=take('connect');marker(f'connect-{n}.open')
    end=time.time()+8
    while not (root/'connect-release').exists() and time.time()<end:time.sleep(0.02)
    conn.sendall(b'{"ok":true}\n')
    while conn.recv(4096):pass
    marker(f'connect-{n}.closed')
   elif obj['op']=='token':
    n=take('token');marker(f'token-{n}.open')
    end=time.time()+8
    while not (root/'token-release').exists() and time.time()<end:time.sleep(0.02)
    conn.sendall(b'{"ok":true,"token":"'+b'b'*64+b'"}\n')
    marker(f'token-{n}.closed')
   else:
    conn.sendall(b'{"ok":false,"error":"unsupported","code":"other"}\n')
 except Exception as e:print(type(e).__name__,str(e),flush=True)
while True:
 raw,_=listener.accept();threading.Thread(target=serve,args=(raw,),daemon=True).start()
"""#
    }
}
#endif
