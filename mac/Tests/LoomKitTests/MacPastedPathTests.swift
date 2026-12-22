import Foundation
import XCTest
@testable import LoomKit
#if canImport(FoundationNetworking)
import FoundationNetworking
#endif

/// FT59-07: a Mac path pasted as text into a remote host's terminal. The shell
/// answers only for the exact path on the Mac's own clipboard, so a page can
/// neither probe nor upload any other Mac file.
final class MacPastedPathTests: XCTestCase {
    private var root: URL!

    override func setUpWithError() throws {
        root = FileManager.default.temporaryDirectory.appendingPathComponent("loom-pasted-path-" + UUID().uuidString, isDirectory: true)
        try FileManager.default.createDirectory(at: root, withIntermediateDirectories: false)
    }

    override func tearDownWithError() throws { try FileManager.default.removeItem(at: root) }

    func testOnlyTheClipboardsOwnMacPathResolves() {
        let home = URL(fileURLWithPath: "/Users/x")
        let cases: [(String, String?, String?)] = [
            ("/Users/x/Downloads/crash.log", "/Users/x/Downloads/crash.log", "/Users/x/Downloads/crash.log"),
            ("/Users/x/a b [1]*.log", "/Users/x/a b [1]*.log\n", "/Users/x/a b [1]*.log"), // one trailing newline on the clipboard
            ("~/Desktop/设计稿.png", "~/Desktop/设计稿.png", "/Users/x/Desktop/设计稿.png"),
            ("/Volumes/盘/a.txt", "/Volumes/盘/a.txt", "/Volumes/盘/a.txt"),
            ("/Users/x/secret.txt", "/Users/x/other.txt", nil), // not what the user copied
            ("/Users/x/a.log", nil, nil),
            ("/etc/passwd", "/etc/passwd", nil),
            ("/Users/x/../../etc/passwd", "/Users/x/../../etc/passwd", nil),
            ("/Users/x/a\u{1b}.log", "/Users/x/a\u{1b}.log", nil),
            ("/Users/x/a.log\n/Users/x/b.log", "/Users/x/a.log\n/Users/x/b.log", nil),
        ]
        for (asked, clipboard, want) in cases {
            XCTAssertEqual(MacPastedPath.resolve(asked, clipboard: clipboard, home: home)?.path, want, asked)
        }
    }

    func testStatReportsOneRegularFile() throws {
        let file = root.appendingPathComponent("crash.log")
        try Data("boom\n".utf8).write(to: file)
        XCTAssertEqual(MacPastedPath.stat(file), MacPastedPath.Stat(name: "crash.log", size: 5))
        let link = root.appendingPathComponent("link.log")
        try FileManager.default.createSymbolicLink(at: link, withDestinationURL: file)
        XCTAssertEqual(MacPastedPath.stat(link)?.size, 5, "a symlink to a file is the file")
        XCTAssertNil(MacPastedPath.stat(root), "a directory is not uploaded")
        XCTAssertNil(MacPastedPath.stat(root.appendingPathComponent("missing")))
        let big = root.appendingPathComponent("big.bin")
        FileManager.default.createFile(atPath: big.path, contents: nil)
        let handle = try FileHandle(forWritingTo: big)
        try handle.truncate(atOffset: UInt64(MacPastedPath.maxFileBytes + 1))
        try handle.close()
        XCTAssertEqual(MacPastedPath.stat(big)?.size, MacPastedPath.maxFileBytes + 1, "reported, so the page can say it is too big")
    }

    func testUploadSendsTheBytesToTheHostsUploadAndLeavesNoStaging() async throws {
        let bytes = Data([0, 255, 10, 13, 27, 42])
        let file = root.appendingPathComponent("报告 final.bin")
        try bytes.write(to: file)
        let staging = root.appendingPathComponent("staging", isDirectory: true)
        try FileManager.default.createDirectory(at: staging, withIntermediateDirectories: false)
        let host = try TransferFixture { path, headers, body in
            XCTAssertEqual(path, "/api/upload", "the ordinary upload: its 50 MiB limit, not a transfer's")
            XCTAssertEqual(headers["authorization"], "Bearer host-token")
            XCTAssertNotNil(body.range(of: bytes))
            XCTAssertNotNil(body.range(of: Data("filename=\"报告 final.bin\"".utf8)))
            return TransferReply(body: Data("[{\"path\":\"/run/u/ab/报告 final.bin\",\"name\":\"报告 final.bin\",\"size\":6}]".utf8))
        }
        defer { host.stop() }
        let up = try await MacPastedPath.upload(file, to: host.endpoint("host-token"), stagingRoot: staging)
        XCTAssertEqual(host.requests, 1)
        XCTAssertEqual(up.path, "/run/u/ab/报告 final.bin")
        XCTAssertEqual(try FileManager.default.contentsOfDirectory(atPath: staging.path), [])
    }

    func testAFailedUploadLeavesNoStagingAndSaysWhy() async throws {
        let file = root.appendingPathComponent("a.txt")
        try Data("x".utf8).write(to: file)
        let staging = root.appendingPathComponent("staging", isDirectory: true)
        try FileManager.default.createDirectory(at: staging, withIntermediateDirectories: false)
        let host = try TransferFixture { _, _, _ in TransferReply(status: 413, body: Data("{\"error\":\"「a.txt」超过 50 MiB\"}".utf8)) }
        defer { host.stop() }
        do {
            _ = try await MacPastedPath.upload(file, to: host.endpoint("t"), stagingRoot: staging)
            XCTFail("a refused upload must throw")
        } catch {
            XCTAssertTrue(error.localizedDescription.contains("超过 50 MiB"), error.localizedDescription)
        }
        XCTAssertEqual(try FileManager.default.contentsOfDirectory(atPath: staging.path), [])
    }

    func testAFileOverTheLimitIsNeverSent() async throws {
        let big = root.appendingPathComponent("big.bin")
        FileManager.default.createFile(atPath: big.path, contents: nil)
        let handle = try FileHandle(forWritingTo: big)
        try handle.truncate(atOffset: UInt64(MacPastedPath.maxFileBytes + 1))
        try handle.close()
        let host = try TransferFixture { _, _, _ in TransferReply(body: Data("[]".utf8)) }
        defer { host.stop() }
        do {
            _ = try await MacPastedPath.upload(big, to: host.endpoint("t"), stagingRoot: root)
            XCTFail("over the limit must throw")
        } catch {
            XCTAssertTrue(error.localizedDescription.contains("50 MiB"), error.localizedDescription)
        }
        XCTAssertEqual(host.requests, 0)
    }
}

/// The AppKit side cannot run on Linux: its order is pinned by reading the
/// source (as FileDownloadWiringTests).
final class MacPastedPathWiringTests: XCTestCase {
    func testTheWindowRoutesBothOperationsWithItsOwnHostAndLocality() throws {
        let text = try LoomSource.read("LoomWindow.swift")
        let route = try LoomSource.slice(text, from: "case \"pastedPath\":", to: "case \"notify\":")
        XCTAssertTrue(route.contains("FileTransferCenter.shared.pastedPath(body, host: target, isLocal: routed?.isLocal ?? true)"))
        XCTAssertTrue(route.contains("if window != nil && !closed"), route)
        XCTAssertTrue(route.contains("return await self.showAlert(alert, host: host)"), route)
        XCTAssertTrue(route.contains("FileTransferCenter.shared.uploadPastedPath(body, host: target, isLocal: routed?.isLocal ?? true, hostName: routed?.displayName ?? \"远程\", presentAlert: presentAlert)"), route)
        XCTAssertFalse(route.contains("host: hostID"), "the page host must not shadow the routed host")
        XCTAssertFalse(route.contains("session.isLocal"), "local page locality must not block remote hosts")
        XCTAssertTrue(ShellCapability.all.contains(ShellCapability.pastedPath))
    }

    func testStatAndUploadAnswerOnlyForTheClipboardAndUploadWaitsForTheMacClick() throws {
        let text = try LoomSource.read("FileTransferCenter.swift")
        let stat = try LoomSource.slice(text, from: "func pastedPath(_ body:", to: "func uploadPastedPath(")
        XCTAssertTrue(stat.contains("host: UUID?"), "nil host replies cleanly with found: false")
        XCTAssertTrue(stat.contains("!isLocal, connections[host] != nil"), "a remote host's own page only")
        XCTAssertTrue(stat.contains("MacPastedPath.resolve(asked, clipboard: NSPasteboard.general.string(forType: .string)"), "only the clipboard's own path")
        let upload = try LoomSource.slice(text, from: "func uploadPastedPath(", to: "static func script(")
        XCTAssertTrue(upload.contains("host: UUID?"), "nil host replies cleanly with phase: error")
        XCTAssertTrue(upload.contains("guard let host else {"), "missing routed host resolves the JS promise with an error")
        let resolve = try XCTUnwrap(upload.range(of: "MacPastedPath.resolve(asked, clipboard: NSPasteboard.general.string(forType: .string)"))
        let sheet = try XCTUnwrap(upload.range(of: "answer = await presentAlert(alert, host)"))
        let confirmed = try XCTUnwrap(upload.range(of: "guard !Task.isCancelled, answer == .alertFirstButtonReturn else {"))
        let revalidated = try XCTUnwrap(upload.range(of: "guard let current = self.connections[host], current.generation == generation else {"))
        let send = try XCTUnwrap(upload.range(of: "MacPastedPath.upload(file, to: current.endpoint)"))
        let cancelCheck = try XCTUnwrap(upload.range(of: "try Task.checkCancellation()"))
        XCTAssertTrue(resolve.lowerBound < sheet.lowerBound && sheet.lowerBound < confirmed.lowerBound && confirmed.lowerBound < revalidated.lowerBound && revalidated.lowerBound < send.lowerBound && send.lowerBound < cancelCheck.lowerBound,
                      "clipboard re-checked, then the Mac-side click, then generation revalidation, then the upload")
        XCTAssertTrue(upload.contains("guard !isLocal, let connection = connections[host]"))
        XCTAssertTrue(upload.contains("guard let presentAlert, confirming[host] == nil else"), "one confirmation per host at a time")
        XCTAssertTrue(upload.contains("confirming[host] = id"))
        XCTAssertTrue(upload.contains("if self?.confirming[host] == id {"))
        XCTAssertTrue(upload.contains("active[id] = Active(source: host, target: host, task: task)"))
        XCTAssertTrue(upload.contains("defer { self?.active.removeValue(forKey: id) }"))
        XCTAssertFalse(upload.contains("beginSheetModal"), "confirmation sheets must go through LoomWindow's SheetPromptQueue")
    }
}
