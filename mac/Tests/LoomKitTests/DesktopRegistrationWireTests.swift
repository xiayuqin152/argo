import Foundation
import XCTest
@testable import LoomKit

@MainActor
final class DesktopRegistrationWireTests: XCTestCase {
    private let localID = UUID(uuidString: "11111111-1111-1111-1111-111111111111")!
    private let remoteID = UUID(uuidString: "22222222-2222-2222-2222-222222222222")!
    private let tokenA = String(repeating: "a", count: 64)
    private let tokenB = String(repeating: "b", count: 64)

    private var fixtureURL: URL {
        URL(fileURLWithPath: #filePath)
            .deletingLastPathComponent()
            .appendingPathComponent("Fixtures/desktop-registration.json")
    }

    private func decoded(_ data: Data) throws -> [Any] {
        try XCTUnwrap(JSONSerialization.jsonObject(with: data) as? [Any])
    }

    private func canonicalCommands() -> [DesktopRegistrationCommand] {
        let local = DesktopHostRegistration(
            hostID: localID, kind: .local, name: "本机",
            endpoint: "127.0.0.1:51001", bearer: tokenA, capabilities: ["serve.local"])
        let remote = DesktopHostRegistration(
            hostID: remoteID, kind: .remote, name: "SG 开发机",
            endpoint: "127.0.0.1:51002", bearer: tokenB,
            capabilities: ["projects", "terminals.flow"])
        return [
            .register(local),
            .register(remote),
            .offline(remoteID),
            .register(remote),
            .unregister(remoteID),
        ]
    }

    /// The Go contract test replays this exact fixture through
    /// `internal/desktop`. Keeping it in one place means a Swift field rename
    /// or an `op` spelling change fails both sides.
    func testWireFixtureMatchesTheSwiftEncoder() async throws {
        let expected = try decoded(Data(contentsOf: fixtureURL))
        let actual = try canonicalCommands().enumerated().map { index, command in
            try XCTUnwrap(JSONSerialization.jsonObject(
                with: DesktopRegistrationWire.message(command, requestID: "r\(index + 1)")))
        }
        XCTAssertEqual(actual.count, expected.count)
        for (index, pair) in zip(actual, expected).enumerated() {
            XCTAssertEqual(pair.0 as? NSDictionary, pair.1 as? NSDictionary,
                           "registration message \(index + 1)")
        }
    }

    func testWireUsesLowercaseHostIDAndOptionalRequestID() async throws {
        let command = DesktopRegistrationCommand.offline(remoteID)
        let data = DesktopRegistrationWire.message(command, requestID: "r9")
        let object = try XCTUnwrap(JSONSerialization.jsonObject(with: data) as? [String: Any])
        XCTAssertEqual(object["op"] as? String, "offline")
        XCTAssertEqual(object["hostID"] as? String, "22222222-2222-2222-2222-222222222222")
        XCTAssertEqual(object["requestID"] as? String, "r9")
        XCTAssertNil(object["bearer"])
        XCTAssertNil(object["endpoint"])

        let noRequest = try XCTUnwrap(
            JSONSerialization.jsonObject(with: DesktopRegistrationWire.message(command)) as? [String: Any])
        XCTAssertNil(noRequest["requestID"])
    }

    func testRegistrarEmitsTheCanonicalWireSequence() async {
        let registrar = DesktopRegistrar()
        let local = DesktopHostRegistration(
            hostID: localID, kind: .local, name: "本机",
            endpoint: "127.0.0.1:51001", bearer: tokenA, capabilities: ["serve.local"])
        let remote = DesktopHostRegistration(
            hostID: remoteID, kind: .remote, name: "SG 开发机",
            endpoint: "127.0.0.1:51002", bearer: tokenB,
            capabilities: ["projects", "terminals.flow"])

        var commands: [DesktopRegistrationCommand] = []
        commands += registrar.apply(.online(local))
        commands += registrar.apply(.online(remote))
        commands += registrar.apply(.offline(remoteID))
        commands += registrar.apply(.online(remote))
        commands += registrar.apply(.unregister(remoteID))
        XCTAssertEqual(commands, canonicalCommands())
    }

    func testRemovingAnOfflineHostStillUnregistersIt() async {
        let registrar = DesktopRegistrar()
        let local = DesktopHostRegistration(
            hostID: localID, kind: .local, name: "本机",
            endpoint: "127.0.0.1:51001", bearer: tokenA, capabilities: [])
        let remote = DesktopHostRegistration(
            hostID: remoteID, kind: .remote, name: "SG 开发机",
            endpoint: "127.0.0.1:51002", bearer: tokenB, capabilities: ["projects"])
        _ = registrar.apply(.online(local))
        _ = registrar.apply(.online(remote))
        _ = registrar.apply(.offline(remoteID))
        // offline keeps the server's directory entry, so a later removal must
        // still delete it instead of leaving a stale row.
        XCTAssertEqual(registrar.apply(.unregister(remoteID)), [.unregister(remoteID)])

        // A fresh connection forgets every route on the server, so the same
        // removal has nothing to delete afterwards.
        _ = registrar.apply(.online(remote))
        _ = registrar.apply(.offline(remoteID))
        _ = registrar.connectionOpened()
        XCTAssertEqual(registrar.apply(.unregister(remoteID)), [])
    }

    func testRegistrarReplaysAllHostsWhenTheNativeConnectionReopens() async {
        let registrar = DesktopRegistrar()
        let second = UUID(uuidString: "33333333-3333-3333-3333-333333333333")!
        let local = DesktopHostRegistration(
            hostID: localID, kind: .local, name: "本机",
            endpoint: "127.0.0.1:51001", bearer: tokenA, capabilities: [])
        let a = DesktopHostRegistration(
            hostID: remoteID, kind: .remote, name: "SG 开发机",
            endpoint: "127.0.0.1:51002", bearer: tokenB, capabilities: ["projects"])
        let b = DesktopHostRegistration(
            hostID: second, kind: .remote, name: "SP 看板机",
            endpoint: "127.0.0.1:51003", bearer: String(repeating: "c", count: 64),
            capabilities: ["projects"])
        _ = registrar.apply(.online(local))
        _ = registrar.apply(.online(a))
        _ = registrar.apply(.online(b))
        _ = registrar.apply(.offline(remoteID))

        XCTAssertEqual(registrar.connectionOpened(),
                       [.register(local), .register(b)],
                       "offline hosts must not be registered again; order is local then connect order")
    }
}
