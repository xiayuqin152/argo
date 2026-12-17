import Foundation
import XCTest
@testable import LoomKit
#if canImport(Network)
import Network

/// Loopback-only transport tests for macOS. No real gateway, adb or Agent CLI.
final class TunnelChannelTests: XCTestCase {
    private let queue = DispatchQueue(label: "loom.test.channels")

    private func listen(_ accept: @escaping (NWConnection) -> Void) throws -> NWListener {
        let params = NWParameters.tcp
        params.requiredLocalEndpoint = .hostPort(host: .ipv4(.loopback), port: .any)
        params.requiredInterfaceType = .loopback
        let listener = try NWListener(using: params)
        let ready = expectation(description: "loopback listener ready")
        listener.stateUpdateHandler = { state in
            if case .ready = state { ready.fulfill() }
            if case .failed(let error) = state { XCTFail("\(error)"); ready.fulfill() }
        }
        listener.newConnectionHandler = { local in local.start(queue: self.queue); accept(local) }
        listener.start(queue: queue)
        wait(for: [ready], timeout: 5)
        return listener
    }

    private func spec(_ port: UInt16) throws -> MacCapChannelSpec {
        let request = try MacCapRequest.parse(["id": 1, "op": "channel.open", "args": [
            "name": "web", "kind": "from-mac", "target": "127.0.0.1:\(port)",
        ]]).get()
        return try MacCapChannelSpec(request)
    }

    func testReverseTransfersBufferedBytesAndCloseDisconnectsBothEnds() throws {
        let replied = expectation(description: "reply crosses attach")
        let targetClosed = expectation(description: "target disconnected")
        let gatewayClosed = expectation(description: "attach disconnected")
        let refused = expectation(description: "closed channel refuses new stream")
        let target = try listen { local in
            local.receive(minimumIncompleteLength: 4, maximumLength: 4) { data, _, _, error in
                XCTAssertNil(error)
                XCTAssertEqual(data, Data("ping".utf8))
                local.send(content: Data("pong".utf8), completion: .contentProcessed { error in
                    XCTAssertNil(error)
                    local.receive(minimumIncompleteLength: 1, maximumLength: 1) { _, _, complete, error in
                        XCTAssertTrue(complete || error != nil)
                        local.cancel()
                        targetClosed.fulfill()
                    }
                })
            }
        }
        defer { target.cancel() }
        let gateway = try listen { remote in
            remote.receive(minimumIncompleteLength: 4, maximumLength: 4) { data, _, _, error in
                XCTAssertNil(error)
                XCTAssertEqual(data, Data("pong".utf8))
                replied.fulfill()
                remote.receive(minimumIncompleteLength: 1, maximumLength: 1) { _, _, complete, error in
                    XCTAssertTrue(complete || error != nil)
                    remote.cancel()
                    gatewayClosed.fulfill()
                }
            }
        }
        defer { gateway.cancel() }
        let gatewayPort = try XCTUnwrap(gateway.port)
        let channels = TunnelChannels(queue: queue, host: UUID(), hostName: "test", ports: ArgoLocalPorts(), open: { op, stream, port, done in
            XCTAssertEqual(op, .attach)
            XCTAssertEqual(stream, "s1")
            XCTAssertNil(port)
            let remote = NWConnection(host: .ipv4(.loopback), port: gatewayPort, using: .tcp)
            remote.stateUpdateHandler = { state in
                if case .ready = state {
                    remote.stateUpdateHandler = nil
                    do {
                        let reply = try GatewayReply.parse(Data(#"{"ok":true}"#.utf8))
                        done(.success(OpenedStream(connection: remote, reply: reply, rest: Data("ping".utf8))))
                    } catch { XCTFail("\(error)") }
                }
            }
            remote.start(queue: self.queue)
        }, refuse: { stream, _ in XCTAssertEqual(stream, "s2"); refused.fulfill() })
        defer { queue.sync { channels.closeAll() } }
        let spec = try spec(XCTUnwrap(target.port).rawValue)
        queue.async {
            channels.open(spec) { result in if case .failure(let error) = result { XCTFail("\(error)") } }
            channels.reverse(stream: "s1", channel: "web")
        }
        wait(for: [replied], timeout: 5)
        queue.sync {
            channels.close("web")
            channels.reverse(stream: "s2", channel: "web")
        }
        wait(for: [targetClosed, gatewayClosed, refused], timeout: 5)
    }

    func testCloseWhileAttachIsPendingClosesTargetAndRejectsLateSuccess() throws {
        let pending = expectation(description: "attach requested")
        let targetClosed = expectation(description: "pending target disconnected")
        let lateClosed = expectation(description: "late attach disconnected")
        let target = try listen { local in
            local.receive(minimumIncompleteLength: 1, maximumLength: 1) { _, _, complete, error in
                XCTAssertTrue(complete || error != nil)
                local.cancel()
                targetClosed.fulfill()
            }
        }
        defer { target.cancel() }
        let gateway = try listen { remote in
            remote.receive(minimumIncompleteLength: 1, maximumLength: 1) { _, _, complete, error in
                XCTAssertTrue(complete || error != nil)
                remote.cancel()
                lateClosed.fulfill()
            }
        }
        defer { gateway.cancel() }
        var attach: ((Result<OpenedStream, GatewayError>) -> Void)?
        let channels = TunnelChannels(queue: queue, host: UUID(), hostName: "test", ports: ArgoLocalPorts(), open: { _, _, _, done in attach = done; pending.fulfill() },
                                      refuse: { _, reason in XCTFail(reason) })
        defer { queue.sync { channels.closeAll() } }
        let spec = try spec(XCTUnwrap(target.port).rawValue)
        queue.async {
            channels.open(spec) { result in if case .failure(let error) = result { XCTFail("\(error)") } }
            channels.reverse(stream: "s1", channel: "web")
        }
        wait(for: [pending], timeout: 5)
        queue.sync { channels.close("web") }
        wait(for: [targetClosed], timeout: 5)
        let remote = NWConnection(host: .ipv4(.loopback), port: try XCTUnwrap(gateway.port), using: .tcp)
        remote.stateUpdateHandler = { state in
            if case .ready = state {
                remote.stateUpdateHandler = nil
                do {
                    let reply = try GatewayReply.parse(Data(#"{"ok":true}"#.utf8))
                    attach?(.success(OpenedStream(connection: remote, reply: reply, rest: Data())))
                } catch { XCTFail("\(error)") }
            }
        }
        remote.start(queue: queue)
        defer { remote.cancel() }
        wait(for: [lateClosed], timeout: 5)
    }

    func testToMacListenerUsesConnectAndCloseCancelsPendingForward() throws {
        let port = try XCTUnwrap(Ports.bind(0))
        let request = try MacCapRequest.parse(["id": 1, "op": "channel.open", "args": [
            "name": "forward", "kind": "to-mac", "port": port,
        ]]).get()
        let spec = try MacCapChannelSpec(request)
        let ready = expectation(description: "forward listener ready")
        let pending = expectation(description: "gateway connect requested")
        let closed = expectation(description: "pending forward closed")
        let channels = TunnelChannels(queue: queue, host: UUID(), hostName: "test", ports: ArgoLocalPorts(), open: { op, stream, targetPort, _ in
            XCTAssertEqual(op, .connect)
            XCTAssertEqual(stream, "127.0.0.1")
            XCTAssertEqual(targetPort, port)
            pending.fulfill()
        }, refuse: { _, reason in XCTFail(reason) })
        defer { queue.sync { channels.closeAll() } }
        queue.async {
            channels.open(spec) { result in
                if case .failure(let error) = result { XCTFail("\(error)") }
                ready.fulfill()
            }
        }
        wait(for: [ready], timeout: 5)
        let local = NWConnection(host: .ipv4(.loopback), port: NWEndpoint.Port(rawValue: UInt16(port))!, using: .tcp)
        local.stateUpdateHandler = { state in
            if case .ready = state {
                local.stateUpdateHandler = nil
                local.receive(minimumIncompleteLength: 1, maximumLength: 1) { _, _, complete, error in
                    XCTAssertTrue(complete || error != nil)
                    closed.fulfill()
                }
            }
        }
        local.start(queue: queue)
        defer { local.cancel() }
        wait(for: [pending], timeout: 5)
        queue.sync { channels.close("forward") }
        wait(for: [closed], timeout: 5)
    }

    func testCancelOpeningWithNonMatchingTokenLeavesLiveChannelIntact() throws {
        let port = try XCTUnwrap(Ports.bind(0))
        let request = try MacCapRequest.parse(["id": 1, "op": "channel.open", "args": [
            "name": "forward", "kind": "to-mac", "port": port,
        ]]).get()
        let spec = try MacCapChannelSpec(request)
        let hostID = UUID()
        let ports = ArgoLocalPorts()
        let ready = expectation(description: "forward listener ready")
        let idempotentReady = expectation(description: "idempotent open succeeds")
        let flowConnected = expectation(description: "active flow connected")
        var flowClosed = false
        let channels = TunnelChannels(queue: queue, host: hostID, hostName: "test", ports: ports, open: { _, _, _, _ in
            flowConnected.fulfill()
        }, refuse: { _, reason in XCTFail(reason) })
        defer { queue.sync { channels.closeAll() } }

        let originalToken = UUID()
        queue.async {
            channels.open(spec, token: originalToken) { result in
                if case .failure(let error) = result { XCTFail("\(error)") }
                ready.fulfill()
            }
        }
        wait(for: [ready], timeout: 5)

        let local = NWConnection(host: .ipv4(.loopback), port: NWEndpoint.Port(rawValue: UInt16(port))!, using: .tcp)
        local.stateUpdateHandler = { state in
            if case .ready = state {
                local.stateUpdateHandler = nil
                local.receive(minimumIncompleteLength: 1, maximumLength: 1) { _, _, complete, error in
                    if complete || error != nil { flowClosed = true }
                }
            }
        }
        local.start(queue: queue)
        defer { local.cancel() }
        wait(for: [flowConnected], timeout: 5)

        let duplicateToken = UUID()
        queue.sync {
            channels.open(spec, token: duplicateToken) { result in
                if case .failure(let error) = result { XCTFail("\(error)") }
                idempotentReady.fulfill()
            }
            channels.cancelOpening("forward", token: duplicateToken)
            channels.cancelOpening("forward", token: originalToken)
        }
        wait(for: [idempotentReady], timeout: 5)

        let target = try ChannelTarget(host: "127.0.0.1", port: port)
        XCTAssertNotNil(ports.refusal(target: target, channelHost: hostID), "live port claim must remain held")
        let stats = queue.sync { channels.stats() }
        XCTAssertEqual(stats.first(where: { $0.name == "forward" })?.state, "ready")
        XCTAssertEqual(stats.first(where: { $0.name == "forward" })?.conns, 1)
        XCTAssertFalse(flowClosed, "active flow must not be torn down by cancelling an idempotent open")
    }

    func testCancelOpeningWithMatchingTokenAbortsPendingToMacListener() throws {
        let port = try XCTUnwrap(Ports.bind(0))
        let request = try MacCapRequest.parse(["id": 1, "op": "channel.open", "args": [
            "name": "forward", "kind": "to-mac", "port": port,
        ]]).get()
        let spec = try MacCapChannelSpec(request)
        let channels = TunnelChannels(queue: queue, host: UUID(), hostName: "test", ports: ArgoLocalPorts(),
                                      open: { _, _, _, _ in }, refuse: { _, _ in })
        defer { queue.sync { channels.closeAll() } }

        // Open once and close so ChannelListenerRetry enters the EADDRINUSE retry window on reopen.
        let initialReady = expectation(description: "initial listener ready")
        queue.async {
            channels.open(spec, token: UUID()) { result in
                if case .failure(let error) = result { XCTFail("\(error)") }
                initialReady.fulfill()
            }
        }
        wait(for: [initialReady], timeout: 5)
        queue.sync { channels.close("forward") }

        // Hold the port briefly so the reopen stays in the "opening" state.
        let params = LoopbackListener.parameters(port: NWEndpoint.Port(rawValue: UInt16(port))!)
        params.allowLocalEndpointReuse = false
        let blocker = try NWListener(using: params)
        let blockerReady = expectation(description: "blocker listening")
        blocker.stateUpdateHandler = { state in
            if case .ready = state { blockerReady.fulfill() }
            if case .failed(let error) = state { XCTFail("\(error)"); blockerReady.fulfill() }
        }
        blocker.newConnectionHandler = { $0.cancel() }
        blocker.start(queue: queue)
        defer { blocker.cancel() }
        wait(for: [blockerReady], timeout: 5)

        let aborted = expectation(description: "matching token aborts opening")
        let pendingToken = UUID()
        queue.async {
            channels.open(spec, token: pendingToken) { result in
                if case .success = result { XCTFail("cancelled opening must fail") }
                aborted.fulfill()
            }
        }
        let wrongTokenState: String? = queue.sync {
            channels.cancelOpening("forward", token: UUID())
            return channels.stats().first(where: { $0.name == "forward" })?.state
        }
        XCTAssertEqual(wrongTokenState, "opening", "wrong token must not abort another attempt's pending open")

        queue.async { channels.cancelOpening("forward", token: pendingToken) }
        wait(for: [aborted], timeout: 5)
        XCTAssertTrue(queue.sync { channels.stats().isEmpty })
    }

    func testTunnelOpenChannelCancelDoesNotBlockOnOccupiedQueue() async throws {
        let tunnelQueue = DispatchQueue(label: "loom.test.tunnel.cancel")
        let host = LoomHost(name: "dev", address: "127.0.0.1", gatewayPort: 6779,
                            fingerprint: Base64URL.encode(Data(repeating: 1, count: 32)), deviceID: "d1")
        let tunnel = Tunnel(host: host, localPort: 0, token: String(repeating: "a", count: 64), queue: tunnelQueue)
        let spec = try spec(3000)

        let entered = expectation(description: "tunnel queue occupied")
        let release = DispatchSemaphore(value: 0)
        tunnelQueue.async {
            entered.fulfill()
            _ = release.wait(timeout: .now() + 5)
        }
        await fulfillment(of: [entered], timeout: 2)

        let openTask = Task { try await tunnel.openChannel(spec) }
        try await Task.sleep(nanoseconds: 50_000_000)

        let cancelStarted = Date()
        openTask.cancel()
        let cancelElapsed = Date().timeIntervalSince(cancelStarted)
        XCTAssertLessThan(cancelElapsed, 0.5, "cancelling openChannel must not block synchronously on Tunnel.queue")

        release.signal()
        do {
            _ = try await openTask.value
            XCTFail("cancelled openChannel must throw")
        } catch is CancellationError {
            // Expected.
        }
    }
}
#endif

final class TunnelChannelCancellationWiringTests: XCTestCase {
    func testOpenChannelCancellationIsTokenScopedAndAsyncAcrossLayers() throws {
        let tunnel = try LoomSource.read("Tunnel.swift", target: "LoomKit")
        let openChannel = try LoomSource.slice(tunnel, from: "public func openChannel(", to: "public func closeChannel(")
        XCTAssertTrue(openChannel.contains("let token = UUID()"), openChannel)
        XCTAssertTrue(openChannel.contains("self.channelStreams.open(spec, token: token)"), openChannel)
        XCTAssertTrue(openChannel.contains("self.queue.async { self.channelStreams.cancelOpening(spec.name, token: token) }"), openChannel)
        XCTAssertFalse(openChannel.contains("self.closeChannel(spec.name)"),
                       "onCancel must never block on Tunnel.queue or unconditionally tear down live channels")

        let channels = try LoomSource.read("TunnelChannels.swift", target: "LoomKit")
        XCTAssertTrue(channels.contains("var openToken: UUID?"), "Entry must record its attempt-scoped open token")
        let cancelFn = try LoomSource.slice(channels, from: "func cancelOpening(", to: "func close(_ name: String)")
        XCTAssertTrue(cancelFn.contains("entry.openToken == token, entry.ready != nil"), cancelFn)

        let appChannels = try LoomSource.read("MacCap/MacCapChannels.swift")
        let openBody = try LoomSource.slice(appChannels, from: "private func open(", to: "func synchronize(")
        XCTAssertTrue(openBody.contains("let wasActive = active[spec.name] == spec"), openBody)
        XCTAssertTrue(openBody.contains("if !wasActive || rev != revision || cancelled.contains(spec.name) || !policyAllows()"), openBody)
    }
}
