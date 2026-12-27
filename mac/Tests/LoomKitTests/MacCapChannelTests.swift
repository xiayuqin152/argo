import Foundation
import XCTest
@testable import LoomKit

private func channel(_ args: [String: Any], op: String = "channel.open") throws -> MacCapRequest {
    try MacCapRequest.parse(["id": 17, "op": op, "args": args,
                             "caller": ["run": "r1", "terminal": "t1"]]).get()
}

private func spec(_ name: String = "web", target: String = "127.0.0.1:3000") throws -> MacCapChannelSpec {
    try MacCapChannelSpec(channel(["name": name, "kind": "from-mac", "target": target]))
}

final class MacCapChannelSpecTests: XCTestCase {
    func testIndependentMacListenerAndRemoteTarget() throws {
        let mapped = try MacCapChannelSpec(channel(["name": "dashboard", "kind": "to-mac", "port": 3000,
            "target": "internal.dev:3000", "localPort": -1, "label": "仪表盘"]))
        XCTAssertEqual(mapped.listenPort, -1)
        XCTAssertEqual(mapped.resolvingLocalPort(45000).listenPort, 45000)
        XCTAssertEqual(mapped.target, "internal.dev:3000")
        XCTAssertTrue(mapped.auditTarget.contains("internal.dev:3000"))
        XCTAssertTrue(mapped.auditTarget.contains("自动分配"))
        let saved = try JSONDecoder().decode(MacCapChannelSpec.self, from: JSONEncoder().encode(mapped.resolvingLocalPort(45000)))
        XCTAssertEqual(saved.listenPort, 45000)
        XCTAssertEqual(saved.label, "仪表盘")
        for args: [String: Any] in [
            ["name": "bad", "kind": "to-mac", "port": 3000, "localPort": 80],
            ["name": "bad", "kind": "to-mac", "port": 3000, "localPort": -2],
            ["name": "bad", "kind": "to-mac", "port": 3000, "target": "host:4000"],
            ["name": "bad", "kind": "from-mac", "target": "localhost:3000", "localPort": 8000],
            ["name": "bad", "kind": "to-mac", "port": 3000, "label": "a\nb"],
        ] { XCTAssertThrowsError(try MacCapChannelSpec(channel(args))) }
    }
    func testWireNamesAndCaller() throws {
        for op in ["channel.open", "channel.close"] {
            let request = try channel(["name": "adb"], op: op)
            XCTAssertEqual(request.op.capability, .channels)
            XCTAssertEqual(request.caller, "agent:r1")
            XCTAssertEqual(request.terminal, "t1")
            XCTAssertEqual(try MacCapChannelSpec.name(request), "adb")
        }
        let adb = try MacCapChannelSpec(channel(["name": "adb", "kind": "adb", "target": "127.0.0.1:5037", "tcp": 15037]))
        XCTAssertEqual(try adb.reverseTarget, try ChannelTarget(host: "127.0.0.1", port: 5037))
        XCTAssertTrue(adb.needsPhone)
        XCTAssertTrue(adb.auditTarget.contains("adb → 127.0.0.1:5037"))
        XCTAssertTrue(adb.auditTarget.contains("15037"))
        let card = adb.tcpConfirmation(host: "dev", caller: "agent:r1")
        XCTAssertTrue(card.hasPrefix("dev：agent:r1 想打开 adb → 127.0.0.1:5037"))
        XCTAssertTrue(card.contains("只接受你本人账号的进程"))
        XCTAssertTrue(card.contains("该账号下的任何程序都能"))
    }

    func testOnlyExactLoopbackSpellingsAndNumericPorts() throws {
        XCTAssertEqual(try spec(target: "[::1]:80").reverseTarget, try ChannelTarget(host: "::1", port: 80))
        XCTAssertEqual(try spec(target: "localhost:65535").reverseTarget, try ChannelTarget(host: "127.0.0.1", port: 65535))
        for target in ["192.0.2.1:80", "0.0.0.0:80", "127.1.2.3:80", "::1:80", "localhost.evil:80",
                       "127.0.0.1.evil:80", "LOCALHOST:80", "localhost.:80", "localhost:0", "localhost:65536",
                       "localhost:+80", "localhost: 80", "localhost:http", "localhost:80\n", "localhost:80/path",
                       "localhost:80:90", "localhost", "127.0.0.1:80\0"] {
            XCTAssertThrowsError(try spec(target: target), target)
        }
        for name in ["", "../x", "-x", "Web", "x\n", String(repeating: "x", count: 33)] {
            XCTAssertThrowsError(try spec(name), name)
        }
    }

    func testOtherGoSpecsAndMalformedTypes() throws {
        let toMac = try MacCapChannelSpec(channel(["name": "to-mac-3000", "kind": "to-mac", "port": 3000]))
        XCTAssertEqual(toMac.port, 3000)
        XCTAssertNil(try toMac.reverseTarget)
        let phone = try MacCapChannelSpec(channel(["name": "phone-8080", "kind": "phone", "port": 8080, "serial": "a:b-c_1.2"]))
        XCTAssertTrue(phone.needsPhone)
        let bad: [[String: Any]] = [
            ["name": "web", "kind": "from-mac", "target": "localhost:80", "tcp": true],
            ["name": "web", "kind": "from-mac", "target": "localhost:80", "tcp": "8080"],
            ["name": "web", "kind": "from-mac", "target": "localhost:80", "tcp": 1023],
            ["name": "web", "kind": "from-mac", "target": 3000],
            ["name": "adb", "kind": "from-mac", "target": "localhost:5037"],
            ["name": "web", "kind": "adb", "target": "localhost:5037"],
            ["name": "adb", "kind": "adb", "target": "localhost:3000"],
            ["name": "web", "kind": "future"],
            ["name": "web", "kind": "to-mac", "port": 3000, "tcp": 9000],
            ["name": "web", "kind": "to-mac", "port": 3000, "target": "http://bad:3000/path"],
            ["name": "phone", "kind": "phone", "port": true],
            ["name": "phone", "kind": "phone", "port": 8080, "serial": "x; command"],
        ]
        for args in bad {
            XCTAssertThrowsError(try MacCapChannelSpec(channel(args)), "\(args)")
        }
    }

    func testRestoreUsesCurrentChannelsAndPhoneGrants() throws {
        let web = try spec()
        let adb = try MacCapChannelSpec(channel(["name": "adb", "kind": "adb", "target": "127.0.0.1:5037"]))
        var policy = MacCapHostPolicy(enabled: false)
        XCTAssertFalse(web.canRestore(policy: policy))
        policy.enabled = true
        XCTAssertTrue(web.canRestore(policy: policy))
        XCTAssertTrue(adb.canRestore(policy: policy))
        policy.setGrant(.ask, for: .phone)
        XCTAssertTrue(web.canRestore(policy: policy))
        XCTAssertFalse(adb.canRestore(policy: policy))
        policy.setGrant(.ask, for: .channels)
        XCTAssertFalse(web.canRestore(policy: policy))
        policy.setGrant(.session, for: .channels)
        XCTAssertTrue(web.canRestore(policy: policy))
        XCTAssertFalse(web.canRestore(policy: MacCapPolicyEngine.endSession(policy)))
    }
}

private final class ChannelPeer: MacCapChannelTransport, @unchecked Sendable {
    func setPairRecordAuthorizer(_ authorize: @escaping @Sendable (String) async throws -> Void) {}
    private let lock = NSLock()
    private var active: Set<String> = []
    private var listeners: Set<String> = []
    private var streams: [UUID: (channel: String, pending: Bool)] = [:]
    private var continuations: [String: CheckedContinuation<Void, Error>] = [:]
    var delayOpen = false
    var failure: MacCapError?

    func openChannel(_ spec: MacCapChannelSpec) async throws -> MacCapChannelSpec {
        try await withCheckedThrowingContinuation { (c: CheckedContinuation<Void, Error>) in
            lock.lock()
            defer { lock.unlock() }
            if let failure { c.resume(throwing: failure); return }
            active.insert(spec.name)
            if spec.kind == .toMac { listeners.insert(spec.name) }
            if delayOpen { continuations[spec.name] = c } else { c.resume() }
        }
        return spec
    }
    func closeChannel(_ name: String) {
        lock.lock()
        active.remove(name)
        listeners.remove(name)
        streams = streams.filter { $0.value.channel != name }
        lock.unlock()
    }
    func closeChannels() { lock.lock(); active = []; listeners = []; streams = [:]; lock.unlock() }
    func contains(_ name: String) -> Bool { lock.lock(); defer { lock.unlock() }; return active.contains(name) }
    func listening(_ name: String) -> Bool { lock.lock(); defer { lock.unlock() }; return listeners.contains(name) }
    func stream(_ name: String, pending: Bool) -> UUID? {
        lock.lock()
        defer { lock.unlock() }
        guard active.contains(name) else { return nil }
        let id = UUID()
        streams[id] = (name, pending)
        return id
    }
    var streamCount: Int { lock.lock(); defer { lock.unlock() }; return streams.count }
    var pending: Bool { pendingCount > 0 }
    var pendingCount: Int { lock.lock(); defer { lock.unlock() }; return continuations.count }
    func finish() {
        lock.lock()
        let pending = Array(continuations.values)
        continuations = [:]
        lock.unlock()
        for c in pending { c.resume() }
    }
}

final class MacCapChannelServiceTests: XCTestCase {
    private func defaults() throws -> UserDefaults {
        let name = "loom-channel-tests-\(UUID().uuidString)"
        let defaults = try XCTUnwrap(UserDefaults(suiteName: name))
        addTeardownBlock { defaults.removePersistentDomain(forName: name) }
        return defaults
    }

    @MainActor func testCloseSuspendRevokeAndHostIsolation() async throws {
        let defaults = try defaults()
        let host = UUID(), other = UUID()
        let peer = ChannelPeer()
        let service = MacCapChannelService(host: host, transport: peer, defaults: defaults)
        let web = try spec()
        try await service.open(web)
        XCTAssertTrue(peer.contains("web"))
        service.suspend()
        XCTAssertFalse(peer.contains("web"))
        let next = MacCapChannelService(host: host, transport: peer, defaults: defaults)
        XCTAssertEqual(try next.saved(), [web], "intent survives a new host connection")
        XCTAssertTrue(try MacCapChannelService(host: other, transport: peer, defaults: defaults).saved().isEmpty)
        try await next.open(web)
        try next.close("web")
        XCTAssertFalse(peer.contains("web"))
        XCTAssertTrue(try next.saved().isEmpty)
        try await next.open(web)
        next.revoke()
        XCTAssertFalse(peer.contains("web"))
        XCTAssertTrue(try MacCapChannelService(host: host, transport: peer, defaults: defaults).saved().isEmpty)
    }

    @MainActor func testFailedOpenAndConflictingTargetNeverReplaceIntent() async throws {
        let peer = ChannelPeer()
        let service = MacCapChannelService(host: UUID(), transport: peer, defaults: try defaults())
        peer.failure = MacCapError(.failed, "port busy")
        do { try await service.open(spec()); XCTFail("failed open accepted") } catch {}
        XCTAssertTrue(try service.saved().isEmpty)
        peer.failure = nil
        try await service.open(spec())
        do { try await service.open(spec(target: "localhost:3001")); XCTFail("conflict accepted") } catch {}
        XCTAssertEqual(try service.saved(), [try spec()])
        XCTAssertTrue(peer.contains("web"))
    }

    @MainActor func testCloseRevokeSuspendAndCancelDuringPendingOpenCannotResurrectChannel() async throws {
        for mode in ["close", "revoke", "suspend", "cancel"] {
            let peer = ChannelPeer()
            peer.delayOpen = true
            let service = MacCapChannelService(host: UUID(), transport: peer, defaults: try defaults())
            let task = Task { try await service.open(spec()) }
            while !peer.pending { await Task.yield() }
            do { try await service.open(spec()); XCTFail("pending channel opened twice") }
            catch let error as MacCapError { XCTAssertEqual(error.code, .unavailable, "restoring channels must map to CLI exit 3") }
            switch mode {
            case "close": try service.close("web")
            case "revoke": service.revoke()
            case "suspend": service.suspend()
            default: task.cancel()
            }
            if mode != "cancel" { XCTAssertFalse(peer.contains("web")) }
            peer.finish()
            do { try await task.value; XCTFail("late open accepted") } catch let e as MacCapError {
                XCTAssertEqual(e.code, .aborted)
            }
            XCTAssertTrue(try service.saved().isEmpty)
            XCTAssertFalse(peer.contains("web"))
        }
    }

    @MainActor func testClosingOnePendingChannelDoesNotAbortAnother() async throws {
        let peer = ChannelPeer()
        peer.delayOpen = true
        let service = MacCapChannelService(host: UUID(), transport: peer, defaults: try defaults())
        let one = Task { try await service.open(spec("one")) }
        let two = Task { try await service.open(spec("two")) }
        while peer.pendingCount != 2 { await Task.yield() }
        try service.close("one")
        peer.finish()
        do { try await one.value; XCTFail("closed channel opened") } catch {}
        try await two.value
        XCTAssertEqual(try service.saved().map(\.name), ["two"])
        XCTAssertTrue(peer.contains("two"))
        service.revoke()
    }

    @MainActor func testSavedIntentIsRevalidatedAndOfflineRevocationIsPersistent() async throws {
        let defaults = try defaults()
        let host = UUID()
        let peer = ChannelPeer()
        let service = MacCapChannelService(host: host, transport: peer, defaults: defaults)
        try await service.open(spec())
        service.suspend()
        let key = "loom.maccap.channels.\(host.uuidString)"
        let data = try XCTUnwrap(defaults.data(forKey: key))
        let tampered = String(decoding: data, as: UTF8.self).replacingOccurrences(of: "127.0.0.1", with: "192.0.2.1")
        defaults.set(Data(tampered.utf8), forKey: key)
        let next = MacCapChannelService(host: host, transport: peer, defaults: defaults)
        XCTAssertThrowsError(try next.saved())
        XCTAssertFalse(peer.contains("web"))
        MacCapChannelService.revokeSaved(host: host, defaults: defaults)
        XCTAssertTrue(try MacCapChannelService(host: host, transport: peer, defaults: defaults).saved().isEmpty)
    }

    @MainActor func testOfflineToMacCloseIsNotRestoredFromOldSavedIntent() async throws {
        let defaults = try defaults()
        let host = UUID()
        let peer = ChannelPeer()
        let args: [String: Any] = ["name": "forward", "kind": "to-mac", "port": try XCTUnwrap(Ports.bind(0))]
        let forward = try MacCapChannelSpec(channel(args))
        let service = MacCapChannelService(host: host, transport: peer, defaults: defaults)
        try await service.open(forward)
        XCTAssertTrue(peer.listening("forward"))
        XCTAssertNotNil(peer.stream("forward", pending: false))
        XCTAssertNotNil(peer.stream("forward", pending: true))
        service.suspend() // Mac offline; its consent remains stored.
        XCTAssertEqual(try service.saved(), [forward])
        XCTAssertFalse(peer.listening("forward"))
        XCTAssertEqual(peer.streamCount, 0)

        // loomd closes the channel while the Mac is offline. The next
        // connection's first frame is the authoritative empty list.
        let frame = try XCTUnwrap(MacCapJSON.decode(#"{"type":"channels","channels":[]}"#))
        let current = try MacCapChannelSpec.snapshot(frame["channels"])
        let next = MacCapChannelService(host: host, transport: peer, defaults: defaults)
        var audit: [String] = []
        let candidates = try next.reconcile(current) { spec, error in
            XCTAssertNil(error)
            audit.append(spec.name)
        }
        var policy = MacCapHostPolicy()
        policy.enabled = true
        for spec in candidates where spec.canRestore(policy: policy) { try await next.open(spec) }
        XCTAssertEqual(audit, ["forward"])
        XCTAssertTrue(candidates.isEmpty)
        XCTAssertTrue(try next.saved().isEmpty)
        XCTAssertFalse(peer.listening("forward"))
        XCTAssertNil(peer.stream("forward", pending: false))
        XCTAssertNil(peer.stream("forward", pending: true))
        XCTAssertEqual(peer.streamCount, 0)
        XCTAssertTrue(try MacCapChannelService(host: host, transport: peer, defaults: defaults).saved().isEmpty)
    }

    @MainActor func testReconcileRetainsOnlyExactPreviouslyApprovedSpecsAndHost() async throws {
        let defaults = try defaults()
        let host = UUID(), otherHost = UUID()
        let peer = ChannelPeer(), otherPeer = ChannelPeer()
        let service = MacCapChannelService(host: host, transport: peer, defaults: defaults)
        let other = MacCapChannelService(host: otherHost, transport: otherPeer, defaults: defaults)
        let forward = try MacCapChannelSpec(channel(["name": "kept", "kind": "to-mac", "port": 3000]))
        let old = try spec("changed")
        try await service.open(forward)
        try await service.open(old)
        try await other.open(old)
        service.suspend()
        let current = try MacCapChannelSpec.snapshot([
            ["name": "kept", "kind": "to-mac", "port": 3000, "conns": 0, "created": "2026-10-31T00:00:00Z"],
            ["name": "changed", "kind": "from-mac", "target": "localhost:3001"],
            ["name": "new", "kind": "to-mac", "port": 9000, "tcp": 0],
        ])
        let candidates = try service.reconcile(current)
        XCTAssertEqual(candidates, [forward], "new or changed specs need a fresh channel.open consent")
        var policy = MacCapHostPolicy(enabled: false)
        for spec in candidates where spec.canRestore(policy: policy) { try await service.open(spec) }
        XCTAssertFalse(peer.listening("kept"), "master switch still governs a valid snapshot")
        policy.enabled = true
        policy.setGrant(.ask, for: .channels)
        for spec in candidates where spec.canRestore(policy: policy) { try await service.open(spec) }
        XCTAssertFalse(peer.listening("kept"), "ask grants never auto-restore")
        policy.setGrant(.always, for: .channels)
        for spec in candidates where spec.canRestore(policy: policy) { try await service.open(spec) }
        XCTAssertTrue(peer.listening("kept"), "network reconnect / same-spec daemon restart still restores")
        XCTAssertFalse(peer.contains("changed"))
        XCTAssertFalse(peer.listening("new"))
        XCTAssertEqual(try other.saved(), [old])
        XCTAssertTrue(otherPeer.contains("changed"))
        service.revoke()
        other.revoke()
    }

    @MainActor func testReconcileClosesExistingAndPendingChannelResources() async throws {
        let peer = ChannelPeer()
        let service = MacCapChannelService(host: UUID(), transport: peer, defaults: try defaults())
        let existing = try MacCapChannelSpec(channel(["name": "existing", "kind": "to-mac", "port": 3000]))
        let pending = try MacCapChannelSpec(channel(["name": "pending", "kind": "to-mac", "port": 3001]))
        try await service.open(existing)
        XCTAssertNotNil(peer.stream("existing", pending: false))
        peer.delayOpen = true
        let opening = Task { try await service.open(pending) }
        while !peer.pending { await Task.yield() }
        XCTAssertNotNil(peer.stream("pending", pending: true))
        var closed: Set<String> = []
        XCTAssertTrue(try service.reconcile([]) { spec, error in
            XCTAssertNil(error)
            closed.insert(spec.name)
        }.isEmpty)
        XCTAssertEqual(closed, ["existing", "pending"])
        XCTAssertFalse(peer.listening("existing"))
        XCTAssertFalse(peer.listening("pending"))
        XCTAssertEqual(peer.streamCount, 0)
        peer.finish()
        do { try await opening.value; XCTFail("late listener resurrected") } catch let error as MacCapError {
            XCTAssertEqual(error.code, .aborted)
        }
        XCTAssertTrue(try service.saved().isEmpty)
        XCTAssertFalse(peer.contains("pending"))
    }

    @MainActor func testCloseAbortsInFlightPhoneChannelOpenWithoutPersisting() async throws {
        let peer = ChannelPeer()
        let service = MacCapChannelService(host: UUID(), transport: peer, defaults: try defaults())
        let adb = try MacCapChannelSpec(channel(["name": "adb", "kind": "adb", "target": "127.0.0.1:5037"]))
        peer.delayOpen = true
        let opening = Task { try await service.open(adb) }
        while !peer.pending { await Task.yield() }
        // Closing an in-flight phone channel marks service.cancelled and closes transport.
        try service.close(adb.name)
        XCTAssertFalse(peer.contains("adb"))
        peer.finish()
        do {
            _ = try await opening.value
            XCTFail("revoked in-flight phone channel must abort instead of persisting")
        } catch let error as MacCapError {
            XCTAssertEqual(error.code, .aborted)
        }
        XCTAssertTrue(try service.saved().isEmpty)
        XCTAssertFalse(peer.contains("adb"))
    }

    func testSnapshotValidationAndFailedListeners() throws {
        XCTAssertEqual(try MacCapChannelSpec.snapshot([
            ["name": "broken", "kind": "to-mac", "port": 3000, "error": "port busy"],
        ]), [])
        for bad: Any in [NSNull(), [:], ["not an object"], [
            ["name": "web", "kind": "from-mac", "target": "192.0.2.1:3000"],
        ], [
            ["name": "same", "kind": "to-mac", "port": 3000],
            ["name": "same", "kind": "to-mac", "port": 3000],
        ]] {
            XCTAssertThrowsError(try MacCapChannelSpec.snapshot(bad))
        }
    }

    @MainActor func testIdempotentToMacReopenAllowsSelfClaimedPortWhileRefusingOtherOwners() async throws {
        let ports = ArgoLocalPorts()
        let hostA = UUID(), hostB = UUID()
        let peerA = ChannelPeer(), peerB = ChannelPeer()
        let serviceA = MacCapChannelService(host: hostA, transport: peerA, defaults: try defaults(), ports: ports)
        let serviceB = MacCapChannelService(host: hostB, transport: peerB, defaults: try defaults(), ports: ports)

        let web = try MacCapChannelSpec(channel(["name": "web", "kind": "to-mac", "port": 34401]))
        try await serviceA.open(web)
        // Simulate TunnelChannels claiming the bound to-mac port for (hostA, "web").
        XCTAssertTrue(ports.claim(34401, .init(host: hostA, hostName: "devbox-a", service: "to-mac 通道 web", channel: "web")))

        // 2-argument refusal still refuses, while self-channel to-mac refusal exempts it.
        let target34401 = try ChannelTarget(host: "127.0.0.1", port: 34401)
        XCTAssertNotNil(ports.refusal(target: target34401, channelHost: hostA))
        XCTAssertNil(ports.refusal(target: target34401, channelHost: hostA, forToMacChannel: "web"))

        // Idempotent re-open/restore of the exact same (host, channel, spec) succeeds.
        let reopened = try await serviceA.open(web)
        XCTAssertEqual(reopened, web)
        XCTAssertTrue(peerA.listening("web"))

        // Different channel name on the same host is still refused.
        let otherName = try MacCapChannelSpec(channel(["name": "other", "kind": "to-mac", "port": 34401]))
        do {
            try await serviceA.open(otherName)
            XCTFail("different to-mac channel name must be refused")
        } catch let error as MacCapError {
            XCTAssertEqual(error.code, .denied)
        }

        // Changed spec under the same channel name is still refused.
        let changedSpec = try MacCapChannelSpec(channel(["name": "web", "kind": "to-mac", "port": 3001, "localPort": 34401]))
        do {
            try await serviceA.open(changedSpec)
            XCTFail("changed to-mac spec must be refused")
        } catch let error as MacCapError {
            XCTAssertEqual(error.code, .denied)
        }

        // Different host with the same channel name is still refused.
        do {
            try await serviceB.open(web)
            XCTFail("different host must be refused")
        } catch let error as MacCapError {
            XCTAssertEqual(error.code, .denied)
        }

        // from-mac channel targeting its own host's to-mac port is still refused (BG85-01).
        do {
            try await serviceA.open(spec("loop", target: "127.0.0.1:34401"))
            XCTFail("from-mac targeting self to-mac port must be refused")
        } catch let error as MacCapError {
            XCTAssertEqual(error.code, .denied)
        }

        // A live non-channel owner (channel == nil, e.g. tunnel/forward) is never exempted.
        XCTAssertTrue(ports.claim(34402, .init(host: hostA, hostName: "devbox-a", service: "端口转发")))
        XCTAssertNotNil(ports.refusal(target: try ChannelTarget(host: "127.0.0.1", port: 34402), channelHost: hostA, forToMacChannel: "web"))

        // An in-flight reservation on the port still refuses idempotent to-mac re-open.
        let res = try XCTUnwrap(ports.reserveExact(34401, owner: .init(host: hostA, hostName: "devbox-a", service: "本地运行时 Argo")))
        do {
            try await serviceA.open(web)
            XCTFail("pending reservation must refuse to-mac re-open")
        } catch let error as MacCapError {
            XCTAssertEqual(error.code, .denied)
            XCTAssertTrue(error.message.contains("本地运行时 Argo"), error.message)
        }
        ports.releaseReservation(res.port, token: res.token)
        try await serviceA.open(web)

        // A saved host tunnel/SOCKS port is always refused even when liveOwner matches.
        var savedHost = LoomHost(name: "devbox-b", address: "198.51.100.2", gatewayPort: 6779, fingerprint: "", deviceID: "")
        savedHost.id = hostB
        savedHost.localPort = 34401
        ports.setSavedHosts([savedHost])
        do {
            try await serviceA.open(web)
            XCTFail("saved tunnel port must always be refused")
        } catch let error as MacCapError {
            XCTAssertEqual(error.code, .denied)
            XCTAssertTrue(error.message.contains("devbox-b"), error.message)
        }
        ports.setSavedHosts([])
        ports.releaseAll(host: hostA)
    }

    @MainActor func testRevokeSavedPhoneRemovesPhoneChannelsOfflineWhilePreservingNonPhoneChannels() async throws {
        let defaults = try defaults()
        let hostA = UUID(), hostB = UUID()
        let peerA = ChannelPeer(), peerB = ChannelPeer()
        let serviceA = MacCapChannelService(host: hostA, transport: peerA, defaults: defaults)
        let serviceB = MacCapChannelService(host: hostB, transport: peerB, defaults: defaults)

        let zeta = try spec("zeta", target: "127.0.0.1:3000")
        let alpha = try MacCapChannelSpec(channel(["name": "alpha", "kind": "to-mac", "port": 34410]))
        let adb = try MacCapChannelSpec(channel(["name": "adb", "kind": "adb", "target": "127.0.0.1:5037"]))
        let hdc = try MacCapChannelSpec(channel(["name": "hdc", "kind": "hdc", "target": "127.0.0.1:8710"]))
        let usbmux = try MacCapChannelSpec(channel(["name": "usbmux", "kind": "usbmux", "target": "/var/run/usbmuxd"]))
        let phone = try MacCapChannelSpec(channel(["name": "phone-8080", "kind": "phone", "port": 8080]))
        let rawAdbPort = try spec("raw-adb", target: "127.0.0.1:5037")
        let rawHdcPort = try spec("raw-hdc", target: "127.0.0.1:8710")

        for s in [zeta, alpha, adb, hdc, usbmux, phone, rawAdbPort, rawHdcPort] {
            try await serviceA.open(s)
        }
        try await serviceB.open(adb)
        serviceA.suspend()
        serviceB.suspend()

        // Narrowing phone grant while hostA is offline removes all phone-dependent channels
        // and preserves non-phone channels sorted by name, leaving hostB untouched.
        MacCapChannelService.revokeSavedPhone(host: hostA, defaults: defaults)
        let reloadedA = MacCapChannelService(host: hostA, transport: peerA, defaults: defaults)
        XCTAssertEqual(try reloadedA.saved(), [alpha, zeta])
        XCTAssertEqual(try MacCapChannelService(host: hostB, transport: peerB, defaults: defaults).saved(), [adb])

        // Re-running when only non-phone channels remain preserves them.
        MacCapChannelService.revokeSavedPhone(host: hostA, defaults: defaults)
        XCTAssertEqual(try MacCapChannelService(host: hostA, transport: peerA, defaults: defaults).saved(), [alpha, zeta])

        // When all saved channels for a host require phone, the defaults key is removed completely.
        let hostBKey = "loom.maccap.channels.\(hostB.uuidString)"
        XCTAssertNotNil(defaults.data(forKey: hostBKey))
        MacCapChannelService.revokeSavedPhone(host: hostB, defaults: defaults)
        XCTAssertNil(defaults.object(forKey: hostBKey))
        XCTAssertTrue(try MacCapChannelService(host: hostB, transport: peerB, defaults: defaults).saved().isEmpty)

        // Calling on a host with no saved channels is a safe no-op.
        MacCapChannelService.revokeSavedPhone(host: UUID(), defaults: defaults)
    }

    @MainActor func testRevokeSavedPhoneClearsUnreadableAndInvalidSavedRecords() async throws {
        let defaults = try defaults()
        let peer = ChannelPeer()
        let untouchedHost = UUID()
        let untouchedService = MacCapChannelService(host: untouchedHost, transport: peer, defaults: defaults)
        let keptWeb = try spec("web", target: "127.0.0.1:3000")
        try await untouchedService.open(keptWeb)
        untouchedService.suspend()

        let webJSON = try JSONEncoder().encode([keptWeb])
        let tamperedNonLoopback = Data(
            String(decoding: webJSON, as: UTF8.self)
                .replacingOccurrences(of: "127.0.0.1", with: "198.51.100.1")
                .utf8
        )
        let tamperedDecoded = try JSONDecoder().decode([MacCapChannelSpec].self, from: tamperedNonLoopback)
        XCTAssertEqual(tamperedDecoded.count, 1)
        XCTAssertFalse(tamperedDecoded[0].needsPhone, "tampered from-mac entry must still be cleared despite needsPhone == false")

        let overLimitSpecs = try (0..<33).map { try spec("ch-\($0)", target: "127.0.0.1:\(3000 + $0)") }
        let overLimitJSON = try JSONEncoder().encode(overLimitSpecs)
        let duplicateNameJSON = try JSONEncoder().encode([keptWeb, keptWeb])
        let futureKindJSON = Data(#"[{"name":"future","kind":"future-kind","target":"","port":8080,"serial":"","tcp":0}]"#.utf8)
        let corruptBytes = Data("{not-valid-json".utf8)

        for (label, payload) in [
            ("corrupt-bytes", corruptBytes),
            ("future-kind", futureKindJSON),
            ("invalid-spec", tamperedNonLoopback),
            ("over-32-entries", overLimitJSON),
            ("duplicate-names", duplicateNameJSON),
        ] {
            let host = UUID()
            let key = "loom.maccap.channels.\(host.uuidString)"
            defaults.set(payload, forKey: key)
            XCTAssertThrowsError(try MacCapChannelService(host: host, transport: peer, defaults: defaults).saved(), label)
            MacCapChannelService.revokeSavedPhone(host: host, defaults: defaults)
            XCTAssertNil(defaults.object(forKey: key), "\(label) must be removed")
            XCTAssertTrue(try MacCapChannelService(host: host, transport: peer, defaults: defaults).saved().isEmpty, label)
        }

        XCTAssertEqual(try MacCapChannelService(host: untouchedHost, transport: peer, defaults: defaults).saved(), [keptWeb])
    }

    @MainActor func testStoredHostsEnumeratesChannelRecordsAndRevokesOfflinePhoneChannelsAcrossReconnect() async throws {
        let defaults = try defaults()
        let hostMixed = UUID(), hostPhoneOnly = UUID(), hostUnreadable = UUID(), hostWrongType = UUID()
        let unrelatedPolicyHost = UUID()
        let peerMixed = ChannelPeer(), peerPhoneOnly = ChannelPeer()

        let web = try spec("web", target: "127.0.0.1:3000")
        let adb = try MacCapChannelSpec(channel(["name": "adb", "kind": "adb", "target": "127.0.0.1:5037", "tcp": 15037]))
        let usbmux = try MacCapChannelSpec(channel(["name": "usbmux", "kind": "usbmux", "target": "/var/run/usbmuxd"]))
        let hdc = try MacCapChannelSpec(channel(["name": "hdc", "kind": "hdc", "target": "127.0.0.1:8710"]))
        let rawAdb = try spec("raw-adb", target: "127.0.0.1:5037")

        let serviceMixed = MacCapChannelService(host: hostMixed, transport: peerMixed, defaults: defaults)
        for s in [web, adb, usbmux, hdc, rawAdb] { try await serviceMixed.open(s) }
        serviceMixed.suspend()

        let servicePhoneOnly = MacCapChannelService(host: hostPhoneOnly, transport: peerPhoneOnly, defaults: defaults)
        try await servicePhoneOnly.open(adb)
        servicePhoneOnly.suspend()

        let unreadableKey = "loom.maccap.channels.\(hostUnreadable.uuidString)"
        let wrongTypeKey = "loom.maccap.channels.\(hostWrongType.uuidString)"
        defaults.set(Data("{corrupt".utf8), forKey: unreadableKey)
        defaults.set("not-data", forKey: wrongTypeKey)
        defaults.set(Data("{}".utf8), forKey: "loom.maccap.\(unrelatedPolicyHost.uuidString)")
        defaults.set(Data("{}".utf8), forKey: "loom.maccap.\(unrelatedPolicyHost.uuidString).corrupt")
        defaults.set(Data("[]".utf8), forKey: "loom.maccap.channels.not-a-uuid")

        let discovered = Set(MacCapChannelService.storedHosts(defaults: defaults))
        XCTAssertEqual(discovered, [hostMixed, hostPhoneOnly, hostUnreadable, hostWrongType])
        XCTAssertThrowsError(try MacCapChannelService(host: hostWrongType, transport: ChannelPeer(), defaults: defaults).saved())

        // Simulate deviceToolsChanged() revoking saved phone channels for offline hosts.
        for host in discovered {
            MacCapChannelService.revokeSavedPhone(host: host, defaults: defaults)
        }

        // Offline mixed host preserves non-phone channels and never auto-restores revoked phone channels on reconnect.
        let reconnectedMixed = MacCapChannelService(host: hostMixed, transport: peerMixed, defaults: defaults)
        XCTAssertEqual(try reconnectedMixed.saved(), [web])
        let toRestoreMixed = try reconnectedMixed.reconcile([web, adb, usbmux, hdc, rawAdb])
        XCTAssertEqual(toRestoreMixed, [web])

        // Offline phone-only host drops its record completely so TCP-bound adb cannot auto-restore on reconnect.
        XCTAssertNil(defaults.object(forKey: "loom.maccap.channels.\(hostPhoneOnly.uuidString)"))
        let reconnectedPhoneOnly = MacCapChannelService(host: hostPhoneOnly, transport: peerPhoneOnly, defaults: defaults)
        XCTAssertTrue(try reconnectedPhoneOnly.reconcile([adb]).isEmpty)

        // Unreadable and wrong-type records are removed so hasPhone never stays stuck true.
        XCTAssertNil(defaults.object(forKey: unreadableKey))
        XCTAssertNil(defaults.object(forKey: wrongTypeKey))
        XCTAssertTrue(try MacCapChannelService(host: hostUnreadable, transport: ChannelPeer(), defaults: defaults).saved().isEmpty)
        XCTAssertTrue(try MacCapChannelService(host: hostWrongType, transport: ChannelPeer(), defaults: defaults).saved().isEmpty)
    }

    @MainActor func testCancellingIdempotentOpenPreservesLiveTransportChannel() async throws {
        let peer = ChannelPeer()
        let service = MacCapChannelService(host: UUID(), transport: peer, defaults: try defaults())
        let web = try spec()
        try await service.open(web)
        XCTAssertTrue(peer.contains("web"))

        // Cancelling a duplicate/idempotent open after transport returns leaves the live channel intact.
        peer.delayOpen = true
        let duplicate = Task { try await service.open(web) }
        while !peer.pending { await Task.yield() }
        duplicate.cancel()
        peer.finish()
        do {
            _ = try await duplicate.value
            XCTFail("cancelled idempotent open must throw aborted")
        } catch let error as MacCapError {
            XCTAssertEqual(error.code, .aborted)
        }
        XCTAssertTrue(peer.contains("web"), "cancelling an idempotent open must not tear down the live channel")
        XCTAssertEqual(try service.saved(), [web])

        // Explicit close during a duplicate open still tears down the channel.
        let explicitClose = Task { try await service.open(web) }
        while !peer.pending { await Task.yield() }
        try service.close("web")
        peer.finish()
        do {
            _ = try await explicitClose.value
            XCTFail("explicit close during open must abort")
        } catch let error as MacCapError {
            XCTAssertEqual(error.code, .aborted)
        }
        XCTAssertFalse(peer.contains("web"))
        XCTAssertTrue(try service.saved().isEmpty)

        // After suspend(closeTransport: true), cancelling a restore open closes transport because it is not yet open on transport.
        peer.delayOpen = false
        try await service.open(web)
        service.suspend(closeTransport: true)
        XCTAssertFalse(peer.contains("web"))
        peer.delayOpen = true
        let restore = Task { try await service.open(web) }
        while !peer.pending { await Task.yield() }
        restore.cancel()
        peer.finish()
        do {
            _ = try await restore.value
            XCTFail("cancelled restore open must abort")
        } catch let error as MacCapError {
            XCTAssertEqual(error.code, .aborted)
        }
        XCTAssertFalse(peer.contains("web"), "cancelling a non-live restore open must close the newly opened channel")
    }

    @MainActor func testSynchronizeRevokesOfflineNarrowedChannelsAndPhoneWithoutCollateralWipe() async throws {
        let defaults = try defaults()
        let host = UUID()
        let peer = ChannelPeer()
        let service = MacCapChannelService(host: host, transport: peer, defaults: defaults)
        let web = try spec("web", target: "127.0.0.1:3000")
        let toMac = try MacCapChannelSpec(channel(["name": "dash", "kind": "to-mac", "port": 34420, "label": "旧标签"]))
        let toMacRelabeled = try MacCapChannelSpec(channel(["name": "dash", "kind": "to-mac", "port": 34420, "label": "新标签"]))
        let adb = try MacCapChannelSpec(channel(["name": "adb", "kind": "adb", "target": "127.0.0.1:5037", "tcp": 15037]))
        let phone = try MacCapChannelSpec(channel(["name": "phone-8080", "kind": "phone", "port": 8080]))
        let changedWeb = try spec("web", target: "127.0.0.1:3001")
        let extraWeb = try spec("extra", target: "127.0.0.1:3002")

        var allowAll = MacCapHostPolicy(enabled: true)
        allowAll.setGrant(.always, for: .channels)
        allowAll.setGrant(.always, for: .phone)

        // 1) Offline .channels narrowing deletes saved specs; reconnect with live non-phone
        // (and optional phone) channels must emit scope "all" so loomd does not wedge in "restoring".
        try await service.open(web)
        try await service.open(adb)
        service.suspend()
        MacCapChannelService.revokeSaved(host: host, defaults: defaults)
        let afterAllRevoke = MacCapChannelService(host: host, transport: peer, defaults: defaults)
        let allPlan = try afterAllRevoke.synchronize([web, adb], policy: allowAll)
        XCTAssertEqual(allPlan.revokeScope, .all)
        XCTAssertTrue(allPlan.restore.isEmpty)
        XCTAssertTrue(allPlan.unrestorable.isEmpty, "scope .all covers all channels")
        XCTAssertTrue(try afterAllRevoke.saved().isEmpty)

        // 2) Offline .phone narrowing / deviceToolsChanged deletes only saved phone specs;
        // reconnect with mixed [web, adb] must emit scope "phone" and keep restoring web.
        try await afterAllRevoke.open(web)
        try await afterAllRevoke.open(adb)
        afterAllRevoke.suspend()
        MacCapChannelService.revokeSavedPhone(host: host, defaults: defaults)
        let afterPhoneRevoke = MacCapChannelService(host: host, transport: peer, defaults: defaults)
        let phonePlan = try afterPhoneRevoke.synchronize([web, adb], policy: allowAll)
        XCTAssertEqual(phonePlan.revokeScope, .phone)
        XCTAssertEqual(phonePlan.restore, [web])
        XCTAssertTrue(phonePlan.unrestorable.isEmpty, "scope .phone covers adb while web restores")
        XCTAssertEqual(try afterPhoneRevoke.saved(), [web])

        // 3) Offline .phone revoke with phone-only live snapshot emits minimal scope "phone".
        let phoneOnlyPlan = try MacCapChannelService(host: UUID(), transport: ChannelPeer(), defaults: defaults)
            .synchronize([adb], policy: allowAll)
        XCTAssertEqual(phoneOnlyPlan.revokeScope, .phone)
        XCTAssertTrue(phoneOnlyPlan.restore.isEmpty)
        XCTAssertTrue(phoneOnlyPlan.unrestorable.isEmpty)

        // 4) Empty snapshot (including failed-bind error entries filtered by snapshot) never revokes.
        let failedOnly = try MacCapChannelSpec.snapshot([["name": "broken", "kind": "to-mac", "port": 3000, "error": "port busy"]])
        var restricted = MacCapHostPolicy(enabled: false)
        restricted.setGrant(.off, for: .channels)
        let emptyPlan = try MacCapChannelService(host: UUID(), transport: ChannelPeer(), defaults: defaults)
            .synchronize(failedOnly, policy: restricted)
        XCTAssertNil(emptyPlan.revokeScope)
        XCTAssertTrue(emptyPlan.restore.isEmpty)
        XCTAssertTrue(emptyPlan.unrestorable.isEmpty)

        // 5) Mixed consented + unconsented snapshots never emit a coarse scope that would
        // wipe a restorable channel on loomd (no split-brain or collateral damage), and
        // surface remaining unrestorable channels so Mac publishes terminal error stats.
        let mixedHost = UUID()
        let mixedService = MacCapChannelService(host: mixedHost, transport: ChannelPeer(), defaults: defaults)
        try await mixedService.open(toMac)
        mixedService.suspend()
        let reconnectedMixed = MacCapChannelService(host: mixedHost, transport: ChannelPeer(), defaults: defaults)
        let mixedNonPhone = try reconnectedMixed.synchronize([toMacRelabeled, changedWeb, extraWeb], policy: allowAll)
        XCTAssertNil(mixedNonPhone.revokeScope, "must not emit 'all' while toMac is restorable")
        XCTAssertEqual(mixedNonPhone.restore, [toMac], "label-ignoring equality must preserve daemon-relabeled channel")
        XCTAssertEqual(mixedNonPhone.unrestorable, [changedWeb, extraWeb],
                       "mismatched and unconsented channels must be reported unrestorable while relabeled consented channel is excluded")

        // Mixed consented non-phone + unconsented non-phone + unconsented phone still revokes "phone"
        // and reports only the non-phone unconsented channel as unrestorable.
        let mixedWithPhone = try reconnectedMixed.synchronize([toMacRelabeled, extraWeb, adb], policy: allowAll)
        XCTAssertEqual(mixedWithPhone.revokeScope, .phone)
        XCTAssertEqual(mixedWithPhone.restore, [toMac])
        XCTAssertEqual(mixedWithPhone.unrestorable, [extraWeb],
                       "scope .phone covers adb; only non-phone extraWeb remains unrestorable")

        // Mixed consented phone + unconsented phone must NOT emit "phone", and reports unconsented phone unrestorable.
        let mixedPhoneHost = UUID()
        let mixedPhoneSvc = MacCapChannelService(host: mixedPhoneHost, transport: ChannelPeer(), defaults: defaults)
        try await mixedPhoneSvc.open(adb)
        mixedPhoneSvc.suspend()
        let reconnectedPhone = MacCapChannelService(host: mixedPhoneHost, transport: ChannelPeer(), defaults: defaults)
        let mixedPhonePlan = try reconnectedPhone.synchronize([adb, phone], policy: allowAll)
        XCTAssertNil(mixedPhonePlan.revokeScope, "must not emit 'phone' while adb is restorable")
        XCTAssertEqual(mixedPhonePlan.restore, [adb])
        XCTAssertEqual(mixedPhonePlan.unrestorable, [phone])

        // Mixed unconsented non-phone + consented phone must NOT emit "all", and reports extraWeb unrestorable.
        let mixedNonPhonePlusConsentedPhone = try reconnectedPhone.synchronize([extraWeb, adb], policy: allowAll)
        XCTAssertNil(mixedNonPhonePlusConsentedPhone.revokeScope, "must not emit 'all' while adb is restorable")
        XCTAssertEqual(mixedNonPhonePlusConsentedPhone.restore, [adb])
        XCTAssertEqual(mixedNonPhonePlusConsentedPhone.unrestorable, [extraWeb])
    }

    @MainActor func testSynchronizeRevokesNonRestorableAskAndEndedSessionChannelsAndClearsSaved() async throws {
        let defaults = try defaults()
        let host = UUID()
        let peer = ChannelPeer()
        let service = MacCapChannelService(host: host, transport: peer, defaults: defaults)
        let web = try spec("web", target: "127.0.0.1:3000")
        let adb = try MacCapChannelSpec(channel(["name": "adb", "kind": "adb", "target": "127.0.0.1:5037"]))

        // 1) .session before endSession still restores (canRestore == true); after endSession
        // it reverts to .ask and reconnect must revoke "all" and clear saved consent.
        try await service.open(web)
        service.suspend()
        var sessionPolicy = MacCapHostPolicy(enabled: true)
        sessionPolicy.setGrant(.session, for: .channels)
        let beforeEnd = try MacCapChannelService(host: host, transport: peer, defaults: defaults)
            .synchronize([web], policy: sessionPolicy)
        XCTAssertNil(beforeEnd.revokeScope)
        XCTAssertEqual(beforeEnd.restore, [web])
        XCTAssertTrue(beforeEnd.closeSaved.isEmpty)

        var closedNames: [String] = []
        let afterEndService = MacCapChannelService(host: host, transport: peer, defaults: defaults)
        let afterEnd = try afterEndService.synchronize([web], policy: MacCapPolicyEngine.endSession(sessionPolicy)) { spec, error in
            XCTAssertNil(error)
            closedNames.append(spec.name)
        }
        XCTAssertEqual(afterEnd.revokeScope, .all)
        XCTAssertTrue(afterEnd.restore.isEmpty)
        XCTAssertEqual(afterEnd.closeSaved, [web])
        XCTAssertEqual(closedNames, ["web"])
        XCTAssertTrue(try afterEndService.saved().isEmpty, "non-restorable .ask/.session specs must be removed from UserDefaults")
        XCTAssertTrue(try MacCapChannelService(host: host, transport: peer, defaults: defaults).saved().isEmpty)

        // 2) Mixed [web, adb] where .channels is .always and .phone was .session -> endSession (.ask):
        // reconnect must revoke "phone", clear adb from saved specs (so hasPhone becomes false),
        // and restore web.
        let mixedHost = UUID()
        let mixedService = MacCapChannelService(host: mixedHost, transport: ChannelPeer(), defaults: defaults)
        try await mixedService.open(web)
        try await mixedService.open(adb)
        mixedService.suspend()
        var phoneSession = MacCapHostPolicy(enabled: true)
        phoneSession.setGrant(.always, for: .channels)
        phoneSession.setGrant(.session, for: .phone)
        let reconnected = MacCapChannelService(host: mixedHost, transport: ChannelPeer(), defaults: defaults)
        var phoneClosed: [String] = []
        let plan = try reconnected.synchronize([web, adb], policy: MacCapPolicyEngine.endSession(phoneSession)) { spec, error in
            XCTAssertNil(error)
            phoneClosed.append(spec.name)
        }
        XCTAssertEqual(plan.revokeScope, .phone)
        XCTAssertEqual(plan.restore, [web])
        XCTAssertEqual(plan.closeSaved, [adb])
        XCTAssertEqual(phoneClosed, ["adb"])
        XCTAssertEqual(try reconnected.saved(), [web])
        XCTAssertFalse(try reconnected.saved().contains { $0.needsPhone }, "hasPhone must not stay stuck true after revoking .ask/.session phone channel")

        // 3) Disabled master switch with stale saved channel clears saved and revokes "all".
        let disabledHost = UUID()
        let disabledSvc = MacCapChannelService(host: disabledHost, transport: ChannelPeer(), defaults: defaults)
        try await disabledSvc.open(web)
        disabledSvc.suspend()
        let disabledReconnected = MacCapChannelService(host: disabledHost, transport: ChannelPeer(), defaults: defaults)
        let disabledPlan = try disabledReconnected.synchronize([web], policy: MacCapHostPolicy(enabled: false))
        XCTAssertEqual(disabledPlan.revokeScope, .all)
        XCTAssertTrue(disabledPlan.restore.isEmpty)
        XCTAssertTrue(disabledPlan.unrestorable.isEmpty)
        XCTAssertTrue(try disabledReconnected.saved().isEmpty)
    }

    func testSynchronizeErrorMessagesAreBoundedNonEmptyAndFitWireLimit() throws {
        XCTAssertFalse(MacCapChannelRestorePolicy.unrestorableErrorMessage.isEmpty)
        XCTAssertFalse(MacCapChannelRestorePolicy.synchronizeFallbackErrorMessage.isEmpty)

        // Concise MacCapError preserves its Chinese message.
        let short = MacCapChannelRestorePolicy.synchronizeErrorMessage(for: MacCapError(.failed, "保存的通道格式错误"))
        XCTAssertEqual(short, "通道同步失败：保存的通道格式错误")

        // Unbounded MacCapError is truncated, and blank/non-MacCapError falls back to the concise Chinese summary.
        let huge = MacCapChannelRestorePolicy.synchronizeErrorMessage(for: MacCapError(.failed, String(repeating: "错", count: 4000)))
        XCTAssertLessThanOrEqual(huge.count, 180)
        XCTAssertTrue(huge.hasSuffix("…"))
        XCTAssertEqual(MacCapChannelRestorePolicy.synchronizeErrorMessage(for: MacCapError(.failed, "   ")),
                       MacCapChannelRestorePolicy.synchronizeFallbackErrorMessage)
        XCTAssertEqual(MacCapChannelRestorePolicy.synchronizeErrorMessage(for: NSError(domain: "test", code: 1, userInfo: [NSLocalizedDescriptionKey: String(repeating: "x", count: 10_000)])),
                       MacCapChannelRestorePolicy.synchronizeFallbackErrorMessage)

        // Repeating the bounded message across 32 channels stays well below loomd's 64 KiB maxEvent limit.
        var errors: [String: String] = [:]
        for i in 0..<MacCapChannelStats.maxChannels {
            errors[String(format: "ch-%02d-long-channel-name-padding", i)] = huge
        }
        let merged = MacCapChannelStats.merge(transport: [], restoreErrors: errors)
        XCTAssertEqual(merged.count, MacCapChannelStats.maxChannels)
        let encoded = try XCTUnwrap(MacCapJSON.encode(["type": "channel-stats", "channels": merged.map(\.json)]))
        XCTAssertLessThan(encoded.utf8.count, 64 * 1024)
    }
}
