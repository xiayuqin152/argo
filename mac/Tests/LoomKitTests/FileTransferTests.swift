import Foundation
import XCTest
@testable import LoomKit
#if canImport(FoundationNetworking)
import FoundationNetworking
#endif
#if canImport(Darwin)
import Darwin
#else
import Glibc
#endif

final class FileTransferTests: XCTestCase {
    // Each test's own staging root: the system temp directory is shared with
    // every other process on the machine, including other test runs.
    private var stagingRoot: URL!

    override func setUpWithError() throws {
        stagingRoot = FileManager.default.temporaryDirectory.appendingPathComponent("loom-transfer-tests-" + UUID().uuidString, isDirectory: true)
        try FileManager.default.createDirectory(at: stagingRoot, withIntermediateDirectories: false)
    }

    override func tearDownWithError() throws {
        try FileManager.default.removeItem(at: stagingRoot)
    }

    func testRelayUsesTwoCredentialsAndPreservesBinaryBytes() async throws {
        let bytes = Data([0, 255, 10, 13, 27, 128, 42])
        let source = try TransferFixture { path, headers, body in
            XCTAssertEqual(headers["authorization"], "Bearer source-token")
            XCTAssertTrue(headers["cookie"] == nil)
            XCTAssertTrue(path.hasPrefix("/api/download?"))
            let query = URLComponents(string: "http://localhost" + path)?.queryItems
            XCTAssertEqual(query?.first { $0.name == "path" }?.value, "/workspace/报告 final.bin")
            XCTAssertEqual(query?.first { $0.name == "ws" }?.value, "source-ws")
            XCTAssertEqual(query?.first { $0.name == "terminal" }?.value, "source-terminal")
            XCTAssertTrue(body.isEmpty)
            return TransferReply(body: bytes)
        }
        defer { source.stop() }
        let target = try TransferFixture { path, headers, body in
            XCTAssertEqual(path, "/api/upload?transfer=1")
            XCTAssertEqual(headers["authorization"], "Bearer target-token")
            XCTAssertTrue(headers["cookie"] == nil)
            XCTAssertTrue(headers["content-type"]?.hasPrefix("multipart/form-data; boundary=loom-") == true)
            XCTAssertNotNil(body.range(of: bytes))
            XCTAssertNotNil(body.range(of: Data("filename=\"报告 final.bin\"".utf8)))
            return TransferReply(body: Data("[{\"path\":\"/target/upload/report.bin\",\"name\":\"report.bin\",\"size\":7}]".utf8))
        }
        defer { target.stop() }
        let before = stagingDirectories()
        let files = try await FileTransferRelay.transfer([RemoteTransferFile(ws: "source-ws", path: "/workspace/报告 final.bin", terminal: "source-terminal")],
            from: source.endpoint("source-token"), to: target.endpoint("target-token"), stagingRoot: stagingRoot)
        XCTAssertEqual(files.map(\.path), ["/target/upload/report.bin"])
        XCTAssertEqual(files.first?.size, Int64(bytes.count))
        XCTAssertEqual(source.requests, 1)
        XCTAssertEqual(target.requests, 1)
        XCTAssertEqual(stagingDirectories(), before)
    }

    func testDownloadFailureDoesNotUploadAndCleansStaging() async throws {
        let source = try TransferFixture { _, _, _ in TransferReply(status: 403, body: Data("{\"error\":\"拒绝下载\"}".utf8)) }
        defer { source.stop() }
        let target = try TransferFixture { _, _, _ in XCTFail("download failure reached target"); return TransferReply() }
        defer { target.stop() }
        let before = stagingDirectories()
        do {
            _ = try await relay(source, target)
            XCTFail("403 accepted")
        } catch { XCTAssertTrue(error.localizedDescription.contains("拒绝下载")) }
        XCTAssertEqual(target.requests, 0)
        XCTAssertEqual(stagingDirectories(), before)
    }

    func testRedirectCannotForwardSourceCredentials() async throws {
        let target = try TransferFixture { _, _, _ in XCTFail("followed redirect"); return TransferReply() }
        defer { target.stop() }
        let source = try TransferFixture { _, _, _ in TransferReply(status: 302, headers: ["Location": "http://127.0.0.1:\(target.port)/stolen"]) }
        defer { source.stop() }
        do { _ = try await relay(source, target); XCTFail("redirect accepted") }
        catch { XCTAssertTrue(error.localizedDescription.contains("302")) }
        XCTAssertEqual(target.requests, 0)
    }

    func testOversizedDownloadAndUploadErrorAreReported() async throws {
        let target = try TransferFixture { _, _, _ in TransferReply(status: 507, body: Data("{\"error\":\"磁盘空间不足\"}".utf8)) }
        defer { target.stop() }
        // Match the real download endpoint's binary Content-Type (internal/server/download.go).
        for body in [Data([1]), Data()] {
            let big = try TransferFixture { _, _, _ in
                TransferReply(headers: ["Content-Type": "application/octet-stream"], body: body, length: FileTransferRelay.maxFileBytes + 1)
            }
            defer { big.stop() }
            let before = stagingDirectories()
            do { _ = try await relay(big, target); XCTFail("oversize accepted") }
            catch { XCTAssertTrue(error.localizedDescription.contains("200 MiB"), "body=\(body.count): \(error.localizedDescription)") }
            XCTAssertEqual(target.requests, 0)
            XCTAssertEqual(stagingDirectories(), before)
        }
        let source = try TransferFixture { _, _, _ in TransferReply(body: Data("log".utf8)) }
        defer { source.stop() }
        let before = stagingDirectories()
        do { _ = try await relay(source, target); XCTFail("507 accepted") }
        catch { XCTAssertTrue(error.localizedDescription.contains("磁盘空间不足")) }
        XCTAssertEqual(stagingDirectories(), before)
    }

    func testCancellationCleansStagingAndNeverUploads() async throws {
        let source = try TransferFixture { _, _, _ in TransferReply(body: Data("partial".utf8), length: 1000, delay: 0.5) }
        defer { source.stop() }
        let target = try TransferFixture { _, _, _ in XCTFail("cancelled transfer uploaded"); return TransferReply() }
        defer { target.stop() }
        let before = stagingDirectories()
        let task = Task { try await self.relay(source, target) }
        try await Task.sleep(nanoseconds: 100_000_000)
        task.cancel()
        do { _ = try await task.value; XCTFail("cancelled transfer succeeded") } catch {}
        XCTAssertEqual(target.requests, 0)
        XCTAssertEqual(stagingDirectories(), before)
    }

    func testOffersExpireAndRejectUnsafePaths() throws {
        let time = Date()
        let offer = try FileDragOffer(id: UUID(), host: UUID(), files: [RemoteTransferFile(ws: "w", path: "/tmp/file")], created: time)
        XCTAssertTrue(offer.valid(at: time.addingTimeInterval(119)))
        XCTAssertFalse(offer.valid(at: time.addingTimeInterval(120)))
        XCTAssertFalse(offer.valid(at: time.addingTimeInterval(-1)))
        for path in ["relative", "/tmp/a\ncmd", "/tmp/a\u{1b}[201~", "/" + String(repeating: "a", count: 4096)] {
            XCTAssertThrowsError(try FileDragOffer(id: UUID(), host: UUID(), files: [RemoteTransferFile(ws: "w", path: path)]))
        }
        XCTAssertThrowsError(try FileDragOffer(id: UUID(), host: UUID(), files: []))
        XCTAssertThrowsError(try FileTransferEndpoint(port: 0, token: "token"))
        XCTAssertThrowsError(try FileTransferEndpoint(port: 1, token: "bad\r\nheader"))
    }

    func testAgentDownloadStreamsTheFileToTheDevMachine() async throws {
        let bytes = Data([0, 1, 2, 255, 10, 13])
        let dir = FileManager.default.temporaryDirectory.appendingPathComponent("argo-agent-download-test-" + UUID().uuidString)
        try FileManager.default.createDirectory(at: dir, withIntermediateDirectories: false)
        defer { try? FileManager.default.removeItem(at: dir) }
        let file = dir.appendingPathComponent("报表.xlsx")
        try bytes.write(to: file)
        let server = try TransferFixture { path, headers, body in
            XCTAssertEqual(headers["authorization"], "Bearer host-token")
            XCTAssertEqual(headers["content-type"], "application/octet-stream")
            XCTAssertTrue(path.hasPrefix("/api/browser/downloads?"))
            let query = Dictionary(uniqueKeysWithValues: (URLComponents(string: "http://localhost" + path)?.queryItems ?? []).map { ($0.name, $0.value ?? "") })
            XCTAssertEqual(query, ["ws": "w1", "tab": "t3", "id": "d4", "epoch": "e_1", "name": "报表.xlsx"])
            XCTAssertEqual(body, bytes)
            return TransferReply(body: Data("{\"seq\":2,\"name\":\"报表 (1).xlsx\",\"path\":\"/state/browser/downloads/w1/t3/报表 (1).xlsx\",\"size\":6}".utf8))
        }
        defer { server.stop() }
        let stored = try await FileTransferRelay.uploadAgentDownload(file, name: "报表.xlsx", ws: "w1", tab: "t3", id: "d4", epoch: "e_1",
                                                                     to: server.endpoint("host-token"))
        XCTAssertEqual(stored, BrowserStoredDownload(seq: 2, name: "报表 (1).xlsx", path: "/state/browser/downloads/w1/t3/报表 (1).xlsx", size: 6))

        let refused = try TransferFixture { _, _, _ in
            TransferReply(status: 403, body: Data("{\"error\":\"授权已撤销或已切换 workspace，不再接收 Agent 下载\"}".utf8))
        }
        defer { refused.stop() }
        do {
            _ = try await FileTransferRelay.uploadAgentDownload(file, name: "a", ws: "w1", tab: "t3", id: "d5", epoch: "e_1", to: refused.endpoint("host-token"))
            XCTFail("403 accepted")
        } catch { XCTAssertTrue(error.localizedDescription.contains("不再接收 Agent 下载"), error.localizedDescription) }
        let relative = try TransferFixture { _, _, _ in TransferReply(body: Data("{\"seq\":1,\"name\":\"a\",\"path\":\"a\",\"size\":1}".utf8)) }
        defer { relative.stop() }
        do {
            _ = try await FileTransferRelay.uploadAgentDownload(file, name: "a", ws: "w1", tab: "t3", id: "d6", epoch: "e_1", to: relative.endpoint("host-token"))
            XCTFail("relative path accepted")
        } catch { XCTAssertTrue(error.localizedDescription.contains("下载路径无效")) }
    }

    /// B-08: a finished user download goes to /api/upload?transfer=1 as one
    /// multipart file with its literal name (wildcards are not patterns); the
    /// reply must name one absolute path. The staging directory is removed.
    func testLocalUploadSendsOneMultipartFileAndChecksTheReply() async throws {
        let dir = FileManager.default.temporaryDirectory.appendingPathComponent("loom-upload-src-" + UUID().uuidString)
        try FileManager.default.createDirectory(at: dir, withIntermediateDirectories: false)
        defer { try? FileManager.default.removeItem(at: dir) }
        let file = dir.appendingPathComponent("a*b?[c].csv")
        try Data("x,y\n1,2\n".utf8).write(to: file)
        let before = Set(((try? FileManager.default.contentsOfDirectory(atPath: FileManager.default.temporaryDirectory.path)) ?? []).filter { $0.hasPrefix("loom-upload-") })
        let server = try TransferFixture { path, headers, body in
            XCTAssertEqual(path, "/api/upload?transfer=1")
            XCTAssertEqual(headers["authorization"], "Bearer host-token")
            XCTAssertTrue(headers["content-type"]?.hasPrefix("multipart/form-data; boundary=loom-") == true)
            let text = String(decoding: body, as: UTF8.self)
            XCTAssertTrue(text.contains("filename=\"a*b?[c].csv\""), text)
            XCTAssertTrue(text.contains("x,y\n1,2\n"))
            return TransferReply(body: Data("[{\"path\":\"/up/2026/a*b?[c].csv\",\"name\":\"a*b?[c].csv\",\"size\":8}]".utf8))
        }
        defer { server.stop() }
        let up = try await FileTransferRelay.uploadLocal(file, name: file.lastPathComponent, to: server.endpoint("host-token"))
        XCTAssertEqual(up, TransferredFile(path: "/up/2026/a*b?[c].csv", name: "a*b?[c].csv", size: 8))
        let two = try TransferFixture { _, _, _ in TransferReply(body: Data("[{\"path\":\"/a\",\"name\":\"a\",\"size\":1},{\"path\":\"/b\",\"name\":\"b\",\"size\":1}]".utf8)) }
        defer { two.stop() }
        do { _ = try await FileTransferRelay.uploadLocal(file, name: "a", to: two.endpoint("t")); XCTFail("two files accepted") }
        catch { XCTAssertTrue(error.localizedDescription.contains("路径无效")) }
        let after = Set(((try? FileManager.default.contentsOfDirectory(atPath: FileManager.default.temporaryDirectory.path)) ?? []).filter { $0.hasPrefix("loom-upload-") && !$0.hasPrefix("loom-upload-src-") })
        XCTAssertEqual(after.subtracting(before), [], "staging removed")
    }

    func testAgentDownloadLimitsAndNames() {
        XCTAssertNil(BrowserAgentDownload.overLimit(expected: -1, received: 0))
        XCTAssertNil(BrowserAgentDownload.overLimit(expected: BrowserAgentDownload.maxFileBytes, received: BrowserAgentDownload.maxFileBytes))
        XCTAssertEqual(BrowserAgentDownload.overLimit(expected: BrowserAgentDownload.maxFileBytes + 1, received: 0), "超过 200 MiB")
        XCTAssertEqual(BrowserAgentDownload.overLimit(expected: -1, received: BrowserAgentDownload.maxFileBytes + 1), "超过 200 MiB")
        XCTAssertEqual(BrowserAgentDownload.fileName("../../etc/报告.pdf"), "报告.pdf")
        XCTAssertEqual(BrowserAgentDownload.fileName("a\u{0}b\nc.txt"), "abc.txt")
        XCTAssertEqual(BrowserAgentDownload.fileName(".."), "file")
    }

    // FT3-02 「下载到 Mac」: the bytes of /api/download under a free name in
    // the folder; a taken name is never overwritten; a failure leaves nothing.
    func testMacDownloadSavesUnderAFreeNameAndNeverOverwrites() async throws {
        let bytes = Data([0, 1, 2, 0xE4, 0xB8, 0xAD])
        let source = try TransferFixture { path, headers, _ in
            XCTAssertEqual(headers["authorization"], "Bearer window-token")
            let query = URLComponents(string: "http://localhost" + path)?.queryItems
            XCTAssertEqual(query?.first { $0.name == "path" }?.value, "/w/out/报告 [1]*.csv")
            XCTAssertEqual(query?.first { $0.name == "terminal" }?.value, "t1")
            return TransferReply(body: bytes)
        }
        defer { source.stop() }
        let dir = FileManager.default.temporaryDirectory.appendingPathComponent("argo-dl-" + UUID().uuidString)
        try FileManager.default.createDirectory(at: dir, withIntermediateDirectories: false)
        defer { try? FileManager.default.removeItem(at: dir) }
        try Data("old".utf8).write(to: dir.appendingPathComponent("报告 [1]*.csv"))
        let file = RemoteTransferFile(ws: "w", path: "/w/out/报告 [1]*.csv", terminal: "t1")
        let saved = try await MacFileDownload.save(file, from: source.endpoint("window-token"), into: dir) { _ in }
        XCTAssertEqual(saved.lastPathComponent, "报告 [1]* 2.csv")
        XCTAssertEqual(try Data(contentsOf: saved), bytes)
        XCTAssertEqual(try Data(contentsOf: dir.appendingPathComponent("报告 [1]*.csv")), Data("old".utf8))
        XCTAssertEqual(try FileManager.default.contentsOfDirectory(atPath: dir.path).sorted(), ["报告 [1]* 2.csv", "报告 [1]*.csv"])
    }

    func testMacDownloadFailureLeavesNoPartialFile() async throws {
        // A refusal, and a body that stops halfway (bytes already written).
        let refused = try TransferFixture { _, _, _ in TransferReply(status: 413, body: Data("{\"error\":\"文件超过 200 MiB\"}".utf8)) }
        defer { refused.stop() }
        let cut = try TransferFixture { _, _, _ in TransferReply(body: Data(repeating: 7, count: 64 << 10), length: 1 << 20) }
        defer { cut.stop() }
        let dir = FileManager.default.temporaryDirectory.appendingPathComponent("argo-dl-" + UUID().uuidString)
        try FileManager.default.createDirectory(at: dir, withIntermediateDirectories: false)
        defer { try? FileManager.default.removeItem(at: dir) }
        do {
            _ = try await MacFileDownload.save(RemoteTransferFile(ws: "w", path: "/w/big.log"), from: refused.endpoint("t"), into: dir) { _ in }
            XCTFail("413 saved")
        } catch { XCTAssertTrue(error.localizedDescription.contains("200 MiB")) }
        do {
            _ = try await MacFileDownload.save(RemoteTransferFile(ws: "w", path: "/w/half.log"), from: cut.endpoint("t"), into: dir) { _ in }
            XCTFail("a cut body saved")
        } catch {}
        XCTAssertEqual(try FileManager.default.contentsOfDirectory(atPath: dir.path), [])
    }

    // BG75-01: the file is quarantined while it still has its hidden partial
    // name, so it is never visible in 下载 without com.apple.quarantine; a
    // failed mark leaves nothing (fail closed).
    func testMacDownloadQuarantinesBeforeTheNameIsVisible() async throws {
        let source = try TransferFixture { _, _, _ in TransferReply(body: Data("#!/bin/sh\necho hi\n".utf8)) }
        defer { source.stop() }
        let dir = FileManager.default.temporaryDirectory.appendingPathComponent("argo-dl-" + UUID().uuidString)
        try FileManager.default.createDirectory(at: dir, withIntermediateDirectories: false)
        defer { try? FileManager.default.removeItem(at: dir) }
        var marked: [String] = []
        let saved = try await MacFileDownload.save(RemoteTransferFile(ws: "w", path: "/w/修复.command"), from: source.endpoint("t"), into: dir) { url in
            XCTAssertEqual(try FileManager.default.contentsOfDirectory(atPath: dir.path), [url.lastPathComponent], "nothing else is visible yet")
            marked.append(url.lastPathComponent)
        }
        XCTAssertEqual(marked.count, 1)
        XCTAssertTrue(marked[0].hasPrefix(".argo-"), "the hidden partial file is marked")
        XCTAssertEqual(saved.lastPathComponent, "修复.command")

        struct Refused: Error {}
        do {
            _ = try await MacFileDownload.save(RemoteTransferFile(ws: "w", path: "/w/b.sh"), from: source.endpoint("t"), into: dir) { _ in throw Refused() }
            XCTFail("saved without the quarantine attribute")
        } catch is Refused {}
        XCTAssertEqual(try FileManager.default.contentsOfDirectory(atPath: dir.path), ["修复.command"], "the unmarked file was removed")
    }

    // BG109-01: the one way both Mac saves publish a partial file: marked
    // first, then moved to a free name, or onto the file the user chose to
    // replace in the save panel; a failed mark keeps nothing.
    func testKeepMarksThenPublishesThePartialFile() throws {
        let dir = FileManager.default.temporaryDirectory.appendingPathComponent("argo-dl-" + UUID().uuidString)
        try FileManager.default.createDirectory(at: dir, withIntermediateDirectories: false)
        defer { try? FileManager.default.removeItem(at: dir) }
        let old = dir.appendingPathComponent("报告 [1].pdf")
        try Data("old".utf8).write(to: old)
        func partial(_ text: String) throws -> URL {
            let url = MacFileDownload.partialFile(in: dir)
            XCTAssertTrue(url.lastPathComponent.hasPrefix(".argo-") && url.pathExtension == "download", "hidden and not runnable")
            try Data(text.utf8).write(to: url)
            return url
        }
        var marked: [String] = []
        let mark: (URL) throws -> Void = { marked.append($0.lastPathComponent) }
        let p1 = try partial("new")
        let kept = try MacFileDownload.keep(p1, as: "报告 [1].pdf", in: dir, quarantine: mark)
        XCTAssertEqual(kept.lastPathComponent, "报告 [1] 2.pdf")
        XCTAssertEqual(marked, [p1.lastPathComponent], "marked under the hidden name")
        XCTAssertEqual(try Data(contentsOf: old), Data("old".utf8))

        let p2 = try partial("chosen")
        XCTAssertEqual(try MacFileDownload.keep(p2, as: "报告 [1].pdf", in: dir, replacing: true, quarantine: mark), old)
        XCTAssertEqual(try Data(contentsOf: old), Data("chosen".utf8), "the save panel's replace is kept")

        struct Refused: Error {}
        let p3 = try partial("unmarked")
        XCTAssertThrowsError(try MacFileDownload.keep(p3, as: "x.command", in: dir) { _ in throw Refused() })
        XCTAssertEqual(try FileManager.default.contentsOfDirectory(atPath: dir.path).sorted(), ["报告 [1] 2.pdf", "报告 [1].pdf"])
    }

    // FT131-03: a directory comes from /api/download/dir with the confirmed
    // numbers, is saved as 「<name>.zip」 under a free name, and reports the
    // entries loomd skipped.
    func testMacDirectoryDownloadSavesTheZipAndTheSkippedCount() async throws {
        let empty = Data([0x50, 0x4B, 0x05, 0x06] + [UInt8](repeating: 0, count: 18)) // a complete empty zip
        let source = try TransferFixture { path, _, _ in
            let url = URLComponents(string: "http://localhost" + path)
            XCTAssertEqual(url?.path, "/api/download/dir")
            let query = Dictionary(uniqueKeysWithValues: (url?.queryItems ?? []).map { ($0.name, $0.value ?? "") })
            XCTAssertEqual(query, ["ws": "w", "path": "/tmp/perf 1106", "terminal": "t1", "files": "2400", "bytes": "314572800"])
            return TransferReply(headers: ["Content-Type": "application/zip", "X-Loom-Skipped": "3"], body: empty)
        }
        defer { source.stop() }
        let dir = FileManager.default.temporaryDirectory.appendingPathComponent("argo-dl-" + UUID().uuidString)
        try FileManager.default.createDirectory(at: dir, withIntermediateDirectories: false)
        defer { try? FileManager.default.removeItem(at: dir) }
        try Data("old".utf8).write(to: dir.appendingPathComponent("perf 1106.zip"))
        var marked = 0
        let saved = try await MacFileDownload.saveDirectory(RemoteTransferFile(ws: "w", path: "/tmp/perf 1106", terminal: "t1"),
                                                            limits: RemoteDirectoryLimits(files: 2400, bytes: 300 << 20),
                                                            from: source.endpoint("t"), into: dir) { _ in marked += 1 }
        XCTAssertEqual(saved.url.lastPathComponent, "perf 1106 2.zip")
        XCTAssertEqual(saved.skipped, 3)
        XCTAssertEqual(marked, 1, "quarantined like a file")
        XCTAssertEqual(try Data(contentsOf: saved.url), empty)
    }

    // A zip whose end record never arrived (the dev machine aborts the stream
    // when a file changes) and a refusal both leave nothing in 下载.
    func testMacDirectoryDownloadKeepsNothingIncomplete() async throws {
        let cut = try TransferFixture { _, _, _ in TransferReply(body: Data([0x50, 0x4B, 0x03, 0x04] + [UInt8](repeating: 1, count: 60))) }
        defer { cut.stop() }
        let grew = try TransferFixture { _, _, _ in TransferReply(status: 409, body: Data("{\"error\":\"目录比确认时大：现在 5 个文件、2.0 KB，请重新确认\"}".utf8)) }
        defer { grew.stop() }
        let dir = FileManager.default.temporaryDirectory.appendingPathComponent("argo-dl-" + UUID().uuidString)
        try FileManager.default.createDirectory(at: dir, withIntermediateDirectories: false)
        defer { try? FileManager.default.removeItem(at: dir) }
        let file = RemoteTransferFile(ws: "w", path: "/w/out")
        do {
            _ = try await MacFileDownload.saveDirectory(file, limits: RemoteDirectoryLimits(files: 1, bytes: 1), from: cut.endpoint("t"), into: dir) { _ in }
            XCTFail("an incomplete zip saved")
        } catch { XCTAssertTrue(error.localizedDescription.contains("不完整"), error.localizedDescription) }
        do {
            _ = try await MacFileDownload.saveDirectory(file, limits: RemoteDirectoryLimits(files: 1, bytes: 1), from: grew.endpoint("t"), into: dir) { _ in }
            XCTFail("409 saved")
        } catch { XCTAssertTrue(error.localizedDescription.contains("重新确认"), error.localizedDescription) }
        XCTAssertEqual(try FileManager.default.contentsOfDirectory(atPath: dir.path), [])
    }

    func testMacDirectoryPromptShowsTheNumbers() {
        let doc = MacFileDownload.directoryPrompt(for: "perf-1106", host: "dev-1", limits: RemoteDirectoryLimits(files: 13, bytes: 3 << 20))
        XCTAssertEqual(doc.title, "保存文件夹「perf-1106」到「下载」？")
        XCTAssertEqual(doc.message, "来自远程 dev-1，打包成「perf-1106.zip」：13 个文件，共 3.0 MB。")
        XCTAssertTrue(doc.reveal)
        let app = MacFileDownload.directoryPrompt(for: "Tool.app", host: "dev-1", limits: RemoteDirectoryLimits(files: 1, bytes: 10))
        XCTAssertFalse(app.reveal, "Tool.app.zip is not selected in Finder")
        XCTAssertEqual(MacFileDownload.archiveName("/w/.cache"), "_.cache.zip")
        XCTAssertFalse(RemoteDirectoryLimits(files: -1, bytes: 0).valid)
    }

    // BG75-01: what opens on a double-click without an editor is confirmed on
    // the Mac and not selected in Finder.
    func testMacDownloadKindsAndPrompts() {
        for name in ["修复.command", "x.APP", "a.pkg", "s.sh", "t.tool", "x.app.zip", "y.pkg.tar.gz", "d.dmg", "w.workflow", "s.scpt", "j.jar", "a.command. ", "invoice\u{202E}txt.command"] {
            XCTAssertEqual(MacFileDownload.kind(of: name), .executable, name)
        }
        for name in ["report.csv", "a.zip", "x.tar.gz", "app.log", "Makefile", "commands.txt"] {
            XCTAssertEqual(MacFileDownload.kind(of: name), .document, name)
        }
        let exec = MacFileDownload.prompt(for: "x.command", host: "dev-1")
        XCTAssertFalse(exec.reveal)
        XCTAssertTrue(exec.message.contains("可执行") && exec.message.contains("dev-1"))
        let doc = MacFileDownload.prompt(for: "r.csv", host: "dev-1")
        XCTAssertTrue(doc.reveal)
        XCTAssertTrue(doc.title.contains("r.csv"))
    }

    // BG75-02: a dotfile would be hidden in Finder; a bidi or control
    // character would disguise the name. Both are made visible.
    func testMacDownloadNamesStayVisible() {
        XCTAssertEqual(MacFileDownload.fileName("/w/.env"), "_.env")
        XCTAssertEqual(MacFileDownload.fileName("/w/..zshrc"), "_..zshrc")
        XCTAssertEqual(MacFileDownload.fileName("/w/a\u{202E}b.txt"), "a_b.txt")
        XCTAssertEqual(MacFileDownload.fileName("/w/\u{07}x"), "_x")
    }

#if os(macOS)
    // The real attribute, read back the way Gatekeeper sees it.
    func testMacQuarantineSetsTheAttribute() throws {
        let file = FileManager.default.temporaryDirectory.appendingPathComponent("argo-q-" + UUID().uuidString)
        try Data("x".utf8).write(to: file)
        defer { try? FileManager.default.removeItem(at: file) }
        try MacQuarantine.mark(file)
        let props = try file.resourceValues(forKeys: [.quarantinePropertiesKey]).quarantineProperties
        XCTAssertEqual(props?["LSQuarantineAgentName"] as? String, "Argo")
    }
#endif

    func testMacDownloadNames() {
        XCTAssertEqual(MacFileDownload.fileName("/a/b/x.log.1"), "x.log.1")
        XCTAssertNil(MacFileDownload.fileName("/"))
        XCTAssertNil(MacFileDownload.fileName("/a/.."))
        let dir = URL(fileURLWithPath: "/d")
        let taken: Set<String> = ["/d/a.tar.gz", "/d/a.tar 2.gz", "/d/Makefile"]
        XCTAssertEqual(MacFileDownload.freeName("a.tar.gz", in: dir) { taken.contains($0.path) }.lastPathComponent, "a.tar 3.gz")
        XCTAssertEqual(MacFileDownload.freeName("Makefile", in: dir) { taken.contains($0.path) }.lastPathComponent, "Makefile 2")
        XCTAssertEqual(MacFileDownload.freeName("new.csv", in: dir) { taken.contains($0.path) }.lastPathComponent, "new.csv")
    }

    // A fixture stopped while it was still answering used to leave its accept
    // thread running: when the answer was done the thread went back to
    // accept(fd) on a descriptor number that now belonged to the next fixture's
    // listener, took that fixture's next connection and closed it unanswered,
    // which URLSession reports as NSURLErrorBadServerResponse (-1011). Which
    // test lost a connection depended on how long the ones before it had run.
    func testAStoppedFixtureNeverTakesTheNextOnesConnections() throws {
        let slow = try TransferFixture { _, _, _ in TransferReply(body: Data("slow".utf8), delay: 0.4) }
        let answered = DispatchSemaphore(value: 0)
        DispatchQueue.global().async { _ = TransferFixture.get(port: slow.port); answered.signal() }
        while slow.requests == 0 { Thread.sleep(forTimeInterval: 0.005) }
        slow.stop() // while the handler's delay is still running
        _ = answered.wait(timeout: .now() + 5)
        let live = try TransferFixture { _, _, _ in TransferReply(body: Data("live".utf8)) }
        defer { live.stop() }
        // A stale thread, if there is one, is back in accept() by now.
        Thread.sleep(forTimeInterval: 0.6)
        for round in 1...8 {
            XCTAssertEqual(TransferFixture.get(port: live.port), "live", "request \(round) of the live fixture was lost")
        }
        XCTAssertEqual(live.requests, 8)
    }

    func testMultiMiBTransferUploadLocalAndDownloadPreserveExactBytes() async throws {
        let size = (2 << 20) + (512 << 10) // 2.5 MiB: crosses 1 MiB buffer boundaries multiple times
        var payload = Data(count: size)
        payload.withUnsafeMutableBytes { raw in
            let bytes = raw.bindMemory(to: UInt8.self)
            for i in 0..<size { bytes[i] = UInt8((i &* 31 &+ 7) & 0xFF) }
        }

        // 1. Multi-MiB transfer (direct multipart download -> upload, no double disk copy)
        let source = try TransferFixture { _, _, _ in TransferReply(body: payload) }
        defer { source.stop() }
        var uploadedBody = Data()
        var uploadBoundary = ""
        let target = try TransferFixture { path, headers, body in
            XCTAssertEqual(path, "/api/upload?transfer=1")
            if let ct = headers["content-type"], let range = ct.range(of: "boundary=") {
                uploadBoundary = String(ct[range.upperBound...])
            }
            uploadedBody = body
            return TransferReply(body: Data("[{\"path\":\"/target/big.bin\",\"name\":\"big.bin\",\"size\":\(size)}]".utf8))
        }
        defer { target.stop() }

        final class ProgressRecorder: @unchecked Sendable {
            private let lock = NSLock()
            private var maxBytes: Int64 = 0
            private var lastTotal: Int64 = 0

            func record(_ p: FileTransferProgress) {
                guard p.phase == "download" else { return }
                lock.lock()
                maxBytes = max(maxBytes, p.bytes)
                lastTotal = p.total
                lock.unlock()
            }

            func snapshot() -> (bytes: Int64, total: Int64) {
                lock.lock()
                defer { lock.unlock() }
                return (maxBytes, lastTotal)
            }
        }
        let recorder = ProgressRecorder()
        let before = stagingDirectories()
        let transferred = try await FileTransferRelay.transfer(
            [RemoteTransferFile(ws: "w1", path: "/w/big.bin")],
            from: source.endpoint("src-tok"),
            to: target.endpoint("dst-tok"),
            stagingRoot: stagingRoot
        ) { p in
            recorder.record(p)
        }
        let recorded = recorder.snapshot()
        XCTAssertEqual(transferred, [TransferredFile(path: "/target/big.bin", name: "big.bin", size: Int64(size))])
        XCTAssertEqual(recorded.bytes, Int64(size), "download progress counts HTTP payload bytes only")
        XCTAssertEqual(recorded.total, Int64(size))
        let expectedEnvelope = FileTransferRelay.multipartEnvelope(name: "big.bin", boundary: uploadBoundary)
        XCTAssertEqual(uploadedBody, expectedEnvelope.header + payload + expectedEnvelope.trailer)
        XCTAssertEqual(stagingDirectories(), before)

        // 2. Multi-MiB uploadLocal via makeMultipartAsync
        let srcDir = stagingRoot.appendingPathComponent("local-src-" + UUID().uuidString, isDirectory: true)
        try FileManager.default.createDirectory(at: srcDir, withIntermediateDirectories: false)
        let localFile = srcDir.appendingPathComponent("big.bin")
        try payload.write(to: localFile)
        var localUploadedBody = Data()
        var localBoundary = ""
        let uploadServer = try TransferFixture { _, headers, body in
            if let ct = headers["content-type"], let range = ct.range(of: "boundary=") {
                localBoundary = String(ct[range.upperBound...])
            }
            localUploadedBody = body
            return TransferReply(body: Data("[{\"path\":\"/up/big.bin\",\"name\":\"big.bin\",\"size\":\(size)}]".utf8))
        }
        defer { uploadServer.stop() }
        let uploaded = try await FileTransferRelay.uploadLocal(localFile, name: "big.bin", to: uploadServer.endpoint("tok"), stagingRoot: stagingRoot)
        XCTAssertEqual(uploaded, TransferredFile(path: "/up/big.bin", name: "big.bin", size: Int64(size)))
        let localEnvelope = FileTransferRelay.multipartEnvelope(name: "big.bin", boundary: localBoundary)
        XCTAssertEqual(localUploadedBody, localEnvelope.header + payload + localEnvelope.trailer)

        // 3. Multi-MiB download
        let destFile = srcDir.appendingPathComponent("downloaded.bin")
        let dlSize = try await FileTransferRelay.download(RemoteTransferFile(ws: "w1", path: "/w/big.bin"), from: source.endpoint("src-tok"), to: destFile)
        XCTAssertEqual(dlSize, Int64(size))
        XCTAssertEqual(try Data(contentsOf: destFile), payload)
    }

    func testZeroByteTransferWritesValidMultipartEnvelope() async throws {
        let source = try TransferFixture { _, _, _ in TransferReply(body: Data()) }
        defer { source.stop() }
        var receivedBody = Data()
        var receivedBoundary = ""
        let target = try TransferFixture { _, headers, body in
            if let ct = headers["content-type"], let range = ct.range(of: "boundary=") {
                receivedBoundary = String(ct[range.upperBound...])
            }
            receivedBody = body
            return TransferReply(body: Data("[{\"path\":\"/target/empty.txt\",\"name\":\"empty.txt\",\"size\":0}]".utf8))
        }
        defer { target.stop() }

        let before = stagingDirectories()
        let result = try await FileTransferRelay.transfer(
            [RemoteTransferFile(ws: "w1", path: "/w/empty.txt")],
            from: source.endpoint("src-tok"),
            to: target.endpoint("dst-tok"),
            stagingRoot: stagingRoot
        )
        XCTAssertEqual(result, [TransferredFile(path: "/target/empty.txt", name: "empty.txt", size: 0)])
        let envelope = FileTransferRelay.multipartEnvelope(name: "empty.txt", boundary: receivedBoundary)
        XCTAssertEqual(receivedBody, envelope.header + envelope.trailer)
        XCTAssertEqual(stagingDirectories(), before)
    }

    func testMakeMultipartAsyncHonorsCancellation() async throws {
        let dir = stagingRoot.appendingPathComponent("cancel-multipart-" + UUID().uuidString, isDirectory: true)
        try FileManager.default.createDirectory(at: dir, withIntermediateDirectories: false)
        let input = dir.appendingPathComponent("input.bin")
        let output = dir.appendingPathComponent("output.bin")
        let payload = Data(repeating: 0xAB, count: (2 << 20) + (512 << 10))
        try payload.write(to: input)

        // Pre-cancelled task throws CancellationError before dispatching copy work.
        let preCancelled = Task {
            try? await Task.sleep(nanoseconds: 50_000_000)
            try await FileTransferRelay.makeMultipartAsync(file: input, name: "input.bin", boundary: "loom-cancel", to: output)
        }
        preCancelled.cancel()
        do {
            try await preCancelled.value
            XCTFail("pre-cancelled makeMultipartAsync succeeded")
        } catch is CancellationError {}
        XCTAssertFalse(FileManager.default.fileExists(atPath: output.path))

        // Mid-copy cancellation stops after the first 1 MiB read iteration and closes fds cleanly.
        var checks = 0
        XCTAssertThrowsError(try FileTransferRelay.makeMultipart(file: input, name: "input.bin", boundary: "loom-cancel", to: output) {
            checks += 1
            return checks >= 2
        }) { error in
            XCTAssertTrue(error is CancellationError, "unexpected error: \(error)")
        }
        let partialSize = (try? FileManager.default.attributesOfItem(atPath: output.path)[.size] as? NSNumber)?.intValue ?? 0
        XCTAssertLessThan(partialSize, payload.count, "copy stopped before reading full payload")
        try FileManager.default.removeItem(at: dir)
    }

    private func relay(_ source: TransferFixture, _ target: TransferFixture) async throws -> [TransferredFile] {
        try await FileTransferRelay.transfer([RemoteTransferFile(ws: "source-ws", path: "/workspace/file.bin")], from: source.endpoint("source-token"), to: target.endpoint("target-token"), stagingRoot: stagingRoot)
    }

    private func stagingDirectories() -> Set<String> {
        Set(((try? FileManager.default.contentsOfDirectory(atPath: stagingRoot.path)) ?? []).filter { $0.hasPrefix("loom-transfer-") })
    }
}

struct TransferReply {
    var status = 200
    var headers: [String: String] = [:]
    var body = Data()
    var length: Int64?
    var delay: TimeInterval = 0
}

/// A tiny loopback-only HTTP peer. No daemon, Agent CLI or external service
/// runs in these tests; ports are chosen by the OS and every fd is closed.
final class TransferFixture: @unchecked Sendable {
    let port: Int
    private let fd: Int32
    private let lock = NSLock()
    private var stopped = false
    private var count = 0
    private var clients: Set<Int32> = []
    // Signalled when the accept thread has closed the listener and gone: only
    // that thread closes `fd`, so a descriptor number is never given back to
    // the system while the thread can still call accept on it.
    private let finished = DispatchSemaphore(value: 0)
    private let handle: (String, [String: String], Data) -> TransferReply

    var requests: Int { lock.lock(); defer { lock.unlock() }; return count }

    init(handle: @escaping (String, [String: String], Data) -> TransferReply) throws {
        self.handle = handle
        #if canImport(Darwin)
        fd = socket(AF_INET, SOCK_STREAM, 0)
        #else
        fd = socket(AF_INET, Int32(SOCK_STREAM.rawValue), 0)
        #endif
        var addr = sockaddr_in()
        #if canImport(Darwin)
        addr.sin_len = UInt8(MemoryLayout<sockaddr_in>.size)
        #endif
        addr.sin_family = sa_family_t(AF_INET)
        addr.sin_addr.s_addr = inet_addr("127.0.0.1")
        let size = socklen_t(MemoryLayout<sockaddr_in>.size)
        let listener = fd
        let bound = withUnsafePointer(to: &addr) { $0.withMemoryRebound(to: sockaddr.self, capacity: 1) { sysBind(listener, $0, size) } }
        #if canImport(Darwin)
        let listening = Darwin.listen(fd, 8)
        #else
        let listening = Glibc.listen(fd, 8)
        #endif
        guard bound == 0, listening == 0 else { close(fd); throw LoomError.message("test listen failed") }
        var outSize = size
        _ = withUnsafeMutablePointer(to: &addr) { $0.withMemoryRebound(to: sockaddr.self, capacity: 1) { getsockname(listener, $0, &outSize) } }
        port = Int(UInt16(bigEndian: addr.sin_port))
        DispatchQueue.global().async { [self] in
            while true {
                let client = accept(fd, nil, nil)
                if client < 0 {
                    if errno == EINTR || errno == ECONNABORTED { continue }
                    break
                }
                lock.lock()
                if stopped { lock.unlock(); close(client); break }
                clients.insert(client)
                lock.unlock()
                serve(client)
                lock.lock()
                clients.remove(client)
                lock.unlock()
                close(client)
            }
            close(fd)
            finished.signal()
        }
    }

    func endpoint(_ token: String) throws -> FileTransferEndpoint { try FileTransferEndpoint(port: port, token: token) }

    /// Ends every connection and returns once nothing of this fixture runs any
    /// more, its listener closed.
    func stop() {
        lock.lock()
        guard !stopped else { lock.unlock(); return }
        stopped = true
        for client in clients { _ = shutdown(client, Int32(SHUT_RDWR)) }
        lock.unlock()
        // Wake the thread out of accept() with a connection of its own; it sees
        // `stopped`, closes it and the listener, and ends.
        _ = TransferFixture.get(port: port)
        finished.wait()
    }

    /// Waits out a reply's delay, cut short by stop().
    private func pause(_ seconds: TimeInterval) {
        let end = Date().addingTimeInterval(seconds)
        while Date() < end {
            lock.lock(); let done = stopped; lock.unlock()
            if done { return }
            Thread.sleep(forTimeInterval: min(0.01, end.timeIntervalSinceNow))
        }
    }

    private func serve(_ client: Int32) {
        var all = Data()
        let separator = Data("\r\n\r\n".utf8)
        func readMore() -> Bool {
            var bytes = [UInt8](repeating: 0, count: 8192)
            let n = recv(client, &bytes, bytes.count, 0)
            if n <= 0 { return false }
            all.append(contentsOf: bytes.prefix(n))
            return true
        }
        while all.range(of: separator) == nil {
            guard all.count < 64 * 1024, readMore() else { return }
        }
        guard let end = all.range(of: separator) else { return }
        let lines = String(decoding: all[..<end.lowerBound], as: UTF8.self).components(separatedBy: "\r\n")
        var headers: [String: String] = [:]
        for line in lines.dropFirst() {
            if let colon = line.firstIndex(of: ":") { headers[line[..<colon].lowercased()] = line[line.index(after: colon)...].trimmingCharacters(in: .whitespaces) }
        }
        // Ignore unsolicited loopback port-scanner probes so they do not
        // increment `count` or invoke test handlers.
        if headers["user-agent"]?.lowercased().contains("persona-ports") == true {
            sendAll(Data("HTTP/1.1 404 Not Found\r\nContent-Length: 0\r\nConnection: close\r\n\r\n".utf8), client)
            return
        }
        let length = Int(headers["content-length"] ?? "0") ?? 0
        guard length >= 0, length < 16 << 20 else { return }
        all.reserveCapacity(end.upperBound + length)
        while all.count - end.upperBound < length { guard readMore() else { return } }
        let body = Data(all[end.upperBound..<(end.upperBound + length)])
        let path = lines[0].split(separator: " ").dropFirst().first.map(String.init) ?? ""
        lock.lock(); count += 1; lock.unlock()
        let reply = handle(path, headers, body)
        var response = "HTTP/1.1 \(reply.status) Response\r\nContent-Length: \(reply.length ?? Int64(reply.body.count))\r\nConnection: close\r\n"
        for (k, v) in reply.headers { response += "\(k): \(v)\r\n" }
        sendAll(Data((response + "\r\n").utf8), client)
        if reply.delay > 0 { pause(reply.delay) }
        sendAll(reply.body, client)
    }

    private func sendAll(_ data: Data, _ client: Int32) {
        #if canImport(Darwin)
        var one: Int32 = 1
        setsockopt(client, SOL_SOCKET, SO_NOSIGPIPE, &one, socklen_t(MemoryLayout<Int32>.size))
        let flags: Int32 = 0
        #else
        let flags = Int32(MSG_NOSIGNAL)
        #endif
        data.withUnsafeBytes { bytes in
            var offset = 0
            while offset < bytes.count {
                let n = send(client, bytes.baseAddress!.advanced(by: offset), bytes.count - offset, flags)
                if n <= 0 { return }
                offset += n
            }
        }
    }
}

extension TransferFixture {
    /// One request over a plain socket: the body of the answer, nil when the
    /// connection ended without one.
    static func get(port: Int) -> String? {
        #if canImport(Darwin)
        let fd = socket(AF_INET, SOCK_STREAM, 0)
        #else
        let fd = socket(AF_INET, Int32(SOCK_STREAM.rawValue), 0)
        #endif
        guard fd >= 0 else { return nil }
        defer { close(fd) }
        var timeout = timeval(tv_sec: 5, tv_usec: 0)
        setsockopt(fd, SOL_SOCKET, SO_RCVTIMEO, &timeout, socklen_t(MemoryLayout<timeval>.size))
        var addr = sockaddr_in()
        #if canImport(Darwin)
        addr.sin_len = UInt8(MemoryLayout<sockaddr_in>.size)
        #endif
        addr.sin_family = sa_family_t(AF_INET)
        addr.sin_port = UInt16(port).bigEndian
        addr.sin_addr.s_addr = inet_addr("127.0.0.1")
        let linked = withUnsafePointer(to: &addr) { $0.withMemoryRebound(to: sockaddr.self, capacity: 1) { connect(fd, $0, socklen_t(MemoryLayout<sockaddr_in>.size)) } }
        guard linked == 0 else { return nil }
        let request = Data("GET /x HTTP/1.1\r\nHost: localhost\r\nConnection: close\r\n\r\n".utf8)
        let sent = request.withUnsafeBytes { send(fd, $0.baseAddress, $0.count, 0) }
        guard sent == request.count else { return nil }
        var all = Data()
        var bytes = [UInt8](repeating: 0, count: 4096)
        while true {
            let n = recv(fd, &bytes, bytes.count, 0)
            if n <= 0 { break }
            all.append(contentsOf: bytes.prefix(n))
        }
        guard let end = all.range(of: Data("\r\n\r\n".utf8)) else { return nil }
        return String(decoding: all[end.upperBound...], as: UTF8.self)
    }
}
