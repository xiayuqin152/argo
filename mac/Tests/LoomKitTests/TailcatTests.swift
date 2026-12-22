import Dispatch
import Foundation
#if canImport(Network)
import Network
#endif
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

    private func waitForFile(_ url: URL, timeout: TimeInterval = 3) -> Bool {
        let deadline = Date().addingTimeInterval(timeout)
        while Date() < deadline {
            if FileManager.default.fileExists(atPath: url.path) { return true }
            Thread.sleep(forTimeInterval: 0.01)
        }
        return FileManager.default.fileExists(atPath: url.path)
    }

    func testWithEndpointDirectUsesHostAddressWithoutSpawningHelper() async throws {
        let h = host()
        let q = DispatchQueue(label: "test.tailcat.withEndpoint.direct")
        let missing = FileManager.default.temporaryDirectory.appendingPathComponent("missing-helper-\(UUID().uuidString)")
        var dialed: (String, Int)?
        let value = try await TailcatForward.withEndpoint(host: h, tailcatAddress: nil, queue: q, executable: missing) { dialHost, dialPort in
            dialed = (dialHost, dialPort)
            return "direct-ok"
        }
        XCTAssertEqual(value, "direct-ok")
        XCTAssertEqual(dialed?.0, h.address)
        XCTAssertEqual(dialed?.1, h.gatewayPort)
    }

    func testWithEndpointTailcatMissingCredentialThrowsWithoutDialing() async throws {
        var h = host()
        h.transport = .tailcat
        let q = DispatchQueue(label: "test.tailcat.withEndpoint.missingCred")
        let missing = FileManager.default.temporaryDirectory.appendingPathComponent("missing-helper-\(UUID().uuidString)")
        var invoked = false
        do {
            _ = try await TailcatForward.withEndpoint(host: h, tailcatAddress: nil, queue: q, executable: missing) { _, _ in
                invoked = true
                return "unexpected"
            }
            XCTFail("expected missing Tailcat credential error")
        } catch {
            XCTAssertFalse(invoked, "operation must not run when Tailcat credential is absent")
            XCTAssertTrue(error.localizedDescription.contains("Tailcat 凭据"), error.localizedDescription)
        }
    }

    func testWithEndpointTailcatForwardsLoopbackAndStopsHelperOnReturnErrorAndCancel() async throws {
        var h = host()
        h.transport = .tailcat
        let q = DispatchQueue(label: "test.tailcat.withEndpoint.tailcat")

        // 1) Normal return: yields 127.0.0.1:<readyPort> and stops helper on return.
        do {
            let markerDir = FileManager.default.temporaryDirectory.appendingPathComponent("argo-tailcat-stop-ret-\(UUID().uuidString)")
            try FileManager.default.createDirectory(at: markerDir, withIntermediateDirectories: false)
            defer { try? FileManager.default.removeItem(at: markerDir) }
            let stopped = markerDir.appendingPathComponent("stopped")
            let (dir, executable) = try script("""
            DONE='\(stopped.path)'
            trap 'printf stopped > "$DONE"; exit 0' TERM INT
            trap 'printf stopped > "$DONE"' EXIT
            read config
            printf '%s\\n' '{"port":41234,"path":"relay"}'
            while read line; do :; done
            """)
            defer { try? FileManager.default.removeItem(at: dir) }

            var dialed: (String, Int)?
            let out = try await TailcatForward.withEndpoint(host: h, tailcatAddress: address, queue: q, executable: executable) { dialHost, dialPort in
                dialed = (dialHost, dialPort)
                return 42
            }
            XCTAssertEqual(out, 42)
            XCTAssertEqual(dialed?.0, "127.0.0.1")
            XCTAssertEqual(dialed?.1, 41234)
            XCTAssertTrue(waitForFile(stopped), "helper must be stopped after normal return")
        }

        // 2) Operation throws: propagates error and stops helper.
        do {
            let markerDir = FileManager.default.temporaryDirectory.appendingPathComponent("argo-tailcat-stop-err-\(UUID().uuidString)")
            try FileManager.default.createDirectory(at: markerDir, withIntermediateDirectories: false)
            defer { try? FileManager.default.removeItem(at: markerDir) }
            let stopped = markerDir.appendingPathComponent("stopped")
            let (dir, executable) = try script("""
            DONE='\(stopped.path)'
            trap 'printf stopped > "$DONE"; exit 0' TERM INT
            trap 'printf stopped > "$DONE"' EXIT
            read config
            printf '%s\\n' '{"port":41235,"path":"direct"}'
            while read line; do :; done
            """)
            defer { try? FileManager.default.removeItem(at: dir) }

            do {
                _ = try await TailcatForward.withEndpoint(host: h, tailcatAddress: address, queue: q, executable: executable) { dialHost, dialPort -> Int in
                    XCTAssertEqual(dialHost, "127.0.0.1")
                    XCTAssertEqual(dialPort, 41235)
                    throw LoomError.message("probe-failed")
                }
                XCTFail("expected operation error")
            } catch let error as LoomError {
                XCTAssertEqual(error, .message("probe-failed"))
            }
            XCTAssertTrue(waitForFile(stopped), "helper must be stopped after operation error")
        }

        // 3) Task cancelled while operation is running: stops helper and throws CancellationError.
        do {
            let markerDir = FileManager.default.temporaryDirectory.appendingPathComponent("argo-tailcat-stop-opcancel-\(UUID().uuidString)")
            try FileManager.default.createDirectory(at: markerDir, withIntermediateDirectories: false)
            defer { try? FileManager.default.removeItem(at: markerDir) }
            let stopped = markerDir.appendingPathComponent("stopped")
            let (dir, executable) = try script("""
            DONE='\(stopped.path)'
            trap 'printf stopped > "$DONE"; exit 0' TERM INT
            trap 'printf stopped > "$DONE"' EXIT
            read config
            printf '%s\\n' '{"port":41236,"path":"relay"}'
            while read line; do :; done
            """)
            defer { try? FileManager.default.removeItem(at: dir) }

            let entered = DispatchSemaphore(value: 0)
            let task = Task {
                try await TailcatForward.withEndpoint(host: h, tailcatAddress: self.address, queue: q, executable: executable) { dialHost, dialPort in
                    XCTAssertEqual(dialHost, "127.0.0.1")
                    XCTAssertEqual(dialPort, 41236)
                    entered.signal()
                    try await Task.sleep(nanoseconds: 10_000_000_000)
                }
            }
            XCTAssertEqual(entered.wait(timeout: .now() + 3), .success)
            task.cancel()
            do {
                try await task.value
                XCTFail("expected cancellation")
            } catch is CancellationError {
                // expected
            }
            XCTAssertTrue(waitForFile(stopped), "helper must be stopped on task cancellation during operation")
        }

        // 4) Task cancelled while helper is still starting: stops helper and throws CancellationError.
        do {
            let markerDir = FileManager.default.temporaryDirectory.appendingPathComponent("argo-tailcat-stop-startcancel-\(UUID().uuidString)")
            try FileManager.default.createDirectory(at: markerDir, withIntermediateDirectories: false)
            defer { try? FileManager.default.removeItem(at: markerDir) }
            let started = markerDir.appendingPathComponent("started")
            let stopped = markerDir.appendingPathComponent("stopped")
            let (dir, executable) = try script("""
            STARTED='\(started.path)'
            DONE='\(stopped.path)'
            trap 'printf stopped > "$DONE"; exit 0' TERM INT
            trap 'printf stopped > "$DONE"' EXIT
            read config
            printf started > "$STARTED"
            while read line; do :; done
            """)
            defer { try? FileManager.default.removeItem(at: dir) }

            let task = Task {
                try await TailcatForward.withEndpoint(host: h, tailcatAddress: self.address, queue: q, executable: executable) { _, _ in
                    XCTFail("operation must not run after startup cancellation")
                }
            }
            XCTAssertTrue(waitForFile(started), "helper should start before cancellation")
            task.cancel()
            do {
                try await task.value
                XCTFail("expected cancellation")
            } catch is CancellationError {
                // expected
            }
            XCTAssertTrue(waitForFile(stopped), "helper must be stopped on task cancellation during startup")
        }
    }

    func testDoctorAndDiagExportRouteTailcatHostsThroughWithEndpoint() throws {
        let gateway = try LoomSource.read("DoctorGateway.swift", target: "LoomKit")
        let inspect = try LoomSource.slice(gateway, from: "public static func inspect(", to: "public static func fetch(")
        XCTAssertTrue(inspect.contains("tailcatAddress: String? = nil"), inspect)
        XCTAssertTrue(inspect.contains("TailcatForward.withEndpoint(host: host, tailcatAddress: tailcatAddress, queue: queue)"), inspect)
        XCTAssertTrue(inspect.contains("GatewayEndpoint(host: dialHost, port: dialPort, fingerprint: base.fingerprint)"), inspect)

        let fetch = try LoomSource.slice(gateway, from: "public static func fetch(", to: "private static func get(")
        XCTAssertTrue(fetch.contains("what: String, tailcatAddress: String? = nil"), fetch)
        XCTAssertTrue(fetch.contains("TailcatForward.withEndpoint(host: host, tailcatAddress: tailcatAddress, queue: queue)"), fetch)
        XCTAssertTrue(fetch.contains("GatewayEndpoint(host: dialHost, port: dialPort, fingerprint: base.fingerprint)"), fetch)

        let checks = try LoomSource.read("DoctorChecks.swift")
        let run = try LoomSource.slice(checks, from: "func run(host: LoomHost?) async {", to: "var text: String {")
        XCTAssertTrue(run.contains("host.transport == .tailcat"), run)
        XCTAssertTrue(run.contains("TailcatCredentialStore.read(hostID)"), run)
        XCTAssertTrue(run.contains("DoctorGateway.inspect(host: host, token: token, tailcatAddress: tailcatAddress)"), run)

        let diag = try LoomSource.read("DiagExport.swift")
        let part = try LoomSource.slice(diag, from: "private static func part(", to: "private static func shellLog(")
        XCTAssertTrue(part.contains("host.transport == .tailcat"), part)
        XCTAssertTrue(part.contains("TailcatCredentialStore.read(host.id)"), part)
        XCTAssertTrue(part.contains("tailcatAddress: tailcatAddress)"), part)
    }

    func testPairingCodeExtractAndTailcatRepairClashCheck() throws {
        let secret = Base64URL.encode(Data(repeating: 4, count: 16))
        let directText = "argo1:dev.example:12345:\(fingerprint):\(secret)"
        let legacyText = "loom1:dev.example:12345:\(fingerprint):\(secret)"
        let direct = try XCTUnwrap(PairingCode.extract(from: "prompt$ \(directText)\n"))
        XCTAssertEqual(direct.host, "dev.example")
        XCTAssertEqual(direct.port, 12345)
        XCTAssertEqual(direct.secret, secret)

        let legacy = try XCTUnwrap(PairingCode.extract(from: legacyText))
        XCTAssertEqual(legacy, direct)

        let tcWithPair = try envelope([
            "address": address,
            "host": "dev.example",
            "port": 12345,
            "fingerprint": fingerprint,
            "pair": directText,
        ])
        XCTAssertEqual(PairingCode.extract(from: "连接码：\n\(tcWithPair)"), direct)

        let tcWithoutPair = try envelope([
            "address": address,
            "host": "dev.example",
            "port": 12345,
            "fingerprint": fingerprint,
        ])
        XCTAssertNil(PairingCode.extract(from: tcWithoutPair))
        XCTAssertNil(PairingCode.extract(from: "not a pairing code"))
        // Must match GatewayPairing.pair(text:name:) dispatch order: an invalid
        // argotc1: envelope does not fall back to a trailing argo1: token.
        XCTAssertNil(PairingCode.extract(from: "\(TailcatCode.prefix)invalid \(directText)"))

        // Re-pairing an existing host via argotc1: (existing == nil) must match
        // the saved host by (address, port) so its own name never self-clashes,
        // while clashing names and empty-name displayName collisions are caught.
        let savedDev = host()
        let savedOther = LoomHost(name: "other", address: "other.example", gatewayPort: 6779,
                                  fingerprint: fingerprint, deviceID: String(repeating: "b", count: 32))
        let savedIPNamed = LoomHost(name: "198.51.100.20", address: "box.example", gatewayPort: 6779,
                                    fingerprint: fingerprint, deviceID: String(repeating: "c", count: 32))
        let allHosts = [savedDev, savedOther, savedIPNamed]

        let extracted = try XCTUnwrap(PairingCode.extract(from: tcWithPair))
        var sameHostProbe = allHosts.first {
            $0.address.caseInsensitiveCompare(extracted.host) == .orderedSame && $0.gatewayPort == extracted.port
        } ?? LoomHost(name: "", address: extracted.host, gatewayPort: extracted.port, fingerprint: "", deviceID: "")
        sameHostProbe.name = savedDev.name
        sameHostProbe.address = extracted.host
        sameHostProbe.gatewayPort = extracted.port
        XCTAssertNil(HostNames.clash(sameHostProbe, in: allHosts), "re-pairing via argotc1: must not clash with itself")

        var renamedClashProbe = sameHostProbe
        renamedClashProbe.name = savedOther.name
        XCTAssertEqual(HostNames.clash(renamedClashProbe, in: allHosts)?.id, savedOther.id)

        let newIPCode = "argo1:198.51.100.20:6779:\(fingerprint):\(secret)"
        let newIPParsed = try XCTUnwrap(PairingCode.extract(from: newIPCode))
        let emptyNameProbe = LoomHost(name: "", address: newIPParsed.host, gatewayPort: newIPParsed.port,
                                      fingerprint: "", deviceID: "")
        XCTAssertEqual(HostNames.clash(emptyNameProbe, in: allHosts)?.id, savedIPNamed.id,
                       "empty name falls back to address displayName and must be checked before pairing")
    }

    func testPairingPrewriteValidationAndCancellationWiring() throws {
        let pairing = try LoomSource.read("PairingView.swift")
        let pairBody = try LoomSource.slice(pairing, from: "private func pair()", to: "enum PairingQR")
        XCTAssertTrue(pairBody.contains("PairingCode.extract(from: code)"), pairBody)
        XCTAssertFalse(pairBody.contains("TailcatCredentialStore.save("),
                       "PairingView must not write Tailcat credentials before HostStore.savePairing validates")
        XCTAssertTrue(pairBody.contains("try store.savePairing(host, token: credential.token, tailcatAddress: tailcatAddress)"), pairBody)
        let cancelCatch = try XCTUnwrap(pairBody.range(of: "catch is CancellationError {")).lowerBound
        let errorCatch = try XCTUnwrap(pairBody.range(of: "self.error = PairingReachability.message(for: error, code: code)")).lowerBound
        XCTAssertLessThan(cancelCatch, errorCatch)

        let store = try LoomSource.read("HostStore.swift")
        let savePairing = try LoomSource.slice(store, from: "func savePairing(", to: "/// Deletes the host")
        XCTAssertTrue(savePairing.contains("tailcatAddress: String? = nil"), savePairing)
        let writableIdx = try XCTUnwrap(savePairing.range(of: "try archive.requireWritable()")).lowerBound
        let validateIdx = try XCTUnwrap(savePairing.range(of: "try host.validate()")).lowerBound
        let clashIdx = try XCTUnwrap(savePairing.range(of: "HostNames.clash(named, in: hosts)")).lowerBound
        let tcValidIdx = try XCTUnwrap(savePairing.range(of: "TailcatCode.validAddress(tailcatAddress)")).lowerBound
        let devSaveIdx = try XCTUnwrap(savePairing.range(of: "try DeviceTokenStore.save(token, for: host.id)")).lowerBound
        let tcSaveIdx = try XCTUnwrap(savePairing.range(of: "try TailcatCredentialStore.save(tailcatAddress, for: host.id)")).lowerBound
        let hostSaveIdx = try XCTUnwrap(savePairing.range(of: "try save(host)")).lowerBound
        let tcDeleteIdx = try XCTUnwrap(savePairing.range(of: "TailcatCredentialStore.delete(host.id)")).lowerBound
        XCTAssertLessThan(writableIdx, devSaveIdx)
        XCTAssertLessThan(validateIdx, devSaveIdx)
        XCTAssertLessThan(clashIdx, devSaveIdx)
        XCTAssertLessThan(tcValidIdx, devSaveIdx)
        XCTAssertLessThan(devSaveIdx, tcSaveIdx)
        XCTAssertLessThan(tcSaveIdx, hostSaveIdx)
        XCTAssertLessThan(hostSaveIdx, tcDeleteIdx)
        XCTAssertTrue(savePairing.contains("if tailcatAddress == nil && host.transport == .direct"))

        let gateway = try LoomSource.read("GatewayConnection.swift", target: "LoomKit")
        let pairFn = try LoomSource.slice(gateway, from: "public enum GatewayPairing", to: "\n#endif")
        XCTAssertTrue(pairFn.contains("withTaskCancellationHandler"), pairFn)
        XCTAssertTrue(pairFn.contains("OpenerBox"), pairFn)
        XCTAssertTrue(pairFn.contains("box.cancel()"), pairFn)
        XCTAssertTrue(pairFn.contains("opener?.cancel()"), pairFn)
        XCTAssertTrue(pairFn.contains("if box.isCancelled || Task.isCancelled"), pairFn)
        XCTAssertTrue(pairFn.contains("opened.connection.cancel()"), pairFn)
    }

    func testHostEditorEditPrewriteValidationWiring() throws {
        let editor = try LoomSource.read("HostEditor.swift")
        XCTAssertFalse(editor.contains("TailcatCredentialStore.save("),
                       "HostEditor must not write Tailcat credentials before HostStore.saveEdit validates")
        XCTAssertFalse(editor.contains("TailcatCredentialStore.read("),
                       "HostEditor must delegate existing Tailcat credential checks to HostStore.saveEdit")
        XCTAssertTrue(editor.contains("try HostStore.shared.saveEdit(host, tailcatAddress: tailcatAddress)"), editor)

        let store = try LoomSource.read("HostStore.swift")
        let saveEdit = try LoomSource.slice(store, from: "func saveEdit(", to: "/// Stores a fresh pairing:")
        XCTAssertTrue(saveEdit.contains("tailcatAddress: String? = nil"), saveEdit)
        let writableIdx = try XCTUnwrap(saveEdit.range(of: "try archive.requireWritable()")).lowerBound
        let validateIdx = try XCTUnwrap(saveEdit.range(of: "try named.validate()")).lowerBound
        let clashIdx = try XCTUnwrap(saveEdit.range(of: "HostNames.clash(named, in: hosts)")).lowerBound
        let tcValidIdx = try XCTUnwrap(saveEdit.range(of: "TailcatCode.validAddress(tailcatAddress)")).lowerBound
        let tcSaveIdx = try XCTUnwrap(saveEdit.range(of: "try TailcatCredentialStore.save(tailcatAddress, for: named.id)")).lowerBound
        let tcReadIdx = try XCTUnwrap(saveEdit.range(of: "TailcatCredentialStore.read(named.id) == nil")).lowerBound
        let hostSaveIdx = try XCTUnwrap(saveEdit.range(of: "try save(named)")).lowerBound
        XCTAssertLessThan(writableIdx, tcSaveIdx)
        XCTAssertLessThan(validateIdx, tcSaveIdx)
        XCTAssertLessThan(clashIdx, tcSaveIdx)
        XCTAssertLessThan(tcValidIdx, tcSaveIdx)
        XCTAssertLessThan(tcSaveIdx, hostSaveIdx)
        XCTAssertLessThan(clashIdx, tcReadIdx)
        XCTAssertLessThan(tcReadIdx, hostSaveIdx)
    }

    #if canImport(Network)
    func testGatewayPairingPairCancelsPromptlyAgainstSilentListener() async throws {
        let queue = DispatchQueue(label: "test.gateway.pair.cancel")
        let params = NWParameters.tcp
        params.requiredLocalEndpoint = .hostPort(host: .ipv4(.loopback), port: .any)
        params.requiredInterfaceType = .loopback
        let listener = try NWListener(using: params)

        final class ListenerState: @unchecked Sendable {
            private let lock = NSLock()
            private var connections: [NWConnection] = []
            private var accepted = false
            private var acceptedWaiter: CheckedContinuation<Void, Never>?

            func add(_ conn: NWConnection) {
                let waiter: CheckedContinuation<Void, Never>? = lock.withLock {
                    connections.append(conn)
                    accepted = true
                    let w = acceptedWaiter
                    acceptedWaiter = nil
                    return w
                }
                waiter?.resume()
            }

            func waitForAccept(queue: DispatchQueue, timeout: TimeInterval) async {
                await withCheckedContinuation { (c: CheckedContinuation<Void, Never>) in
                    let alreadyAccepted: Bool = lock.withLock {
                        if accepted { return true }
                        acceptedWaiter = c
                        return false
                    }
                    if alreadyAccepted {
                        c.resume()
                        return
                    }
                    queue.asyncAfter(deadline: .now() + timeout) {
                        let waiter: CheckedContinuation<Void, Never>? = self.lock.withLock {
                            let w = self.acceptedWaiter
                            self.acceptedWaiter = nil
                            return w
                        }
                        waiter?.resume()
                    }
                }
            }

            func cancelAll() {
                let all: [NWConnection] = lock.withLock {
                    let copy = connections
                    connections.removeAll()
                    return copy
                }
                for c in all { c.cancel() }
            }
        }

        let state = ListenerState()
        defer {
            listener.cancel()
            state.cancelAll()
        }

        let port: UInt16 = try await withCheckedThrowingContinuation { continuation in
            final class Once: @unchecked Sendable {
                private let lock = NSLock()
                private var done = false
                func claim() -> Bool {
                    lock.withLock {
                        guard !done else { return false }
                        done = true
                        return true
                    }
                }
            }
            let once = Once()
            listener.stateUpdateHandler = { status in
                switch status {
                case .ready:
                    guard once.claim() else { return }
                    listener.stateUpdateHandler = nil
                    if let port = listener.port?.rawValue {
                        continuation.resume(returning: port)
                    } else {
                        continuation.resume(throwing: LoomError.message("listener ready without port"))
                    }
                case .failed(let error):
                    guard once.claim() else { return }
                    listener.stateUpdateHandler = nil
                    continuation.resume(throwing: error)
                case .cancelled:
                    guard once.claim() else { return }
                    listener.stateUpdateHandler = nil
                    continuation.resume(throwing: CancellationError())
                default:
                    break
                }
            }
            listener.newConnectionHandler = { conn in
                conn.start(queue: queue)
                state.add(conn)
            }
            listener.start(queue: queue)
        }

        let secret = Base64URL.encode(Data(repeating: 5, count: 16))
        let code = try PairingCode(parsing: "argo1:127.0.0.1:\(port):\(fingerprint):\(secret)")

        let pairTask = Task {
            try await GatewayPairing.pair(code, name: "test-mac")
        }
        await state.waitForAccept(queue: queue, timeout: 2)
        let cancelledAt = Date()
        pairTask.cancel()

        do {
            _ = try await pairTask.value
            XCTFail("expected CancellationError when pairing task is cancelled")
        } catch is CancellationError {
            XCTAssertLessThan(Date().timeIntervalSince(cancelledAt), 3.0,
                              "GatewayPairing.pair must cancel promptly without waiting for the 15 s timeout")
        }
    }
    #endif

}
