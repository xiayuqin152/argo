import Foundation
import XCTest
@testable import LoomKit

private struct RecordedCall: Sendable, Equatable {
    var executable: String
    var arguments: [String]
    var environment: [String: String]
    var timeout: TimeInterval
}

private final class RecordingRunner: LocalRuntimeCommandRunning, @unchecked Sendable {
    private let lock = NSLock()
    private(set) var calls: [RecordedCall] = []
    var handler: @Sendable (RecordedCall) async throws -> LocalRuntimeCommandResult

    init(handler: @escaping @Sendable (RecordedCall) async throws -> LocalRuntimeCommandResult) {
        self.handler = handler
    }

    func run(executable: URL, arguments: [String], environment: [String: String],
             timeout: TimeInterval) async throws -> LocalRuntimeCommandResult {
        let call = RecordedCall(executable: executable.path, arguments: arguments,
                                environment: environment, timeout: timeout)
        lock.lock(); calls.append(call); lock.unlock()
        return try await handler(call)
    }

    var snapshot: [RecordedCall] {
        lock.lock(); defer { lock.unlock() }
        return calls
    }
}

private struct StaticHasher: LocalRuntimeFileHashing {
    var hash: String
    func sha256(_ file: URL) async throws -> String { hash }
}

private final class CountingHasher: LocalRuntimeFileHashing, @unchecked Sendable {
    private let lock = NSLock()
    private var _calls = 0
    let hash: String

    init(hash: String) { self.hash = hash }

    var calls: Int {
        lock.lock(); defer { lock.unlock() }
        return _calls
    }

    func sha256(_ file: URL) async throws -> String {
        lock.lock(); _calls += 1; lock.unlock()
        return hash
    }
}

private actor IntCounter {
    private(set) var count = 0
    func increment() { count += 1 }
}

private actor RuntimeTransition {
    private var installed = false, stopped = false, started = false
    var snapshot: (installed: Bool, stopped: Bool, started: Bool) { (installed, stopped, started) }
    func didInstall() { installed = true }
    func didStop() { stopped = true }
    func didStart() { started = true }
}

private final class RuntimeFixture {
    let root: URL
    let resources: URL
    let bundleRoot: URL
    let binary: URL
    let hash = String(repeating: "a", count: 64)
    let version = "0.1.0"
    let commit = "abc123"

    init(arch: Arch = .arm64, declarationArch: Arch? = nil, build: Int? = nil) throws {
        root = FileManager.default.temporaryDirectory
            .appendingPathComponent("argo-local-runtime-\(UUID().uuidString)", isDirectory: true)
        resources = root.appendingPathComponent("resources", isDirectory: true)
        bundleRoot = resources.appendingPathComponent("local", isDirectory: true)
        try FileManager.default.createDirectory(at: bundleRoot, withIntermediateDirectories: true)
        let dir = bundleRoot.appendingPathComponent(arch.darwinDir, isDirectory: true)
        try FileManager.default.createDirectory(at: dir, withIntermediateDirectories: true)
        binary = dir.appendingPathComponent("argo")
        let payload = Data("#!/bin/sh\nexit 0\n".utf8)
        try payload.write(to: binary)
        let key = "\(arch.darwinDir)/argo"
        let manifest = Manifest(loomd: LoomdVersion(version: version, commit: commit, ptyd: 1, build: build),
                                files: [key: .init(sha256: hash, size: Int64(payload.count))])
        let data = try JSONEncoder().encode(manifest)
        try data.write(to: bundleRoot.appendingPathComponent("manifest.json"))
        if let declarationArch {
            // A valid file for the wrong runtime arch is caught by load(arch:).
            let wrong = Manifest(loomd: manifest.loomd,
                                 files: ["\(declarationArch.darwinDir)/argo": .init(sha256: hash, size: Int64(payload.count))])
            try JSONEncoder().encode(wrong).write(to: bundleRoot.appendingPathComponent("manifest.json"))
        }
    }

    func bundle(arch: Arch = .arm64) async throws -> LocalRuntimeBundle {
        try await LocalRuntimeBundle.load(resources: resources, arch: arch,
                                          hasher: StaticHasher(hash: hash))
    }

    func paths() -> LocalRuntimePaths {
        LocalRuntimePaths(runtimeRoot: root.appendingPathComponent("runtime", isDirectory: true))
    }

    func makeToken(_ paths: LocalRuntimePaths, token: String = "tok-secret") throws {
        let dir = paths.tokenFile.deletingLastPathComponent()
        try FileManager.default.createDirectory(at: dir, withIntermediateDirectories: true,
                                                 attributes: [.posixPermissions: 0o700])
        try Data(token.utf8).write(to: paths.tokenFile)
        try FileManager.default.setAttributes([.posixPermissions: 0o600], ofItemAtPath: paths.tokenFile.path)
    }

    deinit { try? FileManager.default.removeItem(at: root) }
}

private let standaloneStop = ["stop", "--if-local", "34567", "12345", "1760000000.123456"]
private let supervisedStop = standaloneStop + ["9001", "1760000000.000001"]

private func statusJSON(running: Bool, verified: Bool, port: Int?, mode: String = "local",
                        reason: String? = nil, version: String = "0.1.0", commit: String = "abc123",
                        supervisorRunning: Bool = false, supervisorVerified: Bool = true, supervisorPID: Int? = 9001,
                        supervisorStart: String? = "1760000000.000001", build: Int? = nil,
                        pid: Int = 12_345) -> String {
    var serve: [String: Any] = ["running": running, "verified": verified, "pid": pid, "mode": mode]
    serve["port"] = port
    // status --json only includes the listener and version of a verified serve.
    if verified {
        serve["start"] = "1760000000.123456"
        if let port { serve["bound"] = "127.0.0.1:\(port)" }
        serve["version"] = version
        serve["commit"] = commit
    }
    if let build { serve["build"] = build }
    if let reason { serve["reason"] = reason }
    var supervisor: [String: Any] = ["running": supervisorRunning, "verified": supervisorRunning && supervisorVerified]
    if supervisorRunning {
        supervisor["pid"] = supervisorPID
        supervisor["start"] = supervisorStart
    }
    let doc: [String: Any] = [
        "schema": 1,
        "serve": serve,
        "supervisor": supervisor,
        "ptyd": ["running": false, "verified": false],
        "gateway": "disabled",
        "tailcat": "disabled",
    ]
    return String(decoding: try! JSONSerialization.data(withJSONObject: doc), as: UTF8.self)
}

final class LocalRuntimeBundleTests: XCTestCase {
    func testManifestArchAndHashAreVerified() async throws {
        let fixture = try RuntimeFixture()
        let bundle = try await fixture.bundle()
        XCTAssertEqual(bundle.version, "0.1.0")
        XCTAssertEqual(bundle.binary.lastPathComponent, "argo")

        do {
            _ = try await LocalRuntimeBundle.load(resources: fixture.resources, arch: .amd64,
                                                   hasher: StaticHasher(hash: fixture.hash))
            XCTFail("wrong arch must fail")
        } catch let error as LocalRuntimeError {
            XCTAssertTrue(error.localizedDescription.contains("darwin-amd64"))
        }
    }

    func testWrongHashFails() async throws {
        let fixture = try RuntimeFixture()
        do {
            _ = try await LocalRuntimeBundle.load(resources: fixture.resources, arch: .arm64,
                                                   hasher: StaticHasher(hash: String(repeating: "b", count: 64)))
            XCTFail("wrong hash must fail")
        } catch let error as LocalRuntimeError {
            XCTAssertTrue(error.localizedDescription.contains("SHA-256"))
        }
    }

    func testIncompleteManifestCommitOrSizeIsRejected() async throws {
        let fixture = try RuntimeFixture()
        let manifestURL = fixture.bundleRoot.appendingPathComponent("manifest.json")
        let raw = try JSONSerialization.jsonObject(with: Data(contentsOf: manifestURL)) as! [String: Any]
        var withoutCommit = raw
        var loomd = withoutCommit["loomd"] as! [String: Any]
        loomd.removeValue(forKey: "commit")
        withoutCommit["loomd"] = loomd
        try JSONSerialization.data(withJSONObject: withoutCommit).write(to: manifestURL)
        do {
            _ = try await LocalRuntimeBundle.load(resources: fixture.resources, arch: .arm64,
                                                   hasher: StaticHasher(hash: fixture.hash))
            XCTFail("missing commit must fail")
        } catch let error as LocalRuntimeError {
            XCTAssertTrue(error.localizedDescription.contains("version/commit/ptyd"))
        }

        var withoutSize = raw
        var files = withoutSize["files"] as! [String: Any]
        let key = "\(Arch.arm64.darwinDir)/argo"
        var file = files[key] as! [String: Any]
        file.removeValue(forKey: "size")
        files[key] = file
        withoutSize["files"] = files
        try JSONSerialization.data(withJSONObject: withoutSize).write(to: manifestURL)
        do {
            _ = try await LocalRuntimeBundle.load(resources: fixture.resources, arch: .arm64,
                                                   hasher: StaticHasher(hash: fixture.hash))
            XCTFail("missing size must fail")
        } catch let error as LocalRuntimeError {
            XCTAssertTrue(error.localizedDescription.contains("size"))
        }
    }

    func testRuntimeRootRejectsSymlink() throws {
        let base = FileManager.default.temporaryDirectory
            .appendingPathComponent("argo-runtime-symlink-\(UUID().uuidString)", isDirectory: true)
        let target = base.appendingPathComponent("target", isDirectory: true)
        let link = base.appendingPathComponent("link", isDirectory: true)
        defer { try? FileManager.default.removeItem(at: base) }
        try FileManager.default.createDirectory(at: target, withIntermediateDirectories: true)
        try FileManager.default.createSymbolicLink(at: link, withDestinationURL: target)
        XCTAssertThrowsError(try LocalRuntimePaths(runtimeRoot: link).ensure())
    }

}

final class LocalRuntimeStarterTests: XCTestCase {
    private func checkBuildTransition(installedBuild: Int?, runningBuild: Int?, targetBuild: Int,
                                      install: Bool, restart: Bool) async throws {
        let fixture = try RuntimeFixture(build: targetBuild)
        let paths = fixture.paths()
        try fixture.makeToken(paths)
        try FileManager.default.createDirectory(at: paths.link.deletingLastPathComponent(),
                                                withIntermediateDirectories: true)
        try Data().write(to: paths.link)
        let bundle = try await fixture.bundle()
        let transition = RuntimeTransition()
        let runner = RecordingRunner { call in
            let state = await transition.snapshot
            if call.arguments == ["version", "--json"] {
                let value = LoomdVersion(version: fixture.version, commit: fixture.commit,
                                         ptyd: 1, build: installedBuild)
                return LocalRuntimeCommandResult(exitCode: 0,
                    stdout: String(decoding: try JSONEncoder().encode(value), as: UTF8.self), stderr: "")
            }
            if call.arguments == ["install", "--link", paths.link.path, "--json"] {
                XCTAssertTrue(install)
                XCTAssertEqual(call.executable, bundle.binary.path)
                await transition.didInstall()
                return LocalRuntimeCommandResult(exitCode: 0, stdout: "", stderr: "")
            }
            if call.arguments == ["status", "--json"] {
                return LocalRuntimeCommandResult(exitCode: 0,
                    stdout: statusJSON(running: true, verified: true, port: 34567,
                                       build: state.started ? targetBuild : runningBuild), stderr: "")
            }
            if call.arguments == standaloneStop {
                XCTAssertTrue(restart)
                XCTAssertEqual(state.installed, install)
                await transition.didStop()
                return LocalRuntimeCommandResult(exitCode: 0, stdout: "", stderr: "")
            }
            if call.arguments == ["serve", "--local", "--daemon", "--port", "34567", "--link", paths.link.path] {
                XCTAssertTrue(state.stopped)
                await transition.didStart()
                return LocalRuntimeCommandResult(exitCode: 0, stdout: "", stderr: "")
            }
            XCTFail("unexpected runtime command: \(call.arguments)")
            return LocalRuntimeCommandResult(exitCode: 1, stdout: "", stderr: "unexpected command")
        }
        let starter = LocalRuntimeStarter(paths: paths, bundle: bundle, runner: runner,
            healthProbe: { _, _ in
                let state = await transition.snapshot
                XCTAssertEqual(state.started, restart)
                return Health.Info(capabilities: ["serve.local"])
            }, portChooser: { _ in XCTFail("upgrade must preserve the page port"); return 9999 })
        let endpoint = try await starter.start(preferredPort: nil, baseEnvironment: [:])
        let state = await transition.snapshot
        XCTAssertEqual(state.installed, install, "the installed binary and the running process need independent build checks")
        XCTAssertEqual(state.stopped, restart)
        XCTAssertEqual(state.started, restart)
        XCTAssertEqual(endpoint.port, 34567)
        XCTAssertEqual(endpoint.status.serve?.build ?? 0, targetBuild)
        XCTAssertFalse(runner.snapshot.contains { $0.arguments.contains("ptyd") }, "local upgrade must preserve terminals")
    }

    func testSameCommitNewBuildInstallsAndRestartsLocalPageService() async throws {
        try await checkBuildTransition(installedBuild: 3699, runningBuild: 3699,
                                       targetBuild: 3701, install: true, restart: true)
    }

    func testCurrentLinkStillRestartsOlderRunningBuild() async throws {
        try await checkBuildTransition(installedBuild: 3701, runningBuild: 3699,
                                       targetBuild: 3701, install: false, restart: true)
    }

    func testLinkUpgradeReplacesOldBuildRecoveredBySupervisor() async throws {
        try await checkSupervisorUpgrade(reserved: true)
        try await checkSupervisorUpgrade(reserved: false)
    }

    private func checkSupervisorUpgrade(reserved: Bool, replaced: Bool = false) async throws {
        let fixture = try RuntimeFixture(build: 3701)
        let paths = fixture.paths()
        try paths.ensure()
        try fixture.makeToken(paths)
        try Data().write(to: paths.link)
        let bundle = try await fixture.bundle()
        let transition = RuntimeTransition()
        let old = statusJSON(running: true, verified: true, port: 34567, supervisorRunning: true, build: 3699)
        let gone = statusJSON(running: false, verified: false, port: 34567, reason: "process_gone",
                              supervisorRunning: true, build: 0, pid: 12_344)
        let upgradePort = reserved ? 34567 : 34588
        let current = statusJSON(running: true, verified: true, port: upgradePort, supervisorRunning: true,
                                 supervisorPID: 9002, build: 3701, pid: 12_346)
        let recover = ["serve", "--local", "--daemon", "--port", "34567", "--link", paths.link.path]
        let restart = ["serve", "--local", "--daemon", "--port", String(upgradePort), "--link", paths.link.path]
        let resolutions = IntCounter()
        let runner = RecordingRunner { call in
            XCTAssertEqual(call.environment["XDG_STATE_HOME"], paths.state.path)
            let state = await transition.snapshot
            if call.arguments == ["version", "--json"] {
                return .init(exitCode: 0, stdout: #"{"version":"0.1.0","commit":"abc123","ptyd":1,"build":3699}"#, stderr: "")
            }
            if call.arguments == ["status", "--json"] {
                guard state.installed else { return .init(exitCode: 1, stdout: "", stderr: "old status unavailable") }
                let status = !state.started ? gone : (state.stopped ? current : old)
                return .init(exitCode: 0, stdout: status, stderr: "")
            }
            if call.arguments == ["install", "--link", paths.link.path, "--json"] {
                await transition.didInstall()
            } else if call.arguments == (state.stopped ? restart : recover) {
                XCTAssertEqual(call.environment["PATH"], "/opt/argo-test")
                await transition.didStart()
            } else if call.arguments == supervisedStop {
                XCTAssertEqual(call.executable, paths.link.path)
                XCTAssertTrue(state.started, "process_gone alone must not authorize a stop")
                await transition.didStop()
                if replaced { return .init(exitCode: 1, stdout: "local_changed\n", stderr: "changed") }
            } else {
                XCTFail("unexpected command \(call.arguments)")
            }
            return .init(exitCode: 0, stdout: "", stderr: "")
        }
        let starter = LocalRuntimeStarter(paths: paths, bundle: bundle, runner: runner,
            healthProbe: { port, _ in
                let state = await transition.snapshot
                XCTAssertTrue(state.stopped, "must not probe the recovered old build")
                XCTAssertEqual(port, upgradePort)
                return Health.Info(capabilities: ["serve.local"])
            }, portChooser: { preferred in
                XCTAssertFalse(reserved)
                XCTAssertEqual(preferred, 34567)
                XCTAssertEqual(runner.snapshot.last?.arguments, supervisedStop, "only choose a new port after stopping")
                return 34588
            }, portReserver: { port in
                XCTAssertEqual(port, 34567)
                return reserved
            })
        let endpoint = try await starter.start(preferredPort: 9999, baseEnvironment: [:], resolveStartEnvironment: {
            await resolutions.increment()
            return ["PATH": "/opt/argo-test"]
        })
        let resolutionCount = await resolutions.count
        XCTAssertEqual(resolutionCount, 1)
        XCTAssertEqual(endpoint.status.serve?.build, 3701)
        XCTAssertEqual(endpoint.status.serve?.pid, 12_346)
        XCTAssertEqual(runner.snapshot.dropFirst(2).map(\.arguments), [
            ["install", "--link", paths.link.path, "--json"], ["status", "--json"],
            recover, ["status", "--json"], supervisedStop,
        ] + (replaced ? [] : [restart]) + [["status", "--json"]])
    }

    private enum LaunchFailure { case version, owner, mode, stop, replaced }

    private func checkRejectedLaunch(initial: String, launched: String, commands: [String],
                                     failure: LaunchFailure = .version,
                                     file: StaticString = #filePath, line: UInt = #line) async throws {
        let fixture = try RuntimeFixture(build: 3701)
        let paths = fixture.paths()
        try paths.ensure()
        try Data().write(to: paths.link)
        let bundle = try await fixture.bundle()
        let transition = RuntimeTransition()
        let runner = RecordingRunner { call in
            switch call.arguments.first {
            case "version":
                return .init(exitCode: 0, stdout: #"{"version":"0.1.0","commit":"abc123","ptyd":1,"build":3701}"#, stderr: "")
            case "status":
                let state = await transition.snapshot
                return .init(exitCode: 0, stdout: state.started || state.stopped ? launched : initial, stderr: "")
            case "serve": await transition.didStart()
            case "stop":
                if failure == .stop { return .init(exitCode: 1, stdout: "", stderr: "still running") }
                if failure == .replaced {
                    XCTAssertEqual(call.arguments, supervisedStop, file: file, line: line)
                    await transition.didStop()
                    return .init(exitCode: 1, stdout: "local_changed\n", stderr: "changed")
                }
            default: XCTFail("unexpected command \(call.arguments)", file: file, line: line)
            }
            return .init(exitCode: 0, stdout: "", stderr: "")
        }
        // No token file: attempting to read it would throw .token instead.
        let starter = LocalRuntimeStarter(paths: paths, bundle: bundle, runner: runner,
            healthProbe: { _, _ in XCTFail("unexpected health probe", file: file, line: line); return nil },
            portChooser: { _ in 34567 })
        do {
            _ = try await starter.start(preferredPort: 34567, baseEnvironment: [:])
            XCTFail("unexpectedly accepted \(launched)", file: file, line: line)
        } catch let error as LocalRuntimeError {
            switch (failure, error) {
            case (.version, .invalidStatus(let detail)):
                let status = try JSONDecoder().decode(LoomdStatus.self, from: Data(launched.utf8))
                let serve = try XCTUnwrap(status.serve)
                let actual = [try XCTUnwrap(serve.version), try XCTUnwrap(serve.commit), "build \(serve.build ?? 0)"]
                let target = [fixture.version, fixture.commit, "build \(bundle.buildNumber)"]
                for value in actual + target + ["34567"] {
                    XCTAssertTrue(detail.contains(value), detail, file: file, line: line)
                }
            case (.owner, .unknownOwner), (.mode, .wrongMode), (.replaced, .invalidStatus): break
            case (.stop, .commandFailed(command: "argo stop", status: 1, stderr: "still running")): break
            default: XCTFail("unexpected launch failure \(error)", file: file, line: line)
            }
        }
        XCTAssertEqual(runner.snapshot.dropFirst(2).compactMap { $0.arguments.first }, commands, file: file, line: line)
    }

    func testUpgradeRejectsPersistentVersionCommitOrBuildMismatchBeforeToken() async throws {
        let initial = statusJSON(running: true, verified: true, port: 34567, build: 3699, pid: 12_344)
        for stale in [
            statusJSON(running: true, verified: true, port: 34567, version: "0.0.9", build: 3701),
            statusJSON(running: true, verified: true, port: 34567, commit: "old", build: 3701),
            statusJSON(running: true, verified: true, port: 34567, build: 3699),
            statusJSON(running: true, verified: true, port: 34567),
        ] {
            try await checkRejectedLaunch(initial: initial, launched: stale, commands: ["stop", "serve", "status"])
        }
    }

    func testSupervisorRecoveryDoesNotStopOrProbeAnotherProcess() async throws {
        let gone = statusJSON(running: false, verified: false, port: 34567, reason: "process_gone", supervisorRunning: true)
        let cases: [(String, LaunchFailure)] = [
            (statusJSON(running: false, verified: false, port: 34567, reason: "identity_mismatch", supervisorRunning: true), .owner),
            (statusJSON(running: true, verified: true, port: 34567, mode: "default", supervisorRunning: true, build: 3699), .mode),
            (statusJSON(running: true, verified: true, port: 34568, supervisorRunning: true, build: 3699), .owner),
            (statusJSON(running: true, verified: true, port: 34567, supervisorRunning: true,
                        supervisorVerified: false, build: 3699), .version),
            (statusJSON(running: true, verified: true, port: 34567, supervisorRunning: true,
                        supervisorPID: 9002, build: 3699), .version),
            (statusJSON(running: true, verified: true, port: 34567, supervisorRunning: true,
                        supervisorStart: "1760000001.000001", build: 3699), .version),
        ]
        for (other, failure) in cases {
            try await checkRejectedLaunch(initial: gone, launched: other, commands: ["serve", "status"], failure: failure)
        }
    }

    func testRecoveryRequiresOriginalLocalRecordAndVerifiedSupervisor() async throws {
        let cases: [(Int?, String?, Int?)] = [(nil, "s", 34567), (9001, nil, 34567), (9001, "s", nil)]
        for (pid, start, port) in cases {
            let gone = statusJSON(running: false, verified: false, port: port, reason: "process_gone",
                                  supervisorRunning: true, supervisorPID: pid, supervisorStart: start)
            let old = statusJSON(running: true, verified: true, port: 34567, supervisorRunning: true,
                                 supervisorPID: pid, supervisorStart: start, build: 3699)
            try await checkRejectedLaunch(initial: gone, launched: old, commands: ["serve", "status"])
        }
        let old = statusJSON(running: true, verified: true, port: 34567, supervisorRunning: true, build: 3699)
        let unverified = statusJSON(running: false, verified: false, port: 34567, reason: "process_gone",
                                    supervisorRunning: true, supervisorVerified: false)
        let cold = statusJSON(running: false, verified: false, port: 34567, reason: "process_gone")
        let otherMode = statusJSON(running: false, verified: false, port: 34567, mode: "default",
                                   reason: "process_gone", supervisorRunning: true)
        for initial in [unverified, cold, otherMode] {
            try await checkRejectedLaunch(initial: initial, launched: old, commands: ["serve", "status"])
        }
    }

    func testLiveUpgradeRequiresCompleteSupervisorIdentity() async throws {
        for status in [
            statusJSON(running: true, verified: true, port: 34567, supervisorRunning: true, supervisorVerified: false),
            statusJSON(running: true, verified: true, port: 34567, supervisorRunning: true, supervisorStart: nil),
        ] {
            try await checkRejectedLaunch(initial: status, launched: status, commands: [], failure: .owner)
        }
    }

    func testRecoveredBuildStillStaleAfterOneRestartIsRejected() async throws {
        let gone = statusJSON(running: false, verified: false, port: 34567, reason: "process_gone", supervisorRunning: true)
        let old = statusJSON(running: true, verified: true, port: 34567, supervisorRunning: true, build: 3699)
        try await checkRejectedLaunch(initial: gone, launched: old, commands: ["serve", "status", "stop", "serve", "status"])
        try await checkRejectedLaunch(initial: gone, launched: old, commands: ["serve", "status", "stop"], failure: .stop)
    }

    func testUpgradeRechecksSamePortReplacementWithoutStoppingIt() async throws {
        // After recovery the replacement is already current. No second launch.
        try await checkSupervisorUpgrade(reserved: true, replaced: true)

        // A running old build can be replaced before stop, too. Recheck once
        // without reading the token for a stale or different listener.
        let old = statusJSON(running: true, verified: true, port: 34567, supervisorRunning: true, build: 3699)
        for replacement in [
            statusJSON(running: true, verified: true, port: 34567, build: 3699, pid: 12_346),
            statusJSON(running: true, verified: true, port: 34568, build: 3701, pid: 12_346),
            statusJSON(running: true, verified: true, port: 34567, mode: "default", build: 3701, pid: 12_346),
        ] {
            try await checkRejectedLaunch(initial: old, launched: replacement,
                                          commands: ["stop", "status"], failure: .replaced)
        }
    }

    func testOldLinkIsUpdatedWithoutRestartingCurrentBuild() async throws {
        try await checkBuildTransition(installedBuild: 3699, runningBuild: 3701,
                                       targetBuild: 3701, install: true, restart: false)
    }

    func testSameBuildReusesLocalServiceAndUnnumberedBuildStillUpgrades() async throws {
        try await checkBuildTransition(installedBuild: 3701, runningBuild: 3701,
                                       targetBuild: 3701, install: false, restart: false)
        try await checkBuildTransition(installedBuild: nil, runningBuild: nil,
                                       targetBuild: 3701, install: true, restart: true)
    }

    func testExplicitOlderBundleReplacesNewerLocalBuild() async throws {
        try await checkBuildTransition(installedBuild: 3701, runningBuild: 3701,
                                       targetBuild: 3699, install: true, restart: true)
    }

    func testCancelledUpgradePreflightKeepsHealthyRuntimeAndLink() async throws {
        let fixture = try RuntimeFixture(build: 3701)
        let paths = fixture.paths()
        try paths.ensure()
        try fixture.makeToken(paths)
        let oldBinary = fixture.root.appendingPathComponent("old-argo")
        try Data().write(to: oldBinary)
        try FileManager.default.createSymbolicLink(at: paths.link, withDestinationURL: oldBinary)
        let bundle = try await fixture.bundle()
        let installArgs = ["install", "--link", paths.link.path, "--json"]
        let runner = RecordingRunner { call in
            switch call.arguments {
            case ["version", "--json"]:
                return LocalRuntimeCommandResult(exitCode: 0,
                    stdout: #"{"version":"0.1.0","commit":"abc123","ptyd":1,"build":3699}"#, stderr: "")
            case ["status", "--json"]:
                return LocalRuntimeCommandResult(exitCode: 0, stdout: statusJSON(
                    running: true, verified: true, port: 34567, supervisorRunning: true, build: 3699), stderr: "")
            case installArgs:
                return LocalRuntimeCommandResult(exitCode: 1,
                    stdout: #"{"code":"ptyd_mismatch","confirm":"C1","error":"terminals running"}"#, stderr: "")
            default:
                return LocalRuntimeCommandResult(exitCode: 1, stdout: "", stderr: "unexpected \(call.arguments)")
            }
        }
        let starter = LocalRuntimeStarter(paths: paths, bundle: bundle, runner: runner,
            healthProbe: { _, _ in Health.Info(capabilities: ["serve.local"]) })

        do {
            _ = try await starter.start(preferredPort: nil, baseEnvironment: [:], confirmUpgrade: { _ in false })
            XCTFail("cancelled upgrade must throw")
        } catch LocalRuntimeError.cancelled {
        }

        let endpoint = try await starter.probe(baseEnvironment: [:])
        XCTAssertEqual(endpoint.status.serve?.build, 3699)
        XCTAssertEqual(try FileManager.default.destinationOfSymbolicLink(atPath: paths.link.path), oldBinary.path)
        let lifecycle = runner.snapshot.map(\.arguments).filter { $0.first != "status" && $0.first != "version" }
        XCTAssertEqual(lifecycle, [installArgs])
    }

    func testFreshStartInstallsPassesLinkAndUsesVerifiedStatusBeforeToken() async throws {
        let fixture = try RuntimeFixture()
        let paths = fixture.paths()
        try fixture.makeToken(paths)
        let bundle = try await fixture.bundle()
        let link = paths.link
        var installed = false
        var started = false
        var healthCalls = 0
        let runner = RecordingRunner { call in
            if call.executable == bundle.binary.path, call.arguments.starts(with: ["install"]) {
                try FileManager.default.createDirectory(at: link.deletingLastPathComponent(),
                                                        withIntermediateDirectories: true)
                try Data().write(to: link)
                installed = true
                return LocalRuntimeCommandResult(exitCode: 0, stdout: "ok\n", stderr: "")
            }
            if call.arguments == ["serve", "--local", "--daemon", "--port", "34567", "--link", link.path] {
                XCTAssertTrue(installed)
                started = true
                return LocalRuntimeCommandResult(exitCode: 0, stdout: "", stderr: "")
            }
            if call.arguments == ["status", "--json"] {
                return LocalRuntimeCommandResult(
                    exitCode: 0,
                    stdout: started ? statusJSON(running: true, verified: true, port: 34567)
                                    : statusJSON(running: false, verified: false, port: nil, reason: "process_gone"),
                    stderr: "")
            }
            return LocalRuntimeCommandResult(exitCode: 1, stdout: "", stderr: "unexpected \(call.arguments)")
        }
        let starter = LocalRuntimeStarter(
            paths: paths, bundle: bundle, runner: runner,
            healthProbe: { port, token in
                healthCalls += 1
                XCTAssertEqual(port, 34567)
                XCTAssertEqual(token, "tok-secret")
                return Health.Info(version: "0.1.0", capabilities: ["serve.local"])
            },
            portChooser: { _ in 34567 })
        let endpoint = try await starter.start(preferredPort: 34567,
                                               baseEnvironment: ["HOME": "/tmp/test-home", "PATH": "/usr/bin"])
        XCTAssertEqual(endpoint.port, 34567)
        XCTAssertEqual(endpoint.token, "tok-secret")
        XCTAssertEqual(healthCalls, 1)
        let calls = runner.snapshot
        XCTAssertTrue(calls.contains { $0.arguments.starts(with: ["install", "--link"]) })
        XCTAssertTrue(calls.contains { $0.arguments.contains("--local") && $0.arguments.contains("--daemon") })
        XCTAssertFalse(calls.contains { $0.arguments.joined().contains("tok-secret") })
        XCTAssertTrue(calls.allSatisfy { $0.environment["XDG_STATE_HOME"] == paths.state.path })
        XCTAssertEqual(calls.first?.timeout ?? 0, 60)
    }

    func testVerifiedReuseDoesNotInstallStartOrProbeAnotherListener() async throws {
        let fixture = try RuntimeFixture()
        let paths = fixture.paths()
        try fixture.makeToken(paths)
        try FileManager.default.createDirectory(at: paths.link.deletingLastPathComponent(),
                                                withIntermediateDirectories: true)
        try Data().write(to: paths.link)
        let bundle = try await fixture.bundle()
        var startCalls = 0
        let runner = RecordingRunner { call in
            if call.arguments == ["version", "--json"] {
                return LocalRuntimeCommandResult(exitCode: 0, stdout: #"{"version":"0.1.0","commit":"abc123","ptyd":1}"#, stderr: "")
            }
            if call.arguments == ["status", "--json"] {
                return LocalRuntimeCommandResult(exitCode: 0,
                    stdout: statusJSON(running: true, verified: true, port: 34567), stderr: "")
            }
            if call.arguments.first == "serve" { startCalls += 1 }
            return LocalRuntimeCommandResult(exitCode: 1, stdout: "", stderr: "unexpected")
        }
        let starter = LocalRuntimeStarter(paths: paths, bundle: bundle, runner: runner,
                                          healthProbe: { _, _ in Health.Info(capabilities: ["serve.local"]) },
                                          portChooser: { _ in 34567 })
        let endpoint = try await starter.start(preferredPort: 9999, baseEnvironment: [:])
        XCTAssertEqual(endpoint.port, 34567)
        XCTAssertEqual(startCalls, 0)
        XCTAssertFalse(runner.snapshot.contains { $0.arguments.first == "install" })
        XCTAssertFalse(runner.snapshot.contains { $0.arguments.first == "stop" },
                       "reuse/viewer startup must never stop the local daemon")
        let probed = try await starter.probe(port: 34567, baseEnvironment: [:])
        XCTAssertEqual(probed.token, "tok-secret")
    }

    func testUnknownOwnerAndWrongModeAreRefusedBeforeTokenOrStart() async throws {
        let fixture = try RuntimeFixture()
        let paths = fixture.paths()
        try fixture.makeToken(paths)
        try FileManager.default.createDirectory(at: paths.link.deletingLastPathComponent(),
                                                withIntermediateDirectories: true)
        try Data().write(to: paths.link)
        let bundle = try await fixture.bundle()
        for status in [
            statusJSON(running: false, verified: false, port: 34567, reason: "identity_mismatch"),
            statusJSON(running: true, verified: true, port: 34567, mode: "default"),
        ] {
            var startCalls = 0
            var healthCalls = 0
            let runner = RecordingRunner { call in
                if call.arguments == ["version", "--json"] {
                    return LocalRuntimeCommandResult(exitCode: 0, stdout: #"{"version":"0.1.0","commit":"abc123","ptyd":1}"#, stderr: "")
                }
                if call.arguments == ["status", "--json"] {
                    return LocalRuntimeCommandResult(exitCode: 0, stdout: status, stderr: "")
                }
                if call.arguments.first == "serve" { startCalls += 1 }
                return LocalRuntimeCommandResult(exitCode: 1, stdout: "", stderr: "unexpected")
            }
            let starter = LocalRuntimeStarter(paths: paths, bundle: bundle, runner: runner,
                                              healthProbe: { _, _ in healthCalls += 1; return nil },
                                              portChooser: { _ in 34567 })
            do {
                _ = try await starter.start(preferredPort: 34567, baseEnvironment: [:])
                XCTFail("unknown/wrong mode must fail")
            } catch {
                XCTAssertTrue(error is LocalRuntimeError)
            }
            XCTAssertEqual(startCalls, 0)
            XCTAssertEqual(healthCalls, 0)
        }
    }

    func testStartTimeoutAndHealthCapabilityFailureAreExplicit() async throws {
        let fixture = try RuntimeFixture()
        let paths = fixture.paths()
        try fixture.makeToken(paths)
        try FileManager.default.createDirectory(at: paths.link.deletingLastPathComponent(),
                                                withIntermediateDirectories: true)
        try Data().write(to: paths.link)
        let bundle = try await fixture.bundle()
        let runner = RecordingRunner { call in
            if call.arguments == ["version", "--json"] {
                return LocalRuntimeCommandResult(exitCode: 0, stdout: #"{"version":"0.1.0","commit":"abc123","ptyd":1}"#, stderr: "")
            }
            if call.arguments == ["status", "--json"] {
                return LocalRuntimeCommandResult(exitCode: 0,
                    stdout: statusJSON(running: false, verified: false, port: nil, reason: "process_gone"), stderr: "")
            }
            if call.arguments.first == "serve" { throw LocalRuntimeError.timedOut("argo serve") }
            return LocalRuntimeCommandResult(exitCode: 1, stdout: "", stderr: "")
        }
        let starter = LocalRuntimeStarter(paths: paths, bundle: bundle, runner: runner,
                                          healthProbe: { _, _ in nil }, portChooser: { _ in 34567 })
        do {
            _ = try await starter.start(preferredPort: 34567, baseEnvironment: [:])
            XCTFail("timeout must fail")
        } catch let error as LocalRuntimeError {
            if case .timedOut = error {} else { XCTFail("expected timeout, got \(error)") }
        }
    }


    func testSupervisorRestartForcesRecordedPort() async throws {
        let fixture = try RuntimeFixture()
        let paths = fixture.paths()
        try fixture.makeToken(paths)
        try FileManager.default.createDirectory(at: paths.link.deletingLastPathComponent(),
                                                withIntermediateDirectories: true)
        try Data().write(to: paths.link)
        let bundle = try await fixture.bundle()
        let transition = RuntimeTransition()
        let runner = RecordingRunner { call in
            if call.arguments == ["version", "--json"] {
                return LocalRuntimeCommandResult(exitCode: 0, stdout: #"{"version":"0.1.0","commit":"abc123","ptyd":1}"#, stderr: "")
            }
            if call.arguments == ["status", "--json"] {
                let state = await transition.snapshot
                return LocalRuntimeCommandResult(exitCode: 0, stdout: state.started
                    ? statusJSON(running: true, verified: true, port: 34567, supervisorRunning: true)
                    : statusJSON(running: false, verified: false, port: 34567,
                                 reason: "process_gone", supervisorRunning: true), stderr: "")
            }
            if call.arguments.starts(with: ["serve", "--local", "--daemon", "--port"]) {
                XCTAssertEqual(call.arguments[4], "34567")
                await transition.didStart()
                return LocalRuntimeCommandResult(exitCode: 0, stdout: "", stderr: "")
            }
            if call.arguments.first == "stop" { XCTFail("restart must not stop the supervisor") }
            return LocalRuntimeCommandResult(exitCode: 1, stdout: "", stderr: "")
        }
        let starter = LocalRuntimeStarter(paths: paths, bundle: bundle, runner: runner,
                                          healthProbe: { _, _ in Health.Info(capabilities: ["serve.local"]) },
                                          portChooser: { _ in XCTFail("a restarting supervisor keeps its port"); return 9999 })
        let endpoint = try await starter.start(preferredPort: nil, baseEnvironment: [:])
        XCTAssertEqual(endpoint.port, 34567)
    }

    func testSupervisedMissingOrInvalidServePortDoesNotForcePreferredPort() async throws {
        final class PortBox: @unchecked Sendable {
            private let lock = NSLock()
            private var _startedPort: Int?
            private var _chosenPreferred: [Int?] = []
            private var _reservedPorts: [Int] = []

            var startedPort: Int? { lock.withLock { _startedPort } }
            func setStartedPort(_ port: Int) { lock.withLock { _startedPort = port } }
            var chosenPreferred: [Int?] { lock.withLock { _chosenPreferred } }
            func recordChosen(_ preferred: Int?) { lock.withLock { _chosenPreferred.append(preferred) } }
            var reservedPorts: [Int] { lock.withLock { _reservedPorts } }
            func recordReserved(_ port: Int) { lock.withLock { _reservedPorts.append(port) } }
        }

        // 1. preferredPort: 0 (e.g. fresh LoomHost.local().localPort) with running supervisor
        //    and missing/zero serve.port must not fail with missing loopback port or invoke portReserver.
        for (servePort, reason) in [(nil as Int?, "process_gone" as String?), (nil, nil), (0, "process_gone")] {
            let fixture = try RuntimeFixture()
            let paths = fixture.paths()
            try fixture.makeToken(paths)
            try FileManager.default.createDirectory(at: paths.link.deletingLastPathComponent(),
                                                    withIntermediateDirectories: true)
            try Data().write(to: paths.link)
            let bundle = try await fixture.bundle()
            let box = PortBox()
            let runner = RecordingRunner { call in
                if call.arguments == ["version", "--json"] {
                    return LocalRuntimeCommandResult(exitCode: 0, stdout: #"{"version":"0.1.0","commit":"abc123","ptyd":1}"#, stderr: "")
                }
                if call.arguments == ["status", "--json"] {
                    if let port = box.startedPort {
                        return LocalRuntimeCommandResult(exitCode: 0,
                            stdout: statusJSON(running: true, verified: true, port: port, supervisorRunning: true),
                            stderr: "")
                    }
                    return LocalRuntimeCommandResult(exitCode: 0,
                        stdout: statusJSON(running: false, verified: false, port: servePort,
                                           reason: reason, supervisorRunning: true),
                        stderr: "")
                }
                if call.arguments.starts(with: ["serve", "--local", "--daemon", "--port"]),
                   let port = Int(call.arguments[4]) {
                    box.setStartedPort(port)
                    return LocalRuntimeCommandResult(exitCode: 0, stdout: "", stderr: "")
                }
                return LocalRuntimeCommandResult(exitCode: 1, stdout: "", stderr: "unexpected \(call.arguments)")
            }
            let starter = LocalRuntimeStarter(
                paths: paths, bundle: bundle, runner: runner,
                healthProbe: { _, _ in Health.Info(capabilities: ["serve.local"]) },
                portChooser: { preferred in
                    box.recordChosen(preferred)
                    return 34588
                },
                portReserver: { port in
                    box.recordReserved(port)
                    XCTFail("portReserver must not be invoked when serve.port is missing/invalid")
                    return false
                }
            )
            let endpoint = try await starter.start(preferredPort: 0, baseEnvironment: [:])
            XCTAssertEqual(endpoint.port, 34588)
            XCTAssertEqual(box.startedPort, 34588)
            XCTAssertEqual(box.chosenPreferred, [nil], "invalid preferredPort 0 must be sanitized to nil")
            XCTAssertEqual(box.reservedPorts, [])
        }

        // 2. Non-zero preferredPort that is in excludedPorts must not be forced when serve.port is nil.
        for (reason, chooserReturnsExcluded) in [("process_gone" as String?, false), (nil, false), ("process_gone", true)] {
            let fixture = try RuntimeFixture()
            let paths = fixture.paths()
            try fixture.makeToken(paths)
            try FileManager.default.createDirectory(at: paths.link.deletingLastPathComponent(),
                                                    withIntermediateDirectories: true)
            try Data().write(to: paths.link)
            let bundle = try await fixture.bundle()
            let box = PortBox()
            let runner = RecordingRunner { call in
                if call.arguments == ["version", "--json"] {
                    return LocalRuntimeCommandResult(exitCode: 0, stdout: #"{"version":"0.1.0","commit":"abc123","ptyd":1}"#, stderr: "")
                }
                if call.arguments == ["status", "--json"] {
                    if let port = box.startedPort {
                        return LocalRuntimeCommandResult(exitCode: 0,
                            stdout: statusJSON(running: true, verified: true, port: port, supervisorRunning: true),
                            stderr: "")
                    }
                    return LocalRuntimeCommandResult(exitCode: 0,
                        stdout: statusJSON(running: false, verified: false, port: nil,
                                           reason: reason, supervisorRunning: true),
                        stderr: "")
                }
                if call.arguments.starts(with: ["serve", "--local", "--daemon", "--port"]),
                   let port = Int(call.arguments[4]) {
                    box.setStartedPort(port)
                    return LocalRuntimeCommandResult(exitCode: 0, stdout: "", stderr: "")
                }
                return LocalRuntimeCommandResult(exitCode: 1, stdout: "", stderr: "unexpected \(call.arguments)")
            }
            let starter = LocalRuntimeStarter(
                paths: paths, bundle: bundle, runner: runner,
                healthProbe: { _, _ in Health.Info(capabilities: ["serve.local"]) },
                excludedPorts: [34567],
                portChooser: { preferred in
                    box.recordChosen(preferred)
                    return chooserReturnsExcluded ? (preferred ?? 34567) : 34589
                },
                portReserver: { port in
                    box.recordReserved(port)
                    XCTFail("portReserver must not be invoked when serve.port is nil")
                    return false
                }
            )
            let endpoint = try await starter.start(preferredPort: 34567, baseEnvironment: [:])
            XCTAssertEqual(box.reservedPorts, [])
            XCTAssertEqual(box.chosenPreferred, [34567])
            XCTAssertNotEqual(endpoint.port, 34567, "excluded preferredPort must not be forced")
            XCTAssertTrue((1...65535).contains(endpoint.port))
            if !chooserReturnsExcluded {
                XCTAssertEqual(endpoint.port, 34589)
            }
            XCTAssertEqual(box.startedPort, endpoint.port)
        }
    }

    func testVersionUpgradeInstallsStopsThenStartsWithLink() async throws {
        let fixture = try RuntimeFixture()
        let paths = fixture.paths()
        try fixture.makeToken(paths)
        try FileManager.default.createDirectory(at: paths.link.deletingLastPathComponent(),
                                                withIntermediateDirectories: true)
        try Data().write(to: paths.link)
        let bundle = try await fixture.bundle()
        var installed = false, stopped = false, started = false
        let runner = RecordingRunner { call in
            if call.arguments == ["version", "--json"] {
                return LocalRuntimeCommandResult(exitCode: 0, stdout: #"{"version":"0.0.9","commit":"old","ptyd":1}"#, stderr: "")
            }
            if call.arguments.starts(with: ["install", "--link"]) {
                installed = true
                return LocalRuntimeCommandResult(exitCode: 0, stdout: "ok", stderr: "")
            }
            if call.arguments == ["status", "--json"] {
                if !started {
                    return LocalRuntimeCommandResult(exitCode: 0, stdout: statusJSON(
                        running: true, verified: true, port: 34567, version: "0.0.9", commit: "old"), stderr: "")
                }
                return LocalRuntimeCommandResult(exitCode: 0, stdout: statusJSON(
                    running: true, verified: true, port: 34567), stderr: "")
            }
            if call.arguments == standaloneStop {
                stopped = true
                return LocalRuntimeCommandResult(exitCode: 0, stdout: "stopped", stderr: "")
            }
            if call.arguments.starts(with: ["serve", "--local", "--daemon"]) {
                XCTAssertTrue(installed && stopped)
                started = true
                return LocalRuntimeCommandResult(exitCode: 0, stdout: "", stderr: "")
            }
            return LocalRuntimeCommandResult(exitCode: 1, stdout: "", stderr: "")
        }
        let starter = LocalRuntimeStarter(paths: paths, bundle: bundle, runner: runner,
                                          healthProbe: { _, _ in Health.Info(capabilities: ["serve.local"]) },
                                          portChooser: { _ in 34567 })
        let endpoint = try await starter.start(preferredPort: 34567, baseEnvironment: [:])
        XCTAssertEqual(endpoint.version, "0.1.0")
        XCTAssertTrue(installed && stopped && started)
    }

    func testVersionUpgradeReservesExistingPortBeforeStopAndFallsBackOnConflict() async throws {
        // Case 1: portReserver succeeds before `stop` -> existing port reused, portChooser untouched.
        do {
            let fixture = try RuntimeFixture()
            let paths = fixture.paths()
            try fixture.makeToken(paths)
            try FileManager.default.createDirectory(at: paths.link.deletingLastPathComponent(),
                                                    withIntermediateDirectories: true)
            try Data().write(to: paths.link)
            let bundle = try await fixture.bundle()
            final class Events: @unchecked Sendable {
                private let lock = NSLock()
                var log: [String] = []
                func add(_ item: String) { lock.lock(); log.append(item); lock.unlock() }
            }
            let events = Events()
            var started = false
            let runner = RecordingRunner { call in
                if call.arguments == ["version", "--json"] {
                    return LocalRuntimeCommandResult(exitCode: 0, stdout: #"{"version":"0.1.0","commit":"abc123","ptyd":1}"#, stderr: "")
                }
                if call.arguments == ["status", "--json"] {
                    return LocalRuntimeCommandResult(exitCode: 0, stdout: started
                        ? statusJSON(running: true, verified: true, port: 34567)
                        : statusJSON(running: true, verified: true, port: 34567, version: "0.0.9", commit: "old"), stderr: "")
                }
                if call.arguments == standaloneStop {
                    events.add("stop")
                    return LocalRuntimeCommandResult(exitCode: 0, stdout: "stopped", stderr: "")
                }
                if call.arguments.starts(with: ["serve", "--local", "--daemon", "--port"]) {
                    events.add("serve:\(call.arguments[4])")
                    started = true
                    return LocalRuntimeCommandResult(exitCode: 0, stdout: "", stderr: "")
                }
                return LocalRuntimeCommandResult(exitCode: 1, stdout: "", stderr: "")
            }
            let starter = LocalRuntimeStarter(
                paths: paths, bundle: bundle, runner: runner,
                healthProbe: { _, _ in Health.Info(capabilities: ["serve.local"]) },
                portChooser: { _ in events.add("choose"); return 34599 },
                portReserver: { port in events.add("reserve:\(port)"); return true }
            )
            let endpoint = try await starter.start(preferredPort: 34567, baseEnvironment: [:])
            XCTAssertEqual(endpoint.port, 34567)
            XCTAssertEqual(events.log, ["reserve:34567", "stop", "serve:34567"],
                           "upgrade must reserve existing port before stopping the old daemon")
        }

        // Case 2: portReserver refuses (conflict) -> falls back to portChooser after `stop`.
        do {
            let fixture = try RuntimeFixture()
            let paths = fixture.paths()
            try fixture.makeToken(paths)
            try FileManager.default.createDirectory(at: paths.link.deletingLastPathComponent(),
                                                    withIntermediateDirectories: true)
            try Data().write(to: paths.link)
            let bundle = try await fixture.bundle()
            final class Events: @unchecked Sendable {
                private let lock = NSLock()
                var log: [String] = []
                func add(_ item: String) { lock.lock(); log.append(item); lock.unlock() }
            }
            let events = Events()
            var started = false
            let runner = RecordingRunner { call in
                if call.arguments == ["version", "--json"] {
                    return LocalRuntimeCommandResult(exitCode: 0, stdout: #"{"version":"0.1.0","commit":"abc123","ptyd":1}"#, stderr: "")
                }
                if call.arguments == ["status", "--json"] {
                    return LocalRuntimeCommandResult(exitCode: 0, stdout: started
                        ? statusJSON(running: true, verified: true, port: 34588)
                        : statusJSON(running: true, verified: true, port: 34567, version: "0.0.9", commit: "old"), stderr: "")
                }
                if call.arguments == standaloneStop {
                    events.add("stop")
                    return LocalRuntimeCommandResult(exitCode: 0, stdout: "stopped", stderr: "")
                }
                if call.arguments.starts(with: ["serve", "--local", "--daemon", "--port"]) {
                    events.add("serve:\(call.arguments[4])")
                    started = true
                    return LocalRuntimeCommandResult(exitCode: 0, stdout: "", stderr: "")
                }
                return LocalRuntimeCommandResult(exitCode: 1, stdout: "", stderr: "")
            }
            let starter = LocalRuntimeStarter(
                paths: paths, bundle: bundle, runner: runner,
                healthProbe: { _, _ in Health.Info(capabilities: ["serve.local"]) },
                portChooser: { preferred in events.add("choose:\(preferred ?? 0)"); return 34588 },
                portReserver: { port in events.add("reserve:\(port)"); return false }
            )
            let endpoint = try await starter.start(preferredPort: 34567, baseEnvironment: [:])
            XCTAssertEqual(endpoint.port, 34588)
            XCTAssertEqual(events.log, ["reserve:34567", "stop", "choose:34567", "serve:34588"],
                           "conflicting upgrade port must fall back to portChooser after stop")
        }
    }

    func testSupervisorRestartReservesForcedPortWithoutSwitching() async throws {
        let fixture = try RuntimeFixture()
        let paths = fixture.paths()
        try fixture.makeToken(paths)
        try FileManager.default.createDirectory(at: paths.link.deletingLastPathComponent(),
                                                withIntermediateDirectories: true)
        try Data().write(to: paths.link)
        let bundle = try await fixture.bundle()
        final class Events: @unchecked Sendable {
            private let lock = NSLock()
            var log: [String] = []
            func add(_ item: String) { lock.lock(); log.append(item); lock.unlock() }
        }
        let events = Events()
        var started = false
        let runner = RecordingRunner { call in
            if call.arguments == ["version", "--json"] {
                return LocalRuntimeCommandResult(exitCode: 0, stdout: #"{"version":"0.1.0","commit":"abc123","ptyd":1}"#, stderr: "")
            }
            if call.arguments == ["status", "--json"] {
                return LocalRuntimeCommandResult(exitCode: 0, stdout: started
                    ? statusJSON(running: true, verified: true, port: 34567)
                    : statusJSON(running: false, verified: false, port: 34567,
                                 reason: "process_gone", supervisorRunning: true), stderr: "")
            }
            if call.arguments.starts(with: ["serve", "--local", "--daemon", "--port"]) {
                events.add("serve:\(call.arguments[4])")
                started = true
                return LocalRuntimeCommandResult(exitCode: 0, stdout: "", stderr: "")
            }
            return LocalRuntimeCommandResult(exitCode: 1, stdout: "", stderr: "")
        }
        let starter = LocalRuntimeStarter(
            paths: paths, bundle: bundle, runner: runner,
            healthProbe: { _, _ in Health.Info(capabilities: ["serve.local"]) },
            portChooser: { _ in events.add("choose"); return 34599 },
            portReserver: { port in events.add("reserve:\(port)"); return false }
        )
        let endpoint = try await starter.start(preferredPort: nil, baseEnvironment: [:])
        XCTAssertEqual(endpoint.port, 34567)
        XCTAssertEqual(events.log, ["reserve:34567", "serve:34567"],
                       "supervisor restart must invoke portReserver before serve and keep its forced port")
    }

    func testProbeDetectsRuntimeDeathAndRecovery() async throws {
        let fixture = try RuntimeFixture()
        let paths = fixture.paths()
        try fixture.makeToken(paths)
        try FileManager.default.createDirectory(at: paths.link.deletingLastPathComponent(),
                                                withIntermediateDirectories: true)
        try Data().write(to: paths.link)
        let bundle = try await fixture.bundle()
        var verified = true
        let runner = RecordingRunner { call in
            if call.arguments == ["status", "--json"] {
                return LocalRuntimeCommandResult(exitCode: 0, stdout: verified
                    ? statusJSON(running: true, verified: true, port: 34567)
                    : statusJSON(running: false, verified: false, port: 34567, reason: "process_gone"), stderr: "")
            }
            return LocalRuntimeCommandResult(exitCode: 1, stdout: "", stderr: "")
        }
        let starter = LocalRuntimeStarter(paths: paths, bundle: bundle, runner: runner,
                                          healthProbe: { _, _ in Health.Info(capabilities: ["serve.local"]) },
                                          portChooser: { _ in 34567 })
        let live = try await starter.probe(port: 34567, baseEnvironment: [:])
        XCTAssertEqual(live.port, 34567)
        verified = false
        do {
            _ = try await starter.probe(port: 34567, baseEnvironment: [:])
            XCTFail("dead runtime must fail the monitor probe")
        } catch {}
        verified = true
        let recovered = try await starter.probe(port: 34567, baseEnvironment: [:])
        XCTAssertEqual(recovered.port, 34567)
    }

    func testProbeRequiresVerifiedLocalStatusBeforeToken() async throws {
        let fixture = try RuntimeFixture()
        let paths = fixture.paths()
        try fixture.makeToken(paths)
        try FileManager.default.createDirectory(at: paths.link.deletingLastPathComponent(),
                                                withIntermediateDirectories: true)
        try Data().write(to: paths.link)
        let bundle = try await fixture.bundle()
        var healthCalls = 0
        let runner = RecordingRunner { call in
            if call.arguments == ["status", "--json"] {
                return LocalRuntimeCommandResult(exitCode: 0, stdout: statusJSON(
                    running: false, verified: false, port: 34567, reason: "identity_mismatch"), stderr: "")
            }
            return LocalRuntimeCommandResult(exitCode: 1, stdout: "", stderr: "")
        }
        let starter = LocalRuntimeStarter(paths: paths, bundle: bundle, runner: runner,
                                          healthProbe: { _, _ in healthCalls += 1; return Health.Info(capabilities: ["serve.local"]) })
        do {
            _ = try await starter.probe(port: 34567, baseEnvironment: [:])
            XCTFail("unverified local status must not be probed")
        } catch let error as LocalRuntimeError {
            if case .invalidStatus = error {} else { XCTFail("expected invalidStatus, got \(error)") }
        }
        XCTAssertEqual(healthCalls, 0)
    }

    func testMalformedStatusAndMissingCapabilityAreExplicit() async throws {
        let fixture = try RuntimeFixture()
        let paths = fixture.paths()
        try fixture.makeToken(paths)
        try FileManager.default.createDirectory(at: paths.link.deletingLastPathComponent(),
                                                withIntermediateDirectories: true)
        try Data().write(to: paths.link)
        let bundle = try await fixture.bundle()
        let malformed = RecordingRunner { call in
            if call.arguments == ["version", "--json"] {
                return LocalRuntimeCommandResult(exitCode: 0, stdout: #"{"version":"0.1.0","commit":"abc123","ptyd":1}"#, stderr: "")
            }
            if call.arguments == ["status", "--json"] {
                return LocalRuntimeCommandResult(exitCode: 0, stdout: "not json", stderr: "")
            }
            return LocalRuntimeCommandResult(exitCode: 1, stdout: "", stderr: "")
        }
        let first = LocalRuntimeStarter(paths: paths, bundle: bundle, runner: malformed,
                                        healthProbe: { _, _ in nil }, portChooser: { _ in 34567 })
        do {
            _ = try await first.start(preferredPort: 34567, baseEnvironment: [:])
            XCTFail("malformed status must fail")
        } catch let error as LocalRuntimeError {
            if case .invalidStatus = error {} else { XCTFail("expected invalidStatus, got \(error)") }
        }

        let reuse = RecordingRunner { call in
            if call.arguments == ["version", "--json"] {
                return LocalRuntimeCommandResult(exitCode: 0, stdout: #"{"version":"0.1.0","commit":"abc123","ptyd":1}"#, stderr: "")
            }
            if call.arguments == ["status", "--json"] {
                return LocalRuntimeCommandResult(exitCode: 0, stdout: statusJSON(running: true, verified: true, port: 34567), stderr: "")
            }
            return LocalRuntimeCommandResult(exitCode: 1, stdout: "", stderr: "")
        }
        let second = LocalRuntimeStarter(paths: paths, bundle: bundle, runner: reuse,
                                         healthProbe: { _, _ in Health.Info(capabilities: ["other"]) },
                                         portChooser: { _ in 34567 })
        do {
            _ = try await second.start(preferredPort: 34567, baseEnvironment: [:])
            XCTFail("missing serve.local must fail")
        } catch let error as LocalRuntimeError {
            if case .health = error {} else { XCTFail("expected health, got \(error)") }
        }
    }

    func testTokenPermissionsAreEnforcedBeforeHealth() async throws {
        let fixture = try RuntimeFixture()
        let paths = fixture.paths()
        try fixture.makeToken(paths)
        try FileManager.default.setAttributes([.posixPermissions: 0o644], ofItemAtPath: paths.tokenFile.path)
        try FileManager.default.createDirectory(at: paths.link.deletingLastPathComponent(),
                                                withIntermediateDirectories: true)
        try Data().write(to: paths.link)
        let bundle = try await fixture.bundle()
        var healthCalls = 0
        let runner = RecordingRunner { call in
            if call.arguments == ["version", "--json"] {
                return LocalRuntimeCommandResult(exitCode: 0, stdout: #"{"version":"0.1.0","commit":"abc123","ptyd":1}"#, stderr: "")
            }
            if call.arguments == ["status", "--json"] {
                return LocalRuntimeCommandResult(exitCode: 0, stdout: statusJSON(running: true, verified: true, port: 34567), stderr: "")
            }
            return LocalRuntimeCommandResult(exitCode: 1, stdout: "", stderr: "")
        }
        let starter = LocalRuntimeStarter(paths: paths, bundle: bundle, runner: runner,
                                          healthProbe: { _, _ in healthCalls += 1; return Health.Info(capabilities: ["serve.local"]) },
                                          portChooser: { _ in 34567 })
        do {
            _ = try await starter.start(preferredPort: 34567, baseEnvironment: [:])
            XCTFail("0644 token must be refused")
        } catch let error as LocalRuntimeError {
            if case .token = error {} else { XCTFail("expected token error, got \(error)") }
        }
        XCTAssertEqual(healthCalls, 0)
    }

    func testPathsKeepHomeAndCLIConfigsAndPrivateXDG() {
        let paths = LocalRuntimePaths(runtimeRoot: URL(fileURLWithPath: "/tmp/argo-runtime"))
        let base = ["HOME": "/Users/alice", "CLAUDE_CONFIG_DIR": "/Users/alice/.claude",
                    "CODEX_HOME": "/Users/alice/.codex", "PATH": "/usr/bin"]
        let env = paths.environment(base: base)
        XCTAssertEqual(env["HOME"], "/Users/alice")
        XCTAssertEqual(env["CLAUDE_CONFIG_DIR"], "/Users/alice/.claude")
        XCTAssertEqual(env["CODEX_HOME"], "/Users/alice/.codex")
        XCTAssertEqual(env["XDG_CONFIG_HOME"], "/tmp/argo-runtime/config")
        XCTAssertEqual(env["XDG_DATA_HOME"], "/tmp/argo-runtime/data")
        XCTAssertEqual(env["XDG_STATE_HOME"], "/tmp/argo-runtime/state")
        XCTAssertEqual(env["XDG_CACHE_HOME"], "/tmp/argo-runtime/cache")
        XCTAssertEqual(env["XDG_RUNTIME_DIR"], "/tmp/argo-runtime/run")
    }

    func testWarmReuseSkipsSHA256AndResolveStartEnvironment() async throws {
        let fixture = try RuntimeFixture()
        let paths = fixture.paths()
        try fixture.makeToken(paths)
        try FileManager.default.createDirectory(at: paths.link.deletingLastPathComponent(),
                                                withIntermediateDirectories: true)
        try Data().write(to: paths.link)
        let bundle = try LocalRuntimeBundle.loadManifest(resources: fixture.resources, arch: .arm64)
        XCTAssertFalse(bundle.isHashVerified)
        let hasher = CountingHasher(hash: fixture.hash)
        let resolveCounter = IntCounter()
        let runner = RecordingRunner { call in
            if call.arguments == ["version", "--json"] {
                return LocalRuntimeCommandResult(exitCode: 0, stdout: #"{"version":"0.1.0","commit":"abc123","ptyd":1}"#, stderr: "")
            }
            if call.arguments == ["status", "--json"] {
                return LocalRuntimeCommandResult(exitCode: 0,
                    stdout: statusJSON(running: true, verified: true, port: 34567), stderr: "")
            }
            return LocalRuntimeCommandResult(exitCode: 1, stdout: "", stderr: "unexpected \(call.arguments)")
        }
        let starter = LocalRuntimeStarter(paths: paths, bundle: bundle, runner: runner,
                                          healthProbe: { _, _ in Health.Info(capabilities: ["serve.local"]) },
                                          portChooser: { _ in 34567 },
                                          hasher: hasher)
        let endpoint = try await starter.start(
            preferredPort: 9999,
            baseEnvironment: ["PATH": "/usr/bin"],
            resolveStartEnvironment: {
                await resolveCounter.increment()
                return ["PATH": "/opt/hydrated/bin"]
            })
        XCTAssertEqual(endpoint.port, 34567)
        XCTAssertEqual(hasher.calls, 0, "warm reuse must skip SHA-256 verification")
        let resolveCalls = await resolveCounter.count
        XCTAssertEqual(resolveCalls, 0, "warm reuse must not invoke resolveStartEnvironment")
    }

    func testInstallVerifiesSHA256BeforeExecutingBinaryAndRejectsTampered() async throws {
        let fixture = try RuntimeFixture()
        let paths = fixture.paths()
        try fixture.makeToken(paths)
        let bundle = try LocalRuntimeBundle.loadManifest(resources: fixture.resources, arch: .arm64)
        let badHasher = CountingHasher(hash: String(repeating: "f", count: 64))
        let badRunner = RecordingRunner { _ in
            XCTFail("tampered bundle.binary must never be executed")
            return LocalRuntimeCommandResult(exitCode: 0, stdout: "", stderr: "")
        }
        let badStarter = LocalRuntimeStarter(paths: paths, bundle: bundle, runner: badRunner,
                                             healthProbe: { _, _ in Health.Info(capabilities: ["serve.local"]) },
                                             portChooser: { _ in 34567 },
                                             hasher: badHasher)
        do {
            _ = try await badStarter.start(preferredPort: 34567, baseEnvironment: [:])
            XCTFail("tampered binary must fail before install")
        } catch let error as LocalRuntimeError {
            if case .manifest(let msg) = error {
                XCTAssertTrue(msg.contains("SHA-256"))
            } else {
                XCTFail("expected manifest error, got \(error)")
            }
        }
        XCTAssertEqual(badHasher.calls, 1)
        XCTAssertTrue(badRunner.snapshot.isEmpty, "bundle.binary must not run when hash verification fails")

        let goodHasher = CountingHasher(hash: fixture.hash)
        let link = paths.link
        let transition = RuntimeTransition()
        let goodRunner = RecordingRunner { call in
            let state = await transition.snapshot
            if call.executable == bundle.binary.path, call.arguments.starts(with: ["install"]) {
                XCTAssertEqual(goodHasher.calls, 1, "SHA-256 must run before executing bundle.binary")
                try FileManager.default.createDirectory(at: link.deletingLastPathComponent(),
                                                        withIntermediateDirectories: true)
                try Data().write(to: link)
                await transition.didInstall()
                return LocalRuntimeCommandResult(exitCode: 0, stdout: "ok", stderr: "")
            }
            if call.arguments == ["status", "--json"] {
                return LocalRuntimeCommandResult(exitCode: 0,
                    stdout: state.started
                        ? statusJSON(running: true, verified: true, port: 34567)
                        : statusJSON(running: false, verified: false, port: nil, reason: "process_gone"),
                    stderr: "")
            }
            if call.arguments.starts(with: ["serve", "--local", "--daemon"]) {
                await transition.didStart()
                return LocalRuntimeCommandResult(exitCode: 0, stdout: "", stderr: "")
            }
            return LocalRuntimeCommandResult(exitCode: 1, stdout: "", stderr: "unexpected \(call.arguments)")
        }
        let goodStarter = LocalRuntimeStarter(paths: paths, bundle: bundle, runner: goodRunner,
                                              healthProbe: { _, _ in Health.Info(capabilities: ["serve.local"]) },
                                              portChooser: { _ in 34567 },
                                              hasher: goodHasher)
        let endpoint = try await goodStarter.start(preferredPort: 34567, baseEnvironment: [:])
        XCTAssertEqual(endpoint.port, 34567)
        XCTAssertEqual(goodHasher.calls, 1)
    }

    func testResolveStartEnvironmentAppliesOnlyOnColdOrUpgradeDaemonStart() async throws {
        // Cold start: resolveStartEnvironment is called once for startDaemon with XDG paths applied.
        do {
            let fixture = try RuntimeFixture()
            let paths = fixture.paths()
            try fixture.makeToken(paths)
            try FileManager.default.createDirectory(at: paths.link.deletingLastPathComponent(),
                                                    withIntermediateDirectories: true)
            try Data().write(to: paths.link)
            let bundle = try LocalRuntimeBundle.loadManifest(resources: fixture.resources, arch: .arm64)
            let resolveCounter = IntCounter()
            let transition = RuntimeTransition()
            let runner = RecordingRunner { call in
                let state = await transition.snapshot
                if call.arguments == ["version", "--json"] {
                    return LocalRuntimeCommandResult(exitCode: 0, stdout: #"{"version":"0.1.0","commit":"abc123","ptyd":1}"#, stderr: "")
                }
                if call.arguments == ["status", "--json"] {
                    return LocalRuntimeCommandResult(exitCode: 0,
                        stdout: state.started
                            ? statusJSON(running: true, verified: true, port: 34567)
                            : statusJSON(running: false, verified: false, port: nil, reason: "process_gone"),
                        stderr: "")
                }
                if call.arguments.starts(with: ["serve", "--local", "--daemon"]) {
                    await transition.didStart()
                    return LocalRuntimeCommandResult(exitCode: 0, stdout: "", stderr: "")
                }
                return LocalRuntimeCommandResult(exitCode: 1, stdout: "", stderr: "unexpected")
            }
            let starter = LocalRuntimeStarter(paths: paths, bundle: bundle, runner: runner,
                                              healthProbe: { _, _ in Health.Info(capabilities: ["serve.local"]) },
                                              portChooser: { _ in 34567 })
            _ = try await starter.start(
                preferredPort: 34567,
                baseEnvironment: ["PATH": "/usr/bin"],
                resolveStartEnvironment: {
                    await resolveCounter.increment()
                    return ["PATH": "/opt/hydrated/bin:/usr/bin"]
                })
            let resolveCalls = await resolveCounter.count
            XCTAssertEqual(resolveCalls, 1)
            let serveCall = try XCTUnwrap(runner.snapshot.first { $0.arguments.first == "serve" })
            XCTAssertEqual(serveCall.environment["PATH"], "/opt/hydrated/bin:/usr/bin")
            XCTAssertEqual(serveCall.environment["XDG_STATE_HOME"], paths.state.path)
            let statusCalls = runner.snapshot.filter { $0.arguments == ["status", "--json"] }
            XCTAssertTrue(statusCalls.allSatisfy { $0.environment["PATH"] == "/usr/bin" })
        }

        // Upgrade start: resolveStartEnvironment is called once on daemon restart.
        do {
            let fixture = try RuntimeFixture(build: 3701)
            let paths = fixture.paths()
            try fixture.makeToken(paths)
            try FileManager.default.createDirectory(at: paths.link.deletingLastPathComponent(),
                                                    withIntermediateDirectories: true)
            try Data().write(to: paths.link)
            let bundle = try LocalRuntimeBundle.loadManifest(resources: fixture.resources, arch: .arm64)
            let resolveCounter = IntCounter()
            let transition = RuntimeTransition()
            let runner = RecordingRunner { call in
                let state = await transition.snapshot
                if call.arguments == ["version", "--json"] {
                    return LocalRuntimeCommandResult(exitCode: 0,
                        stdout: #"{"version":"0.1.0","commit":"abc123","ptyd":1,"build":3701}"#, stderr: "")
                }
                if call.arguments == ["status", "--json"] {
                    return LocalRuntimeCommandResult(exitCode: 0,
                        stdout: statusJSON(running: true, verified: true, port: 34567,
                                           build: state.started ? 3701 : 3699), stderr: "")
                }
                if call.arguments == standaloneStop {
                    await transition.didStop()
                    return LocalRuntimeCommandResult(exitCode: 0, stdout: "", stderr: "")
                }
                if call.arguments.starts(with: ["serve", "--local", "--daemon"]) {
                    await transition.didStart()
                    return LocalRuntimeCommandResult(exitCode: 0, stdout: "", stderr: "")
                }
                return LocalRuntimeCommandResult(exitCode: 1, stdout: "", stderr: "unexpected")
            }
            let starter = LocalRuntimeStarter(paths: paths, bundle: bundle, runner: runner,
                                              healthProbe: { _, _ in Health.Info(capabilities: ["serve.local"]) },
                                              portChooser: { _ in 9999 })
            _ = try await starter.start(
                preferredPort: nil,
                baseEnvironment: ["PATH": "/usr/bin"],
                resolveStartEnvironment: {
                    await resolveCounter.increment()
                    return ["PATH": "/opt/upgrade/bin"]
                })
            let resolveCalls = await resolveCounter.count
            XCTAssertEqual(resolveCalls, 1)
            let serveCall = try XCTUnwrap(runner.snapshot.first { $0.arguments.first == "serve" })
            XCTAssertEqual(serveCall.environment["PATH"], "/opt/upgrade/bin")
            XCTAssertEqual(serveCall.environment["XDG_CONFIG_HOME"], paths.config.path)
        }
    }

    func testProbeWarmClassifiesReadyNeedsStartAndStaticProbeWorksWithoutBundle() async throws {
        let fixture = try RuntimeFixture(build: 10)
        let paths = fixture.paths()
        try fixture.makeToken(paths)
        let bundle = try LocalRuntimeBundle.loadManifest(resources: fixture.resources, arch: .arm64)

        // Missing link -> likelyNeedsDaemonStart: true
        let emptyRunner = RecordingRunner { _ in LocalRuntimeCommandResult(exitCode: 1, stdout: "", stderr: "") }
        let missingLink = await LocalRuntimeStarter.probeWarm(
            paths: paths, bundle: bundle, runner: emptyRunner,
            healthProbe: { _, _ in Health.Info(capabilities: ["serve.local"]) },
            baseEnvironment: [:])
        XCTAssertEqual(missingLink, .needsStart(likelyNeedsDaemonStart: true))

        // Create link for subsequent cases.
        try FileManager.default.createDirectory(at: paths.link.deletingLastPathComponent(),
                                                withIntermediateDirectories: true)
        try Data().write(to: paths.link)

        // Matching link + matching running daemon + healthy -> .ready(ep)
        let readyRunner = RecordingRunner { call in
            if call.arguments == ["version", "--json"] {
                return LocalRuntimeCommandResult(exitCode: 0,
                    stdout: #"{"version":"0.1.0","commit":"abc123","ptyd":1,"build":10}"#, stderr: "")
            }
            if call.arguments == ["status", "--json"] {
                return LocalRuntimeCommandResult(exitCode: 0,
                    stdout: statusJSON(running: true, verified: true, port: 34567, build: 10), stderr: "")
            }
            return LocalRuntimeCommandResult(exitCode: 1, stdout: "", stderr: "")
        }
        let ready = await LocalRuntimeStarter.probeWarm(
            paths: paths, bundle: bundle, runner: readyRunner,
            healthProbe: { _, _ in Health.Info(capabilities: ["serve.local"]) },
            baseEnvironment: [:])
        if case .ready(let ep) = ready {
            XCTAssertEqual(ep.port, 34567)
            XCTAssertEqual(ep.token, "tok-secret")
        } else {
            XCTFail("expected .ready, got \(ready)")
        }

        // Static probe works without loading a bundle.
        let staticProbed = try await LocalRuntimeStarter.probe(
            paths: paths, runner: readyRunner,
            healthProbe: { _, _ in Health.Info(capabilities: ["serve.local"]) },
            port: 34567, baseEnvironment: [:])
        XCTAssertEqual(staticProbed.port, 34567)
        XCTAssertEqual(staticProbed.token, "tok-secret")

        // Process gone -> likelyNeedsDaemonStart: true
        let coldRunner = RecordingRunner { call in
            if call.arguments == ["version", "--json"] {
                return LocalRuntimeCommandResult(exitCode: 0,
                    stdout: #"{"version":"0.1.0","commit":"abc123","ptyd":1,"build":10}"#, stderr: "")
            }
            if call.arguments == ["status", "--json"] {
                return LocalRuntimeCommandResult(exitCode: 0,
                    stdout: statusJSON(running: false, verified: false, port: nil, reason: "process_gone"), stderr: "")
            }
            return LocalRuntimeCommandResult(exitCode: 1, stdout: "", stderr: "")
        }
        let cold = await LocalRuntimeStarter.probeWarm(
            paths: paths, bundle: bundle, runner: coldRunner,
            healthProbe: { _, _ in Health.Info(capabilities: ["serve.local"]) },
            baseEnvironment: [:])
        XCTAssertEqual(cold, .needsStart(likelyNeedsDaemonStart: true))

        // Link-only update (daemon already current, link old) -> likelyNeedsDaemonStart: false
        let linkOnlyRunner = RecordingRunner { call in
            if call.arguments == ["version", "--json"] {
                return LocalRuntimeCommandResult(exitCode: 0,
                    stdout: #"{"version":"0.1.0","commit":"abc123","ptyd":1,"build":9}"#, stderr: "")
            }
            if call.arguments == ["status", "--json"] {
                return LocalRuntimeCommandResult(exitCode: 0,
                    stdout: statusJSON(running: true, verified: true, port: 34567, build: 10), stderr: "")
            }
            return LocalRuntimeCommandResult(exitCode: 1, stdout: "", stderr: "")
        }
        let linkOnly = await LocalRuntimeStarter.probeWarm(
            paths: paths, bundle: bundle, runner: linkOnlyRunner,
            healthProbe: { _, _ in Health.Info(capabilities: ["serve.local"]) },
            baseEnvironment: [:])
        XCTAssertEqual(linkOnly, .needsStart(likelyNeedsDaemonStart: false))

        // Wrong mode / unknown owner / health error -> likelyNeedsDaemonStart: false
        for status in [
            statusJSON(running: true, verified: true, port: 34567, mode: "default", build: 10),
            statusJSON(running: false, verified: false, port: 34567, reason: "identity_mismatch", build: 10),
        ] {
            let errRunner = RecordingRunner { call in
                if call.arguments == ["version", "--json"] {
                    return LocalRuntimeCommandResult(exitCode: 0,
                        stdout: #"{"version":"0.1.0","commit":"abc123","ptyd":1,"build":10}"#, stderr: "")
                }
                if call.arguments == ["status", "--json"] {
                    return LocalRuntimeCommandResult(exitCode: 0, stdout: status, stderr: "")
                }
                return LocalRuntimeCommandResult(exitCode: 1, stdout: "", stderr: "")
            }
            let result = await LocalRuntimeStarter.probeWarm(
                paths: paths, bundle: bundle, runner: errRunner,
                healthProbe: { _, _ in Health.Info(capabilities: ["serve.local"]) },
                baseEnvironment: [:])
            XCTAssertEqual(result, .needsStart(likelyNeedsDaemonStart: false))
        }
        let healthFail = await LocalRuntimeStarter.probeWarm(
            paths: paths, bundle: bundle, runner: readyRunner,
            healthProbe: { _, _ in nil },
            baseEnvironment: [:])
        XCTAssertEqual(healthFail, .needsStart(likelyNeedsDaemonStart: false))
    }

    func testSteadyStateProbeSkipsSubprocessAndFallsBackOnIncarnationTokenOrHealthChange() async throws {
        final class StateBox: @unchecked Sendable {
            private let lock = NSLock()
            var incarnation: LocalRuntimeProcessIncarnation?
            var healthOK = true
            func getIncarnation() -> LocalRuntimeProcessIncarnation? {
                lock.lock(); defer { lock.unlock() }; return incarnation
            }
            func setIncarnation(_ v: LocalRuntimeProcessIncarnation?) {
                lock.lock(); incarnation = v; lock.unlock()
            }
            func isHealthOK() -> Bool {
                lock.lock(); defer { lock.unlock() }; return healthOK
            }
            func setHealthOK(_ v: Bool) {
                lock.lock(); healthOK = v; lock.unlock()
            }
        }

        let fixture = try RuntimeFixture()
        let paths = fixture.paths()
        try fixture.makeToken(paths, token: "tok-v1")
        let box = StateBox()
        let initial = LocalRuntimeProcessIncarnation(pid: 12_345, startSec: 1_760_000_000, startUsec: 123_456)
        box.setIncarnation(initial)

        let runner = RecordingRunner { call in
            if call.arguments == ["status", "--json"] {
                return LocalRuntimeCommandResult(
                    exitCode: 0,
                    stdout: statusJSON(running: true, verified: true, port: 34567, build: 10),
                    stderr: "")
            }
            return LocalRuntimeCommandResult(exitCode: 1, stdout: "", stderr: "unexpected \(call.arguments)")
        }
        let healthProbe: LocalRuntimeStarter.HealthProbe = { _, _ in
            box.isHealthOK() ? Health.Info(capabilities: ["serve.local"]) : nil
        }
        let incProbe: LocalRuntimeStarter.ProcessIncarnationProbe = { pid in
            guard let cur = box.getIncarnation(), Int(cur.pid) == pid else { return nil }
            return cur
        }

        // First probe has no cache -> runs full `argo status --json` once and captures incarnation.
        let first = try await LocalRuntimeStarter.probeSteadyState(
            cached: nil, paths: paths, runner: runner, healthProbe: healthProbe,
            baseEnvironment: [:], incarnationProbe: incProbe)
        XCTAssertEqual(runner.snapshot.count, 1)
        XCTAssertEqual(first.verified?.incarnation, initial)

        // Steady state: matching incarnation, token, and health -> ZERO subprocess invocations.
        let steady = try await LocalRuntimeStarter.probeSteadyState(
            cached: first.verified, paths: paths, runner: runner, healthProbe: healthProbe,
            baseEnvironment: [:], incarnationProbe: incProbe)
        XCTAssertEqual(runner.snapshot.count, 1, "steady-state probe must not spawn argo status --json")
        XCTAssertEqual(steady.endpoint.port, 34567)
        XCTAssertEqual(steady.endpoint.token, "tok-v1")

        // PID reuse (different start timestamp on same PID) -> falls back to full `argo status --json`.
        let reused = LocalRuntimeProcessIncarnation(pid: 12_345, startSec: 1_760_000_999, startUsec: 0)
        box.setIncarnation(reused)
        let afterReuse = try await LocalRuntimeStarter.probeSteadyState(
            cached: steady.verified, paths: paths, runner: runner, healthProbe: healthProbe,
            baseEnvironment: [:], incarnationProbe: incProbe)
        XCTAssertEqual(runner.snapshot.count, 2, "PID reuse must trigger full status verification")
        XCTAssertEqual(afterReuse.verified?.incarnation, reused)

        // Token rotation -> falls back to full `argo status --json` and picks up new token.
        try fixture.makeToken(paths, token: "tok-v2")
        let afterRotate = try await LocalRuntimeStarter.probeSteadyState(
            cached: afterReuse.verified, paths: paths, runner: runner, healthProbe: healthProbe,
            baseEnvironment: [:], incarnationProbe: incProbe)
        XCTAssertEqual(runner.snapshot.count, 3, "token rotation must trigger full status verification")
        XCTAssertEqual(afterRotate.endpoint.token, "tok-v2")

        // Health failure -> falls back to full `argo status --json` (and throws health error).
        box.setHealthOK(false)
        do {
            _ = try await LocalRuntimeStarter.probeSteadyState(
                cached: afterRotate.verified, paths: paths, runner: runner, healthProbe: healthProbe,
                baseEnvironment: [:], incarnationProbe: incProbe)
            XCTFail("expected health failure")
        } catch let error as LocalRuntimeError {
            if case .health = error {} else { XCTFail("expected health error, got \(error)") }
        }
        XCTAssertEqual(runner.snapshot.count, 4, "health failure must fall back to full status verification")
    }

    func testInstallLinkRetriesPtydMismatchConfirmAndThrowsWhenExhausted() async throws {
        func mismatchJSON(confirm: String, error: String? = "terminals running") -> String {
            if let error {
                return #"{"code":"ptyd_mismatch","confirm":"\#(confirm)","error":"\#(error)","terminals":[{"id":"t1","title":"term-1"}]}"#
            }
            return #"{"code":"ptyd_mismatch","confirm":"\#(confirm)","terminals":[{"id":"t1","title":"term-1"}]}"#
        }

        // Helper to drive `installLink` via `starter.start(...)` with missing link.
        func runScenario(
            installResponses: [LocalRuntimeCommandResult],
            createLinkOnAttempt: Int? = nil,
            confirmUpgrade: (@Sendable (String) async -> Bool)?
        ) async throws -> (calls: [[String]], result: Result<LocalRuntimeEndpoint, Error>) {
            let fixture = try RuntimeFixture()
            let paths = fixture.paths()
            try fixture.makeToken(paths)
            let bundle = try await fixture.bundle()
            let installCalls = IntCounter()
            let started = RuntimeTransition()
            let runner = RecordingRunner { call in
                if call.arguments.starts(with: ["install", "--link"]) {
                    let idx = await installCalls.count
                    await installCalls.increment()
                    if createLinkOnAttempt == idx {
                        try FileManager.default.createDirectory(at: paths.link.deletingLastPathComponent(),
                                                                withIntermediateDirectories: true)
                        try Data().write(to: paths.link)
                    }
                    return installResponses[min(idx, installResponses.count - 1)]
                }
                if call.arguments == ["status", "--json"] {
                    let st = await started.snapshot
                    return LocalRuntimeCommandResult(
                        exitCode: 0,
                        stdout: statusJSON(running: st.started, verified: st.started, port: st.started ? 34567 : nil,
                                           reason: st.started ? nil : "process_gone"),
                        stderr: "")
                }
                if call.arguments.starts(with: ["serve", "--local", "--daemon"]) {
                    await started.didStart()
                    return LocalRuntimeCommandResult(exitCode: 0, stdout: "", stderr: "")
                }
                return LocalRuntimeCommandResult(exitCode: 1, stdout: "", stderr: "unexpected \(call.arguments)")
            }
            let starter = LocalRuntimeStarter(paths: paths, bundle: bundle, runner: runner,
                                              healthProbe: { _, _ in Health.Info(capabilities: ["serve.local"]) },
                                              portChooser: { _ in 34567 })
            let outcome: Result<LocalRuntimeEndpoint, Error>
            do {
                let ep = try await starter.start(preferredPort: 34567, baseEnvironment: [:],
                                                 confirmUpgrade: confirmUpgrade)
                outcome = .success(ep)
            } catch {
                outcome = .failure(error)
            }
            let installs = runner.snapshot.filter { $0.arguments.starts(with: ["install", "--link"]) }.map(\.arguments)
            return (installs, outcome)
        }

        // 1) 1-step confirm retry succeeds on attempt 1; attempt 0 omits --confirm-terminals.
        do {
            let prompts = IntCounter()
            let (calls, outcome) = try await runScenario(
                installResponses: [
                    LocalRuntimeCommandResult(exitCode: 1, stdout: mismatchJSON(confirm: "C1"), stderr: ""),
                    LocalRuntimeCommandResult(exitCode: 0, stdout: "ok", stderr: ""),
                ],
                createLinkOnAttempt: 1,
                confirmUpgrade: { _ in await prompts.increment(); return true }
            )
            _ = try outcome.get()
            let promptCount = await prompts.count
            XCTAssertEqual(promptCount, 1)
            XCTAssertEqual(calls.count, 2)
            XCTAssertFalse(calls[0].contains("--confirm-terminals"))
            XCTAssertEqual(Array(calls[1].suffix(2)), ["--confirm-terminals", "C1"])
        }

        // 2) 2-step changing confirm code (C1 -> C2) retries twice and succeeds on attempt 2.
        do {
            let prompts = IntCounter()
            let (calls, outcome) = try await runScenario(
                installResponses: [
                    LocalRuntimeCommandResult(exitCode: 1, stdout: mismatchJSON(confirm: "C1"), stderr: ""),
                    LocalRuntimeCommandResult(exitCode: 1, stdout: mismatchJSON(confirm: "C2"), stderr: ""),
                    LocalRuntimeCommandResult(exitCode: 0, stdout: "ok", stderr: ""),
                ],
                createLinkOnAttempt: 2,
                confirmUpgrade: { _ in await prompts.increment(); return true }
            )
            _ = try outcome.get()
            let promptCount = await prompts.count
            XCTAssertEqual(promptCount, 2)
            XCTAssertEqual(calls.count, 3)
            XCTAssertEqual(Array(calls[1].suffix(2)), ["--confirm-terminals", "C1"])
            XCTAssertEqual(Array(calls[2].suffix(2)), ["--confirm-terminals", "C2"])
        }

        // 3) Exhausted 3 attempts throws commandFailed (preferring reply.error) WITHOUT a dead 3rd prompt.
        do {
            let prompts = IntCounter()
            let (calls, outcome) = try await runScenario(
                installResponses: [
                    LocalRuntimeCommandResult(exitCode: 1, stdout: mismatchJSON(confirm: "C1", error: "err1"), stderr: "raw1"),
                    LocalRuntimeCommandResult(exitCode: 1, stdout: mismatchJSON(confirm: "C2", error: "err2"), stderr: "raw2"),
                    LocalRuntimeCommandResult(exitCode: 1, stdout: mismatchJSON(confirm: "C3", error: "final mismatch"), stderr: "raw3"),
                ],
                createLinkOnAttempt: nil,
                confirmUpgrade: { _ in await prompts.increment(); return true }
            )
            let promptCount = await prompts.count
            XCTAssertEqual(promptCount, 2, "must not prompt on final attempt when no retry will run")
            XCTAssertEqual(calls.count, 3)
            switch outcome {
            case .success:
                XCTFail("exhausted installLink retries must throw instead of silently succeeding")
            case .failure(let error):
                guard case LocalRuntimeError.commandFailed(_, _, let detail) = error else {
                    return XCTFail("expected commandFailed, got \(error)")
                }
                XCTAssertEqual(detail, "final mismatch")
            }
        }

        // 4) Repeated identical confirm code does not re-prompt and throws commandFailed.
        do {
            let prompts = IntCounter()
            let (calls, outcome) = try await runScenario(
                installResponses: [
                    LocalRuntimeCommandResult(exitCode: 1, stdout: mismatchJSON(confirm: "C1", error: "first"), stderr: ""),
                    LocalRuntimeCommandResult(exitCode: 1, stdout: mismatchJSON(confirm: "C1", error: "still C1"), stderr: "fallback"),
                ],
                createLinkOnAttempt: nil,
                confirmUpgrade: { _ in await prompts.increment(); return true }
            )
            let promptCount = await prompts.count
            XCTAssertEqual(promptCount, 1)
            XCTAssertEqual(calls.count, 2)
            switch outcome {
            case .success:
                XCTFail("repeated identical confirm code must fail")
            case .failure(let error):
                guard case LocalRuntimeError.commandFailed(_, _, let detail) = error else {
                    return XCTFail("expected commandFailed, got \(error)")
                }
                XCTAssertEqual(detail, "still C1")
            }
        }

        // 5) User cancels confirmUpgrade -> throws LocalRuntimeError.cancelled.
        do {
            let (calls, outcome) = try await runScenario(
                installResponses: [
                    LocalRuntimeCommandResult(exitCode: 1, stdout: mismatchJSON(confirm: "C1"), stderr: ""),
                ],
                createLinkOnAttempt: nil,
                confirmUpgrade: { _ in false }
            )
            XCTAssertEqual(calls.count, 1)
            switch outcome {
            case .success:
                XCTFail("cancelled upgrade must throw")
            case .failure(let error):
                if case LocalRuntimeError.cancelled = error {} else { XCTFail("expected cancelled, got \(error)") }
            }
        }

        // 6) nil confirmUpgrade throws commandFailed preferring reply.error over stderr.
        do {
            let (calls, outcome) = try await runScenario(
                installResponses: [
                    LocalRuntimeCommandResult(exitCode: 1, stdout: mismatchJSON(confirm: "C1", error: "needs confirmation"), stderr: "raw stderr"),
                ],
                createLinkOnAttempt: nil,
                confirmUpgrade: nil
            )
            XCTAssertEqual(calls.count, 1)
            switch outcome {
            case .success:
                XCTFail("nil confirmUpgrade must throw")
            case .failure(let error):
                guard case LocalRuntimeError.commandFailed(_, _, let detail) = error else {
                    return XCTFail("expected commandFailed, got \(error)")
                }
                XCTAssertEqual(detail, "needs confirmation")
            }
        }
    }

    func testCommandRunStateClosesHandlesOnlyInCancelHandlerWiring() throws {
        let src = try LoomSource.read("LocalRuntime.swift", target: "LoomKit")
        let state = try LoomSource.slice(src, from: "private final class CommandRunState:", to: "public struct DarwinLocalFileHasher:")
        XCTAssertTrue(state.contains("outSource.setCancelHandler { try? outHandle.close() }"))
        XCTAssertTrue(state.contains("errSource.setCancelHandler { try? errHandle.close() }"))
        let finish = try LoomSource.slice(state, from: "func finish(", to: "private func resume(")
        XCTAssertFalse(finish.contains(".close()"), "finish() must not close FileHandles directly outside setCancelHandler")
        XCTAssertTrue(finish.contains("cancelAllStreams()"))
        let exited = try LoomSource.slice(state, from: "private func processExited(", to: "private func appendOut(")
        let drainIdx = try XCTUnwrap(exited.range(of: "readAvailable(isOut: true)")).lowerBound
        let cancelIdx = try XCTUnwrap(exited.range(of: "cancelAllStreams()")).lowerBound
        XCTAssertLessThan(drainIdx, cancelIdx, "processExited must drain active streams before cancelling sources")
    }

}

final class LocalShellPathHydratorTests: XCTestCase {
    func testMarkersPreservePathOrderAndStripANSI() async {
        let runner = RecordingRunner { call in
            LocalRuntimeCommandResult(
                exitCode: 0,
                stdout: "\u{1B}[31mbanner\u{1B}[0m\n__ARGO_SHELL_PATH__/usr/local/bin:/usr/bin:/usr/local/bin:/opt/tool__ARGO_SHELL_PATH__\n",
                stderr: "")
        }
        let result = await LocalShellPathHydrator(runner: runner).hydrate(
            baseEnvironment: ["SHELL": "/bin/zsh", "PATH": "/usr/bin", "HOME": "/Users/test"])
        XCTAssertTrue(result.ok)
        XCTAssertEqual(result.path, "/usr/local/bin:/usr/bin:/opt/tool")
        XCTAssertEqual(result.segments, ["/usr/local/bin", "/usr/bin", "/opt/tool"])
        XCTAssertEqual(runner.snapshot.first?.arguments.first, "-ilc")
        XCTAssertEqual(runner.snapshot.first?.environment["ARGO_SHELL_PATH_PROBE"], "1")
        XCTAssertEqual(runner.snapshot.first?.environment["HOME"], "/Users/test")
    }

    func testTimeoutAndMalformedOutputFailWithoutChangingBaseEnvironment() async {
        let timeout = RecordingRunner { _ in throw LocalRuntimeError.timedOut("/bin/zsh") }
        let result = await LocalShellPathHydrator(runner: timeout).hydrate(
            baseEnvironment: ["SHELL": "/bin/zsh", "PATH": "/usr/bin"])
        XCTAssertFalse(result.ok)
        XCTAssertEqual(result.reason, "timeout")

        let malformed = RecordingRunner { _ in
            LocalRuntimeCommandResult(exitCode: 0, stdout: "no markers here", stderr: "")
        }
        let bad = await LocalShellPathHydrator(runner: malformed).hydrate(
            baseEnvironment: ["SHELL": "/bin/zsh", "PATH": "/usr/bin"])
        XCTAssertFalse(bad.ok)
        XCTAssertEqual(bad.reason, "empty_path")
    }
}

final class LocalRuntimeWatchStateTests: XCTestCase {
    func testThreeConsecutiveFailuresExhaustAndSuccessResets() {
        var watch = LocalRuntimeWatchState()
        let gen = watch.begin()
        XCTAssertEqual(watch.failure(generation: gen), .failure(count: 1))
        XCTAssertEqual(watch.success(generation: gen), .live)
        XCTAssertEqual(watch.failures, 0)
        XCTAssertEqual(watch.failure(generation: gen), .failure(count: 1))
        XCTAssertEqual(watch.failure(generation: gen), .failure(count: 2))
        XCTAssertEqual(watch.failure(generation: gen), .exhausted)
        XCTAssertTrue(watch.exhausted)
        XCTAssertNil(watch.failure(generation: gen), "no fourth automatic failure")
        let retried = watch.manualRetry()
        XCTAssertFalse(watch.exhausted)
        XCTAssertEqual(watch.failures, 0)
        XCTAssertEqual(watch.failure(generation: retried), .failure(count: 1))
    }

    func testStaleGenerationCannotMarkTheNewConnection() {
        var watch = LocalRuntimeWatchState()
        let old = watch.begin()
        let new = watch.manualRetry()
        XCTAssertNotEqual(old, new)
        XCTAssertNil(watch.success(generation: old))
        XCTAssertNil(watch.failure(generation: old))
        XCTAssertEqual(watch.failures, 0)
        XCTAssertEqual(watch.success(generation: new), .live)
        watch.stop()
        XCTAssertNil(watch.success(generation: new), "stopped generation rejects late completions")
    }
}

final class LocalRuntimeConnectionTrackerTests: XCTestCase {
    private func endpoint(pid: Int, start: String, port: Int, token: String) throws -> LocalRuntimeEndpoint {
        let doc: [String: Any] = [
            "schema": 1,
            "serve": ["running": true, "verified": true, "pid": pid, "start": start,
                      "port": port, "mode": "local", "version": "0.1.0", "commit": "abc123",
                      "bound": "127.0.0.1:\(port)"],
            "supervisor": ["running": false, "verified": false],
            "ptyd": ["running": true, "verified": true, "pid": pid + 1],
        ]
        let status = try JSONDecoder().decode(LoomdStatus.self,
            from: JSONSerialization.data(withJSONObject: doc))
        return LocalRuntimeEndpoint(port: port, token: token, status: status,
                                    health: Health.Info(capabilities: ["serve.local"]),
                                    version: "0.1.0", commit: "abc123")
    }

    func testHealthyProbeDoesNothingAndReplacementRebindsOnce() throws {
        var tracker = LocalRuntimeConnectionTracker()
        let original = try endpoint(pid: 100, start: "s1", port: 34567, token: "t1")
        XCTAssertTrue(tracker.verified(original))
        XCTAssertFalse(tracker.verified(try endpoint(pid: 100, start: "s1", port: 34567, token: "t1")),
                       "unchanged healthy 15s probe must not rebind/revoke")
        XCTAssertTrue(tracker.verified(try endpoint(pid: 201, start: "s2", port: 34567, token: "t1")),
                      "replaced pid/start must rebind")
        XCTAssertFalse(tracker.verified(try endpoint(pid: 201, start: "s2", port: 34567, token: "t1")))
        XCTAssertTrue(tracker.verified(try endpoint(pid: 201, start: "s2", port: 34567, token: "t2")),
                      "token rotation must rebind")
        XCTAssertTrue(tracker.verified(try endpoint(pid: 201, start: "s2", port: 34568, token: "t2")),
                      "port change must rebind")
        XCTAssertTrue(tracker.invalidate(), "failed verification stops old holders")
        XCTAssertFalse(tracker.invalidate(), "repeated failure is idempotent")
        XCTAssertTrue(tracker.verified(original), "recovery binds exactly once")
        XCTAssertFalse(tracker.verified(original))
    }

    func testPageCredentialReauthOnlyForPortOrTokenChange() throws {
        let page = LocalRuntimePageCredential(port: 34567, token: "t1")
        XCTAssertFalse(page.requiresReauth(
            for: try endpoint(pid: 100, start: "s1", port: 34567, token: "t1")),
            "same-credential transient recovery keeps the page cookie/layout")
        XCTAssertFalse(page.requiresReauth(
            for: try endpoint(pid: 201, start: "s2", port: 34567, token: "t1")),
            "a same-credential serve replacement still needs no page reauth")
        XCTAssertTrue(page.requiresReauth(
            for: try endpoint(pid: 100, start: "s1", port: 34567, token: "t2")),
            "token rotation must navigate once to replace the HttpOnly cookie")
        XCTAssertTrue(page.requiresReauth(
            for: try endpoint(pid: 100, start: "s1", port: 34568, token: "t1")),
            "a port change is a new page origin")
    }

    func testFailedProbeRecoveryRebindsButSameCredentialPageDoesNotReauth() throws {
        let original = try endpoint(pid: 100, start: "s1", port: 34567, token: "t1")
        let page = LocalRuntimePageCredential(port: original.port, token: original.token)
        var tracker = LocalRuntimeConnectionTracker()
        XCTAssertTrue(tracker.verified(original))
        XCTAssertTrue(tracker.invalidate(), "failure tears down native holders")
        XCTAssertTrue(tracker.verified(original), "recovery binds a fresh ungranted epoch")
        XCTAssertFalse(page.requiresReauth(for: original),
                       "the surviving page cookie still matches the recovered credential")
    }

    func testVerifiedReplacementStartsANewBrowserRetryBudget() throws {
        let original = try endpoint(pid: 100, start: "s1", port: 34567, token: "t1")
        let replacement = try endpoint(pid: 100, start: "s2", port: 34567, token: "t1")
        var tracker = LocalRuntimeConnectionTracker()
        let recovery = BrowserReconnectPolicy()

        XCTAssertTrue(tracker.verified(original))
        recovery.bindVerifiedLocalRuntime(try XCTUnwrap(tracker.identity))
        for _ in 0..<3 { _ = recovery.transportClosed(code: nil) }
        XCTAssertTrue(recovery.isExhausted)

        tracker.invalidate()
        recovery.stop()
        XCTAssertTrue(tracker.verified(replacement))
        recovery.bindVerifiedLocalRuntime(try XCTUnwrap(tracker.identity))
        XCTAssertFalse(recovery.isExhausted, "a verified replacement gets its own budget even at the same port and token")
        XCTAssertEqual(recovery.transportClosed(code: nil), .reconnect(after: 1))
        XCTAssertEqual(recovery.transportClosed(code: nil), .reconnect(after: 2))
        XCTAssertEqual(recovery.transportClosed(code: nil), .exhausted)

        XCTAssertFalse(tracker.verified(replacement))
        recovery.bindVerifiedLocalRuntime(try XCTUnwrap(tracker.identity))
        XCTAssertTrue(recovery.isExhausted)

        // A replacement between two successful probes needs no intervening failure.
        XCTAssertTrue(tracker.verified(try endpoint(pid: 201, start: "s2", port: 34567, token: "t1")))
        recovery.bindVerifiedLocalRuntime(try XCTUnwrap(tracker.identity))
        XCTAssertEqual(recovery.transportClosed(code: nil), .reconnect(after: 1))
    }

    func testReverifiedSameDaemonKeepsTheExhaustedBrowserBudget() throws {
        let original = try endpoint(pid: 100, start: "s1", port: 34567, token: "t1")
        var tracker = LocalRuntimeConnectionTracker()
        let recovery = BrowserReconnectPolicy()

        XCTAssertTrue(tracker.verified(original))
        recovery.bindVerifiedLocalRuntime(try XCTUnwrap(tracker.identity))
        for _ in 0..<3 { _ = recovery.transportClosed(code: nil) }

        tracker.invalidate()
        recovery.stop()
        XCTAssertTrue(tracker.verified(original), "a missed probe requires rebinding the transport")
        recovery.bindVerifiedLocalRuntime(try XCTUnwrap(tracker.identity))
        XCTAssertTrue(recovery.isExhausted)

        XCTAssertTrue(tracker.verified(try endpoint(pid: 100, start: "s1", port: 34567, token: "t2")))
        recovery.bindVerifiedLocalRuntime(try XCTUnwrap(tracker.identity))
        XCTAssertTrue(recovery.isExhausted, "rotating the credential rebinds the socket for the same process")
    }

    func testOldGenerationCannotClearWatchOrIdentity() {
        var watch = LocalRuntimeWatchState()
        let old = watch.begin()
        let new = watch.manualRetry()
        XCTAssertNil(watch.success(generation: old))
        XCTAssertNil(watch.failure(generation: old))
        XCTAssertEqual(watch.success(generation: new), .live)
        watch.stop()
        XCTAssertFalse(watch.isCurrent(new))
    }
}

final class LocalHostPersistenceTests: XCTestCase {
    func testLocalHostRoundTripsWithoutPairingFieldsAndOldHostsRemainRemote() throws {
        let local = LoomHost.local(id: UUID(uuidString: "11111111-1111-1111-1111-111111111111")!)
        XCTAssertTrue(local.isLocal)
        XCTAssertFalse(local.isPaired)
        XCTAssertEqual(local.gatewayLabel, "本地")
        XCTAssertNoThrow(try local.validate())
        let decoded = try JSONDecoder().decode(LoomHost.self, from: JSONEncoder().encode(local))
        XCTAssertEqual(decoded, local)
        XCTAssertEqual(decoded.runtime, .local)

        let old = try JSONDecoder().decode(LoomHost.self, from: Data(
            #"{"id":"22222222-2222-2222-2222-222222222222","name":"remote","address":"host","fingerprint":"","deviceID":""}"#.utf8))
        XCTAssertEqual(old.runtime, .remote)
    }


    func testLocalWorkspaceLayoutUsesStableHostID() throws {
        let dir = FileManager.default.temporaryDirectory
            .appendingPathComponent("argo-local-layout-\(UUID().uuidString)", isDirectory: true)
        defer { try? FileManager.default.removeItem(at: dir) }
        let local = LoomHost.local(id: UUID(uuidString: "44444444-4444-4444-4444-444444444444")!)
        let store = HostLayoutStore(directory: dir)
        let ui: [String: Any] = [
            "ctx": "root:/Users/alice/project",
            "contexts": ["root:/Users/alice/project": ["tabs": [] as [Any]]],
        ]
        let snapshot: [String: Any] = [
            "version": 1,
            "hostID": local.id.uuidString.lowercased(),
            "savedAt": 1,
            "lastWs": "w1",
            "workspaces": ["w1": ["savedAt": 1, "ui": ui]],
        ]
        XCTAssertTrue(store.save(hostID: local.id, snapshot: snapshot))
        let reopened = HostLayoutStore(directory: dir)
        let record = try XCTUnwrap(reopened.record(hostID: local.id))
        let workspaces = record["workspaces"] as? [String: Any]
        let ws = workspaces?["w1"] as? [String: Any]
        let loadedUI = ws?["ui"] as? [String: Any]
        XCTAssertEqual(loadedUI?["ctx"] as? String, "root:/Users/alice/project",
                       "workspace/layout consumers use the stable local host UUID")
    }

    func testEnsureLocalKeepsTheSameUUIDAcrossPersistence() throws {
        var hosts: [LoomHost] = []
        let made = LocalHostIdentity.ensureLocal(in: &hosts,
            makeID: { UUID(uuidString: "33333333-3333-3333-3333-333333333333")! })
        XCTAssertTrue(made.created)
        XCTAssertEqual(LocalHostIdentity.local(in: hosts)?.id, made.host.id)
        var reloaded = try JSONDecoder().decode([LoomHost].self, from: JSONEncoder().encode(hosts))
        let again = LocalHostIdentity.ensureLocal(in: &reloaded)
        XCTAssertFalse(again.created)
        XCTAssertEqual(again.host.id, made.host.id)
        XCTAssertEqual(reloaded.filter(\.isLocal).count, 1)
    }
}
