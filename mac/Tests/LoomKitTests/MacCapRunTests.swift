import Foundation
import XCTest
@testable import LoomKit
#if canImport(Darwin)
import Darwin
#else
import Glibc
// Adopt only this fixture's escaped children so the test can reap them after
// killing the exact PID. No process-name cleanup or long-lived orphan remains.
@_silgen_name("prctl")
private func runTestPrctl(_ option: Int32, _ a2: UInt, _ a3: UInt, _ a4: UInt, _ a5: UInt) -> Int32

private func runTestStart(_ pid: pid_t) -> String? {
    guard let stat = try? String(contentsOfFile: "/proc/\(pid)/stat"), let end = stat.lastIndex(of: ")") else { return nil }
    let fields = stat[stat.index(after: end)...].split(separator: " ")
    return fields.count > 19 ? String(fields[19]) : nil
}

#endif

private final class RunCapture: @unchecked Sendable {
    private let lock = NSLock()
    private var outputs: [String: Data] = [:]
    func put(_ stream: String, _ data: Data) { lock.lock(); outputs[stream, default: Data()].append(data); lock.unlock() }
    func text(_ stream: String) -> String { lock.lock(); defer { lock.unlock() }; return String(decoding: outputs[stream] ?? Data(), as: UTF8.self) }
}

final class MacCapRunTests: XCTestCase {
    func testComputerControlCannotApproveOwnNativeCards() throws {
        XCTAssertThrowsError(try MacCapInputGate.authorizeExternalTarget(123, hostPid: 123)) { error in
            XCTAssertEqual((error as? MacCapError)?.code, .denied)
        }
        XCTAssertThrowsError(try MacCapInputGate.authorizeExternalTarget(nil, hostPid: 123))
        XCTAssertNoThrow(try MacCapInputGate.authorizeExternalTarget(456, hostPid: 123))
    }
    /// SEC-L3: an exact rule allows only its arguments; a prefix rule (and
    /// one saved before `exact` existed) still allows appending, and says so.
    func testExactRuleRefusesAppendedArguments() throws {
        let path = URL(fileURLWithPath: "/bin/echo").resolvingSymlinksInPath().path
        let exact = [MacCapToolRule(path: path, prefix: ["simctl", "list"], exact: true)]
        XCTAssertEqual(try MacCapToolRule.resolve("echo", args: ["simctl", "list"], rules: exact), path)
        for args in [["simctl", "list", "-c", "import os"], ["simctl"], []] {
            XCTAssertThrowsError(try MacCapToolRule.resolve("echo", args: args, rules: exact), "\(args)")
        }
        let old = try JSONDecoder().decode(MacCapToolRule.self, from: Data(#"{"path":"\#(path)","prefix":["simctl"]}"#.utf8))
        XCTAssertFalse(old.exact)
        XCTAssertEqual(try MacCapToolRule.resolve("echo", args: ["simctl", "x"], rules: [old]), path)
        XCTAssertNil(exact[0].risk)
        XCTAssertEqual(old.risk, "允许以这些参数开头、后面任意追加的参数")
        for interpreter in ["/usr/bin/python3", "/usr/bin/python3.12", "/bin/sh", "/usr/bin/osascript"] {
            XCTAssertTrue(MacCapToolRule(path: interpreter).risk?.contains("运行任意程序") == true, interpreter)
        }
        XCTAssertEqual(try JSONDecoder().decode(MacCapToolRule.self, from: JSONEncoder().encode(exact[0])), exact[0])
    }

    func testWhitelistIsEmptyAndPrefixUsesWholeArguments() throws {
        let path = URL(fileURLWithPath: "/bin/echo").resolvingSymlinksInPath().path
        XCTAssertThrowsError(try MacCapToolRule.resolve("echo", args: [], rules: []))
        let rules = [MacCapToolRule(path: path, prefix: ["safe"])]
        XCTAssertEqual(try MacCapToolRule.resolve("echo", args: ["safe", "$(touch /tmp/no)"], rules: rules), path)
        for args in [[], ["safely"], ["safe\0bad"]] { XCTAssertThrowsError(try MacCapToolRule.resolve("echo", args: args, rules: rules)) }
        XCTAssertThrowsError(try MacCapToolRule.resolve("/bin/sh", args: ["safe"], rules: rules))
    }

    func testAllowAllResolvesInstalledToolsAndCanBeRestrictedAgain() throws {
        var policy = MacCapHostPolicy()
        let path = URL(fileURLWithPath: "/bin/echo").resolvingSymlinksInPath().path
        XCTAssertEqual(try MacCapToolRule.resolve("echo", args: [], rules: policy.toolRules, allowAll: policy.allowAllTools), path)
        XCTAssertEqual(try MacCapToolRule.resolve("/bin/echo", args: [], rules: [], allowAll: true), path)
        policy.allowAllTools = false
        XCTAssertThrowsError(try MacCapToolRule.resolve("echo", args: [], rules: policy.toolRules, allowAll: policy.allowAllTools)) { error in
            XCTAssertEqual((error as? MacCapError)?.code, .denied)
        }
        for allowAll in [true, false] {
            for args in [["bad\0arg"], [String(repeating: "x", count: 65537)], Array(repeating: "", count: 257)] {
                XCTAssertThrowsError(try MacCapToolRule.resolve("echo", args: args, rules: [], allowAll: allowAll)) { error in
                    XCTAssertEqual((error as? MacCapError)?.code, .usage)
                }
            }
            XCTAssertThrowsError(try MacCapToolRule.resolve("echo\0bad", args: [], rules: [], allowAll: allowAll))
        }
        XCTAssertThrowsError(try MacCapToolRule.resolve("./echo", args: [], rules: [], allowAll: true))
        XCTAssertThrowsError(try MacCapToolRule.resolve("/bin", args: [], rules: [], allowAll: true))
        XCTAssertThrowsError(try MacCapToolRule.resolve("python3 -c 'open(\"/tmp/x\")'", args: [], rules: [], allowAll: true)) { error in
            let mc = error as? MacCapError
            XCTAssertEqual(mc?.code, .usage)
            XCTAssertTrue(mc?.message.contains("不经过 shell") == true, "\(String(describing: mc))")
        }
        XCTAssertThrowsError(try MacCapToolRule.resolve("python3 --version", args: [], rules: [], allowAll: true)) { error in
            let mc = error as? MacCapError
            XCTAssertEqual(mc?.code, .notFound)
            XCTAssertTrue(mc?.message.contains("不经过 shell") == true, "\(String(describing: mc))")
        }
    }

    func testAllowAllUsesOrderedAbsoluteSearchDirectories() throws {
        let dir = FileManager.default.temporaryDirectory.appendingPathComponent(UUID().uuidString)
        defer { try? FileManager.default.removeItem(at: dir) }
        let first = dir.appendingPathComponent("first"), second = dir.appendingPathComponent("second")
        for folder in [first, second] { try FileManager.default.createDirectory(at: folder, withIntermediateDirectories: true) }
        let name = "argo-tool-\(UUID().uuidString)"
        try FileManager.default.createSymbolicLink(atPath: first.appendingPathComponent(name).path, withDestinationPath: "/bin/echo")
        try FileManager.default.createSymbolicLink(atPath: second.appendingPathComponent(name).path, withDestinationPath: "/usr/bin/true")
        let search = ":.:relative:\(first.path):\(second.path)"
        XCTAssertEqual(try MacCapToolRule.resolve(name, args: [], rules: [], allowAll: true, searchPath: search), URL(fileURLWithPath: "/bin/echo").resolvingSymlinksInPath().path)
        XCTAssertEqual(try MacCapToolRule.resolve(second.appendingPathComponent(name).path, args: [], rules: [], allowAll: true, searchPath: search), URL(fileURLWithPath: "/usr/bin/true").resolvingSymlinksInPath().path)
        try FileManager.default.removeItem(at: first.appendingPathComponent(name))
        try FileManager.default.removeItem(at: second.appendingPathComponent(name))
        XCTAssertThrowsError(try MacCapToolRule.resolve(name, args: [], rules: [], allowAll: true, searchPath: search)) { error in
            XCTAssertEqual((error as? MacCapError)?.code, .notFound)
        }
    }

    func testArgumentArrayIsLiteralAndOutputIsStreamed() async throws {
        let policy = MacCapHostPolicy()
        XCTAssertEqual(MacCapPolicyEngine.decide(.tools, policy: policy), .allow)
        let args = ["$(printf injected)", "a;b", "空 格"]
        let path = try MacCapToolRule.resolve("echo", args: args, rules: policy.toolRules, allowAll: policy.allowAllTools)
        let output = RunCapture()
        let code = try await MacCapProcess().run(path: path, args: args, timeout: 2) { stream, bytes in output.put(stream, bytes) }
        XCTAssertEqual(code, 0)
        XCTAssertEqual(output.text("stdout"), "$(printf injected) a;b 空 格\n")
    }
    func testStdoutStderrAndExitCode() async throws {
        let output = RunCapture()
        // Shell is only this test fixture; the production runner receives an
        // executable path plus argv, and never inserts a shell.
        let code = try await MacCapProcess().run(path: "/bin/sh", args: ["-c", "printf out; printf err >&2; exit 7"], timeout: 2) { stream, bytes in output.put(stream, bytes) }
        XCTAssertEqual(code, 7)
        XCTAssertEqual(output.text("stdout"), "out"); XCTAssertEqual(output.text("stderr"), "err")
    }
    func testCancellationKillsSpawnedProcessGroup() async throws {
        let output = RunCapture()
        let process = MacCapProcess()
        let job = Task { try await process.run(path: "/bin/sh", args: ["-c", "echo $$; exec sleep 30"], timeout: 10) { stream, data in output.put(stream, data) } }
        for _ in 0..<100 { if !output.text("stdout").isEmpty { break }; try await Task.sleep(nanoseconds: 10_000_000) }
        let pid = try XCTUnwrap(Int32(output.text("stdout").trimmingCharacters(in: .whitespacesAndNewlines)))
        XCTAssertEqual(getpgid(pid), pid)
        job.cancel()
        do { _ = try await job.value; XCTFail("cancel succeeded") } catch let e as MacCapError { XCTAssertEqual(e.code, .aborted) }
        XCTAssertEqual(kill(pid, 0), -1)
    }
    func testCancellationAlsoEndsDescendantHoldingOutputPipe() async throws {
        let output = RunCapture()
        let process = MacCapProcess()
        let job = Task { try await process.run(path: "/bin/sh", args: ["-c", "sleep 2 & echo $$ $!; wait"], timeout: 5) { stream, data in output.put(stream, data) } }
        for _ in 0..<100 { if output.text("stdout").contains(" ") { break }; try await Task.sleep(nanoseconds: 10_000_000) }
        XCTAssertTrue(output.text("stdout").contains(" "), "fixture started parent and descendant")
        let start = Date()
        job.cancel()
        do { _ = try await job.value; XCTFail("cancel succeeded") } catch let e as MacCapError { XCTAssertEqual(e.code, .aborted) }
        XCTAssertLessThan(Date().timeIntervalSince(start), 1, "descendant kept stdout pipe open after cancellation")
    }

    func testDisconnectDuringPostExitAckKillsProcessGroup() async throws {
        #if os(Linux)
        // Adopt the orphan so we can check its exit signal and reap it even on failure.
        var previous: Int32 = 0
        XCTAssertEqual(withUnsafeMutablePointer(to: &previous) { runTestPrctl(37, UInt(bitPattern: $0), 0, 0, 0) }, 0)
        XCTAssertEqual(runTestPrctl(36, 1, 0, 0, 0), 0)
        defer { _ = runTestPrctl(36, UInt(previous), 0, 0, 0) }
        #endif
        let relay = MacCapRunRelay()
        let process = MacCapProcess(onStop: { relay.cancel() })
        let output = RunCapture()
        let job = Task {
            try await process.run(path: "/bin/sh", args: ["-c", "sleep 3 & echo $$ $!; exit 7"], timeout: 5) { stream, data in
                try relay.emit(stream: stream, data: data) { _, stream, data in output.put(stream, data) }
            }
        }
        defer { job.cancel() }
        // stdout is waiting for its ACK. The idle stderr pipe can only time out
        // once the runner has observed the leader's exit.
        for _ in 0..<200 {
            if process.outputWarning != nil && output.text("stdout").contains(" ") { break }
            try await Task.sleep(nanoseconds: 10_000_000)
        }
        XCTAssertNotNil(process.outputWarning)
        let pids = output.text("stdout").split(whereSeparator: \.isWhitespace).compactMap { pid_t($0) }
        let leader = try XCTUnwrap(pids.first), child = try XCTUnwrap(pids.dropFirst().first)
        XCTAssertEqual(getpgid(child), leader)
        var info = siginfo_t()
        XCTAssertEqual(waitid(P_PID, id_t(leader), &info, WEXITED | WNOHANG | WNOWAIT), 0, "leader PID must stay reserved during ACK wait")
        var status: Int32 = 0
        #if os(Linux)
        XCTAssertEqual(waitpid(child, &status, WNOHANG), 0, "descendant should still be alive before disconnect")
        #endif

        relay.cancel()
        do { _ = try await job.value; XCTFail("disconnected relay returned an exit code") }
        catch let error as MacCapError { XCTAssertEqual(error.code, .aborted) }
        XCTAssertTrue(waitpid(leader, &status, WNOHANG) == -1 && errno == ECHILD, "runner must reap its leader before returning")
        #if os(Linux)
        XCTAssertEqual(waitpid(child, &status, 0), child)
        XCTAssertEqual(status & 0x7f, SIGKILL, "same-group descendant survived disconnect")
        #else
        for _ in 0..<100 {
            if kill(child, 0) == -1 { break }
            try await Task.sleep(nanoseconds: 10_000_000)
        }
        XCTAssertEqual(kill(child, 0), -1, "same-group descendant survived disconnect")
        #endif
    }

    #if os(Linux)
    func testEscapedDescendantCannotKeepRunOutputOpen() async throws {
        var previous: Int32 = 0
        let get = withUnsafeMutablePointer(to: &previous) { runTestPrctl(37, UInt(bitPattern: $0), 0, 0, 0) }
        XCTAssertEqual(get, 0)
        XCTAssertEqual(runTestPrctl(36, 1, 0, 0, 0), 0)
        defer { _ = runTestPrctl(36, UInt(previous), 0, 0, 0) }
        for mode in ["exit", "cancel", "timeout"] {
            let dir = FileManager.default.temporaryDirectory.appendingPathComponent(UUID().uuidString)
            try FileManager.default.createDirectory(at: dir, withIntermediateDirectories: true)
            defer { try? FileManager.default.removeItem(at: dir) }
            let pidFile = dir.appendingPathComponent("escaped.pid").path
            let output = RunCapture()
            let process = MacCapProcess()
            let script = "setsid /bin/sh -c 'echo $$ > \"\(pidFile)\"; exec sleep 30' & echo ready; " + (mode == "exit" ? "exit 7" : "wait")
            let job = Task { try await process.run(path: "/bin/sh", args: ["-c", script], timeout: mode == "timeout" ? 0.25 : 10) { stream, data in output.put(stream, data) } }
            var child: pid_t?
            for _ in 0..<100 {
                if let text = try? String(contentsOfFile: pidFile), let pid = Int32(text.trimmingCharacters(in: .whitespacesAndNewlines)) { child = pid; break }
                try await Task.sleep(nanoseconds: 10_000_000)
            }
            guard let child, let identity = runTestStart(child) else { job.cancel(); _ = try? await job.value; XCTFail("setsid fixture did not start"); return }
            XCTAssertEqual(getsid(child), child, "fixture must escape the leader's session/group")
            let cleanup: @Sendable () -> Void = {
                if runTestStart(child) == identity { _ = kill(child, SIGKILL) }
            }
            // Makes the old unbounded implementation fail in two seconds,
            // instead of leaving a 30-second process behind on a red test.
            let watchdog = DispatchWorkItem(block: cleanup)
            DispatchQueue.global().asyncAfter(deadline: .now() + 2, execute: watchdog)
            defer {
                watchdog.cancel(); cleanup()
                var status: Int32 = 0
                while waitpid(child, &status, 0) < 0 && errno == EINTR {}
                XCTAssertNil(runTestStart(child), "owned escaped child was not reaped")
            }
            let start = Date()
            if mode == "cancel" { job.cancel() }
            do {
                let code = try await job.value
                XCTAssertEqual(mode, "exit"); XCTAssertEqual(code, 7)
            } catch let error as MacCapError {
                XCTAssertEqual(error.code, mode == "timeout" ? .timeout : .aborted)
                XCTAssertTrue(error.message.contains("有子进程仍持有输出"), error.message)
            }
            XCTAssertLessThan(Date().timeIntervalSince(start), 1.2, "\(mode): escaped stdout kept the request open")
            XCTAssertEqual(output.text("stdout"), "ready\n")
            XCTAssertTrue(process.outputWarning?.contains("有子进程仍持有输出") == true, "\(mode): output truncation must be visible")
        }
    }
    #endif

    func testExecutionTimeoutAlsoReleasesBlockedOutputCredit() async throws {
        let relay = MacCapRunRelay()
        let process = MacCapProcess(onStop: { relay.cancel() })
        let start = Date()
        do {
            _ = try await process.run(path: "/bin/echo", args: ["output"], timeout: 0.05) { stream, data in
                try relay.emit(stream: stream, data: data) { _, _, _ in }
            }
            XCTFail("timeout succeeded")
        } catch let error as MacCapError { XCTAssertEqual(error.code, .timeout) }
        XCTAssertLessThan(Date().timeIntervalSince(start), 1)
    }

    func testTimeoutAndRelayCreditCancellation() async throws {
        do { _ = try await MacCapProcess().run(path: "/bin/sleep", args: ["30"], timeout: 0.05) { _, _ in }; XCTFail("timeout succeeded") }
        catch let e as MacCapError { XCTAssertEqual(e.code, .timeout) }
        let relay = MacCapRunRelay()
        let sent = expectation(description: "first chunk")
        let done = expectation(description: "cancel reader")
        DispatchQueue.global().async {
            do { try relay.emit(stream: "stdout", data: Data([1])) { _, _, _ in sent.fulfill() }; XCTFail("credit ignored") } catch {}
            done.fulfill()
        }
        await fulfillment(of: [sent], timeout: 1)
        relay.cancel()
        await fulfillment(of: [done], timeout: 1)
    }

    func testFastExitingLargeOutputDrainsCompletelyOverSlowRemoteRelay() async throws {
        let relay = MacCapRunRelay()
        let process = MacCapProcess(onStop: { relay.cancel() })
        let output = RunCapture()
        let script = #"dd if=/dev/zero bs=1024 count=64 2>/dev/null | tr '\0' 'A'"#
        let code = try await process.run(path: "/bin/sh", args: ["-c", script], timeout: 5) { stream, data in
            try relay.emit(stream: stream, data: data) { seq, s, chunk in
                output.put(s, chunk)
                DispatchQueue.global().asyncAfter(deadline: .now() + 0.1) {
                    relay.acknowledge(seq)
                }
            }
        }
        XCTAssertEqual(code, 0)
        XCTAssertNil(process.outputWarning, "normal EOF drain must not trigger escaped-descendant warning")
        let text = output.text("stdout")
        XCTAssertEqual(text.count, 65536, "all 64 KiB must arrive even when remote acks exceed 250 ms")
        XCTAssertEqual(text, String(repeating: "A", count: 65536))
    }

    func testRelayFailureDuringPostExitDrainIsNotSwallowed() async throws {
        let relay = MacCapRunRelay()
        let process = MacCapProcess(onStop: { relay.cancel() })
        let script = #"dd if=/dev/zero bs=1024 count=64 2>/dev/null | tr '\0' 'B'"#
        do {
            _ = try await process.run(path: "/bin/sh", args: ["-c", script], timeout: 5) { stream, data in
                try relay.emit(stream: stream, data: data) { seq, _, _ in
                    if seq == 1 {
                        DispatchQueue.global().asyncAfter(deadline: .now() + 0.05) {
                            relay.acknowledge(seq)
                        }
                    } else {
                        DispatchQueue.global().asyncAfter(deadline: .now() + 0.05) {
                            relay.cancel()
                        }
                    }
                }
            }
            XCTFail("relay failure during post-exit drain must not return exit code 0")
        } catch let error as MacCapError {
            XCTAssertEqual(error.code, .aborted)
        }
    }

    #if os(Linux)
    func testSpammingEscapedDescendantIsBoundedAfterLeaderExit() async throws {
        var previous: Int32 = 0
        XCTAssertEqual(withUnsafeMutablePointer(to: &previous) { runTestPrctl(37, UInt(bitPattern: $0), 0, 0, 0) }, 0)
        XCTAssertEqual(runTestPrctl(36, 1, 0, 0, 0), 0)
        defer { _ = runTestPrctl(36, UInt(previous), 0, 0, 0) }
        let dir = FileManager.default.temporaryDirectory.appendingPathComponent(UUID().uuidString)
        try FileManager.default.createDirectory(at: dir, withIntermediateDirectories: true)
        defer { try? FileManager.default.removeItem(at: dir) }
        let pidFile = dir.appendingPathComponent("spam.pid").path
        defer {
            if let text = try? String(contentsOfFile: pidFile),
               let child = Int32(text.trimmingCharacters(in: .whitespacesAndNewlines)) {
                _ = kill(child, SIGKILL)
                var status: Int32 = 0
                while waitpid(child, &status, 0) < 0 && errno == EINTR {}
            }
        }
        let process = MacCapProcess()
        let script = "setsid /bin/sh -c 'echo $$ > \"\(pidFile)\"; exec yes' & while [ ! -s \"\(pidFile)\" ]; do :; done; exit 7"
        let start = Date()
        let code = try await process.run(path: "/bin/sh", args: ["-c", script], timeout: 10) { _, _ in }
        let elapsed = Date().timeIntervalSince(start)
        XCTAssertEqual(code, 7)
        XCTAssertLessThan(elapsed, 2.0, "spamming escaped descendant must be cut off promptly after leader exit")
        XCTAssertTrue(process.outputWarning?.contains("有子进程仍持有输出") == true)
    }

    func testTricklingEscapedDescendantIsBoundedOverSlowRemoteRelay() async throws {
        var previous: Int32 = 0
        XCTAssertEqual(withUnsafeMutablePointer(to: &previous) { runTestPrctl(37, UInt(bitPattern: $0), 0, 0, 0) }, 0)
        XCTAssertEqual(runTestPrctl(36, 1, 0, 0, 0), 0)
        defer { _ = runTestPrctl(36, UInt(previous), 0, 0, 0) }
        let dir = FileManager.default.temporaryDirectory.appendingPathComponent(UUID().uuidString)
        try FileManager.default.createDirectory(at: dir, withIntermediateDirectories: true)
        defer { try? FileManager.default.removeItem(at: dir) }
        let pidFile = dir.appendingPathComponent("trickle.pid").path
        defer {
            if let text = try? String(contentsOfFile: pidFile),
               let child = Int32(text.trimmingCharacters(in: .whitespacesAndNewlines)) {
                _ = kill(child, SIGKILL)
                var status: Int32 = 0
                while waitpid(child, &status, 0) < 0 && errno == EINTR {}
            }
        }
        let relay = MacCapRunRelay()
        let process = MacCapProcess(onStop: { relay.cancel() })
        let output = RunCapture()
        let script = """
        setsid /bin/sh -c 'echo $$ > "\(pidFile)"; i=0; while [ "$i" -lt 200 ]; do printf "0123456789abcdef"; sleep 0.03; i=$((i+1)); done' &
        while [ ! -s "\(pidFile)" ]; do :; done
        exit 7
        """
        let start = Date()
        let code = try await process.run(path: "/bin/sh", args: ["-c", script], timeout: 5) { stream, data in
            try relay.emit(stream: stream, data: data) { seq, s, chunk in
                output.put(s, chunk)
                DispatchQueue.global().asyncAfter(deadline: .now() + 0.1) {
                    relay.acknowledge(seq)
                }
            }
        }
        let elapsed = Date().timeIntervalSince(start)
        XCTAssertEqual(code, 7)
        XCTAssertLessThan(elapsed, 2.0, "trickling escaped descendant over slow relay must obey post-exit wall-clock budget")
        XCTAssertTrue(process.outputWarning?.contains("有子进程仍持有输出") == true)
    }
    #endif
}
