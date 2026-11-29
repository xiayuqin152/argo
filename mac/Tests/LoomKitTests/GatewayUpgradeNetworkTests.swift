#if canImport(Network)
import CryptoKit
import Foundation
import XCTest
@testable import LoomKit

/// Exercises the public Tunnel.upgrade entry, including pinned TLS and its
/// control stream, against Go's one-result timing (not a pre-upload ack).
final class GatewayUpgradeNetworkTests: XCTestCase {
    private final class Gateway {
        let root: URL
        let process: Process
        let port: Int
        let fingerprint: String
        init(mode: String) throws {
            root = FileManager.default.temporaryDirectory.appendingPathComponent(UUID().uuidString)
            try FileManager.default.createDirectory(at: root, withIntermediateDirectories: true)
            process = Process()
            process.executableURL = URL(fileURLWithPath: "/usr/bin/env")
            process.arguments = ["python3", "-u", "-c", Self.script, root.path, mode]
            let log = root.appendingPathComponent("fixture.log")
            _ = FileManager.default.createFile(atPath: log.path, contents: nil)
            let output = try FileHandle(forWritingTo: log)
            process.standardOutput = output; process.standardError = output
            try process.run()
            let info = root.appendingPathComponent("listen.json")
            let end = Date().addingTimeInterval(8)
            while !FileManager.default.fileExists(atPath: info.path) && Date() < end { Thread.sleep(forTimeInterval: 0.02) }
            guard let data = try? Data(contentsOf: info),
                  let object = try JSONSerialization.jsonObject(with: data) as? [String: Any],
                  let port = object["port"] as? Int, let fingerprint = object["fingerprint"] as? String else {
                process.terminate(); process.waitUntilExit()
                throw LoomError.message("测试网关未启动：\((try? String(contentsOf: log)) ?? "")")
            }
            self.port = port; self.fingerprint = fingerprint
        }
        deinit {
            if process.isRunning { process.terminate(); process.waitUntilExit() }
            try? FileManager.default.removeItem(at: root)
        }
        private static let script = #"""
import base64,hashlib,json,pathlib,socket,ssl,subprocess,sys,threading,time
root=pathlib.Path(sys.argv[1]);mode=sys.argv[2]
subprocess.run(['openssl','req','-x509','-newkey','rsa:2048','-nodes','-keyout',str(root/'key.pem'),'-out',str(root/'cert.pem'),'-subj','/CN=localhost','-days','1'],check=True,stdout=subprocess.DEVNULL,stderr=subprocess.DEVNULL)
ctx=ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER);ctx.minimum_version=ctx.maximum_version=ssl.TLSVersion.TLSv1_3
ctx.load_cert_chain(root/'cert.pem',root/'key.pem')
listener=socket.socket();listener.bind(('127.0.0.1',0));listener.listen()
der=ssl.PEM_cert_to_DER_cert((root/'cert.pem').read_text())
fp=base64.urlsafe_b64encode(hashlib.sha256(der).digest()).decode().rstrip('=')
(root/'listen.json').write_text(json.dumps({'port':listener.getsockname()[1],'fingerprint':fp}))
def serve(raw):
 try:
  with ctx.wrap_socket(raw,server_side=True) as conn:
   conn.settimeout(3);header=b''
   while not header.endswith(b'\n'):header+=conn.recv(1)
   obj=json.loads(header)
   if obj['op']=='control':
    with (root/'control.log').open('a') as log:log.write('connected\n')
    conn.sendall(b'{"ok":true}\n{"type":"hello","proto":1,"version":"old","commit":"old","ptyd":1,"arch":"amd64","heartbeat":15,"capabilities":["upgrade"]}\n')
    if mode=='heartbeat':
     reader=conn.makefile('rb')
     for line in reader:
      msg=json.loads(line)
      if msg['type']=='ping':
       time.sleep(.3);conn.sendall((json.dumps({'type':'pong','t':msg['t']})+'\n').encode())
    else:
     while conn.recv(4096):pass
   elif obj['op']=='upgrade':
    (root/'header.json').write_text(json.dumps(obj))
    if mode=='reject':
     conn.sendall(b'{"ok":false,"code":"busy","error":"another upgrade is active"}\n');return
    body=b''
    while len(body)<obj['size']:
     block=conn.recv(min(65536,obj['size']-len(body)))
     if not block:break
     body+=block
     if mode=='disconnect':return
    (root/'body.bin').write_bytes(body)
    assert len(body)==obj['size']
    conn.sendall(b'{"ok":true,"version":"2.0","commit":"new","path":"/private/argo"}\n')
 except Exception as e:print(type(e).__name__,str(e),flush=True)
while True:
 raw,_=listener.accept();threading.Thread(target=serve,args=(raw,),daemon=True).start()
"""#
    }

    private func exercise(_ mode: String, force: Bool = false) async throws {
        let gateway = try Gateway(mode: mode)
        let host = LoomHost(name: "Test", address: "127.0.0.1", gatewayPort: gateway.port,
                            fingerprint: gateway.fingerprint, deviceID: "test")
        let tunnel = Tunnel(host: host, localPort: Ports.pick(excluding: []), token: String(repeating: "a", count: 64))
        tunnel.start(); defer { tunnel.stop() }
        _ = try await tunnel.waitHello(timeout: 5)
        let body = Data(repeating: 0x63, count: 700_001)
        let file = gateway.root.appendingPathComponent("argo")
        try body.write(to: file)
        let sum = SHA256.hash(data: body).map { String(format: "%02x", $0) }.joined()
        let start = Date()
        do {
            let version = try await tunnel.upgrade(file: file, sha256: sum, size: Int64(body.count), force: force)
            XCTAssertEqual(mode, "success")
            XCTAssertEqual(version, "2.0")
            XCTAssertEqual(try Data(contentsOf: gateway.root.appendingPathComponent("body.bin")), body)
            let header = try XCTUnwrap(JSONSerialization.jsonObject(with: Data(contentsOf: gateway.root.appendingPathComponent("header.json"))) as? [String: Any])
            XCTAssertEqual(header["force"] as? Bool, force)
        } catch let error as GatewayError {
            XCTAssertNotEqual(mode, "success", "body-first gateway must succeed: \(error)")
            if mode == "reject" { XCTAssertEqual(error, .rejected("another upgrade is active")) }
            else { guard case .network = error else { return XCTFail("\(error)") } }
        }
        XCTAssertLessThan(Date().timeIntervalSince(start), 5)
    }

    func testProbeAllowsThreeHundredMillisecondRoundTrip() async throws {
        let gateway = try Gateway(mode: "heartbeat")
        let host = LoomHost(name: "Test", address: "127.0.0.1", gatewayPort: gateway.port,
                            fingerprint: gateway.fingerprint, deviceID: "test")
        let tunnel = Tunnel(host: host, localPort: Ports.pick(excluding: []), token: String(repeating: "a", count: 64))
        tunnel.start(); defer { tunnel.stop() }
        _ = try await tunnel.waitHello(timeout: 5)
        for _ in 0..<3 {
            tunnel.probe()
            try await Task.sleep(nanoseconds: 500_000_000)
            _ = try await tunnel.waitHello(timeout: 1)
        }
        let connections = try String(contentsOf: gateway.root.appendingPathComponent("control.log"))
        XCTAssertEqual(connections, "connected\n", "a delayed pong must preserve the same control connection")
    }

    func testStrictBodyFirstGatewaySucceeds() async throws { try await exercise("success") }
    func testHeaderRejectionReturnsTheServerReason() async throws { try await exercise("reject") }
    func testMidUploadDisconnectFinishes() async throws { try await exercise("disconnect") }
    func testConfirmedPTYDChangeSendsForce() async throws { try await exercise("success", force: true) }
}
#endif
