import Foundation
import XCTest
@testable import LoomKit

private func fromMac(_ target: String) throws -> MacCapChannelSpec {
    try MacCapChannelSpec(MacCapRequest.parse(["id": 1, "op": "channel.open",
        "args": ["name": "web", "kind": "from-mac", "target": target],
        "caller": ["run": "r1", "terminal": "t1"]]).get())
}

private func toMac(_ port: Int) throws -> MacCapChannelSpec {
    try MacCapChannelSpec(MacCapRequest.parse(["id": 2, "op": "channel.open",
        "args": ["name": "tm", "kind": "to-mac", "port": port],
        "caller": ["run": "r1", "terminal": "t1"]]).get())
}

private final class OpenRecorder: MacCapChannelTransport, @unchecked Sendable {
    private let lock = NSLock()
    private var opened: [String] = []
    var names: [String] { lock.lock(); defer { lock.unlock() }; return opened }
    func openChannel(_ spec: MacCapChannelSpec) async throws -> MacCapChannelSpec { lock.lock(); opened.append(spec.target); lock.unlock(); return spec }
    func closeChannel(_ name: String) {}
    func closeChannels() {}
    func setPairRecordAuthorizer(_ authorize: @escaping @Sendable (String) async throws -> Void) {}
}

final class ArgoLocalPortsTests: XCTestCase {
    /// BG85-01: host A's from-mac channel aimed at a port Argo opened on this
    /// Mac for host B (here B's SOCKS egress) would give A host B's network.
    /// It is refused before the transport sees it, whatever the loopback
    /// spelling, and A's own tunnel is refused too; the error names the host
    /// for the audit. The one-switch policy shows no card, so nothing else
    /// stands in the way.
    /// Mutation: drop the ports check from MacCapChannelService.open → red.
    @MainActor func testFromMacTargetMayNotBeAnotherHostsTunnel() async throws {
        let ports = ArgoLocalPorts()
        let a = UUID(), b = UUID()
        ports.claim(34301, .init(host: b, hostName: "devbox-b", service: "SOCKS 出网"))
        ports.claim(34300, .init(host: a, hostName: "devbox-a", service: "页面隧道"))
        let name = "loom-ports-tests-\(UUID().uuidString)"
        let defaults = try XCTUnwrap(UserDefaults(suiteName: name))
        addTeardownBlock { defaults.removePersistentDomain(forName: name) }
        let peer = OpenRecorder()
        let service = MacCapChannelService(host: a, transport: peer, defaults: defaults, ports: ports)
        for (target, refusal) in [("127.0.0.1:34301", "通道目标是主机 devbox-b 的隧道"), ("localhost:34301", "主机 devbox-b 的隧道"),
                                  ("[::1]:34301", "主机 devbox-b 的隧道"), ("127.0.0.1:34300", "本主机 devbox-a 的隧道")] {
            do {
                try await service.open(fromMac(target))
                XCTFail("\(target) opened")
            } catch let error as MacCapError {
                XCTAssertEqual(error.code, .denied)
                XCTAssertTrue(error.message.contains(refusal), error.message)
            }
        }
        XCTAssertEqual(peer.names, [], "no refused channel reached the tunnel")
        XCTAssertTrue(try service.saved().isEmpty)
        try await service.open(fromMac("127.0.0.1:3000"))
        XCTAssertEqual(peer.names, ["127.0.0.1:3000"], "a service Argo does not own still opens")
    }

    /// BG107-01: the BG85-01 check went through a table any host could
    /// rewrite. Host A's to-mac channel on B's SOCKS port used to claim the
    /// port for A, fail to bind (B listens there), and on its cleanup release
    /// the entry, after which A's from-mac channel to that port opened. Now a
    /// to-mac listener on an Argo port is refused up front, a claim never
    /// takes another host's entry, a release only drops the caller's own, and
    /// the saved hosts' tunnel ports are refused even with no claim at all.
    /// Mutation: let claim overwrite (the old `owners[port] = owner`) → red.
    @MainActor func testFailedToMacCannotFreeAnotherHostsTunnel() async throws {
        let ports = ArgoLocalPorts()
        let a = UUID(), b = UUID()
        let name = "loom-ports-tests-\(UUID().uuidString)"
        let defaults = try XCTUnwrap(UserDefaults(suiteName: name))
        addTeardownBlock { defaults.removePersistentDomain(forName: name) }
        let peer = OpenRecorder()
        let service = MacCapChannelService(host: a, transport: peer, defaults: defaults, ports: ports)
        XCTAssertTrue(ports.claim(34320, .init(host: b, hostName: "devbox-b", service: "SOCKS 出网")))
        do { try await service.open(toMac(34320)); XCTFail("a to-mac listener on B's tunnel opened") }
        catch let error as MacCapError { XCTAssertTrue(error.message.contains("主机 devbox-b 的隧道"), error.message) }
        // What the old tunnel code did around a listener that never bound.
        XCTAssertFalse(ports.claim(34320, .init(host: a, hostName: "devbox-a", service: "to-mac 通道 tm")), "another host's entry is not taken")
        ports.release(34320, host: a)
        XCTAssertEqual(ports.owner(of: 34320)?.host, b)
        do { try await service.open(fromMac("127.0.0.1:34320")); XCTFail("from-mac to B's SOCKS opened") }
        catch let error as MacCapError { XCTAssertTrue(error.message.contains("主机 devbox-b 的隧道"), error.message) }
        // The saved hosts' ports are refused with nothing claimed (B offline).
        ports.releaseAll(host: b)
        var saved = LoomHost(name: "devbox-b", address: "192.0.2.2", gatewayPort: 6779, fingerprint: "", deviceID: "")
        saved.id = b
        saved.localPort = 34321
        saved.socksPort = 34322
        ports.setSavedHosts([saved])
        for target in ["127.0.0.1:34321", "127.0.0.1:34322"] {
            do { try await service.open(fromMac(target)); XCTFail("\(target) of a saved host opened") }
            catch let error as MacCapError { XCTAssertTrue(error.message.contains("主机 devbox-b 的隧道"), error.message) }
        }
        XCTAssertFalse(ports.claim(34322, .init(host: a, hostName: "devbox-a", service: "to-mac 通道 tm")), "a saved host's port is not claimable")
        XCTAssertEqual(peer.names, [], "nothing reached the tunnel")
    }

    /// The per-connection check sees ports claimed after a channel opened (B
    /// connects later), and a release only frees the port of its own host.
    func testClaimsFollowTheHostThatOwnsThePort() throws {
        let ports = ArgoLocalPorts()
        let a = UUID(), b = UUID()
        let target = try ChannelTarget(host: "127.0.0.1", port: 34310)
        XCTAssertNil(ports.refusal(target: target, channelHost: a))
        ports.claim(34310, .init(host: b, hostName: "devbox-b", service: "端口转发"))
        XCTAssertNotNil(ports.refusal(target: target, channelHost: a), "a later claim refuses the next connection")
        ports.release(34310, host: a)
        XCTAssertNotNil(ports.refusal(target: target, channelHost: a), "another host cannot release it")
        ports.releaseAll(host: b)
        XCTAssertNil(ports.refusal(target: target, channelHost: a))
        XCTAssertNil(ports.refusal(target: try ChannelTarget(unix: "/var/run/usbmuxd"), channelHost: a))
    }

    /// The app-owned local loomd is claimed while it is online, and only by
    /// the local runtime session (a remote host's page port is its Tunnel's).
    @MainActor func testLocalRuntimePortIsClaimedWhileOnline() async {
        let local = UUID(), remote = UUID()
        let session = HostSessionCore(hostID: local, kind: .local, name: "本机")
        session.localOnline(port: 34399, token: String(repeating: "a", count: 64), capabilities: [])
        XCTAssertEqual(ArgoLocalPorts.shared.owner(of: 34399), .init(host: local, hostName: "本机", service: "本地运行时 Argo"))
        session.transportHalted(reason: "stopped", pairingRequired: false)
        XCTAssertNil(ArgoLocalPorts.shared.owner(of: 34399))
        let other = HostSessionCore(hostID: remote, kind: .remote, name: "devbox")
        other.transportOnline(port: 34398, token: String(repeating: "b", count: 64), capabilities: [])
        XCTAssertNil(ArgoLocalPorts.shared.owner(of: 34398))
    }

    /// Network.framework code is compiled out on Linux: pin where the tunnel
    /// claims its listeners and where every reverse connection is checked.
    func testTunnelClaimsItsPortsAndChecksEveryConnection() throws {
        let tunnel = try LoomSource.read("../LoomKit/Tunnel.swift")
        let begin = try LoomSource.slice(tunnel, from: "private func begin()", to: "private func halt(")
        XCTAssertTrue(begin.contains("claim(localPort") && begin.contains("claim(socksPort"), "page tunnel and SOCKS ports are claimed")
        let shutDown = try LoomSource.slice(tunnel, from: "private func shutDown(", to: "helloWaiters.finish")
        XCTAssertTrue(shutDown.contains("releaseAll(host: host.id)"))
        let forward = try LoomSource.slice(tunnel, from: "private func forwardLocked(", to: "private func listenForward(")
        XCTAssertTrue(forward.contains("claim(local"), "forwards are claimed")
        let channels = try LoomSource.read("../LoomKit/TunnelChannels.swift")
        let reverse = try LoomSource.slice(channels, from: "func reverse(stream: String, channel: String)", to: "let tcp = NWProtocolTCP.Options()")
        XCTAssertTrue(reverse.contains("ports.refusal(target: target, channelHost: host)"), "every reverse connection is checked")
        let open = try LoomSource.slice(channels, from: "func open(_ spec: MacCapChannelSpec", to: "func stats()")
        let ready = try LoomSource.slice(open, from: "case .ready:", to: "case .failed")
        XCTAssertTrue(ready.contains("ports.claim(boundPort") && ready.contains("entry.claimed = true"),
                      "a to-mac port is claimed once bound, and only then marked as ours (BG107-01)")
        XCTAssertEqual(open.components(separatedBy: "ports.claim(").count, 2, "no claim before the listener is bound")
        XCTAssertTrue(open.contains("ports.refusal(target: own, channelHost: host)"), "a to-mac port held by Argo is refused")
        let store = try LoomSource.read("HostStore.swift")
        XCTAssertEqual(store.components(separatedBy: "ArgoLocalPorts.shared.setSavedHosts(hosts)").count, 3,
                       "the saved hosts' ports are published at load and on every change")
        let close = try LoomSource.slice(channels, from: "func close(_ name: String)", to: "func closeAll()")
        XCTAssertTrue(close.contains("entry.claimed"), "only a port this entry claimed is released")
    }

    func testReservedPortsAndTunnelForwardClaimRollbackWiring() throws {
        let ports = ArgoLocalPorts()
        let a = UUID(), b = UUID()
        XCTAssertEqual(ports.reservedPorts(), [])
        XCTAssertTrue(ports.claim(34350, .init(host: a, hostName: "host-a", service: "端口转发")))
        var offline = LoomHost(name: "host-b", address: "192.0.2.9", gatewayPort: 6779, fingerprint: "", deviceID: "")
        offline.id = b
        offline.localPort = 34351
        offline.socksPort = 34352
        ports.setSavedHosts([offline])
        XCTAssertEqual(ports.reservedPorts(), [34350, 34351, 34352])
        ports.release(34350, host: a)
        XCTAssertEqual(ports.reservedPorts(), [34351, 34352])
        ports.setSavedHosts([])
        XCTAssertEqual(ports.reservedPorts(), [])

        let tunnel = try LoomSource.read("../LoomKit/Tunnel.swift")
        let table = try LoomSource.slice(tunnel, from: "private lazy var forwardTable =", to: "private let splices =")
        XCTAssertTrue(table.contains("ArgoLocalPorts.shared.reservedPorts()"),
                      "forwardTable must exclude all saved and claimed ArgoLocalPorts")

        let forward = try LoomSource.slice(tunnel, from: "private func forwardLocked(", to: "private func listenForward(")
        let claimIdx = try XCTUnwrap(forward.range(of: "guard ArgoLocalPorts.shared.claim(local")).lowerBound
        let listenIdx = try XCTUnwrap(forward.range(of: "try listenForward(local")).lowerBound
        XCTAssertLessThan(claimIdx, listenIdx, "forwardLocked must check claim(local) before binding listenForward")
        let catchSlice = try LoomSource.slice(forward, from: "} catch {", to: "return nil")
        XCTAssertTrue(catchSlice.contains("ArgoLocalPorts.shared.release(local, host: host.id)"))
        XCTAssertTrue(catchSlice.contains("forwardTable.remove(remotePort)"))
    }
}
