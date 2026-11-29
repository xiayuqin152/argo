import Foundation
import XCTest
@testable import LoomKit

/// IN-01: the pairing sheet's 「复制安装命令」 copies the bundled loomd for the
/// dev machine's architecture and runs `setup` there. The command is run here
/// for real by bash against fake ssh/scp that record their arguments.
final class InstallCommandTests: XCTestCase {
    func testHostsAShellWouldInterpretAreRefused() {
        for ok in ["devbox", "me@devbox", "me@192.0.2.7", "dev-box.corp.example", "a_b"] {
            XCTAssertTrue(InstallCommand.isValidHost(ok), ok)
        }
        for bad in ["", "-oProxyCommand=x", "a b", "a;rm -rf ~", "$(id)", "a`b`", "a'b", "a\"b", "a|b", "a\nb", "~/x", "a&b"] {
            XCTAssertFalse(InstallCommand.isValidHost(bad), bad)
            XCTAssertNil(InstallCommand.make(remote: URL(fileURLWithPath: "/x/remote"), host: bad), bad)
        }
        XCTAssertNotNil(InstallCommand.make(remote: URL(fileURLWithPath: "/x/remote"), host: "  me@devbox \n"),
                        "surrounding whitespace from a paste is trimmed")
    }

    func testTheCommandCarriesNoCredentialAndQuotesTheBundlePath() throws {
        let cmd = try XCTUnwrap(InstallCommand.make(remote: URL(fileURLWithPath: "/Applications/Argo 2's.app/Contents/Resources/remote"), host: "me@devbox"))
        XCTAssertTrue(cmd.contains(#"'/Applications/Argo 2'\''s.app/Contents/Resources/remote'/linux-"$A"/argo"#), cmd)
        XCTAssertFalse(cmd.contains("argo1:") || cmd.contains("loom1:") || cmd.contains("token") || cmd.contains("secret"), cmd)
        XCTAssertTrue(cmd.hasSuffix(#"ssh -t "$H" './argo-setup setup; rc=$?; rm -f argo-setup; exit $rc'"#), cmd)
    }

    #if os(Linux)
    func testRunsTheMatchingArchitectureAndSetup() throws {
        for (uname, arch) in [("x86_64", "amd64"), ("aarch64", "arm64")] {
            let r = try run(uname: uname)
            XCTAssertEqual(r.status, 0, r.log)
            XCTAssertEqual(r.scp, ["\(r.remote)/linux-\(arch)/argo", "me@devbox:argo-setup"], r.log)
            XCTAssertEqual(r.ssh.last, ["-t", "me@devbox", "./argo-setup setup; rc=$?; rm -f argo-setup; exit $rc"], r.log)
        }
        let unknown = try run(uname: "riscv64")
        XCTAssertNotEqual(unknown.status, 0)
        XCTAssertTrue(unknown.scp.isEmpty, "nothing is copied for an architecture Argo does not carry")
        XCTAssertTrue(unknown.log.contains("远程架构 riscv64 不受支持"), unknown.log)
    }

    private struct Run { var status: Int32; var scp: [String]; var ssh: [[String]]; var log: String; var remote: String }

    private func run(uname: String) throws -> Run {
        let dir = FileManager.default.temporaryDirectory.appendingPathComponent("install-cmd-\(UUID().uuidString)")
        defer { try? FileManager.default.removeItem(at: dir) }
        let bin = dir.appendingPathComponent("bin"), remote = dir.appendingPathComponent("Argo 2.app/remote")
        try FileManager.default.createDirectory(at: bin, withIntermediateDirectories: true)
        let record = dir.appendingPathComponent("calls").path
        // One argument per line, a blank line ends a call.
        let fake = { (name: String, body: String) in
            let path = bin.appendingPathComponent(name).path
            try "#!/bin/sh\necho \(name) >> '\(record)'; for a in \"$@\"; do printf '%s\\n' \"$a\" >> '\(record)'; done; echo >> '\(record)'\n\(body)\n"
                .write(toFile: path, atomically: true, encoding: .utf8)
            try FileManager.default.setAttributes([.posixPermissions: 0o755], ofItemAtPath: path)
        }
        try fake("ssh", #"[ "$2" = uname ] && echo \#(uname); exit 0"#)
        try fake("scp", "exit 0")
        let cmd = try XCTUnwrap(InstallCommand.make(remote: remote, host: "me@devbox"))
        let p = Process()
        p.executableURL = URL(fileURLWithPath: "/bin/bash")
        p.arguments = ["-c", cmd]
        p.environment = ["PATH": bin.path + ":/usr/bin:/bin"]
        let err = Pipe()
        p.standardError = err
        try p.run()
        p.waitUntilExit()
        let calls = ((try? String(contentsOfFile: record, encoding: .utf8)) ?? "")
            .components(separatedBy: "\n\n").filter { !$0.isEmpty }
            .map { $0.split(separator: "\n", omittingEmptySubsequences: false).map(String.init) }
        let log = String(decoding: err.fileHandleForReading.readDataToEndOfFile(), as: UTF8.self) + "\n" + calls.description
        return Run(status: p.terminationStatus,
                   scp: calls.first { $0.first == "scp" }.map { Array($0.dropFirst()) } ?? [],
                   ssh: calls.filter { $0.first == "ssh" }.map { Array($0.dropFirst()) },
                   log: log, remote: remote.standardizedFileURL.path)
    }
    #endif

    /// The sheet copies exactly this command and nothing else.
    func testPairingSheetCopiesTheGeneratedCommand() throws {
        let source = try LoomSource.read("PairingView.swift")
        XCTAssertTrue(source.contains("InstallCommand.make(remote: bundle.root, host: sshHost)"), source)
        XCTAssertTrue(source.contains("NSPasteboard.general.setString(command, forType: .string)"), source)
        XCTAssertTrue(source.contains(#"Button(copiedInstall ? "已复制" : "复制安装命令")"#), source)
    }
}
