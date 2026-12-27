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

    func testMergeRejectsNonRegularModesOversizeAndNormalizesExternalAttributes() throws {
        struct RawEntry {
            let name: String
            let method: UInt16
            let compressed: Data
            let uncompressedSize: UInt32
            let external: UInt32
        }

        func buildZip(_ entries: [RawEntry]) -> Data {
            var local = Data()
            var central = Data()
            func le16(_ d: inout Data, _ v: UInt16) { d.append(contentsOf: [UInt8(v & 0xff), UInt8(v >> 8)]) }
            func le32(_ d: inout Data, _ v: UInt32) { le16(&d, UInt16(v & 0xffff)); le16(&d, UInt16(v >> 16)) }
            for e in entries {
                let nameBytes = Data(e.name.utf8)
                let offset = UInt32(local.count)
                let crc = DiagZip.crc32(e.compressed)
                le32(&local, 0x0403_4b50)
                le16(&local, 20); le16(&local, 0x0800); le16(&local, e.method); le16(&local, 0); le16(&local, 0)
                le32(&local, crc); le32(&local, UInt32(e.compressed.count)); le32(&local, e.uncompressedSize)
                le16(&local, UInt16(nameBytes.count)); le16(&local, 0)
                local.append(nameBytes)
                local.append(e.compressed)

                le32(&central, 0x0201_4b50)
                le16(&central, 0x0314); le16(&central, 20); le16(&central, 0x0800); le16(&central, e.method); le16(&central, 0); le16(&central, 0)
                le32(&central, crc); le32(&central, UInt32(e.compressed.count)); le32(&central, e.uncompressedSize)
                le16(&central, UInt16(nameBytes.count)); le16(&central, 0); le16(&central, 0); le16(&central, 0); le16(&central, 0)
                le32(&central, e.external); le32(&central, offset)
                central.append(nameBytes)
            }
            var end = Data()
            le32(&end, 0x0605_4b50)
            le16(&end, 0); le16(&end, 0)
            le16(&end, UInt16(entries.count)); le16(&end, UInt16(entries.count))
            le32(&end, UInt32(central.count)); le32(&end, UInt32(local.count))
            le16(&end, 0)
            return local + central + end
        }

        func readCentralExternals(_ zip: Data) throws -> [String: UInt32] {
            let b = [UInt8](zip)
            func u16(_ i: Int) -> Int { Int(b[i]) | Int(b[i + 1]) << 8 }
            func u32(_ i: Int) -> UInt32 { UInt32(u16(i)) | (UInt32(u16(i + 2)) << 16) }
            let eocd = b.count - 22
            XCTAssertEqual(u32(eocd), 0x0605_4b50)
            let total = u16(eocd + 10)
            var at = Int(u32(eocd + 16))
            var out: [String: UInt32] = [:]
            for _ in 0..<total {
                XCTAssertEqual(u32(at), 0x0201_4b50)
                let nameLen = u16(at + 28), extraLen = u16(at + 30), commentLen = u16(at + 32)
                let ext = u32(at + 38)
                let name = String(decoding: b[(at + 46)..<(at + 46 + nameLen)], as: UTF8.self)
                out[name] = ext
                at += 46 + nameLen + extraLen + commentLen
            }
            return out
        }

        let okPayload = Data("hello".utf8)
        let validEntry = RawEntry(name: "ok.txt", method: 0, compressed: okPayload, uncompressedSize: UInt32(okPayload.count), external: 0o100644 << 16)

        // Atomic rejection cases (each preceded by a valid entry to prove zero partial writes).
        let badCases: [(String, [RawEntry])] = [
            ("symlink", [validEntry, RawEntry(name: "link", method: 0, compressed: Data("/etc/passwd".utf8), uncompressedSize: 11, external: 0o120777 << 16)]),
            ("fifo", [validEntry, RawEntry(name: "pipe", method: 0, compressed: Data(), uncompressedSize: 0, external: 0o010600 << 16)]),
            ("char device", [validEntry, RawEntry(name: "cdev", method: 0, compressed: Data(), uncompressedSize: 0, external: 0o020600 << 16)]),
            ("block device", [validEntry, RawEntry(name: "bdev", method: 0, compressed: Data(), uncompressedSize: 0, external: 0o060600 << 16)]),
            ("dir mode", [validEntry, RawEntry(name: "dir", method: 0, compressed: Data(), uncompressedSize: 0, external: 0o040755 << 16)]),
            ("empty name", [validEntry, RawEntry(name: "", method: 0, compressed: Data(), uncompressedSize: 0, external: 0o100644 << 16)]),
            ("prefixed name > UInt16.max", [validEntry, RawEntry(name: String(repeating: "a", count: Int(UInt16.max) - 4), method: 0, compressed: okPayload, uncompressedSize: UInt32(okPayload.count), external: 0o100644 << 16)]),
            ("stored size mismatch", [validEntry, RawEntry(name: "bad.bin", method: 0, compressed: okPayload, uncompressedSize: 99, external: 0o100644 << 16)]),
            ("single entry > maxMergedUncompressedBytes", [validEntry, RawEntry(name: "bomb.log", method: 8, compressed: Data([0x03, 0x00]), uncompressedSize: UInt32(DiagZip.maxMergedUncompressedBytes) + 1, external: 0o100644 << 16)]),
            ("cumulative > maxMergedUncompressedBytes", [
                RawEntry(name: "half1.log", method: 8, compressed: Data([0x03, 0x00]), uncompressedSize: UInt32(DiagZip.maxMergedUncompressedBytes / 2 + 10), external: 0o100644 << 16),
                RawEntry(name: "half2.log", method: 8, compressed: Data([0x03, 0x00]), uncompressedSize: UInt32(DiagZip.maxMergedUncompressedBytes / 2 + 10), external: 0o100644 << 16),
            ]),
        ]

        for (label, entries) in badCases {
            var target = DiagZip(now: Date())
            target.add("README.txt", Data("base".utf8))
            let beforeSize = target.finish().count
            XCTAssertThrowsError(try target.merge(buildZip(entries), prefix: "hosts/bad/"), label)
            XCTAssertEqual(target.finish().count, beforeSize, "\(label): rejection must be atomic")
        }

        // Valid regular executable, setuid regular, and mode-0 entries are accepted and normalized to 0o100600 << 16.
        let goodRaw = buildZip([
            RawEntry(name: "exec.sh", method: 0, compressed: okPayload, uncompressedSize: UInt32(okPayload.count), external: 0o100755 << 16),
            RawEntry(name: "suid.bin", method: 0, compressed: okPayload, uncompressedSize: UInt32(okPayload.count), external: 0o104755 << 16),
            RawEntry(name: "dos.txt", method: 0, compressed: okPayload, uncompressedSize: UInt32(okPayload.count), external: 0),
        ])
        var merged = DiagZip(now: Date())
        try merged.merge(goodRaw, prefix: "hosts/good/")
        let externals = try readCentralExternals(merged.finish())
        XCTAssertEqual(externals.count, 3)
        for (name, ext) in externals {
            XCTAssertEqual(ext, DiagZip.regularFileExternal, "\(name) must be normalized to 0o100600 << 16")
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

    private func firstEntryDosTimeAndDate(_ zip: Data) -> (localTime: UInt16, localDate: UInt16, centralTime: UInt16, centralDate: UInt16) {
        let b = [UInt8](zip)
        func u16(_ i: Int) -> UInt16 { UInt16(b[i]) | (UInt16(b[i + 1]) << 8) }
        func u32(_ i: Int) -> Int { Int(u16(i)) | (Int(u16(i + 2)) << 16) }
        XCTAssertEqual(u32(0), 0x0403_4b50)
        let eocd = b.count - 22
        XCTAssertEqual(u32(eocd), 0x0605_4b50)
        let cd = u32(eocd + 16)
        XCTAssertEqual(u32(cd), 0x0201_4b50)
        return (u16(10), u16(12), u16(cd + 12), u16(cd + 14))
    }

    func testDiagZipNonGregorianCalendarsProduceGregorianDOSTimestampsWithoutCrashing() throws {
        // 2026-12-18 00:15:30 UTC == 2026-12-18 07:15:30 UTC+7
        let instant = Date(timeIntervalSince1970: 1_797_552_930)
        let tz = try XCTUnwrap(TimeZone(secondsFromGMT: 7 * 3600))
        let wantDate = UInt16(((2026 - 1980) << 9) | (12 << 5) | 18)
        let wantTime = UInt16((7 << 11) | (15 << 5) | (30 / 2))

        let identifiers: [Calendar.Identifier] = [
            .gregorian, .buddhist, .hebrew, .japanese, .republicOfChina, .islamicCivil,
        ]
        for id in identifiers {
            var cal = Calendar(identifier: id)
            cal.timeZone = tz
            var zip = DiagZip(now: instant, calendar: cal)
            zip.add("README.txt", Data("ok\n".utf8))
            let archive = zip.finish()
            let got = firstEntryDosTimeAndDate(archive)
            XCTAssertEqual(got.localDate, wantDate, "local date mismatch for \(id)")
            XCTAssertEqual(got.centralDate, wantDate, "central date mismatch for \(id)")
            XCTAssertEqual(got.localTime, wantTime, "local time mismatch for \(id)")
            XCTAssertEqual(got.centralTime, wantTime, "central time mismatch for \(id)")

            let url = FileManager.default.temporaryDirectory.appendingPathComponent(UUID().uuidString + ".zip")
            defer { try? FileManager.default.removeItem(at: url) }
            try archive.write(to: url)
            XCTAssertTrue(try unzip(["-t"], url).contains("No errors detected"), "unzip failed for \(id)")
        }

        XCTAssertEqual(DiagBundle.fileName(now: instant, timeZone: tz), "argo-diag-20261218-071530.zip")
    }

    func testDiagZipClampsOutOfRangeAndBoundaryDates() throws {
        var utc = Calendar(identifier: .gregorian)
        utc.timeZone = try XCTUnwrap(TimeZone(secondsFromGMT: 0))

        func makeDate(year: Int, month: Int, day: Int, hour: Int, minute: Int, second: Int) throws -> Date {
            try XCTUnwrap(utc.date(from: DateComponents(calendar: utc, timeZone: utc.timeZone,
                                                        year: year, month: month, day: day,
                                                        hour: hour, minute: minute, second: second)))
        }

        let cases: [(String, Date, UInt16, UInt16)] = [
            ("before 1980", try makeDate(year: 1970, month: 1, day: 1, hour: 0, minute: 0, second: 0),
             UInt16((0 << 9) | (1 << 5) | 1), UInt16(0)),
            ("exact 1980 lower bound", try makeDate(year: 1980, month: 1, day: 1, hour: 0, minute: 0, second: 0),
             UInt16((0 << 9) | (1 << 5) | 1), UInt16(0)),
            ("exact 2107 upper bound", try makeDate(year: 2107, month: 12, day: 31, hour: 23, minute: 59, second: 59),
             UInt16((127 << 9) | (12 << 5) | 31), UInt16((23 << 11) | (59 << 5) | 29)),
            ("post-2107 year 2108", try makeDate(year: 2108, month: 6, day: 15, hour: 12, minute: 34, second: 56),
             UInt16((127 << 9) | (6 << 5) | 15), UInt16((12 << 11) | (34 << 5) | 28)),
        ]
        for (label, date, wantDate, wantTime) in cases {
            var zip = DiagZip(now: date, calendar: utc)
            zip.add("probe.txt", Data("ok".utf8))
            let got = firstEntryDosTimeAndDate(zip.finish())
            XCTAssertEqual(got.localDate, wantDate, "\(label) local date")
            XCTAssertEqual(got.centralDate, wantDate, "\(label) central date")
            XCTAssertEqual(got.localTime, wantTime, "\(label) local time")
            XCTAssertEqual(got.centralTime, wantTime, "\(label) central time")
        }

        // Distant past, BCE (~2974 BC), and distant future must never trap and must clamp year into [1980, 2107].
        let bce = Date(timeIntervalSince1970: -156_000_000_000)
        for (label, date, wantDosYear) in [
            ("distantPast", Date.distantPast, UInt16(0)),
            ("bce", bce, UInt16(0)),
            ("distantFuture", Date.distantFuture, UInt16(127)),
        ] {
            var zip = DiagZip(now: date, calendar: utc)
            zip.add("probe.txt", Data("ok".utf8))
            let got = firstEntryDosTimeAndDate(zip.finish())
            XCTAssertEqual(got.localDate >> 9, wantDosYear, "\(label) clamped DOS year")
            XCTAssertEqual(got.centralDate >> 9, wantDosYear, "\(label) clamped central DOS year")
        }

        // End-to-end DiagBundleWriter.save with a post-2107 date produces a valid archive.
        let downloads = FileManager.default.temporaryDirectory.appendingPathComponent(UUID().uuidString)
        defer { try? FileManager.default.removeItem(at: downloads) }
        let futureNow = try makeDate(year: 2108, month: 6, day: 15, hour: 12, minute: 34, second: 56)
        let saved = try DiagBundleWriter(masker: DiagMasker(homes: [])).save(
            hosts: [], shellLog: [], files: [], shell: "Argo 1.0",
            since: futureNow.addingTimeInterval(-60), now: futureNow, downloads: downloads
        )
        XCTAssertTrue(try unzip(["-t"], saved).contains("No errors detected"))
    }
}
