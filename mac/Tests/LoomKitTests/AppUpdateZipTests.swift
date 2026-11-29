import Foundation
import XCTest
@testable import LoomKit

/// K-8: the central-directory checks that run before ditto sees an untrusted
/// update package. The zip builder here writes only the structures the
/// inspector reads (local header, central header, EOCD).
final class AppUpdateZipTests: XCTestCase {
    private struct Entry {
        var name: String
        var data: Data
        var external: UInt32
        var uncompressed: UInt32
        /// BG116-01 fixtures: what the local file header says when it lies.
        var localName: String? = nil
        var localUncompressed: UInt32? = nil
        /// Bytes before this entry's local header that no central entry covers.
        var hidden = Data()
        /// Streaming form (`ditto`): flag bit 3, zero sizes in the local
        /// header, a signed data descriptor after the data.
        var descriptor = false
    }

    private func entry(_ name: String, _ text: String = "x", external: UInt32 = 0,
                       uncompressed: UInt32? = nil) -> Entry {
        Entry(name: name, data: Data(text.utf8), external: external,
              uncompressed: uncompressed ?? UInt32(text.utf8.count))
    }

    private func zip(_ entries: [Entry]) -> Data {
        var body = Data()
        var central = Data()
        for e in entries {
            let name = Data(e.name.utf8)
            let localName = Data((e.localName ?? e.name).utf8)
            let flags: UInt16 = e.descriptor ? 0x0008 : 0
            body.append(e.hidden)
            let localStart = body.count
            body.append(le32(0x0403_4b50))
            body.append(le16(20))
            body.append(le16(flags))
            body.append(le16(0))
            body.append(le16(0))
            body.append(le16(0))
            body.append(le32(0)) // crc
            body.append(le32(e.descriptor ? 0 : UInt32(e.data.count)))
            body.append(le32(e.descriptor ? 0 : (e.localUncompressed ?? e.uncompressed)))
            body.append(le16(UInt16(localName.count)))
            body.append(le16(0))
            body.append(localName)
            body.append(e.data)
            if e.descriptor {
                body.append(le32(0x0807_4b50))
                body.append(le32(0)) // crc
                body.append(le32(UInt32(e.data.count)))
                body.append(le32(e.localUncompressed ?? e.uncompressed))
            }
            central.append(le32(0x0201_4b50))
            central.append(le16(20))
            central.append(le16(20))
            central.append(le16(flags))
            central.append(le16(0))
            central.append(le16(0))
            central.append(le16(0))
            central.append(le32(0)) // crc
            central.append(le32(UInt32(e.data.count)))
            central.append(le32(e.uncompressed))
            central.append(le16(UInt16(name.count)))
            central.append(le16(0))
            central.append(le16(0))
            central.append(le16(0))
            central.append(le16(0))
            central.append(le32(e.external))
            central.append(le32(UInt32(localStart)))
            central.append(name)
        }
        let cdOffset = UInt32(body.count)
        body.append(central)
        body.append(le32(0x0605_4b50))
        body.append(le16(0))
        body.append(le16(0))
        body.append(le16(UInt16(entries.count)))
        body.append(le16(UInt16(entries.count)))
        body.append(le32(UInt32(central.count)))
        body.append(le32(cdOffset))
        body.append(le16(0))
        return body
    }

    private func inspect(_ entries: [Entry]) throws -> AppUpdateZipSummary {
        let dir = FileManager.default.temporaryDirectory
            .appendingPathComponent("zip-test-" + UUID().uuidString, isDirectory: true)
        defer { try? FileManager.default.removeItem(at: dir) }
        try FileManager.default.createDirectory(at: dir, withIntermediateDirectories: true)
        let url = dir.appendingPathComponent("a.zip")
        try zip(entries).write(to: url)
        return try AppUpdateZipInspector.inspect(file: url)
    }

    func testAWellFormedZipPassesAndSumsTheDirectory() throws {
        let summary = try inspect([entry("Argo.app/Contents/Info.plist", "aaaa"),
                                   entry("Argo.app/Contents/MacOS/Argo", "bbbbbb")])
        XCTAssertEqual(summary.entries.count, 2)
        XCTAssertEqual(summary.totalUncompressed, 10)
        XCTAssertEqual(summary.entries.map(\.name).sorted(),
                       ["Argo.app/Contents/Info.plist", "Argo.app/Contents/MacOS/Argo"])
    }

    func testTraversalIsRejected() {
        XCTAssertThrowsError(try inspect([entry("Argo.app/../../evil")])) { error in
            XCTAssertTrue(String(describing: error).contains("路径不安全"), "\(error)")
        }
        XCTAssertThrowsError(try inspect([entry("a/../b")]))
        XCTAssertThrowsError(try inspect([entry("a\\..\\b")]))
    }

    func testAbsolutePathsAreRejected() {
        XCTAssertThrowsError(try inspect([entry("/tmp/Argo.app")]))
        XCTAssertThrowsError(try inspect([entry("\\tmp\\Argo.app")]))
        XCTAssertThrowsError(try inspect([entry("C:\\Argo.app")]))
    }

    func testSymlinkEntriesAreRejected() {
        // Unix mode 0120777 in the high 16 bits of the external attributes.
        XCTAssertThrowsError(try inspect([entry("Argo.app/link", "x", external: 0xA1FF_0000)])) { error in
            XCTAssertTrue(String(describing: error).contains("符号链接"), "\(error)")
        }
    }

    func testDuplicateNamesAreRejected() {
        XCTAssertThrowsError(try inspect([entry("Argo.app/a"), entry("Argo.app/a")])) { error in
            XCTAssertTrue(String(describing: error).contains("重复条目"), "\(error)")
        }
    }

    func testHugeUncompressedTotalIsRejected() {
        let oneOver = UInt32(AppUpdateZipInspector.maxUncompressedBytes + 1)
        XCTAssertThrowsError(try inspect([entry("Argo.app/big", "x", uncompressed: oneOver)])) { error in
            XCTAssertTrue(String(describing: error).contains("总大小"), "\(error)")
        }
    }

    func testZIP64IsRejectedInsteadOfMisparsed() {
        var data = zip([entry("a")])
        // Set both EOCD entry counts to 0xFFFF.
        let eocd = data.count - 22
        data[eocd + 8] = 0xFF; data[eocd + 9] = 0xFF
        data[eocd + 10] = 0xFF; data[eocd + 11] = 0xFF
        let dir = FileManager.default.temporaryDirectory
            .appendingPathComponent("zip-test-" + UUID().uuidString, isDirectory: true)
        defer { try? FileManager.default.removeItem(at: dir) }
        try? FileManager.default.createDirectory(at: dir, withIntermediateDirectories: true)
        let url = dir.appendingPathComponent("z64.zip")
        try? data.write(to: url)
        XCTAssertThrowsError(try AppUpdateZipInspector.inspect(file: url)) { error in
            XCTAssertTrue(String(describing: error).contains("ZIP64"), "\(error)")
        }
    }

    // MARK: BG116-01 local headers

    /// An extractor that streams local headers (ditto might) must not see a
    /// different name, size or an entry the central directory does not list.
    func testLocalHeadersMustAgreeWithTheCentralDirectory() {
        let ok = entry("Argo.app/Contents/Info.plist", "aaaa")
        for (label, entries, reason) in [
            ("local name traversal", [Entry(name: "Argo.app/Contents/x", data: Data("x".utf8), external: 0, uncompressed: 1,
                                            localName: "../../../Library/LaunchAgents/a.plist")], "本地文件头"),
            ("local size lies", [Entry(name: "Argo.app/a", data: Data("x".utf8), external: 0, uncompressed: 1,
                                       localUncompressed: 1 << 30)], "本地文件头"),
            ("descriptor size lies", [Entry(name: "Argo.app/a", data: Data("x".utf8), external: 0, uncompressed: 1,
                                            localUncompressed: 7, descriptor: true)], "数据描述"),
            ("hidden entry before the first", [Entry(name: "Argo.app/a", data: Data("x".utf8), external: 0, uncompressed: 1,
                                                     hidden: localHeader("../evil", "pwned"))], "中央目录以外"),
            ("hidden entry between", [ok, Entry(name: "Argo.app/b", data: Data("x".utf8), external: 0, uncompressed: 1,
                                                hidden: localHeader("Argo.app/../../evil", "pwned"))], "中央目录以外"),
        ] {
            XCTAssertThrowsError(try inspect(entries), label) { error in
                XCTAssertTrue(String(describing: error).contains(reason), "\(label): \(error)")
            }
        }
    }

    /// ditto writes zero sizes in the local header and a signed data
    /// descriptor after the data; that form still passes.
    func testTheStreamingFormPasses() throws {
        let summary = try inspect([Entry(name: "Argo.app/a", data: Data("abc".utf8), external: 0, uncompressed: 3, descriptor: true),
                                   entry("Argo.app/b", "de")])
        XCTAssertEqual(summary.totalUncompressed, 5)
    }

    // MARK: BG116-01 extracted tree

    private func tree(_ files: [String: String], symlink: (String, String)? = nil) throws -> URL {
        let root = FileManager.default.temporaryDirectory.appendingPathComponent("tree-" + UUID().uuidString, isDirectory: true)
        addTeardownBlock { try? FileManager.default.removeItem(at: root) }
        try FileManager.default.createDirectory(at: root.appendingPathComponent("Argo.app"), withIntermediateDirectories: true)
        for (path, body) in files {
            let url = root.appendingPathComponent(path)
            try FileManager.default.createDirectory(at: url.deletingLastPathComponent(), withIntermediateDirectories: true)
            try Data(body.utf8).write(to: url)
        }
        if let (path, target) = symlink {
            try FileManager.default.createSymbolicLink(atPath: root.appendingPathComponent(path).path, withDestinationPath: target)
        }
        return root
    }

    /// After extraction every item is lstat-ed: exactly the inspected files,
    /// no symlink, nothing larger than the directory said.
    func testTheExtractedTreeMustBeWhatWasInspected() throws {
        let summary = AppUpdateZipSummary(entries: [
            AppUpdateZipEntry(name: "Argo.app/", uncompressedSize: 0, externalAttributes: 0x41ED_0010),
            AppUpdateZipEntry(name: "Argo.app/Contents/Info.plist", uncompressedSize: 4, externalAttributes: 0x81A4_0000),
        ], totalUncompressed: 4)
        XCTAssertNoThrow(try AppUpdateExtractedTree.verify(try tree(["Argo.app/Contents/Info.plist": "aaaa"]), against: summary))
        for (label, root, reason) in [
            ("an extra file", try tree(["Argo.app/Contents/Info.plist": "aaaa", "Argo.app/Contents/x": "x"]), "不在更新包目录里"),
            ("a symlink", try tree(["Argo.app/Contents/Info.plist": "aaaa"], symlink: ("Argo.app/l", "/etc")), "符号链接"),
            ("a bigger file", try tree(["Argo.app/Contents/Info.plist": "aaaaaaaa"]), "大小"),
            ("a missing file", try tree([:]), "缺少"),
        ] {
            XCTAssertThrowsError(try AppUpdateExtractedTree.verify(root, against: summary), label) { error in
                XCTAssertTrue(String(describing: error).contains(reason), "\(label): \(error)")
            }
        }
    }

    /// A bare local file header + data, as an attacker would hide it.
    private func localHeader(_ name: String, _ text: String) -> Data {
        let n = Data(name.utf8), d = Data(text.utf8)
        var h = Data()
        h.append(le32(0x0403_4b50)); h.append(le16(20)); h.append(le16(0)); h.append(le16(0))
        h.append(le16(0)); h.append(le16(0)); h.append(le32(0))
        h.append(le32(UInt32(d.count))); h.append(le32(UInt32(d.count)))
        h.append(le16(UInt16(n.count))); h.append(le16(0)); h.append(n); h.append(d)
        return h
    }

    /// The real packages produced by `mac/build.sh` must pass.
    func testARealBuildZipPasses() throws {
        let root = URL(fileURLWithPath: "/tmp")
        let names = (try? FileManager.default.contentsOfDirectory(atPath: root.path)) ?? []
        let candidates = names.filter { $0.hasPrefix("argo-pkg-") }.sorted().reversed().flatMap { name -> [URL] in
            let base = root.appendingPathComponent(name).appendingPathComponent("dist")
            let files = (try? FileManager.default.contentsOfDirectory(atPath: base.path)) ?? []
            return files.filter { $0.hasSuffix(".zip") }.map { base.appendingPathComponent($0) }
        }
        guard let real = candidates.first else {
            throw XCTSkip("no /tmp/argo-pkg-*/dist/*.zip package to inspect")
        }
        let summary = try AppUpdateZipInspector.inspect(file: real)
        XCTAssertGreaterThan(summary.entries.count, 10, real.path)
        XCTAssertLessThan(summary.totalUncompressed, AppUpdateZipInspector.maxUncompressedBytes)
        // BG116-01: the extracted real package matches its directory. ditto
        // on a Mac, Info-ZIP unzip on Linux.
        let tool = ["/usr/bin/ditto", "/usr/bin/unzip"].first { FileManager.default.isExecutableFile(atPath: $0) }
        guard let tool else { return }
        let out = FileManager.default.temporaryDirectory.appendingPathComponent("real-" + UUID().uuidString, isDirectory: true)
        defer { try? FileManager.default.removeItem(at: out) }
        try FileManager.default.createDirectory(at: out, withIntermediateDirectories: true)
        let p = Process()
        p.executableURL = URL(fileURLWithPath: tool)
        p.arguments = tool.hasSuffix("ditto") ? ["-x", "-k", real.path, out.path] : ["-q", real.path, "-d", out.path]
        try p.run()
        p.waitUntilExit()
        XCTAssertEqual(p.terminationStatus, 0)
        XCTAssertNoThrow(try AppUpdateExtractedTree.verify(out, against: summary))
    }

    private func le16(_ value: UInt16) -> Data {
        Data([UInt8(value & 0xff), UInt8((value >> 8) & 0xff)])
    }

    private func le32(_ value: UInt32) -> Data {
        Data([UInt8(value & 0xff), UInt8((value >> 8) & 0xff),
              UInt8((value >> 16) & 0xff), UInt8((value >> 24) & 0xff)])
    }
}

/// BG116-01 order in the AppKit installer (read as text): inspect → extract
/// into the private temp dir → lstat the tree → only then the signature;
/// the temp dir is removed on every exit.
final class AppUpdateZipWiringTests: XCTestCase {
    func testTheTreeIsCheckedAfterExtractionAndBeforeTheSignature() throws {
        let body = try LoomSource.slice(LoomSource.read("AppUpdateCenter.swift"), from: "private func runInstall(", to: "private func cancelInstall()")
        let inspect = try XCTUnwrap(body.range(of: "let summary = try await Task.detached(priority: .userInitiated) {\n                try AppUpdateZipInspector.inspect(file: zip)"))
        let extract = try XCTUnwrap(body.range(of: "let app = try Self.extractAndFind(zip, into: extract)"))
        let verify = try XCTUnwrap(body.range(of: "try AppUpdateExtractedTree.verify(extract, against: summary)"))
        let signature = try XCTUnwrap(body.range(of: "try Self.bundleFacts(newApp"))
        XCTAssertTrue(inspect.upperBound < extract.lowerBound && extract.upperBound < verify.lowerBound && verify.upperBound < signature.lowerBound)
        XCTAssertTrue(body.contains("if let tempDir { try? FileManager.default.removeItem(at: tempDir) }"), "cleanup on every exit")
        XCTAssertTrue(body.contains(".appendingPathComponent(\"argo-update-\" + UUID().uuidString, isDirectory: true)"))
        XCTAssertTrue(body.contains("attributes: [.posixPermissions: 0o700]"), "private temp dir")
    }
}
