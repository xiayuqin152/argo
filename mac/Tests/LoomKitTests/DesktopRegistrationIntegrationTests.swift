import Foundation
import XCTest
#if canImport(FoundationNetworking)
import FoundationNetworking
#endif
@testable import LoomKit

/// The handshake the production transport sends, asserted without a daemon.
@MainActor
final class DesktopRegistrationHandshakeTests: XCTestCase {
    func testHandshakeCarriesExactOriginAndBearerAndNothingElse() async {
        let token = String(repeating: "c", count: 64)
        let request = WebSocketRegistrationTransport.handshakeRequest(port: 51001, token: token)
        XCTAssertEqual(request.url?.absoluteString, "ws://127.0.0.1:51001/api/hosts/register")
        XCTAssertNil(request.url?.query, "?t= is refused by the local guard")
        XCTAssertEqual(request.value(forHTTPHeaderField: "Origin"), "http://127.0.0.1:51001")
        XCTAssertEqual(request.value(forHTTPHeaderField: "Authorization"), "Bearer \(token)")
        XCTAssertNil(request.value(forHTTPHeaderField: "Cookie"), "cookies cannot register routes")
    }
}

/// Opt-in real-daemon test for the native registration channel on the
/// platform's URLSessionWebSocketTask. It is skipped unless
/// `LOOM_DESKTOP_REGISTER_PORT` and `LOOM_DESKTOP_REGISTER_TOKEN` name a
/// running `loomd serve --local`. On Linux the test is also skipped when the
/// system libcurl has no WebSocket support (swift-corelibs-foundation reports
/// "WebSockets not supported by libcurl"); the registration messages are then
/// verified against the real daemon from Go (cmd/loomd/desktop_swift_test.go).
private final class DirectoryBox: @unchecked Sendable {
    var value: [[String: Any]] = []
}

@MainActor
final class DesktopRegistrationIntegrationTests: XCTestCase {
    private func environment() throws -> (port: Int, token: String) {
        let info = ProcessInfo.processInfo.environment
        guard let raw = info["LOOM_DESKTOP_REGISTER_PORT"], let port = Int(raw),
              (1...65535).contains(port),
              let token = info["LOOM_DESKTOP_REGISTER_TOKEN"], token.count == 64 else {
            throw XCTSkip("LOOM_DESKTOP_REGISTER_PORT/TOKEN 未提供；真实 Argo 登记未请求")
        }
        return (port, token)
    }

    /// A correct handshake must open on this platform. Without that control, a
    /// refused handshake in the tests below could be any client failure.
    private func requireWebSocketSupport(port: Int, token: String) async throws {
        let result = await attempt(WebSocketRegistrationTransport.handshakeRequest(port: port, token: token))
        if let message = result.closeMessage, message.contains("not supported by libcurl") {
            throw XCTSkip("本平台的 URLSessionWebSocketTask 不可用：\(message)")
        }
        XCTAssertTrue(result.opened, "the control handshake did not open: \(result.closeMessage ?? "nil")")
    }

    private func directory(port: Int, token: String) -> [[String: Any]] {
        guard let url = URL(string: "http://127.0.0.1:\(port)/api/hosts") else { return [] }
        var request = URLRequest(url: url, cachePolicy: .reloadIgnoringLocalCacheData, timeoutInterval: 3)
        request.setValue("Bearer \(token)", forHTTPHeaderField: "Authorization")
        let session = URLSession(configuration: .ephemeral)
        let semaphore = DispatchSemaphore(value: 0)
        let box = DirectoryBox()
        session.dataTask(with: request) { data, _, _ in
            if let data, let list = try? JSONSerialization.jsonObject(with: data) as? [[String: Any]] {
                box.value = list
            }
            semaphore.signal()
        }.resume()
        _ = semaphore.wait(timeout: .now() + 5)
        return box.value
    }

    private func waitForDirectory(port: Int, token: String, timeout: TimeInterval,
                                  matches: @escaping ([[String: Any]]) -> Bool) async -> Bool {
        let deadline = Date().addingTimeInterval(timeout)
        while Date() < deadline {
            if matches(directory(port: port, token: token)) { return true }
            try? await Task.sleep(nanoseconds: 100_000_000)
        }
        return false
    }

    func testRealLocalDaemonAcceptsNativeRegistration() async throws {
        let (port, token) = try environment()
        try await requireWebSocketSupport(port: port, token: token)
        let hostID = UUID()
        let opened = expectation(description: "registration opens")
        let reply = expectation(description: "register reply")
        var replyOK = false
        let coordinator = DesktopRegistrationCoordinator { port, token in
            WebSocketRegistrationTransport(port: port, token: token)
        }
        coordinator.onOpen = { opened.fulfill() }
        coordinator.onReply = { _, ok, _ in
            replyOK = ok
            reply.fulfill()
        }
        coordinator.handle(.online(DesktopHostRegistration(
            hostID: hostID, kind: .local, name: "本机",
            endpoint: "127.0.0.1:\(port)", bearer: token, capabilities: [])))
        await fulfillment(of: [opened, reply], timeout: 5)
        XCTAssertTrue(replyOK)

        let listed = await waitForDirectory(port: port, token: token, timeout: 2) { rows in
            rows.contains {
                ($0["id"] as? String)?.lowercased() == hostID.uuidString.lowercased()
                    && ($0["kind"] as? String) == "local"
                    && ($0["state"] as? String) == "online"
            }
        }
        XCTAssertTrue(listed, "real directory did not list the Swift-declared local host")

        coordinator.stop()
        let removed = await waitForDirectory(port: port, token: token, timeout: 2) { rows in
            !rows.contains { ($0["id"] as? String)?.lowercased() == hostID.uuidString.lowercased() }
        }
        XCTAssertTrue(removed, "closing the native channel must revoke the route")
    }

    /// Runs one handshake and reports whether it opened and why it closed.
    private func attempt(_ request: URLRequest) async -> (opened: Bool, closeMessage: String?) {
        let transport = WebSocketRegistrationTransport(request: request)
        let finished = expectation(description: "handshake settled")
        var settled = false
        var opened = false
        var closeMessage: String?
        func settle() {
            guard !settled else { return }
            settled = true
            finished.fulfill()
        }
        transport.onOpen = {
            opened = true
            settle()
        }
        transport.onClose = {
            closeMessage = $0
            settle()
        }
        transport.start()
        await fulfillment(of: [finished], timeout: 5)
        transport.stop()
        return (opened, closeMessage)
    }

    func testRealDaemonRejectsWrongOrMissingOrigin() async throws {
        let (port, token) = try environment()
        try await requireWebSocketSupport(port: port, token: token)
        for origin in [nil, "http://127.0.0.1:1"] as [String?] {
            var request = URLRequest(url: URL(string: "ws://127.0.0.1:\(port)/api/hosts/register")!)
            request.setValue("Bearer \(token)", forHTTPHeaderField: "Authorization")
            if let origin { request.setValue(origin, forHTTPHeaderField: "Origin") }
            let result = await attempt(request)
            XCTAssertFalse(result.opened, "origin \(origin ?? "nil") must not open")
            XCTAssertNotNil(result.closeMessage)
        }
    }

    func testRealDaemonRejectsCookieAndQueryToken() async throws {
        let (port, token) = try environment()
        try await requireWebSocketSupport(port: port, token: token)
        var request = URLRequest(url: URL(string: "ws://127.0.0.1:\(port)/api/hosts/register?t=\(token)")!)
        request.setValue("Bearer \(token)", forHTTPHeaderField: "Authorization")
        request.setValue("http://127.0.0.1:\(port)", forHTTPHeaderField: "Origin")
        request.setValue("loom_\(port)=\(token)", forHTTPHeaderField: "Cookie")
        let result = await attempt(request)
        XCTAssertFalse(result.opened, "the native registration channel must reject ?t= and cookies")
        XCTAssertNotNil(result.closeMessage)
    }
}
