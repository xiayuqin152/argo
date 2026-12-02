import Foundation
@testable import LoomKit
import XCTest

final class DiagBundleTests: XCTestCase {
    private struct Fixture: Decodable {
        struct Case: Decodable { let name, `in`, out: String }
        let home: String?
        let cases: [Case]
    }

    /// redact.json is internal/redact's table (shared with feat/notify-ctrl);
    /// diag-redact.json adds the home rule and the ASCII word boundaries.
    /// loomd reads the same files (internal/redact TestText, internal/diag TestMaskerSharedFixture).
    func testMaskerSharedFixtures() throws {
        for name in ["redact.json", "diag-redact.json"] {
            let fixture = try JSONDecoder().decode(Fixture.self, from: try self.fixture(name))
            let masker = DiagMasker(homes: fixture.home.map { [$0] } ?? [])
            XCTAssertFalse(fixture.cases.isEmpty, name)
            for c in fixture.cases {
                XCTAssertEqual(masker.text(c.in), c.out, "\(name): \(c.name)")
            }
        }
    }

    func testMaskerSymlinkedHome() throws {
        let base = FileManager.default.temporaryDirectory.appendingPathComponent(UUID().uuidString)
        defer { try? FileManager.default.removeItem(at: base) }
        let real = base.appendingPathComponent("srv/data/home/u")
        try FileManager.default.createDirectory(at: real, withIntermediateDirectories: true)
        let link = base.appendingPathComponent("u")
        try FileManager.default.createSymbolicLink(at: link, withDestinationURL: real)
        let realPath = real.resolvingSymlinksInPath().path
        XCTAssertEqual(DiagMasker(homes: [link.path]).text("\(link.path)/a \(realPath)/b"), "~/a ~/b")
    }

    /// A home with mktemp's random suffix (mixed case and digits) becomes "~"
    /// before the credential rules judge the whole path as one key, as
    /// internal/diag TestMaskerRandomHomePath; credentials on the same lines
    /// and an unrelated random path are still masked.
    func testMaskerRandomHomePath() {
        let home = "/tmp/loom-diagb-n7W8lQ/home"
        let masker = DiagMasker(homes: [home])
        let input = "  opened \(home)/proj\n"
            + "probe cookie: session=Zx9Qw8Er7Ty6Ui5Op4As3Df2Gh1Jk0Lm\n"
            + "Authorization: Bearer AbCdEf0123456789AbCdEf0123456789\n"
        XCTAssertEqual(masker.text(input), "  opened ~/proj\nprobe cookie: ***\nAuthorization: Bearer ***\n")
        XCTAssertEqual(masker.text("  opened /tmp/loom-diagb-R4nd0mSuffix/home/proj\n"), "  opened /tmp/***/home/proj\n")
    }

    func testMaskerEdgeCasesAndLargeInput() {
        // Trailing "pass: " at EOF must not crash out-of-bounds in valueSpan.
        XCTAssertEqual(DiagMasker.credentials("pass: "), "pass: ")
        XCTAssertEqual(DiagMasker.credentials("pass:"), "pass:")
        // CamelCase "accessKey" must still match "Key" (not skipped by "sK").
        XCTAssertEqual(DiagMasker.credentials("accessKey=AKxyz12"), "accessKey=***")
        // Query param ?t= / &T= masks while ordinary "t" words stay intact (whitespace-separated since '&' does not end valueSpan).
        XCTAssertEqual(DiagMasker.credentials("https://example.com/?t=abc123 https://example.com/a?x=1&T=xyz987 text=hello"),
                       "https://example.com/?t=*** https://example.com/a?x=1&T=*** text=hello")
        XCTAssertEqual(DiagMasker.credentials("https://example.com/?t=abc123&T=xyz987&text=hello"),
                       "https://example.com/?t=***")
        // Structural rule order + github_pat_ prefilter (contains no "gh").
        XCTAssertEqual(DiagMasker.credentials("xoxb-123-sk-abcdefghijklmnop"), "xoxb-123-***")
        XCTAssertEqual(DiagMasker.credentials("github_pat_1234567890abcdefghij12345"), "***")
        // Unicode Kelvin sign after keyword must not fold into ASCII lookahead.
        XCTAssertEqual(DiagMasker.credentials("token\u{212A} = s3cr3tVal"), "token\u{212A} = ***")
        XCTAssertEqual(DiagMasker.credentials("token\u{212A}=s3cr3tVal"), "token***")
        // Multi-byte CJK / emoji around OTP codes.
        XCTAssertEqual(DiagMasker.credentials("🔐 你的验证码是：839201，请勿泄露；verification code: AB-9021"),
                       "🔐 你的验证码是：***，请勿泄露；verification code: ***")
        // 512 KiB plain log with lots of "t" characters + embedded secrets must complete quickly and accurately.
        let chunk = "2026-11-06T10:00:00Z [tunnel] heartbeat status ok transfer bytes total latency steady\n"
        let repeatCount = (512 * 1024) / chunk.utf8.count
        let big = String(repeating: chunk, count: repeatCount)
            + "Authorization: Bearer AbCdEf0123456789AbCdEf0123456789\n"
            + "https://host.example/cb?t=s3cr3t99\n"
        let masked = DiagMasker(homes: ["/Users/dev"]).text(big)
        XCTAssertTrue(masked.hasSuffix("Authorization: Bearer ***\nhttps://host.example/cb?t=***\n"))
        XCTAssertFalse(masked.contains("AbCdEf0123456789AbCdEf0123456789"))
        XCTAssertFalse(masked.contains("s3cr3t99"))
    }

    private func response(_ status: String, _ body: Data, length: Int? = nil) -> Data {
        Data("HTTP/1.1 \(status)\r\nContent-Type: application/zip\r\nContent-Length: \(length ?? body.count)\r\n\r\n".utf8) + body
    }

    func testDecode() throws {
        let zip = Data([0x50, 0x4b, 0x03, 0x04, 1, 2, 3])
        XCTAssertEqual(try DiagBundle.decode(response("200 OK", zip)), zip)
        let cases: [(Data, String)] = [
            (response("404 Not Found", Data("404 page not found".utf8)), "还没有诊断包接口"),
            (response("400 Bad Request", Data(#"{"error":"since 要在过去 168h0m0s 以内"}"#.utf8)), "since 要在过去"),
            (response("200 OK", zip, length: zip.count + 1), "长度不一致"),
            (response("200 OK", Data("<html>".utf8)), "不是 zip"),
            (Data("garbage".utf8), "格式不对"),
        ]
        for (data, want) in cases {
            XCTAssertThrowsError(try DiagBundle.decode(data)) { XCTAssertTrue($0.localizedDescription.contains(want), "\($0)") }
        }
    }

    func testPathSendsOneInstant() {
        let since = Date(timeIntervalSince1970: 1_793_928_000) // 2026-11-06T01:20:00Z
        XCTAssertEqual(DiagBundle.path(since: since), "/api/diag/bundle?since=2026-11-06T01:20:00Z")
    }

    func testFolderNameDropsWildcardsAndSeparatorsAndStaysUnique() {
        XCTAssertEqual(DiagBundle.folderName("SG*?[1]/../x", taken: []), "SG___1__.._x")
        XCTAssertEqual(DiagBundle.folderName("..", taken: []), "host")
        XCTAssertEqual(DiagBundle.folderName("BOE", taken: ["BOE", "BOE-2"]), "BOE-3")
    }

    private func fixture(_ name: String) throws -> Data {
        try Data(contentsOf: URL(fileURLWithPath: #filePath).deletingLastPathComponent().appendingPathComponent("Fixtures/" + name))
    }

    /// `unzip` (a real tool, not this code) lists and tests what we wrote.
    private func unzip(_ args: [String], _ zip: URL) throws -> String {
        let p = Process()
        p.executableURL = URL(fileURLWithPath: "/usr/bin/unzip")
        p.arguments = args + [zip.path]
        let out = Pipe()
        p.standardOutput = out
        p.standardError = out
        try p.run()
        let data = out.fileHandleForReading.readDataToEndOfFile()
        p.waitUntilExit()
        XCTAssertEqual(p.terminationStatus, 0, String(decoding: data, as: UTF8.self))
        return String(decoding: data, as: UTF8.self)
    }

    /// A zip from Go's archive/zip (diag.Zip; data descriptors, deflate) is
    /// merged under hosts/<name>/ next to stored entries, and unzip accepts it.
    func testMergeGoZip() throws {
        var zip = DiagZip(now: Date())
        zip.add("README.txt", Data("说明\n".utf8))
        try zip.merge(fixture("diag-host.zip"), prefix: "hosts/SG/")
        let url = FileManager.default.temporaryDirectory.appendingPathComponent(UUID().uuidString + ".zip")
        defer { try? FileManager.default.removeItem(at: url) }
        try zip.finish().write(to: url)
        XCTAssertTrue(try unzip(["-t"], url).contains("No errors detected"))
        let list = try unzip(["-Z1"], url).split(separator: "\n").map(String.init)
        XCTAssertEqual(list, ["README.txt", "hosts/SG/README.txt", "hosts/SG/loomd.log", "hosts/SG/perf/perf-20261106-015900.json"])
        XCTAssertEqual(try unzip(["-p"], url).components(separatedBy: "gateway: listening").count - 1, 200)
    }

    func testMergeRefusesUnsafeOrBrokenZips() throws {
        var traversal = DiagZip(now: Date())
        traversal.add("../evil", Data("x".utf8))
        var dup = DiagZip(now: Date())
        dup.add("a", Data()); dup.add("a", Data())
        let good = try fixture("diag-host.zip")
        for (name, data) in [("traversal", traversal.finish()), ("duplicate", dup.finish()), ("truncated", good.prefix(good.count - 30)), ("empty", Data())] {
            var zip = DiagZip(now: Date())
            XCTAssertThrowsError(try zip.merge(data, prefix: "hosts/x/"), name)
            XCTAssertEqual(zip.finish().count, 22, "\(name): nothing merged")
        }
    }

    /// One failing host does not lose the others; a write that fails half-way
    /// leaves nothing in 「下载」; the retry saves the bundle.
    func testSaveFailsCleanlyAndRetries() throws {
        let downloads = FileManager.default.temporaryDirectory.appendingPathComponent(UUID().uuidString)
        defer { try? FileManager.default.removeItem(at: downloads) }
        let now = Date(timeIntervalSince1970: 1_793_932_200)
        let since = now.addingTimeInterval(-1800)
        let pageErrors = FileManager.default.temporaryDirectory.appendingPathComponent(UUID().uuidString + ".jsonl")
        try Data(#"{"message":"TypeError at /Users/dev/x?token=abcdef123"}"#.utf8).write(to: pageErrors)
        defer { try? FileManager.default.removeItem(at: pageErrors) }
        let hosts = [
            DiagHostPart(name: "SG", result: .success(try fixture("diag-host.zip"))),
            DiagHostPart(name: "BOE", result: .failure(LoomError.message("网关 5 秒内未响应"))),
            DiagHostPart(name: "旧机器", result: .success(Data("<html>".utf8))),
        ]
        let log = [
            DiagShellLogLine(date: since.addingTimeInterval(-1), category: "tunnel", message: "before the window"),
            DiagShellLogLine(date: since.addingTimeInterval(60), category: "tunnel", message: "heartbeat lost Authorization: Bearer 0123456789abcdef"),
        ]
        let masker = DiagMasker(homes: ["/Users/dev"])
        let failing = DiagBundleWriter(masker: masker) { data, to in
            try data.prefix(100).write(to: to) // half the file is on disk when the write fails
            throw LoomError.message("磁盘已满")
        }
        XCTAssertThrowsError(try failing.save(hosts: hosts, shellLog: log, files: [("page-errors.jsonl", pageErrors)],
                                              shell: "Argo 1.0", since: since, now: now, downloads: downloads))
        XCTAssertEqual(try FileManager.default.contentsOfDirectory(atPath: downloads.path), [], "half-written bundle left in 下载")

        let writer = DiagBundleWriter(masker: masker)
        let saved = try writer.save(hosts: hosts, shellLog: log, files: [("page-errors.jsonl", pageErrors)],
                                    shell: "Argo 1.0", since: since, now: now, downloads: downloads)
        XCTAssertEqual(saved.lastPathComponent, DiagBundle.fileName(now: now))
        XCTAssertEqual(try FileManager.default.contentsOfDirectory(atPath: downloads.path), [saved.lastPathComponent])
        XCTAssertTrue(try unzip(["-t"], saved).contains("No errors detected"))
        let readme = try unzip(["-p"], saved.deletingLastPathComponent().appendingPathComponent(saved.lastPathComponent)) // whole archive text
        XCTAssertTrue(readme.contains("hosts/SG/") && readme.contains("BOE：未导出，网关 5 秒内未响应") && readme.contains("旧机器：诊断包无法读取")
                      && readme.contains("不会自动上传"), readme)
        XCTAssertTrue(readme.contains("[tunnel] heartbeat lost Authorization: Bearer ***") && !readme.contains("before the window"), readme)
        XCTAssertTrue(readme.contains(#"{"message":"TypeError at ~/x?token=***"}"#), readme)
        XCTAssertTrue(readme.contains("Argo 诊断包 · fixture-host"), "host part merged")
        // A second export in the same second gets its own name.
        let again = try writer.save(hosts: [], shellLog: [], files: [], shell: "Argo 1.0", since: since, now: now, downloads: downloads)
        XCTAssertEqual(again.lastPathComponent, DiagBundle.fileName(now: now).replacingOccurrences(of: ".zip", with: "-2.zip"))
    }

    // MARK: Entries (the AppKit target is pinned by its source on Linux)

    /// Palette: the page posts `diagBundle` only to a shell that lists the capability.
    func testPaletteEntryOpensTheExportSheet() throws {
        XCTAssertTrue(ShellCapability.all.contains("diag.bundle"))
        let window = try LoomSource.read("LoomWindow.swift")
        let palette = try LoomSource.slice(window, from: "case \"diagBundle\":", to: "case \"setTitle\":")
        XCTAssertTrue(palette.contains("DiagExportCenter.shared.request()"))
        let center = try LoomSource.read("DiagExport.swift")
        let request = try LoomSource.slice(center, from: "func request()", to: "func export(")
        XCTAssertTrue(request.contains("DoctorWindow.show()") && request.contains("sheet = true"))
    }

    /// 体检 window: the button opens the sheet; 「导出」 starts the export with the picked range.
    func testDoctorEntryExportsThePickedRange() throws {
        let view = try LoomSource.read("DoctorView.swift")
        XCTAssertTrue(view.contains("Button(\"导出诊断包…\") { diag.sheet = true }.disabled(diag.running)"))
        XCTAssertTrue(view.contains(".sheet(isPresented: $diag.sheet) { DiagExportSheet() }"))
        XCTAssertTrue(try LoomSource.slice(view, from: "Button(\"导出\") {", to: ".keyboardShortcut(.defaultAction)").contains("diag.export(range: range)"))
    }

    /// Confirm then run: the window and the host list are read when 「导出」 is
    /// pressed, not when the sheet opened; each host goes over its own gateway
    /// connection with that one instant.
    func testExportReadsTheClockAndHostsAtTheClick() throws {
        let center = try LoomSource.read("DiagExport.swift")
        let export = try LoomSource.slice(center, from: "func export(range: TimeInterval) {", to: "Task {")
        XCTAssertTrue(export.contains("let now = Date()") && export.contains("let since = now.addingTimeInterval(-range)"))
        XCTAssertTrue(export.contains("HostStore.shared.hosts.filter { $0.isPaired || $0.isLocal }"))
        XCTAssertFalse(export.contains("session(for:"), "exporting must not start a host session")
        let part = try LoomSource.slice(center, from: "private static func part(", to: "private static func shellLog(")
        XCTAssertTrue(part.contains("DiagBundle.path(since: since)") && part.contains("DoctorGateway.fetch(host: host, token: token, path: path"))
        XCTAssertTrue(center.contains("DiagMasker(homes: [NSHomeDirectory()])"))
    }
}
