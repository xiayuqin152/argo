import XCTest
import Foundation
@testable import LoomKit

private let simUDID = "11111111-1111-4111-8111-111111111111"
private let simDeveloperDir = "/Applications/Xcode.app/Contents/Developer"
private let simBetaDeveloperDir = "/Applications/Xcode Beta.app/Contents/Developer"
private let simCLT = "/Library/Developer/CommandLineTools"
private let simPNG = Data(base64Encoded: "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8/x8AAwMCAO+aZ1cAAAAASUVORK5CYII=")!

private actor AsyncGate {
    private var arrived = false
    private var cancelled = false
    private var released = false
    private var arrivalWaiters: [CheckedContinuation<Void, Never>] = []
    private var cancelWaiters: [CheckedContinuation<Void, Never>] = []
    private var releaseWaiters: [CheckedContinuation<Void, Never>] = []

    func enterAndWait(observeCancellation: Bool = false) async {
        arrived = true
        for w in arrivalWaiters { w.resume() }
        arrivalWaiters.removeAll()
        if released { return }
        if observeCancellation {
            await withTaskCancellationHandler {
                await self.waitRelease()
            } onCancel: {
                Task { await self.markCancelled() }
            }
        } else {
            await waitRelease()
        }
    }

    private func waitRelease() async {
        if released { return }
        await withCheckedContinuation { releaseWaiters.append($0) }
    }

    private func markCancelled() {
        cancelled = true
        for w in cancelWaiters { w.resume() }
        cancelWaiters.removeAll()
    }

    func waitUntilEntered() async {
        if arrived { return }
        await withCheckedContinuation { arrivalWaiters.append($0) }
    }

    func waitUntilCancelled() async {
        if cancelled { return }
        await withCheckedContinuation { cancelWaiters.append($0) }
    }

    func release() {
        released = true
        for w in releaseWaiters { w.resume() }
        releaseWaiters.removeAll()
    }
}

private actor SimulatorFixture: SimulatorInputDriver {
    var booted = false
    var mode = "ready"
    var calls: [[String]] = []
    var inputs: [(String, SimulatorInput)] = []
    var releases: [String] = []
    var events: [String] = []
    var preparations = 0
    var activeDeveloperDir = simDeveloperDir
    var registeredDeveloperDir: String? = simDeveloperDir
    var registeredLookups = 0
    var preparedDirectories: [String] = []
    private var inventoryGate: AsyncGate?
    private var launchGate: (bundleId: String, gate: AsyncGate)?
    private var releaseGate: AsyncGate?
    func setMode(_ value: String) { mode = value }
    func setToolchain(active: String, registered: String?) { activeDeveloperDir = active; registeredDeveloperDir = registered }
    func armInventoryGate(_ gate: AsyncGate?) { inventoryGate = gate }
    func armLaunchGate(bundleId: String, gate: AsyncGate?) { launchGate = gate.map { (bundleId, $0) } }
    func armReleaseGate(_ gate: AsyncGate?) { releaseGate = gate }
    func eventLog() -> [String] { events }
    func registeredXcode() -> String? { registeredLookups += 1; return registeredDeveloperDir }
    func toolchainSnapshot() -> (Int, [String]) { (registeredLookups, preparedDirectories) }
    func command(_ path: String, _ rawArgs: [String], _ timeout: TimeInterval) async throws -> Data {
        calls.append([path] + rawArgs)
        let wrapped = path == "/usr/bin/env"
        let args = wrapped ? Array(rawArgs.dropFirst(2)) : rawArgs
        var developerDir = wrapped ? String(rawArgs[0].dropFirst("DEVELOPER_DIR=".count)) : activeDeveloperDir
        if developerDir.hasSuffix(".app") { developerDir += "/Contents/Developer" }
        func failure(_ status: Int32, _ stderr: String) -> SimulatorCommandFailure { SimulatorCommandFailure(path: path, args: rawArgs, status: status, stderr: stderr) }
        if path == "/usr/bin/xcode-select", args == ["-p"] {
            if mode == "selection-failure" { throw MacCapError(.failed, "fixture selection failure") }
            return Data((activeDeveloperDir + "\n").utf8)
        }
        if args == ["--find", "simctl"] {
            if mode == "discovery-timeout" { throw MacCapError(.timeout, "fixture discovery timeout") }
            if mode == "discovery-cancelled" { throw CancellationError() }
            if mode == "registered-timeout", wrapped { throw MacCapError(.timeout, "fixture registered Xcode timeout") }
            if mode == "registered-cancelled", wrapped { throw CancellationError() }
            if mode == "invalid-tool-path" { return Data("relative/simctl\n".utf8) }
            if mode == "no-xcode" || ![simDeveloperDir, simBetaDeveloperDir].contains(developerDir) { throw failure(72, "xcrun: error: unable to find utility simctl") }
            return Data((developerDir + "/usr/bin/simctl\n").utf8)
        }
        if args == ["xcodebuild", "-license", "check"] {
            if ![simDeveloperDir, simBetaDeveloperDir].contains(developerDir) { throw failure(72, "fixture invalid developer directory") }
            if mode == "setup-license" { throw failure(69, "fixture Xcode license not accepted") }
            if mode == "setup-check-failure" { throw failure(64, "fixture check command failed") }
            if mode == "setup-license-timeout" { throw MacCapError(.timeout, "fixture license check timeout") }
            return Data()
        }
        if args == ["xcodebuild", "-checkFirstLaunchStatus"] {
            if mode == "setup-first-launch" { throw failure(1, "fixture first launch incomplete") }
            if mode == "setup-first-launch-cancelled" { throw MacCapError(.aborted, "fixture first launch cancelled") }
            return Data()
        }
        if args == ["simctl", "list", "--json"] {
            if let gate = inventoryGate {
                inventoryGate = nil
                await gate.enterAndWait()
            }
            if mode == "list-failure" { throw MacCapError(.failed, "CoreSimulator fixture failure 42") }
            if ["setup-license", "setup-first-launch", "setup-check-failure", "setup-license-timeout", "setup-first-launch-cancelled", "list-process-failure"].contains(mode) { throw failure(1, "CoreSimulator fixture failure 42") }
            if mode == "invalid-json" { return Data("invalid fixture JSON".utf8) }
            if mode == "list-timeout" { throw MacCapError(.timeout, "fixture list timeout") }
            if mode == "list-cancelled" { throw CancellationError() }
            let available = mode != "unavailable"
            let devices: [[String: Any]] = mode == "no-runtime" ? [] : [["udid": simUDID, "name": "iPhone fixture", "state": booted ? "Booted" : "Shutdown", "isAvailable": available]]
            return try JSONSerialization.data(withJSONObject: ["runtimes": [["identifier": "com.apple.CoreSimulator.SimRuntime.iOS-18-5", "version": "18.5", "isAvailable": available]], "devices": ["com.apple.CoreSimulator.SimRuntime.iOS-18-5": devices]])
        }
        if args.contains("launch"), let target = launchGate, args.last == target.bundleId {
            launchGate = nil
            events.append("launch-start:" + target.bundleId)
            await target.gate.enterAndWait(observeCancellation: true)
            events.append("launch-end:" + target.bundleId)
            try Task.checkCancellation()
        }
        if args.contains("boot") { if mode == "boot-failure" { throw MacCapError(.failed, "simctl boot: fixture failure 42") }; booted = true }
        if args.contains("bootstatus") {
            try await Task.sleep(nanoseconds: mode == "slow-boot" ? 1_000_000_000 : 20_000_000)
        }
        if args.contains("screenshot") {
            if mode == "no-frame" { return Data("not PNG".utf8) }
            if mode == "slow-frame" { try await Task.sleep(nanoseconds: 1_000_000_000) }
            return simPNG
        }
        return Data()
    }
    func prepare(session: String, udid: String, developerDir: String) async throws {
        if mode == "no-hid" { throw MacCapError(.unavailable, "fixture HID unavailable") }
        preparations += 1
        preparedDirectories.append(developerDir)
    }
    func send(session: String, udid: String, input: SimulatorInput) async throws { try Task.checkCancellation(); inputs.append((session, input)) }
    func release(session: String) async {
        events.append("release-start:" + session)
        if let gate = releaseGate {
            releaseGate = nil
            await gate.enterAndWait()
        }
        releases.append(session)
        events.append("release-end:" + session)
    }
    func snapshot() -> ([[String]], Int, Int, Int) { (calls, preparations, inputs.count, releases.count) }
}

final class SimulatorTests: XCTestCase {
    private func make(override: String? = nil) -> (SimulatorHost, SimulatorFixture) {
        let fixture = SimulatorFixture()
        return (SimulatorHost(command: { p, a, t in try await fixture.command(p, a, t) }, developerDirectoryOverride: { override }, registeredXcode: { await fixture.registeredXcode() }, input: fixture), fixture)
    }
    private func connect(_ host: SimulatorHost, _ owner: String = "paired-a", _ ws: String = "ws-a") async throws -> String {
        let reply = try await host.request(owner: owner, op: "connect", args: ["workspace": ws, "udid": simUDID])
        return try XCTUnwrap((reply["session"] as? [String: Any])?["id"] as? String)
    }
    func testAvailabilityPreservesXcodeRuntimeAndDeviceFailures() async throws {
        let (host, fixture) = make()
        for mode in ["no-xcode", "no-runtime", "unavailable"] {
            await fixture.setMode(mode)
            let r = try await host.request(owner: "a", op: "devices", args: ["workspace": "ws-a"])
            XCTAssertEqual(r["available"] as? Bool, false)
            XCTAssertFalse((r["message"] as? String ?? "").isEmpty)
            if mode == "no-xcode" { XCTAssertTrue((r["message"] as? String ?? "").contains("unable to find utility simctl")) }
        }
        await fixture.setMode("boot-failure")
        do { _ = try await connect(host); XCTFail("boot should fail") } catch let e as MacCapError { XCTAssertTrue(e.message.contains("fixture failure 42")) }
        await fixture.setMode("no-hid")
        do { _ = try await connect(host); XCTFail("missing input should fail attach") } catch let e as MacCapError { XCTAssertTrue(e.message.contains("HID unavailable")) }
        await fixture.setMode("no-frame")
        do { _ = try await connect(host); XCTFail("missing frame should fail attach") } catch { }
        await fixture.setMode("ready")
        _ = try await connect(host)
    }
    func testInventoryFailuresKeepTheirStage() async throws {
        let (host, fixture) = make()
        for (mode, code, stage, cause) in [
            ("list-failure", "simulator_enumeration_failed", "enumeration", "failed"),
            ("invalid-json", "simulator_inventory_invalid", "parsing", "failed"),
            ("list-timeout", "simulator_enumeration_failed", "enumeration", "timeout"),
            ("list-cancelled", "simulator_enumeration_failed", "enumeration", "aborted")
        ] {
            await fixture.setMode(mode)
            let reply = try await host.request(owner: "a", op: "devices", args: ["workspace": "ws-a"])
            XCTAssertEqual(reply["code"] as? String, code, mode)
            XCTAssertEqual(reply["stage"] as? String, stage, mode)
            XCTAssertEqual(reply["causeCode"] as? String, cause, mode)
        }
        await fixture.setMode("list-timeout")
        do { _ = try await connect(host); XCTFail("timed out inventory must stop connection") }
        catch let error as MacCapError { XCTAssertEqual(error.code, .timeout); XCTAssertTrue(error.message.contains("fixture list timeout")) }
    }
    func testToolchainSelectionHonorsOverrideAndRegisteredXcode() async throws {
        let cases: [(String, String?, String?, String, String?, Int)] = [
            (simDeveloperDir, simBetaDeveloperDir, nil, "ready", simDeveloperDir, 0),
            (simCLT, simDeveloperDir, nil, "ready", simDeveloperDir, 1),
            (simCLT, nil, nil, "xcode_unavailable", nil, 1),
            (simCLT, "/Applications/Incomplete.app/Contents/Developer", nil, "xcode_unavailable", nil, 1),
            (simCLT, simDeveloperDir, simBetaDeveloperDir, "ready", simBetaDeveloperDir, 0),
            (simCLT, simDeveloperDir, "/Applications/Xcode Beta.app", "ready", simBetaDeveloperDir, 0),
            (simDeveloperDir, simDeveloperDir, "/missing/Xcode.app", "developer_dir_invalid", nil, 0),
            (simDeveloperDir, simDeveloperDir, "relative/Xcode.app", "developer_dir_invalid", nil, 0),
            (simDeveloperDir, simDeveloperDir, "", "developer_dir_invalid", nil, 0)
        ]
        for (active, registered, override, code, directory, lookups) in cases {
            let (host, fixture) = make(override: override)
            await fixture.setToolchain(active: active, registered: registered)
            let reply = try await host.request(owner: "a", op: "devices", args: ["workspace": "ws-a"])
            XCTAssertEqual(reply["code"] as? String, code, "override=\(String(describing: override))")
            let snapshot = await fixture.toolchainSnapshot()
            XCTAssertEqual(snapshot.0, lookups)
            let calls = await fixture.snapshot().0
            if let directory { XCTAssertTrue(calls.contains(["/usr/bin/env", "DEVELOPER_DIR=" + directory, "/usr/bin/xcrun", "simctl", "list", "--json"])) }
            else { XCTAssertFalse(calls.contains { $0.contains("simctl") && $0.contains("list") }) }
            XCTAssertFalse(calls.contains { $0.contains("--switch") || $0.contains("-accept") || $0.contains("-runFirstLaunch") || $0.contains("open") })
        }
    }
    func testDiscoveryIsLazyAndPreservesInterruptions() async throws {
        let (host, fixture) = make()
        await fixture.setToolchain(active: simCLT, registered: simDeveloperDir)
        _ = try await host.request(owner: "a", op: "status", args: ["workspace": "ws-a"])
        do { _ = try await host.request(owner: "a", op: "devices", args: ["workspace": "../invalid"]); XCTFail("invalid request accepted") } catch { }
        let before = await fixture.snapshot()
        XCTAssertTrue(before.0.isEmpty)
        let cases: [(String, String, String?, String, Int)] = [
            ("discovery-timeout", simCLT, nil, "timeout", 0),
            ("discovery-cancelled", simCLT, nil, "aborted", 0),
            ("selection-failure", simCLT, nil, "failed", 0),
            ("invalid-tool-path", simDeveloperDir, nil, "failed", 0),
            ("discovery-timeout", simCLT, simBetaDeveloperDir, "timeout", 0),
            ("discovery-cancelled", simCLT, simBetaDeveloperDir, "aborted", 0),
            ("registered-timeout", simCLT, nil, "timeout", 1),
            ("registered-cancelled", simCLT, nil, "aborted", 1)
        ]
        for (mode, active, override, cause, lookups) in cases {
            let (host, fixture) = make(override: override)
            await fixture.setToolchain(active: active, registered: simDeveloperDir)
            await fixture.setMode(mode)
            let reply = try await host.request(owner: "a", op: "devices", args: ["workspace": "ws-a"])
            XCTAssertEqual(reply["code"] as? String, "toolchain_discovery_failed", mode)
            XCTAssertEqual(reply["stage"] as? String, "discovery")
            XCTAssertEqual(reply["causeCode"] as? String, cause)
            let count = await fixture.toolchainSnapshot().0
            XCTAssertEqual(count, lookups)
        }
    }
    func testSetupClassificationUsesReadOnlyChecks() async throws {
        for (mode, code, stage, firstLaunch, cause, detail) in [
            ("setup-license", "xcode_license_required", "license", false, "failed", "fixture Xcode license not accepted"),
            ("setup-first-launch", "xcode_first_launch_required", "first_launch", true, "failed", "fixture first launch incomplete"),
            ("setup-check-failure", "simulator_enumeration_failed", "enumeration", false, "failed", "fixture check command failed"),
            ("list-process-failure", "simulator_enumeration_failed", "enumeration", true, "failed", "CoreSimulator fixture failure 42"),
            ("setup-license-timeout", "simulator_enumeration_failed", "enumeration", false, "timeout", "fixture license check timeout"),
            ("setup-first-launch-cancelled", "simulator_enumeration_failed", "enumeration", true, "aborted", "fixture first launch cancelled")
        ] {
            let (host, fixture) = make()
            await fixture.setMode(mode)
            let reply = try await host.request(owner: "a", op: "devices", args: ["workspace": "ws-a"])
            XCTAssertEqual(reply["code"] as? String, code, mode)
            XCTAssertEqual(reply["stage"] as? String, stage, mode)
            XCTAssertEqual(reply["causeCode"] as? String, cause, mode)
            XCTAssertTrue((reply["message"] as? String ?? "").contains("CoreSimulator fixture failure 42"))
            XCTAssertTrue((reply["message"] as? String ?? "").contains(detail), mode)
            let calls = await fixture.snapshot().0
            XCTAssertTrue(calls.contains { Array($0.suffix(3)) == ["xcodebuild", "-license", "check"] })
            XCTAssertEqual(calls.contains { $0.contains("-checkFirstLaunchStatus") }, firstLaunch)
            XCTAssertFalse(calls.contains { $0.contains("-accept") || $0.contains("-runFirstLaunch") || $0.contains("--switch") })
        }
    }
    func testConcurrentConnectReusesAndOwnsExactDevice() async throws {
        let (host, fixture) = make()
        async let first = connect(host)
        async let second = connect(host)
        let (a, b) = try await (first, second)
        XCTAssertEqual(a, b)
        let snapshot = await fixture.snapshot()
        XCTAssertEqual(snapshot.1, 1)
        XCTAssertEqual(snapshot.0.filter { $0.contains("boot") }.count, 1)
        do { _ = try await connect(host, "paired-b", "ws-b"); XCTFail("another owner must not attach") } catch { }
        for (owner, ws, token) in [("paired-b", "ws-a", a), ("paired-a", "ws-b", a), ("paired-a", "ws-a", simUDID)] {
            do { _ = try await host.request(owner: owner, op: "input", args: ["workspace": ws, "session": token, "kind": "tap", "x": 0.5, "y": 0.5]); XCTFail("wrong binding accepted") } catch { }
        }
        _ = try await host.request(owner: "paired-a", op: "input", args: ["workspace": "ws-a", "session": a, "kind": "tap", "x": 0.5, "y": 0.5])
        let afterInput = await fixture.snapshot()
        XCTAssertEqual(afterInput.2, 1)
    }
    func testCancellingDuplicateConnectLeavesOtherWaiter() async throws {
        let (host, fixture) = make()
        await fixture.setMode("slow-boot")
        let first = Task { try await host.request(owner: "paired-a", op: "connect", args: ["workspace": "ws-a", "udid": simUDID, "session": UUID().uuidString]) }
        for _ in 0..<100 {
            if (await fixture.snapshot()).0.contains(where: { $0.contains("bootstatus") }) { break }
            try await Task.sleep(nanoseconds: 2_000_000)
        }
        let second = Task { try await host.request(owner: "paired-a", op: "connect", args: ["workspace": "ws-a", "udid": simUDID, "session": UUID().uuidString]) }
        try await Task.sleep(nanoseconds: 50_000_000)
        first.cancel()
        do { _ = try await first.value; XCTFail("cancelled duplicate returned a connection") } catch { }
        let reply = try await second.value
        XCTAssertNotNil(reply["session"])
        let state = try await host.request(owner: "paired-a", op: "status", args: ["workspace": "ws-a"])
        XCTAssertNotNil(state["session"] as? [String: Any])
    }
    func testCancellingAllDuplicateConnectsReleasesDevice() async throws {
        let (host, fixture) = make()
        await fixture.setMode("slow-frame")
        let first = Task { try await self.connect(host) }
        for _ in 0..<100 {
            if (await fixture.snapshot()).1 == 1 { break }
            try await Task.sleep(nanoseconds: 2_000_000)
        }
        let prepared = await fixture.snapshot()
        XCTAssertEqual(prepared.1, 1)
        let second = Task { try await self.connect(host) }
        try await Task.sleep(nanoseconds: 50_000_000)
        first.cancel(); second.cancel()
        for request in [first, second] {
            do { _ = try await request.value; XCTFail("cancelled waiter returned a connection") }
            catch { XCTAssertTrue(error is CancellationError, "unexpected error: \(error)") }
        }
        let state = try await host.request(owner: "paired-a", op: "status", args: ["workspace": "ws-a"])
        let snapshot = await fixture.snapshot()
        XCTAssertTrue(state["session"] is NSNull)
        XCTAssertEqual(state["connecting"] as? Bool, false)
        XCTAssertEqual(snapshot.1, 1)
        XCTAssertEqual(snapshot.3, 1, "all cancelled waiters must release the prepared HID once")
        await fixture.setMode("ready")
        _ = try await connect(host, "paired-b", "ws-b")
        await host.abort(owner: "paired-b")
    }
    func testAbortDisconnectAndRecoveryNeverShutdownDevice() async throws {
        let (host, fixture) = make()
        let first = try await connect(host)
        let frame = try await host.request(owner: "paired-a", op: "screenshot", args: ["workspace": "ws-a", "session": first])
        XCTAssertEqual(frame["udid"] as? String, simUDID)
        XCTAssertEqual(frame["width"] as? Int, 1)
        await host.abort(owner: "paired-a")
        do { _ = try await host.request(owner: "paired-a", op: "launch", args: ["workspace": "ws-a", "session": first, "bundleId": "com.example.app"]); XCTFail("stale session accepted") } catch { }
        let next = try await connect(host, "paired-b", "ws-b")
        XCTAssertNotEqual(first, next)
        _ = try await host.request(owner: "paired-b", op: "disconnect", args: ["workspace": "ws-b", "session": next])
        let snapshot = await fixture.snapshot()
        XCTAssertFalse(snapshot.0.contains { $0.contains("shutdown") || $0.contains("erase") || $0.contains("delete") })
        XCTAssertEqual(snapshot.3, 2)
        XCTAssertEqual(snapshot.0.filter { $0.contains("boot") }.count, 1, "a user-booted Simulator is only attached")
    }
    func testCloseDuringBootCancelsOnlyItsOwnRequest() async throws {
        let (host, fixture) = make()
        await fixture.setMode("slow-boot")
        let requested = UUID().uuidString
        let connect = Task { try await host.request(owner: "paired-a", op: "connect", args: ["workspace": "ws-a", "udid": simUDID, "session": requested]) }
        for _ in 0..<100 {
            if (await fixture.snapshot()).0.contains(where: { $0.contains("bootstatus") }) { break }
            try await Task.sleep(nanoseconds: 2_000_000)
        }
        _ = try await host.request(owner: "paired-a", op: "disconnect", args: ["workspace": "ws-a", "session": requested])
        do { _ = try await connect.value; XCTFail("a closed pane cannot publish a connection") } catch { }
        let state = try await host.request(owner: "paired-a", op: "status", args: ["workspace": "ws-a"])
        XCTAssertTrue(state["session"] is NSNull)
        await fixture.setMode("ready")
        _ = try await self.connect(host, "paired-b", "ws-b")
    }
    func testKeyboardAndCoordinatesRejectBeforePartialInput() throws {
        XCTAssertEqual(try SimulatorKeyboard.events("A"), [.init(0xe1, true), .init(4, true), .init(4, false), .init(0xe1, false)])
        XCTAssertEqual(try SimulatorKeyboard.events("\r\n"), [.init(0x28, true), .init(0x28, false)])
        XCTAssertThrowsError(try SimulatorKeyboard.events("hello你好"))
        let invalid: [Any] = [-0.1, 1.1, Double.nan, true]
        for value in invalid {
            XCTAssertThrowsError(try SimulatorInput(["kind": "tap", "x": value, "y": 0.5]))
        }
        XCTAssertThrowsError(try SimulatorInput(["kind": "tap", "x": 0.5, "y": 0.5, "udid": simUDID]))
        XCTAssertThrowsError(try SimulatorProtocol.frame(Data("not PNG".utf8), session: simUDID, udid: simUDID))
    }
    func testSimulatorAppBundlePolicyAndPlatform() throws {
        let rawRoot = FileManager.default.temporaryDirectory.appendingPathComponent("argo-simulator-test-" + UUID().uuidString)
        try FileManager.default.createDirectory(at: rawRoot, withIntermediateDirectories: true)
        let root = URL(fileURLWithPath: MacCapFilePolicy.realpath(rawRoot.path) ?? rawRoot.path)
        defer { try? FileManager.default.removeItem(at: root) }
        let app = root.appendingPathComponent("Example.app")
        try FileManager.default.createDirectory(at: app, withIntermediateDirectories: true)
        let info: [String: Any] = ["CFBundleIdentifier": "com.example.fixture", "CFBundleSupportedPlatforms": ["iPhoneSimulator"]]
        try PropertyListSerialization.data(fromPropertyList: info, format: .xml, options: 0).write(to: app.appendingPathComponent("Info.plist"))
        let policy = MacCapFilePolicy(home: root.path, roots: [root.path])
        XCTAssertEqual(try SimulatorApp.validate(app.path, policy: policy), "com.example.fixture")
        try FileManager.default.createSymbolicLink(at: app.appendingPathComponent("escape"), withDestinationURL: root)
        XCTAssertThrowsError(try SimulatorApp.validate(app.path, policy: policy))
        try FileManager.default.removeItem(at: app.appendingPathComponent("escape"))
        try PropertyListSerialization.data(fromPropertyList: ["CFBundleIdentifier": "com.example.fixture", "CFBundleSupportedPlatforms": ["iPhoneOS"]], format: .xml, options: 0).write(to: app.appendingPathComponent("Info.plist"))
        XCTAssertThrowsError(try SimulatorApp.validate(app.path, policy: policy))
    }
    func testInstallLaunchAndScreenshotUseBoundSimulatorOnly() async throws {
        let (host, fixture) = make()
        await fixture.setToolchain(active: simCLT, registered: simDeveloperDir)
        let id = try await connect(host)
        await fixture.setToolchain(active: simBetaDeveloperDir, registered: simBetaDeveloperDir)
        let rawRoot = FileManager.default.temporaryDirectory.appendingPathComponent("argo-simulator-app-" + UUID().uuidString)
        try FileManager.default.createDirectory(at: rawRoot, withIntermediateDirectories: true)
        let root = URL(fileURLWithPath: MacCapFilePolicy.realpath(rawRoot.path) ?? rawRoot.path)
        let app = root.appendingPathComponent("Example.app")
        try FileManager.default.createDirectory(at: app, withIntermediateDirectories: true)
        defer { try? FileManager.default.removeItem(at: root) }
        try PropertyListSerialization.data(fromPropertyList: ["CFBundleIdentifier": "com.example.fixture", "CFBundleSupportedPlatforms": ["iPhoneSimulator"]], format: .xml, options: 0).write(to: app.appendingPathComponent("Info.plist"))
        let policy = MacCapFilePolicy(home: root.path, roots: [root.path])
        let installed = try await host.request(owner: "paired-a", op: "install", args: ["workspace": "ws-a", "session": id, "path": app.path], filePolicy: policy)
        XCTAssertEqual(installed["bundleId"] as? String, "com.example.fixture")
        _ = try await host.request(owner: "paired-a", op: "launch", args: ["workspace": "ws-a", "session": id, "bundleId": "com.example.fixture"])
        _ = try await host.request(owner: "paired-a", op: "input", args: ["workspace": "ws-a", "session": id, "kind": "button", "button": "home"])
        let frame = try await host.request(owner: "paired-a", op: "screenshot", args: ["workspace": "ws-a", "session": id])
        XCTAssertEqual(frame["session"] as? String, id)
        let calls = await fixture.snapshot().0
        let prefix = ["/usr/bin/env", "DEVELOPER_DIR=" + simDeveloperDir, "/usr/bin/xcrun"]
        XCTAssertTrue(calls.contains(prefix + ["simctl", "install", simUDID, app.path]))
        XCTAssertTrue(calls.contains(prefix + ["simctl", "launch", simUDID, "com.example.fixture"]))
        XCTAssertTrue(calls.contains(prefix + ["simctl", "launch", simUDID, "com.apple.springboard"]))
        XCTAssertTrue(calls.filter { $0.contains("simctl") && !$0.contains("--find") }.allSatisfy { Array($0.prefix(prefix.count)) == prefix })
        let toolchain = await fixture.toolchainSnapshot()
        XCTAssertEqual(toolchain.0, 1)
        XCTAssertEqual(toolchain.1, [simDeveloperDir])
        XCTAssertFalse(calls.contains { $0.contains("open") || $0.contains("booted") || $0.contains("-b") })
    }
    func testCommandExecutorPreservesExitAndChildEnvironment() async throws {
        let before = ProcessInfo.processInfo.environment["DEVELOPER_DIR"]
        let data = try await SimulatorHost.execute("/usr/bin/env", ["DEVELOPER_DIR=" + simBetaDeveloperDir, "/usr/bin/printenv", "DEVELOPER_DIR"], 5)
        XCTAssertEqual(String(decoding: data, as: UTF8.self).trimmingCharacters(in: .whitespacesAndNewlines), simBetaDeveloperDir)
        XCTAssertEqual(ProcessInfo.processInfo.environment["DEVELOPER_DIR"], before)
        do { _ = try await SimulatorHost.execute("/bin/sh", ["-c", "printf 'fixture stderr' >&2; exit 69"], 5); XCTFail("nonzero command accepted") }
        catch let error as SimulatorCommandFailure { XCTAssertEqual(error.status, 69); XCTAssertEqual(error.stderr, "fixture stderr") }
    }

    func testDetachRejectsResumingJobsAndHoldsReservationUntilDrainCompletes() async throws {
        let (host, fixture) = make()
        let session = try await connect(host)

        let jobGate = AsyncGate()
        await fixture.armLaunchGate(bundleId: "com.example.first", gate: jobGate)
        let firstJob = Task {
            try await host.request(owner: "paired-a", op: "launch", args: ["workspace": "ws-a", "session": session, "bundleId": "com.example.first"])
        }
        await jobGate.waitUntilEntered()

        let inventoryGate = AsyncGate()
        await fixture.armInventoryGate(inventoryGate)
        let secondJob = Task {
            try await host.request(owner: "paired-a", op: "launch", args: ["workspace": "ws-a", "session": session, "bundleId": "com.example.second"])
        }
        await inventoryGate.waitUntilEntered()

        let releaseGate = AsyncGate()
        await fixture.armReleaseGate(releaseGate)
        let disconnectTask = Task {
            try await host.request(owner: "paired-a", op: "disconnect", args: ["workspace": "ws-a", "session": session])
        }
        await jobGate.waitUntilCancelled()

        // While detach awaits work1.result, bindings[scope] is already cleared
        // and reservations[udid] is still held for both same and other scopes.
        let statusDuringDrain = try await host.request(owner: "paired-a", op: "status", args: ["workspace": "ws-a"])
        XCTAssertTrue(statusDuringDrain["session"] is NSNull)
        do {
            _ = try await host.request(owner: "paired-a", op: "screenshot", args: ["workspace": "ws-a", "session": session])
            XCTFail("fresh request during detach must fail")
        } catch let error as MacCapError {
            XCTAssertEqual(error.code, .notFound)
        }
        do {
            _ = try await connect(host, "paired-a", "ws-a")
            XCTFail("same workspace must wait for detach drain before re-binding UDID")
        } catch let error as MacCapError {
            XCTAssertEqual(error.code, .unavailable)
        }
        do {
            _ = try await connect(host, "paired-b", "ws-b")
            XCTFail("other workspace must not bind UDID while detach is draining")
        } catch let error as MacCapError {
            XCTAssertEqual(error.code, .denied)
        }

        // Let work1 unwind so detach advances into await input.release(session:).
        await jobGate.release()
        await releaseGate.waitUntilEntered()

        // Resume Request 2 from inventory while detach is suspended in input.release.
        await inventoryGate.release()
        do {
            _ = try await secondJob.value
            XCTFail("request resuming from inventory during detach must abort without spawning a job")
        } catch let error as MacCapError {
            XCTAssertEqual(error.code, .aborted)
        }

        // Reservation must remain held until input.release finishes.
        do {
            _ = try await connect(host, "paired-b", "ws-b")
            XCTFail("other workspace must not bind UDID before input.release finishes")
        } catch let error as MacCapError {
            XCTAssertEqual(error.code, .denied)
        }
        do {
            _ = try await connect(host, "paired-a", "ws-a")
            XCTFail("same workspace must not bind UDID before input.release finishes")
        } catch let error as MacCapError {
            XCTAssertEqual(error.code, .unavailable)
        }

        await releaseGate.release()
        let disconnected = try await disconnectTask.value
        XCTAssertEqual(disconnected["disconnected"] as? Bool, true)
        do { _ = try await firstJob.value; XCTFail("cancelled job must not succeed") } catch { }

        let calls = await fixture.snapshot().0
        XCTAssertFalse(calls.contains { $0.contains("com.example.second") }, "resuming job must never run simctl launch")
        let events = await fixture.eventLog()
        let launchEnd = try XCTUnwrap(events.firstIndex(of: "launch-end:com.example.first"))
        let releaseStart = try XCTUnwrap(events.firstIndex(of: "release-start:" + session))
        XCTAssertLessThan(launchEnd, releaseStart, "active job must drain before input.release runs")

        let nextSession = try await connect(host, "paired-b", "ws-b")
        XCTAssertNotEqual(nextSession, session)
    }

    func testDetachWithoutActiveJobRejectsResumingRequestAcrossInputRelease() async throws {
        let (host, fixture) = make()
        let session = try await connect(host)

        let inventoryGate = AsyncGate()
        await fixture.armInventoryGate(inventoryGate)
        let screenshotTask = Task {
            try await host.request(owner: "paired-a", op: "screenshot", args: ["workspace": "ws-a", "session": session])
        }
        await inventoryGate.waitUntilEntered()

        let releaseGate = AsyncGate()
        await fixture.armReleaseGate(releaseGate)
        let disconnectTask = Task {
            try await host.request(owner: "paired-a", op: "disconnect", args: ["workspace": "ws-a", "session": session])
        }
        await releaseGate.waitUntilEntered()

        let callsBeforeResume = (await fixture.snapshot()).0.filter { $0.contains("screenshot") }.count
        await inventoryGate.release()
        do {
            _ = try await screenshotTask.value
            XCTFail("screenshot resuming during detach must abort")
        } catch let error as MacCapError {
            XCTAssertEqual(error.code, .aborted)
        }
        let callsAfterResume = (await fixture.snapshot()).0.filter { $0.contains("screenshot") }.count
        XCTAssertEqual(callsBeforeResume, callsAfterResume, "screenshot must not run after detach began")

        await releaseGate.release()
        let reply = try await disconnectTask.value
        XCTAssertEqual(reply["disconnected"] as? Bool, true)
        _ = try await connect(host, "paired-a", "ws-a")
    }

    func testAbortCancelsAndDrainsBeforeReleasingReservation() async throws {
        let (host, fixture) = make()
        let session = try await connect(host)

        let jobGate = AsyncGate()
        await fixture.armLaunchGate(bundleId: "com.example.aborting", gate: jobGate)
        let activeJob = Task {
            try await host.request(owner: "paired-a", op: "launch", args: ["workspace": "ws-a", "session": session, "bundleId": "com.example.aborting"])
        }
        await jobGate.waitUntilEntered()

        let inventoryGate = AsyncGate()
        await fixture.armInventoryGate(inventoryGate)
        let lateJob = Task {
            try await host.request(owner: "paired-a", op: "launch", args: ["workspace": "ws-a", "session": session, "bundleId": "com.example.late"])
        }
        await inventoryGate.waitUntilEntered()

        let releaseGate = AsyncGate()
        await fixture.armReleaseGate(releaseGate)
        let abortTask = Task { await host.abort(owner: "paired-a") }
        await jobGate.waitUntilCancelled()

        do {
            _ = try await connect(host, "paired-b", "ws-b")
            XCTFail("UDID must remain reserved while abort drains active job")
        } catch let error as MacCapError {
            XCTAssertEqual(error.code, .denied)
        }

        await jobGate.release()
        await releaseGate.waitUntilEntered()
        await inventoryGate.release()

        do {
            _ = try await lateJob.value
            XCTFail("late request must abort during host abort")
        } catch let error as MacCapError {
            XCTAssertEqual(error.code, .aborted)
        }
        do {
            _ = try await connect(host, "paired-b", "ws-b")
            XCTFail("UDID must remain reserved until abort finishes input.release")
        } catch let error as MacCapError {
            XCTAssertEqual(error.code, .denied)
        }

        await releaseGate.release()
        await abortTask.value
        do { _ = try await activeJob.value; XCTFail("aborted job must not succeed") } catch { }

        let calls = await fixture.snapshot().0
        XCTAssertFalse(calls.contains { $0.contains("com.example.late") })
        _ = try await connect(host, "paired-b", "ws-b")
    }

    func testDisconnectDuringPendingConnectHoldsReservationUntilReleaseCompletes() async throws {
        let (host, fixture) = make()
        await fixture.setMode("slow-boot")
        let requested = UUID().uuidString
        let pendingConnect = Task {
            try await host.request(owner: "paired-a", op: "connect", args: ["workspace": "ws-a", "udid": simUDID, "session": requested])
        }
        for _ in 0..<100 {
            if (await fixture.snapshot()).0.contains(where: { $0.contains("bootstatus") }) { break }
            try await Task.sleep(nanoseconds: 2_000_000)
        }

        let releaseGate = AsyncGate()
        await fixture.armReleaseGate(releaseGate)
        let disconnectTask = Task {
            try await host.request(owner: "paired-a", op: "disconnect", args: ["workspace": "ws-a", "session": requested])
        }
        await releaseGate.waitUntilEntered()

        await fixture.setMode("ready")
        do {
            _ = try await connect(host, "paired-a", "ws-a")
            XCTFail("same workspace must wait for pending disconnect release")
        } catch let error as MacCapError {
            XCTAssertEqual(error.code, .unavailable)
        }
        do {
            _ = try await connect(host, "paired-b", "ws-b")
            XCTFail("other workspace must wait for pending disconnect release")
        } catch let error as MacCapError {
            XCTAssertEqual(error.code, .denied)
        }

        await releaseGate.release()
        let disconnected = try await disconnectTask.value
        XCTAssertEqual(disconnected["disconnected"] as? Bool, true)
        do { _ = try await pendingConnect.value; XCTFail("disconnected pending connect must fail") } catch { }
        _ = try await connect(host, "paired-b", "ws-b")
    }
}
