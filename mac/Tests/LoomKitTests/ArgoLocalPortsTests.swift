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

    func testConcurrentReserveNeverCollidesAcrossHosts() async throws {
        let ports = ArgoLocalPorts()
        let hostCount = 10
        let hosts = (0..<hostCount).map { _ in UUID() }

        let pairs: [(UUID, ArgoLocalPorts.Reservation, ArgoLocalPorts.Reservation)] = await withTaskGroup(
            of: (UUID, ArgoLocalPorts.Reservation?, ArgoLocalPorts.Reservation?).self
        ) { group in
            for (idx, id) in hosts.enumerated() {
                group.addTask {
                    let local = ports.reserve(
                        preferred: 0,
                        owner: .init(host: id, hostName: "host-\(idx)", service: "页面隧道")
                    )
                    let socks = ports.reserve(
                        preferred: 0,
                        owner: .init(host: id, hostName: "host-\(idx)", service: "SOCKS 出网"),
                        excluding: local.map { [$0.port] } ?? []
                    )
                    return (id, local, socks)
                }
            }
            var out: [(UUID, ArgoLocalPorts.Reservation, ArgoLocalPorts.Reservation)] = []
            for await (id, local, socks) in group {
                if let local, let socks { out.append((id, local, socks)) }
            }
            return out
        }

        XCTAssertEqual(pairs.count, hostCount, "every concurrent host must obtain both local and socks ports")
        let allPorts = pairs.flatMap { [$0.1.port, $0.2.port] }
        XCTAssertEqual(Set(allPorts).count, hostCount * 2, "concurrent multi-host reservations must never collide")
        XCTAssertEqual(ports.reservedPorts(), Set(allPorts))

        let (firstHost, firstLocal, firstSocks) = try XCTUnwrap(pairs.first)
        let otherHost = try XCTUnwrap(pairs.last?.0)
        XCTAssertEqual(ports.owner(of: firstLocal.port)?.host, firstHost)
        XCTAssertTrue(ports.listening(host: firstHost).isEmpty, "pending reservations are not yet live listeners")
        XCTAssertFalse(ports.claim(firstLocal.port, .init(host: otherHost, hostName: "other", service: "页面隧道")),
                       "another host must not claim a pending port")
        // Wrong token must not release another reservation.
        ports.releaseReservation(firstLocal.port, token: UUID())
        XCTAssertEqual(ports.owner(of: firstLocal.port)?.host, firstHost)
        // Same host claiming promotes pending to live owner.
        XCTAssertTrue(ports.claim(firstLocal.port, .init(host: firstHost, hostName: "host-0", service: "页面隧道")))
        XCTAssertEqual(ports.listening(host: firstHost).map(\.port), [firstLocal.port])
        // Releasing reservation by token clears pending without touching unrelated entries.
        ports.releaseReservation(firstSocks.port, token: firstSocks.token)
        XCTAssertNil(ports.owner(of: firstSocks.port))
        // releaseAll drops both live and pending entries for that host only.
        for (id, _, _) in pairs { ports.releaseAll(host: id) }
        XCTAssertEqual(ports.reservedPorts(), [])
    }

    func testReserveRespectsPreferredSavedAndOtherHostConflicts() throws {
        let ports = ArgoLocalPorts()
        let a = UUID(), b = UUID()
        let base = Ports.pick(excluding: [])
        XCTAssertGreaterThan(base, 0)

        var hostA = LoomHost(name: "A", address: "192.0.2.10", gatewayPort: 6779, fingerprint: "", deviceID: "")
        hostA.id = a
        hostA.localPort = base
        ports.setSavedHosts([hostA])

        // Same host keeps its own saved preferred port.
        let resA = try XCTUnwrap(ports.reserve(preferred: base, owner: .init(host: a, hostName: "A", service: "页面隧道")))
        XCTAssertEqual(resA.port, base)

        // Another host requesting the same preferred port is moved off it.
        let resB = try XCTUnwrap(ports.reserve(preferred: base, owner: .init(host: b, hostName: "B", service: "页面隧道")))
        XCTAssertNotEqual(resB.port, base)

        // Explicit exclusion is respected even for preferred port.
        ports.releaseReservation(resA.port, token: resA.token)
        let resAExcluded = try XCTUnwrap(ports.reserve(preferred: base, owner: .init(host: a, hostName: "A", service: "页面隧道"), excluding: [base]))
        XCTAssertNotEqual(resAExcluded.port, base)
        XCTAssertNotEqual(resAExcluded.port, resB.port)
    }

    func testDeduplicateAndReconcileLocalSavedPortsProtectLiveLocalDaemon() throws {
        let ports = ArgoLocalPorts()
        let localID = UUID(), remote1ID = UUID(), remote2ID = UUID()

        var remote1 = LoomHost(name: "R1", address: "192.0.2.21", gatewayPort: 6779, fingerprint: "", deviceID: "")
        remote1.id = remote1ID
        remote1.localPort = 34370
        remote1.socksPort = 34371
        var local = LoomHost.local(id: localID)
        local.localPort = 34370
        var remote2 = LoomHost(name: "R2", address: "192.0.2.22", gatewayPort: 6779, fingerprint: "", deviceID: "")
        remote2.id = remote2ID
        remote2.localPort = 34371
        remote2.socksPort = 34371

        // Legacy archive deduplication prioritizes local host, then earlier remote hosts.
        var legacy = [remote1, local, remote2]
        XCTAssertTrue(ArgoLocalPorts.deduplicateSavedPorts(&legacy))
        XCTAssertEqual(legacy[1].localPort, 34370, "local host keeps its saved port even when listed after remote1")
        XCTAssertEqual(legacy[0].localPort, 0, "remote1 colliding localPort is cleared")
        XCTAssertEqual(legacy[0].socksPort, 34371, "remote1 non-colliding socksPort stays")
        XCTAssertEqual(legacy[2].localPort, 0, "remote2 colliding localPort is cleared")
        XCTAssertEqual(legacy[2].socksPort, 0, "remote2 colliding socksPort is cleared")
        XCTAssertFalse(ArgoLocalPorts.deduplicateSavedPorts(&legacy), "already deduplicated list is a no-op")

        // Stale offline remote holding a live local daemon's port is reconciled so claim & refusal stay enforced.
        var localZero = LoomHost.local(id: localID)
        localZero.localPort = 0
        var staleRemote = LoomHost(name: "Offline", address: "192.0.2.23", gatewayPort: 6779, fingerprint: "", deviceID: "")
        staleRemote.id = remote1ID
        staleRemote.localPort = 34375
        staleRemote.socksPort = 34376
        var hosts = [localZero, staleRemote]
        ports.setSavedHosts(hosts)
        XCTAssertFalse(ports.claim(34375, .init(host: localID, hostName: "本地", service: "本地运行时 Argo")),
                       "before reconciliation, stale remote saved port blocks local claim")
        XCTAssertTrue(ports.reconcileLocalSavedPort(34375, for: localID, in: &hosts))
        XCTAssertEqual(hosts[0].localPort, 34375)
        XCTAssertEqual(hosts[0].socksPort, 0)
        XCTAssertEqual(hosts[1].localPort, 0, "offline remote's conflicting saved port is cleared")
        XCTAssertEqual(hosts[1].socksPort, 34376, "unrelated remote port stays intact")
        ports.setSavedHosts(hosts)
        XCTAssertTrue(ports.claim(34375, .init(host: localID, hostName: "本地", service: "本地运行时 Argo")))
        // Deleting the stale remote must never leave the live local daemon unprotected.
        ports.setSavedHosts([hosts[0]])
        XCTAssertEqual(ports.owner(of: 34375)?.host, localID)
        XCTAssertEqual(ports.listening(host: localID).map(\.port), [34375])
        XCTAssertNotNil(ports.refusal(target: try ChannelTarget(host: "127.0.0.1", port: 34375), channelHost: remote2ID))

        // Reconciliation refuses to clear a port actively listened on by another host, or for a non-local id.
        var activeHosts = [localZero, staleRemote]
        XCTAssertTrue(ports.claim(34376, .init(host: remote1ID, hostName: "Offline", service: "SOCKS 出网")))
        XCTAssertFalse(ports.reconcileLocalSavedPort(34376, for: localID, in: &activeHosts))
        XCTAssertEqual(activeHosts[1].socksPort, 34376, "actively listening remote host's saved port is not cleared")
        XCTAssertFalse(ports.reconcileLocalSavedPort(34377, for: remote1ID, in: &activeHosts))
    }

    func testReserveExactReservesWithoutProbingAndBlocksOtherHosts() throws {
        let ports = ArgoLocalPorts()
        let localID = UUID(), remoteID = UUID()
        let localOwner = ArgoLocalPorts.Owner(host: localID, hostName: "本地", service: "本地运行时 Argo")
        let remoteOwner = ArgoLocalPorts.Owner(host: remoteID, hostName: "远程", service: "页面隧道")

        // reserveExact succeeds even while the same host already owns/binds the port.
        XCTAssertTrue(ports.claim(34380, localOwner))
        let res = try XCTUnwrap(ports.reserveExact(34380, owner: localOwner))
        XCTAssertEqual(res.port, 34380)
        // Releasing the live claim (simulating `argo stop`) still keeps the port reserved via pending.
        ports.release(34380, host: localID)
        XCTAssertEqual(ports.owner(of: 34380)?.host, localID)
        XCTAssertFalse(ports.claim(34380, remoteOwner), "another host cannot claim exact-reserved port during stop/restart")
        let otherRes = try XCTUnwrap(ports.reserve(preferred: 34380, owner: remoteOwner))
        XCTAssertNotEqual(otherRes.port, 34380, "another host cannot reserve exact-reserved port during stop/restart")
        XCTAssertNil(ports.reserveExact(34380, owner: remoteOwner))
        XCTAssertNil(ports.reserveExact(34380, owner: localOwner), "duplicate exact reservation while pending is refused")

        // Release frees the pending entry; excluding/other-owner conflicts refuse reserveExact.
        ports.releaseReservation(res.port, token: UUID())
        XCTAssertEqual(ports.owner(of: 34380)?.host, localID)
        ports.releaseReservation(res.port, token: res.token)
        XCTAssertNil(ports.owner(of: 34380))
        XCTAssertNil(ports.reserveExact(34380, owner: localOwner, excluding: [34380]))
        XCTAssertNil(ports.reserveExact(0, owner: localOwner))
        XCTAssertTrue(ports.claim(34381, remoteOwner))
        XCTAssertNil(ports.reserveExact(34381, owner: localOwner))
        ports.releaseAll(host: remoteID)
    }

    func testMultiHostPortReservationAndTunnelClaimWiring() throws {
        let session = try LoomSource.read("HostSession.swift")
        let remote = try LoomSource.slice(session, from: "private func runRemote(", to: "private func runLocal(")
        XCTAssertTrue(remote.contains("ArgoLocalPorts.shared.reserve("), "runRemote must reserve ports atomically")
        XCTAssertTrue(remote.contains("ArgoLocalPorts.shared.releaseReservation("), "runRemote must release reservations on defer/error")
        XCTAssertFalse(remote.contains("Ports.pick("), "runRemote must not pick unsynchronized ports directly")
        let tailcatRead = try XCTUnwrap(remote.range(of: "TailcatCredentialStore.read(hostID)")).lowerBound
        let takenPorts = try XCTUnwrap(remote.range(of: "HostStore.shared.ports(except: hostID)")).lowerBound
        let firstReserve = try XCTUnwrap(remote.range(of: "ArgoLocalPorts.shared.reserve(")).lowerBound
        XCTAssertLessThan(tailcatRead, takenPorts, "blocking Tailcat Keychain read must happen before reading ports/reserving")
        XCTAssertLessThan(tailcatRead, firstReserve, "blocking Tailcat Keychain read must not hold an ArgoLocalPorts reservation")
        let betweenTailcatAndReserve = remote[tailcatRead..<firstReserve]
        XCTAssertTrue(betweenTailcatAndReserve.contains("try checkOpen(seq)"), "cancelled pass must exit after Tailcat Keychain read before reserving ports")

        let runLocal = try LoomSource.slice(session, from: "private func runLocal(", to: "private func ensureLocalPortClaimed(")
        let localReconcile = try XCTUnwrap(runLocal.range(of: "HostStore.shared.reconcileLocalPort(endpoint.port, for: host.id)")).lowerBound
        let localOnline = try XCTUnwrap(runLocal.range(of: "core.localOnline(port: endpoint.port")).lowerBound
        XCTAssertLessThan(localReconcile, localOnline, "runLocal must reconcile saved port conflicts before core.localOnline claims the port")
        XCTAssertTrue(runLocal.contains("ensureLocalPortClaimed(endpoint.port)"))

        let probeLocal = try LoomSource.slice(session, from: "private func probeLocal(", to: "private func refreshBanner(")
        XCTAssertTrue(probeLocal.contains("HostStore.shared.reconcileLocalPort(endpoint.port, for: host.id)"))
        XCTAssertTrue(probeLocal.contains("ensureLocalPortClaimed(endpoint.port)"))

        let localCenter = try LoomSource.read("LocalRuntimeCenter.swift")
        let start = try LoomSource.slice(localCenter, from: "func start(hostID: UUID", to: "func probe(port:")
        XCTAssertTrue(localCenter.contains("ArgoLocalPorts.shared.reserve("), "LocalRuntimeCenter must back portChooser with atomic reservation")
        XCTAssertTrue(localCenter.contains("ArgoLocalPorts.shared.reserveExact("), "LocalRuntimeCenter must back portReserver with exact reservation")
        XCTAssertTrue(start.contains("portChooser:"), "LocalRuntimeCenter must pass portChooser to LocalRuntimeStarter")
        XCTAssertTrue(start.contains("portReserver:"), "LocalRuntimeCenter must pass portReserver to LocalRuntimeStarter")
        XCTAssertTrue(start.contains("HostStore.shared.setPorts(local: endpoint.port, socks: 0, for: hostID)"),
                      "LocalRuntimeCenter must persist the local runtime port before releasing reservation")
        XCTAssertGreaterThanOrEqual(start.components(separatedBy: "HostStore.shared.reconcileLocalPort(endpoint.port, for: hostID)").count, 3,
                                    "LocalRuntimeCenter must reconcile conflicts on both prewarm-ready and started paths")

        let store = try LoomSource.read("HostStore.swift")
        let storeInit = try LoomSource.slice(store, from: "private init()", to: "func host(_ id: UUID)")
        let dedup = try XCTUnwrap(storeInit.range(of: "ArgoLocalPorts.deduplicateSavedPorts(&hosts)")).lowerBound
        let publish = try XCTUnwrap(storeInit.range(of: "ArgoLocalPorts.shared.setSavedHosts(hosts)")).lowerBound
        XCTAssertLessThan(dedup, publish, "HostStore.init must deduplicate legacy saved port collisions before publishing to ArgoLocalPorts")
        let setPorts = try LoomSource.slice(store, from: "func setPorts(local: Int", to: "private func persist()")
        XCTAssertTrue(setPorts.contains("let taken = Set(ports(except: id))"), "setPorts must check cross-host uniqueness")
        XCTAssertTrue(setPorts.contains("if local > 0, socks > 0, local == socks { return false }"))
        XCTAssertTrue(setPorts.contains("func reconcileLocalPort(_ port: Int, for id: UUID)"))

        let tunnel = try LoomSource.read("../LoomKit/Tunnel.swift")
        let begin = try LoomSource.slice(tunnel, from: "private func begin()", to: "private func halt(")
        let localClaim = try XCTUnwrap(begin.range(of: "guard ArgoLocalPorts.shared.claim(localPort")).lowerBound
        let socksClaim = try XCTUnwrap(begin.range(of: "!ArgoLocalPorts.shared.claim(socksPort")).lowerBound
        let listenCall = try XCTUnwrap(begin.range(of: "try listen(localPort)")).lowerBound
        XCTAssertLessThan(localClaim, listenCall, "Tunnel.begin must claim localPort before binding NWListener")
        XCTAssertLessThan(socksClaim, listenCall, "Tunnel.begin must claim socksPort before binding NWListener")
    }
}
