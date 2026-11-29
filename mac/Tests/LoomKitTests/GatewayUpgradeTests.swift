import Foundation
import XCTest
@testable import LoomKit

/// The peer follows Go handleUpgrade: no acceptance reply, complete body first,
/// or a single immediate error for a rejected header.
final class GatewayUpgradeTests: XCTestCase {
    private final class Peer: @unchecked Sendable {
        enum Mode { case success, reject, disconnect, earlySuccess }
        let mode: Mode
        let expected: Data
        var header: [String: Any]?
        var body = Data()
        var reading = false
        var closed = false
        var progress: [Int64] = []
        var completions = 0
        var receive: ((Result<Data, GatewayError>) -> Void)?
        let queue: DispatchQueue
        init(_ mode: Mode, _ expected: Data, _ queue: DispatchQueue) { self.mode = mode; self.expected = expected; self.queue = queue }
        func result(_ text: String) { let done = receive; receive = nil; done?(.success(Data(text.utf8))) }
        func send(_ bytes: Data, _ done: @escaping (GatewayError?) -> Void) {
            XCTAssertTrue(reading, "listen for early rejection while sending, not after upload")
            guard header != nil else {
                XCTAssertEqual(bytes.last, 10)
                header = (try? JSONSerialization.jsonObject(with: bytes)) as? [String: Any]
                XCTAssertEqual(header?["op"] as? String, "upgrade")
                XCTAssertEqual((header?["size"] as? NSNumber)?.intValue, expected.count)
                if mode == .reject {
                    // Deliberately deliver the failed write before the server error.
                    done(.network("broken pipe"))
                    queue.asyncAfter(deadline: .now() + 0.02) { self.result(#"{"ok":false,"code":"busy","error":"另一个升级正在进行"}"#) }
                } else {
                    if mode == .earlySuccess { result(#"{"ok":true,"version":"2.0","commit":"abc","path":"/private/argo"}"#) }
                    done(nil)
                }
                return
            }
            XCTAssertLessThanOrEqual(bytes.count, 256 * 1024)
            body.append(bytes)
            XCTAssertLessThanOrEqual(body.count, expected.count)
            if mode == .disconnect {
                done(.network("上传连接已断开"))
                let read = receive; receive = nil
                read?(.failure(.network("网关关闭了连接")))
                return
            }
            done(nil)
            if mode == .success && body.count == expected.count {
                XCTAssertEqual(body, expected)
                result(#"{"ok":true,"version":"2.0","commit":"abc","path":"/private/argo"}"#)
            }
        }
    }

    private func exercise(_ mode: Peer.Mode, check: @escaping (Result<GatewayReply, GatewayError>) -> Void) throws {
        let queue = DispatchQueue(label: "test.gateway.upgrade")
        let body = Data(repeating: 0x63, count: 700_001)
        let path = FileManager.default.temporaryDirectory.appendingPathComponent(UUID().uuidString)
        try body.write(to: path)
        defer { try? FileManager.default.removeItem(at: path) }
        let file = try FileHandle(forReadingFrom: path)
        var header = GatewayHeader(op: .upgrade, credential: .init(device: "test", token: String(repeating: "a", count: 64)))
        header.size = Int64(body.count); header.sha256 = String(repeating: "a", count: 64)
        let line = try header.line()
        let peer = Peer(mode, body, queue)
        let completed = expectation(description: "one final upgrade result")
        let upload = GatewayUpgradeTransfer(header: line, file: file, size: Int64(body.count), queue: queue,
            send: { peer.send($0, $1) }, receive: { peer.reading = true; peer.receive = $0 },
            close: { peer.closed = true }, progress: { peer.progress.append($0) }) { result in
                peer.completions += 1
                check(result); completed.fulfill()
            }
        queue.async { upload.start() }
        wait(for: [completed], timeout: 2)
        queue.sync {
            upload.cancel()
            XCTAssertTrue(peer.closed)
            XCTAssertEqual(peer.completions, 1)
            if mode == .success || mode == .earlySuccess {
                XCTAssertEqual(peer.body, body)
                XCTAssertEqual(peer.progress.last, Int64(body.count))
            }
            if mode == .reject { XCTAssertTrue(peer.body.isEmpty) }
            if mode == .disconnect { XCTAssertEqual(peer.body.count, 256 * 1024) }
        }
    }

    func testBodyIsSentBeforeTheOnlySuccessReply() throws {
        try exercise(.success) { result in
            guard case .success(let reply) = result else { return XCTFail("\(result)") }
            XCTAssertEqual(reply.version, "2.0"); XCTAssertEqual(reply.commit, "abc"); XCTAssertEqual(reply.path, "/private/argo")
        }
    }

    func testEarlyRejectionWinsOverBrokenPipe() throws {
        try exercise(.reject) { result in
            guard case .failure(let error) = result else { return XCTFail("expected rejection") }
            XCTAssertEqual(error, .rejected("另一个升级正在进行"))
        }
    }

    func testDisconnectDuringUploadCompletesOnce() throws {
        try exercise(.disconnect) { result in
            guard case .failure(let error) = result else { return XCTFail("expected disconnect") }
            XCTAssertEqual(error, .network("上传连接已断开"))
        }
    }

    func testAnEarlyOKCannotSkipTheBody() throws {
        try exercise(.earlySuccess) { XCTAssertEqual(try? $0.get().version, "2.0") }
    }

    func testUploadAndInstallationShareTheSlowLinkDeadline() {
        XCTAssertEqual(GatewayUpgradeTransfer.timeout(size: 1), 120)
        XCTAssertEqual(GatewayUpgradeTransfer.timeout(size: 40_804_512), 816.09024, accuracy: 0.00001)
    }

    func testForceIsOnlySetForConfirmedProtocolChange() throws {
        for confirmed in [false, true] {
            let header = GatewayHeader.upgrade(credential: .init(device: "test", token: String(repeating: "a", count: 64)),
                                               sha256: String(repeating: "b", count: 64), size: 123, force: confirmed)
            let object = try XCTUnwrap(JSONSerialization.jsonObject(with: header.line()) as? [String: Any])
            XCTAssertEqual(object["force"] as? Bool, confirmed)
            XCTAssertEqual(object["size"] as? Int, 123)
        }
    }

    /// D49 S-1: only a user-confirmed downgrade adds `allowDowngrade`; the
    /// field is absent otherwise, so an old gateway sees exactly its old body.
    func testAllowDowngradeIsOnlySentWhenConfirmed() throws {
        let credential = GatewayCredential(device: "test", token: String(repeating: "a", count: 64))
        let plain = GatewayHeader.upgrade(credential: credential, sha256: String(repeating: "b", count: 64),
                                          size: 123, force: false)
        var object = try XCTUnwrap(JSONSerialization.jsonObject(with: plain.line()) as? [String: Any])
        XCTAssertNil(object["allowDowngrade"])
        let downgrade = GatewayHeader.upgrade(credential: credential, sha256: String(repeating: "b", count: 64),
                                              size: 123, force: false, allowDowngrade: true)
        object = try XCTUnwrap(JSONSerialization.jsonObject(with: downgrade.line()) as? [String: Any])
        XCTAssertEqual(object["allowDowngrade"] as? Bool, true)
        XCTAssertNil(object["replaceCommit"])
        let replace = GatewayHeader.upgrade(credential: credential, sha256: String(repeating: "b", count: 64),
                                            size: 123, force: false, replaceCommit: "aaaaaaa")
        object = try XCTUnwrap(JSONSerialization.jsonObject(with: replace.line()) as? [String: Any])
        XCTAssertEqual(object["replaceCommit"] as? String, "aaaaaaa")
        XCTAssertNil(object["allowDowngrade"])
        XCTAssertNil(object["confirmTerminals"])
        // Merge of IN-05 with D68: a confirmed replacement retried after a
        // ptyd_mismatch refusal carries both fields.
        let both = GatewayHeader.upgrade(credential: credential, sha256: String(repeating: "b", count: 64),
                                         size: 123, force: false, replaceCommit: "aaaaaaa", confirmTerminals: "c0de")
        object = try XCTUnwrap(JSONSerialization.jsonObject(with: both.line()) as? [String: Any])
        XCTAssertEqual(object["replaceCommit"] as? String, "aaaaaaa")
        XCTAssertEqual(object["confirmTerminals"] as? String, "c0de")
    }
}
