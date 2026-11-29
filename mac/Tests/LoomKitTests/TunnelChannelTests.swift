#if canImport(Network)
import Foundation
import Network
import XCTest
@testable import LoomKit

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
}
#endif
