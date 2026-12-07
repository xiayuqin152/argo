import Dispatch
import Foundation
import XCTest
@testable import LoomKit

final class TailcatTests: XCTestCase {
    private let address = "tc" + String(repeating: "A", count: 80)
    private let fingerprint = Base64URL.encode(Data(repeating: 3, count: 32))

    private func envelope(_ fields: [String: Any]) throws -> String {
        TailcatCode.prefix + Base64URL.encode(try JSONSerialization.data(withJSONObject: fields))
    }
    private func host() -> LoomHost {
        LoomHost(name: "dev", address: "dev.example", gatewayPort: 12345, fingerprint: fingerprint, deviceID: String(repeating: "a", count: 32))
    }
    func testCodeSwitchPreservesIdentityPortsAndDeviceAndNeverPersistsPSK() throws {
        var h = host(); h.localPort = 31415; h.socksPort = 31416
        let original = h
        let text = try envelope(["address":address,"host":"127.0.0.1","port":h.gatewayPort,"fingerprint":fingerprint])
        let code = try TailcatCode(parsing: "连接码：\n" + text)
        try code.validateSwitch(to: h)
        h.transport = .tailcat
        let raw = try JSONEncoder().encode(h)
        XCTAssertFalse(String(decoding: raw, as: UTF8.self).contains(address))
        let restored = try JSONDecoder().decode(LoomHost.self, from: raw)
        XCTAssertEqual(restored.transport, .tailcat)
        XCTAssertEqual(restored.id, original.id)
        XCTAssertEqual(restored.deviceID, original.deviceID)
        XCTAssertEqual(restored.localPort, original.localPort)
        XCTAssertEqual(restored.socksPort, original.socksPort)
        XCTAssertEqual(restored.address, original.address)
        var legacy = try XCTUnwrap(JSONSerialization.jsonObject(with: raw) as? [String: Any])
        legacy.removeValue(forKey: "transport")
        XCTAssertEqual(try JSONDecoder().decode(LoomHost.self, from: JSONSerialization.data(withJSONObject: legacy)).transport, .direct)
        var other = host(); other.fingerprint = Base64URL.encode(Data(repeating: 9, count: 32))
        XCTAssertThrowsError(try code.validateSwitch(to: other))
        other = host(); other.gatewayPort += 1
        XCTAssertThrowsError(try code.validateSwitch(to: other))
    }
    func testPairEnvelopeMustHaveSamePinHostAndPort() throws {
        let pair = "argo1:dev.example:12345:\(fingerprint):\(Base64URL.encode(Data(repeating: 2, count: 16)))"
        var f: [String: Any] = ["address":address,"host":"dev.example","port":12345,"fingerprint":fingerprint,"pair":pair]
        XCTAssertEqual(try TailcatCode(parsing: envelope(f)).pair, pair)
        f["host"] = "other.example"
        XCTAssertThrowsError(try TailcatCode(parsing: envelope(f)))
        f["host"] = "dev.example"; f["address"] = "tcPRIVATE PSK"
        XCTAssertThrowsError(try TailcatCode(parsing: envelope(f)))
        XCTAssertThrowsError(try TailcatCode(parsing: String(repeating: "x", count: 65537)))
    }
    private func script(_ text: String) throws -> (URL, URL) {
        let dir = FileManager.default.temporaryDirectory.appendingPathComponent("argo-tailcat-test-\(UUID().uuidString)")
        try FileManager.default.createDirectory(at: dir, withIntermediateDirectories: false)
        let executable = dir.appendingPathComponent("helper")
        try Data(("#!/bin/sh\n" + text).utf8).write(to: executable)
        try FileManager.default.setAttributes([.posixPermissions: 0o700], ofItemAtPath: executable.path)
        return (dir, executable)
    }
    func testHelperReadinessAndHostIsolationAndClose() throws {
        let (dir, executable) = try script("[ \"$#\" -eq 0 ] || exit 2\nread config\nprintf '%s\\n' '{\"port\":12345,\"path\":\"relay\"}'\nwhile read line; do :; done\n")
        defer { try? FileManager.default.removeItem(at: dir) }
        let q = DispatchQueue(label: "test.tailcat")
        let a = TailcatForward(queue: q, executable: executable), b = TailcatForward(queue: q, executable: executable)
        let ra = expectation(description: "a ready"), rb = expectation(description: "b ready")
        let noExit = expectation(description: "b remains alive"); noExit.isInverted = true
        q.async {
            a.start(address: self.address, port: 12345, completion: { r in
                if case .failure(let e) = r { XCTFail(e.localizedDescription) }; ra.fulfill()
            }, exited: { XCTFail("a stop called exit callback") })
            b.start(address: self.address, port: 12345, completion: { r in
                if case .failure(let e) = r { XCTFail(e.localizedDescription) }; rb.fulfill()
            }, exited: { noExit.fulfill() })
        }
        wait(for: [ra, rb], timeout: 3)
        q.sync { a.stop() }
        wait(for: [noExit], timeout: 0.15)
        q.sync { b.stop() }
    }
    func testStartupFailureExhaustsThreeAndProbeCannotResetThenManualRetry() throws {
        let (dir, executable) = try script("read config\nexit 7\n")
        defer { try? FileManager.default.removeItem(at: dir) }
        let q = DispatchQueue(label: "test.tailcat.fail")
        let cycle = ReconnectCycle(maxFailures: 3, queue: q)
        for attempt in 1...3 {
            let failed = expectation(description: "failure \(attempt)")
            let f = TailcatForward(queue: q, executable: executable)
            q.async {
                f.start(address: self.address, port: 12345, completion: { r in
                    if case .success = r { XCTFail("false readiness") }
                    XCTAssertEqual(cycle.recordFailure().count, attempt)
                    failed.fulfill()
                }, exited: { XCTFail("not ready") })
            }
            wait(for: [failed], timeout: 3)
        }
        q.sync {
            XCTAssertTrue(cycle.isExhausted)
            XCTAssertFalse(cycle.advanceScheduledRetry())
            cycle.resetForManualReconnect()
            XCTAssertFalse(cycle.isExhausted)
        }
    }
    func testMissingHelperAndMalformedReadinessFailWithoutCredentialInError() throws {
        let q = DispatchQueue(label: "test.tailcat.missing")
        let (dir, malformed) = try script("read config\nprintf '%s\\n' '{\"port\":0,\"path\":\"relay\"}'\nwhile read line; do :; done\n")
        defer { try? FileManager.default.removeItem(at: dir) }
        for executable in [dir.appendingPathComponent("missing"), malformed] {
            let failed = expectation(description: "failure")
            let f = TailcatForward(queue: q, executable: executable)
            q.async {
                f.start(address: self.address, port: 12345, completion: { r in
                    if case .failure(let e) = r { XCTAssertFalse(e.localizedDescription.contains(self.address)) }
                    else { XCTFail("should fail") }
                    failed.fulfill()
                }, exited: { XCTFail("never ready") })
            }
            wait(for: [failed], timeout: 3)
        }
    }
    func testHelperExitAndCancelPendingStartEachCompleteOnce() throws {
        let q = DispatchQueue(label: "test.tailcat.exit")
        for body in ["read config\nprintf '%s\\n' '{\"port\":12345,\"path\":\"relay\"}'\nexit 7\n",
                     "read config\nwhile read line; do :; done\n"] {
            let (dir, executable) = try script(body)
            defer { try? FileManager.default.removeItem(at: dir) }
            let ended = expectation(description: "terminated or cancelled")
            let f = TailcatForward(queue: q, executable: executable)
            q.async {
                f.start(address: self.address, port: 12345, completion: { r in
                    if case .failure = r { ended.fulfill() }
                }, exited: { ended.fulfill() })
            }
            if body.contains("while") { q.asyncAfter(deadline: .now() + 0.02) { f.stop() } }
            wait(for: [ended], timeout: 3)
            q.sync { f.stop() }
        }
    }

    func testStopThenImmediateRestartSucceedsWithoutSpuriousExit() throws {
        let (dir, executable) = try script("read config\nprintf '%s\\n' '{\"port\":12345,\"path\":\"relay\"}'\nwhile read line; do :; done\n")
        defer { try? FileManager.default.removeItem(at: dir) }
        let q = DispatchQueue(label: "test.tailcat.restart")
        let f = TailcatForward(queue: q, executable: executable)
        let r1 = expectation(description: "first ready")
        q.async {
            f.start(address: self.address, port: 12345, completion: { r in
                if case .failure(let e) = r { XCTFail(e.localizedDescription) }
                r1.fulfill()
            }, exited: { XCTFail("stopped first helper must not fire exited") })
        }
        wait(for: [r1], timeout: 3)

        let r2 = expectation(description: "second ready after synchronous stop+start")
        let noExit = expectation(description: "old helper exit must not fire new exited")
        noExit.isInverted = true
        q.sync {
            f.stop()
            f.start(address: self.address, port: 12345, completion: { r in
                switch r {
                case .success(let ready):
                    XCTAssertEqual(ready.port, 12345)
                    XCTAssertEqual(ready.path, "relay")
                case .failure(let e):
                    XCTFail("immediate restart failed: \(e.localizedDescription)")
                }
                r2.fulfill()
            }, exited: { noExit.fulfill() })
        }
        wait(for: [r2], timeout: 3)
        wait(for: [noExit], timeout: 0.2)
        q.sync { f.stop() }
    }

    func testErrorJSONBeforeImmediateExitIsReliablyParsed() throws {
        let (dir, executable) = try script("read config\nprintf '%s\\n' '{\"error\":\"relay\"}'\nexit 1\n")
        defer { try? FileManager.default.removeItem(at: dir) }
        let q = DispatchQueue(label: "test.tailcat.error-json")
        for i in 0..<25 {
            let done = expectation(description: "error parsed \(i)")
            let f = TailcatForward(queue: q, executable: executable)
            q.async {
                f.start(address: self.address, port: 12345, completion: { r in
                    switch r {
                    case .success:
                        XCTFail("expected failure")
                    case .failure(let error):
                        XCTAssertTrue(error.localizedDescription.contains("中继"),
                                      "must parse structured relay error JSON before exit, got: \(error.localizedDescription)")
                    }
                    done.fulfill()
                }, exited: { XCTFail("never ready") })
            }
            wait(for: [done], timeout: 3)
        }
    }

    func testConcurrentStdoutBurstStopAndRestartNeverCrash() throws {
        let (dir, executable) = try script("""
        read config
        printf '%s\\n' '{"port":12345,"path":"relay"}'
        i=0
        while [ "$i" -lt 400 ]; do
            printf 'log-line-%04d-xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx\\n' "$i"
            i=$((i + 1))
        done
        sleep 5
        """)
        defer { try? FileManager.default.removeItem(at: dir) }
        let q = DispatchQueue(label: "test.tailcat.stress")
        let f = TailcatForward(queue: q, executable: executable)
        for i in 0..<15 {
            let ready = expectation(description: "ready \(i)")
            q.async {
                f.start(address: self.address, port: 12345, completion: { r in
                    if case .failure(let e) = r { XCTFail("run \(i) failed: \(e.localizedDescription)") }
                    ready.fulfill()
                }, exited: {})
            }
            wait(for: [ready], timeout: 5)
            // Let post-ready stdout burst run briefly while racing stop() and immediate restart.
            usleep(10_000)
            q.sync { f.stop() }
        }

        let src = try LoomSource.read("TailcatForward.swift", target: "LoomKit")
        XCTAssertFalse(src.contains("readabilityHandler"), "TailcatForward must use DispatchSourceRead instead of readabilityHandler")
        XCTAssertTrue(src.contains("DispatchSource.makeReadSource("))
        XCTAssertTrue(src.contains("source.setCancelHandler"))
        XCTAssertTrue(src.contains("try? outHandle.close()"))
    }

}
