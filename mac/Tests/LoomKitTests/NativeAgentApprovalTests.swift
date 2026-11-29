import Foundation
import XCTest
#if canImport(FoundationNetworking)
import FoundationNetworking
#endif
@testable import LoomKit

@MainActor
final class NativeAgentApprovalTests: XCTestCase {
    private let host = UUID(uuidString: "00000000-0000-0000-0000-000000000002")!
    private let token = String(repeating: "a", count: 64)
    private let cookie = String(repeating: "b", count: 64)
    private let key = String(repeating: "c", count: 64)

    private func request(_ action: String = "approve", id: String = "request1", hostID: UUID? = nil) throws -> NativeAgentApprovalRequest {
        try XCTUnwrap(NativeAgentApprovalRequest(body: ["hostID": (hostID ?? host).uuidString, "approvalID": id, "action": action]))
    }

    private func makeClient(_ responses: [(Int, [String: String], String)]) -> (NativeAgentApprovalClient, ApprovalFixture) {
        let fixture = ApprovalFixture(responses)
        ApprovalProtocol.install(fixture)
        let config = URLSessionConfiguration.ephemeral
        config.protocolClasses = [ApprovalProtocol.self]
        return (NativeAgentApprovalClient(hostID: host, port: 24261, token: token, configuration: config), fixture)
    }

    private var handshake: (Int, [String: String], String) {
        (303, ["Location": "/#loom-key=\(key)&loom-editor=unused", "Set-Cookie": "loom_24261=\(cookie); Path=/; HttpOnly; SameSite=Strict"], "")
    }

    private func body(_ request: URLRequest) -> Data? {
        if let data = request.httpBody { return data }
        guard let stream = request.httpBodyStream else { return nil }
        stream.open(); defer { stream.close() }
        var data = Data()
        var bytes = [UInt8](repeating: 0, count: 256)
        while true {
            let count = stream.read(&bytes, maxLength: bytes.count)
            if count < 0 { return nil }
            if count == 0 { return data }
            data.append(contentsOf: bytes.prefix(count))
        }
    }

    func testRequestAcceptsOnlyKnownActionAndOnePathSegment() throws {
        XCTAssertEqual(try request().path, "/api/agent-approvals/request1/approve")
        XCTAssertEqual(try request("reject").action, "reject")
        for id in ["", "../other", "a/b", "a?x=y", "a#z", String(repeating: "x", count: 129)] {
            XCTAssertNil(NativeAgentApprovalRequest(body: ["hostID": host.uuidString, "approvalID": id, "action": "approve"]))
        }
        XCTAssertNil(NativeAgentApprovalRequest(body: ["hostID": "self", "approvalID": "request1", "action": "approve"]))
        XCTAssertNil(NativeAgentApprovalRequest(body: ["hostID": host.uuidString, "approvalID": "request1", "action": "delete"]))
    }

    func testDecisionsUsePrivateTargetCredentialsAndExactStoredRequestIdentity() async throws {
        let (client, fixture) = makeClient([handshake, (200, [:], "{\"status\":\"executed\"}"), handshake, (200, [:], "{\"status\":\"rejected\"}")])
        defer { client.close() }
        for action in ["approve", "reject"] {
            let reply = await client.decide(try request(action), isCurrent: { true })
            XCTAssertEqual(reply.status, 200)
            for secret in [token, cookie, key] { XCTAssertFalse(reply.text.contains(secret)) }
        }
        let calls = fixture.requests
        XCTAssertEqual(calls.count, 4)
        XCTAssertEqual(calls[0].url?.query, "t=\(token)")
        XCTAssertNil(calls[0].value(forHTTPHeaderField: "Cookie"))
        XCTAssertEqual(calls[2].value(forHTTPHeaderField: "Cookie"), "loom_24261=\(cookie)")
        for (i, action) in [(1, "approve"), (3, "reject")] {
            XCTAssertEqual(calls[i].url?.absoluteString, "http://127.0.0.1:24261/api/agent-approvals/request1/\(action)")
            XCTAssertEqual(calls[i].httpMethod, "POST")
            XCTAssertEqual(body(calls[i]), Data("{}".utf8))
            XCTAssertNil(calls[i].value(forHTTPHeaderField: "Authorization"))
            XCTAssertEqual(calls[i].value(forHTTPHeaderField: "Cookie"), "loom_24261=\(cookie)")
            XCTAssertEqual(calls[i].value(forHTTPHeaderField: "X-Loom-Session"), key)
            XCTAssertEqual(calls[i].value(forHTTPHeaderField: "Origin"), "http://127.0.0.1:24261")
            XCTAssertEqual(calls[i].value(forHTTPHeaderField: "Sec-Fetch-Site"), "same-origin")
        }
    }

    func testHostMismatchAndStaleConnectionSendNoDecision() async throws {
        let (client, fixture) = makeClient([handshake])
        defer { client.close() }
        let wrong = await client.decide(try request(hostID: UUID()), isCurrent: { true })
        XCTAssertEqual(wrong.status, 403)
        XCTAssertEqual(fixture.requests.count, 0)
        var checks = 0
        let stale = await client.decide(try request(), isCurrent: { checks += 1; return checks == 1 })
        XCTAssertEqual(stale.status, 409)
        XCTAssertEqual(fixture.requests.count, 1)
        XCTAssertEqual(fixture.requests.first?.httpMethod, "GET")
    }

    func testInvalidHandshakeCannotSubmitOrExposeCredentials() async throws {
        for response in [(200, [:], ""), (303, ["Location": "http://other.invalid/#loom-key=\(key)"], ""), (303, ["Location": "/#loom-key=invalid"], "")] {
            let (client, fixture) = makeClient([response])
            let reply = await client.decide(try request(), isCurrent: { true })
            client.close()
            XCTAssertEqual(reply.status, 502)
            XCTAssertEqual(fixture.requests.count, 1)
            for secret in [token, cookie, key] { XCTAssertFalse(reply.text.contains(secret)) }
        }
    }

    func testDecisionFailureIsReturnedWithoutRetry() async throws {
        let (client, fixture) = makeClient([handshake, (400, [:], "{\"error\":\"already decided\"}")])
        defer { client.close() }
        let reply = await client.decide(try request(), isCurrent: { true })
        XCTAssertEqual(reply.status, 400)
        XCTAssertEqual(fixture.requests.count, 2)
        XCTAssertTrue(reply.text.contains("already decided"))
    }

    func testWindowRegistersOnlyTheTrustedMainFrameHandlerAndRetiresItsConnections() throws {
        let source = try LoomSource.read("LoomWindow.swift")
        let handler = try LoomSource.slice(source, from: "/// WebKit supplies the full frame request", to: "func userContentController(_ controller: WKUserContentController, didReceive message: WKScriptMessage) {")
        for text in ["LayoutBridgePolicy.accepts", "message.frameInfo.isMainFrame", "message.webView === webView", "message.frameInfo.request", "approvalDocument.accepts(frameRequest: frameRequest", "bound[request.hostID]", "target.link == .live", "approvalDocument.epoch == document", "approvalEpochs[request.hostID", "self.bound[request.hostID] === target", "replyHandler(reply.message, nil)"] {
            XCTAssertTrue(handler.contains(text), text)
        }
        XCTAssertTrue(source.contains("addScriptMessageHandler(WeakApprovalMessageHandler(self), contentWorld: .page, name: \"loomApproval\")"))
        XCTAssertTrue(source.contains("approvalClients.removeValue(forKey: id)?.close()"))
        XCTAssertTrue(source.contains("approvalDocument.begin(navigation: webView.load("))
        XCTAssertTrue(source.contains("approvalDocument.didStart(navigation: navigation)"))
        XCTAssertTrue(source.contains("approvalDocument.didCommit(navigation: navigation, url: webView.url)"))
        XCTAssertTrue(source.contains("approvalDocument.didFail(navigation: navigation)"))
        XCTAssertTrue(source.contains("NativeApprovalDocument.allowsNavigation(action.request"))
        XCTAssertTrue(source.contains("action.navigationType == .reload, action.sourceFrame.isMainFrame"))
        XCTAssertTrue(source.contains("approvalDocument.accepts(frameRequest: action.sourceFrame.request"))
        XCTAssertFalse(handler.contains("evaluate("))
        XCTAssertFalse(LayoutBridgePolicy.accepts(isMainFrame: false, scheme: "http", host: "127.0.0.1", originPort: 24260, localPort: 24260))
        XCTAssertFalse(LayoutBridgePolicy.accepts(isMainFrame: true, scheme: "http", host: "127.0.0.1", originPort: 24261, localPort: 24260))
        XCTAssertTrue(LayoutBridgePolicy.accepts(isMainFrame: true, scheme: "http", host: "127.0.0.1", originPort: 24260, localPort: 24260))
    }

    func testConcurrentHandshakesKeepEachCookiePairedWithItsOwnPageKey() async throws {
        let (client, fixture) = makeClient([])
        defer { client.close() }
        let firstRequest = try request(id: "cold-a")
        let secondRequest = try request("reject", id: "cold-b")
        let warmRequest = try request(id: "warm-a")
        let otherCookie = String(repeating: "d", count: 64)
        let otherKey = String(repeating: "e", count: 64)

        let first = Task { await client.decide(firstRequest, isCurrent: { true }) }
        await fixture.waitForRequests(1)
        let second = Task { await client.decide(secondRequest, isCurrent: { true }) }
        await fixture.waitForRequests(2)
        XCTAssertNil(fixture.requests[0].value(forHTTPHeaderField: "Cookie"))
        XCTAssertNil(fixture.requests[1].value(forHTTPHeaderField: "Cookie"))
        try fixture.respond(0, with: handshake)
        await fixture.waitForRequests(3)
        XCTAssertEqual(fixture.requests[2].value(forHTTPHeaderField: "Cookie"), "loom_24261=\(cookie)")
        XCTAssertEqual(fixture.requests[2].value(forHTTPHeaderField: "X-Loom-Session"), key)
        try fixture.respond(2, with: (200, [:], "{\"status\":\"executed\"}"))
        let firstReply = await first.value
        XCTAssertEqual(firstReply.status, 200)

        let warm = Task { await client.decide(warmRequest, isCurrent: { true }) }
        await fixture.waitForRequests(4)
        XCTAssertEqual(fixture.requests[3].value(forHTTPHeaderField: "Cookie"), "loom_24261=\(cookie)")
        try fixture.respond(1, with: (303, ["Location": "/#loom-key=\(otherKey)", "Set-Cookie": "loom_24261=\(otherCookie); Path=/; HttpOnly; SameSite=Strict"], ""))
        await fixture.waitForRequests(5)
        XCTAssertEqual(fixture.requests[4].value(forHTTPHeaderField: "Cookie"), "loom_24261=\(otherCookie)")
        XCTAssertEqual(fixture.requests[4].value(forHTTPHeaderField: "X-Loom-Session"), otherKey)
        try fixture.respond(4, with: (200, [:], "{\"status\":\"rejected\"}"))
        let secondReply = await second.value
        XCTAssertEqual(secondReply.status, 200)

        // No Set-Cookie: this response must reuse its GET's C0, even though
        // the other cold handshake has now cached C1 on the same MainActor.
        try fixture.respond(3, with: (303, ["Location": "/#loom-key=\(key)"], ""))
        await fixture.waitForRequests(6)
        let decision = fixture.requests[5]
        XCTAssertEqual(decision.value(forHTTPHeaderField: "Cookie"), "loom_24261=\(cookie)")
        XCTAssertEqual(decision.value(forHTTPHeaderField: "X-Loom-Session"), key)
        let paired = decision.value(forHTTPHeaderField: "Cookie") == "loom_24261=\(cookie)"
        try fixture.respond(5, with: (paired ? 200 : 401, [:], "{}"))
        let warmReply = await warm.value
        XCTAssertEqual(warmReply.status, 200)
        XCTAssertEqual(fixture.requests.count, 6)
        XCTAssertEqual(fixture.heldCount, 0)
    }
}

private final class ApprovalFixture: @unchecked Sendable {
    private let lock = NSLock()
    private var pending: [(Int, [String: String], String)]
    private var calls: [URLRequest] = []
    private var held: [Int: ApprovalProtocol] = [:]
    private var waiters: [(Int, CheckedContinuation<Void, Never>)] = []
    init(_ responses: [(Int, [String: String], String)]) { pending = responses }
    var requests: [URLRequest] { lock.lock(); defer { lock.unlock() }; return calls }
    var heldCount: Int { lock.lock(); defer { lock.unlock() }; return held.count }
    func start(_ item: ApprovalProtocol) {
        lock.lock()
        let index = calls.count
        calls.append(item.request)
        let reply = pending.isEmpty ? nil : pending.removeFirst()
        if reply == nil { held[index] = item }
        let ready = waiters.filter { $0.0 <= calls.count }
        waiters.removeAll { $0.0 <= calls.count }
        lock.unlock()
        for (_, continuation) in ready { continuation.resume() }
        if let reply { item.deliver(reply) }
    }
    func waitForRequests(_ count: Int) async {
        await withCheckedContinuation { continuation in
            lock.lock()
            if calls.count >= count { lock.unlock(); continuation.resume() }
            else { waiters.append((count, continuation)); lock.unlock() }
        }
    }
    func respond(_ index: Int, with reply: (Int, [String: String], String)) throws {
        lock.lock(); let item = held.removeValue(forKey: index); lock.unlock()
        try XCTUnwrap(item).deliver(reply)
    }
    func stop(_ item: ApprovalProtocol) {
        lock.lock(); defer { lock.unlock() }
        if let index = held.first(where: { $0.value === item })?.key { held.removeValue(forKey: index) }
    }
}

private final class ApprovalProtocol: URLProtocol, @unchecked Sendable {
    private static let lock = NSLock()
    private static var fixture: ApprovalFixture?
    private weak var owner: ApprovalFixture?
    static func install(_ value: ApprovalFixture) { lock.lock(); defer { lock.unlock() }; fixture = value }
    override class func canInit(with request: URLRequest) -> Bool { true }
    override class func canonicalRequest(for request: URLRequest) -> URLRequest { request }
    override func startLoading() {
        Self.lock.lock(); let fixture = Self.fixture; Self.lock.unlock()
        guard let fixture else { client?.urlProtocol(self, didFailWithError: URLError(.badServerResponse)); return }
        owner = fixture
        fixture.start(self)
    }
    func deliver(_ reply: (Int, [String: String], String)) {
        let response = HTTPURLResponse(url: request.url!, statusCode: reply.0, httpVersion: "HTTP/1.1", headerFields: reply.1)!
        client?.urlProtocol(self, didReceive: response, cacheStoragePolicy: .notAllowed)
        client?.urlProtocol(self, didLoad: Data(reply.2.utf8))
        client?.urlProtocolDidFinishLoading(self)
    }
    override func stopLoading() { owner?.stop(self) }
}
