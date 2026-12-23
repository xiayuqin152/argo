import Foundation
import XCTest
@testable import LoomKit
#if canImport(Network)
import Network
#endif

/// GW-F: the gateway closes a banned stranger at accept, so the Mac only sees
/// its TLS handshake hung up. The doctor says that this may be a ban and where
/// to lift it, instead of a plain "连不上".
final class DoctorGatewayFailureTests: XCTestCase {
    func testChecksForEachFirstStreamFailure() {
        let closed = GatewayError.handshakeClosed("TLS 握手时连接被关闭（-9806；\(GatewayHandshake.closedHint)）")
        for (error, gateway, pin, banHint) in [
            (closed, DoctorStatus.warn, DoctorStatus.unknown, true),
            (GatewayError.network("开发机拒绝连接"), .error, .unknown, false),
            (GatewayError.banned("x"), .ok, .ok, false),
            (GatewayError.fingerprintChanged, .ok, .error, false),
        ] as [(GatewayError, DoctorStatus, DoctorStatus, Bool)] {
            let checks = DoctorGatewayFailure.checks(gatewayLabel: "dev:6780", fingerprint: "fp", error: error)
            XCTAssertEqual(checks.map(\.id), ["mac.gateway", "mac.fingerprint"], "\(error)")
            XCTAssertEqual(checks.map(\.status), [gateway, pin], "\(error)")
            let text = checks[0].detail + (checks[0].remedy ?? "")
            XCTAssertEqual(text.contains("封禁") && text.contains("设置 › 网络 › 网关"), banHint, "\(error): \(text)")
        }
    }

    func testWhichCloseIsAHandshakeClose() {
        for (posix, tls, closed) in [
            (POSIXErrorCode.ECONNRESET.rawValue, nil, true),
            (POSIXErrorCode.ECONNREFUSED.rawValue, nil, false),
            (nil, -9805, true), (nil, -9806, true), (nil, -9800, false), (nil, nil, false),
        ] as [(Int32?, Int32?, Bool)] {
            XCTAssertEqual(GatewayHandshake.isClosed(posix: posix, tlsStatus: tls), closed, "posix \(String(describing: posix)) tls \(String(describing: tls))")
        }
    }

    /// The Network glue does not build on Linux: pin the two call sites.
    func testConnectorAndDoctorUseTheDecision() throws {
        let kit = URL(fileURLWithPath: #filePath).deletingLastPathComponent().deletingLastPathComponent()
            .deletingLastPathComponent().appendingPathComponent("Sources/LoomKit")
        let connection = try String(contentsOf: kit.appendingPathComponent("GatewayConnection.swift"), encoding: .utf8)
        let connector = try LoomSource.slice(connection, from: "final class StreamOpener", to: "private func readReply")
        XCTAssertTrue(connector.contains("else if error.closedInHandshake { finish(.failure(.handshakeClosed(describe(error)))) }"), connector)
        // describe keeps both the pairing sheet's unreachable texts and the ban hint.
        let describe = try LoomSource.slice(connection, from: "func describe(_ error: NWError)", to: "extension NWError")
        for text in ["PairingReachability.connectTimedOut", "PairingReachability.networkUnreachable", "（\\(GatewayHandshake.closedHint)）", "；\\(GatewayHandshake.closedHint)）"] {
            XCTAssertTrue(describe.contains(text), text)
        }
        let doctor = try String(contentsOf: kit.appendingPathComponent("DoctorGateway.swift"), encoding: .utf8)
        XCTAssertTrue(try LoomSource.slice(doctor, from: "} catch {", to: "mac.remoteReport")
            .contains("DoctorGatewayFailure.checks(gatewayLabel: host.gatewayLabel, fingerprint: host.fingerprint, error: error)"))
    }

    func testDoctorCancelResetsRunningAndCancelsGatewayProbes() throws {
        let checks = try LoomSource.read("DoctorChecks.swift")
        XCTAssertTrue(checks.contains("private var runGeneration: UInt64 = 0"))
        let run = try LoomSource.slice(checks, from: "func run(host: LoomHost?) async {", to: "var text: String {")
        XCTAssertTrue(run.contains("runGeneration &+= 1"), run)
        XCTAssertTrue(run.contains("let gen = runGeneration"), run)
        XCTAssertTrue(run.contains("defer { if runGeneration == gen { running = false } }"), run)
        XCTAssertGreaterThanOrEqual(run.components(separatedBy: "guard !Task.isCancelled, runGeneration == gen else { return }").count - 1, 7, run)
        let catchBody = try LoomSource.slice(run, from: "} catch {", to: "remote = DoctorGatewayResult(")
        XCTAssertTrue(catchBody.contains("guard !Task.isCancelled, runGeneration == gen else { return }"), catchBody)

        let gateway = try LoomSource.read("DoctorGateway.swift", target: "LoomKit")
        let inspect = try LoomSource.slice(gateway, from: "public static func inspect(", to: "public static func fetch(")
        XCTAssertTrue(inspect.contains("checks.append(try await burst("), inspect)

        let getFn = try LoomSource.slice(gateway, from: "private static func get(", to: "private static func burst(")
        XCTAssertTrue(getFn.contains("withTaskCancellationHandler"), getFn)
        XCTAssertTrue(getFn.contains("r?.cancel()"), getFn)
        XCTAssertTrue(getFn.contains("http.connection.cancel()"), getFn)

        let burstFn = try LoomSource.slice(gateway, from: "private static func burst(", to: "private static func open(")
        XCTAssertTrue(burstFn.contains("async throws -> DoctorCheck"), burstFn)
        XCTAssertTrue(burstFn.contains("withTaskCancellationHandler"), burstFn)
        XCTAssertTrue(burstFn.contains("for o in list { o.cancel() }"), burstFn)

        let openFn = try LoomSource.slice(gateway, from: "private static func open(", to: "private final class DoctorResponseReader")
        XCTAssertTrue(openFn.contains("withTaskCancellationHandler"), openFn)
        XCTAssertTrue(openFn.contains("o?.cancel()"), openFn)
        XCTAssertTrue(openFn.contains("if case .success(let opened) = result { opened.connection.cancel() }"), openFn)

        let reader = try LoomSource.slice(gateway, from: "private final class DoctorResponseReader", to: "#endif")
        XCTAssertTrue(reader.contains("func cancel()"), reader)
        XCTAssertTrue(reader.contains("finish(.failure(CancellationError()))"), reader)
        let readerStart = try LoomSource.slice(reader, from: "func start(path: String, token: String)", to: "private func receive()")
        XCTAssertTrue(readerStart.contains("guard !done else { return }"), readerStart)
    }
}

#if canImport(Network)
extension DoctorGatewayFailureTests {
    func testFetchCancelsPromptlyAgainstStalledListener() async throws {
        final class StalledPeerState: @unchecked Sendable {
            private let lock = NSLock()
            private var accepted = false
            private var connection: NWConnection?
            func accept(_ conn: NWConnection) -> Bool {
                lock.lock()
                defer { lock.unlock() }
                guard !accepted else { return false }
                accepted = true
                connection = conn
                return true
            }
            func cancel() {
                lock.lock()
                let conn = connection
                connection = nil
                lock.unlock()
                conn?.cancel()
            }
        }
        let queue = DispatchQueue(label: "loom.test.doctor.cancel")
        let params = NWParameters.tcp
        params.requiredLocalEndpoint = .hostPort(host: .ipv4(.loopback), port: .any)
        params.requiredInterfaceType = .loopback
        let listener = try NWListener(using: params)
        let ready = expectation(description: "stalled listener ready")
        let accepted = expectation(description: "stalled listener accepted connection")
        let peerClosed = expectation(description: "cancelled fetch closed peer socket")
        let peerState = StalledPeerState()
        listener.stateUpdateHandler = { state in
            if case .ready = state { ready.fulfill() }
            if case .failed(let error) = state { XCTFail("\(error)"); ready.fulfill() }
        }
        @Sendable func waitForPeerClose(_ conn: NWConnection) {
            conn.receive(minimumIncompleteLength: 1, maximumLength: 4096) { _, _, complete, error in
                if complete || error != nil {
                    peerClosed.fulfill()
                } else {
                    waitForPeerClose(conn)
                }
            }
        }
        listener.newConnectionHandler = { conn in
            guard peerState.accept(conn) else { conn.cancel(); return }
            conn.start(queue: queue)
            accepted.fulfill()
            waitForPeerClose(conn)
        }
        listener.start(queue: queue)
        defer {
            peerState.cancel()
            listener.cancel()
        }
        await fulfillment(of: [ready], timeout: 5)
        let port = Int(try XCTUnwrap(listener.port).rawValue)
        let host = LoomHost(name: "stalled", address: "127.0.0.1", gatewayPort: port,
                            fingerprint: Base64URL.encode(Data(repeating: 7, count: 32)), deviceID: "d1")
        let token = String(repeating: "a", count: 64)

        let started = Date()
        let task = Task {
            try await DoctorGateway.fetch(host: host, token: token, path: "/api/doctor",
                                          maxBytes: 4096, seconds: 30, what: "test")
        }
        await fulfillment(of: [accepted], timeout: 5)
        task.cancel()
        do {
            _ = try await task.value
            XCTFail("cancelled DoctorGateway.fetch must throw CancellationError")
        } catch is CancellationError {
            // Expected.
        }
        XCTAssertLessThan(Date().timeIntervalSince(started), 2.0, "fetch cancellation must not wait for 5s/30s timeouts")
        await fulfillment(of: [peerClosed], timeout: 5)
    }
}
#endif
