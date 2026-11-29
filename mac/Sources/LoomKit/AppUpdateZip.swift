import Foundation

/// One central-directory entry. `AppUpdateZipInspector` reads the directory
/// and every entry's local file header (BG116-01), never the file contents;
/// `ditto` still does the extraction.
public struct AppUpdateZipEntry: Equatable, Sendable {
    public var name: String
    public var uncompressedSize: Int64
    public var externalAttributes: UInt32

    public init(name: String, uncompressedSize: Int64, externalAttributes: UInt32) {
        self.name = name
        self.uncompressedSize = uncompressedSize
        self.externalAttributes = externalAttributes
    }

    /// The high 16 bits of the external attributes hold the Unix mode.
    public var unixMode: UInt16 { UInt16(truncatingIfNeeded: externalAttributes >> 16) }
    public var isSymlink: Bool { unixMode & 0xF000 == 0xA000 }
}

public struct AppUpdateZipSummary: Equatable, Sendable {
    public var entries: [AppUpdateZipEntry]
    public var totalUncompressed: Int64

    public init(entries: [AppUpdateZipEntry], totalUncompressed: Int64) {
        self.entries = entries
        self.totalUncompressed = totalUncompressed
    }
}

public struct AppUpdateZipError: Error, Equatable, LocalizedError, Sendable {
    public let reason: String

    public init(_ reason: String) {
        self.reason = reason
    }

    public var errorDescription: String? { "更新包格式不安全：\(reason)。旧版本保持不变。" }
}

/// K-8: validates an untrusted zip before `ditto -x -k` sees it. Rejects
/// traversal, absolute paths, symlinks, duplicate names, ZIP64 (unsupported
/// fail-closed), too many entries and an over-large uncompressed total.
/// BG116-01: an extractor may read local file headers instead of the central
/// directory, so each local header must name the same file with the same
/// method, flags and sizes, and the local entries must tile the file from
/// byte 0 to the central directory: no entry hides between or before them.
public enum AppUpdateZipInspector {
    public static let maxEntries = 100_000
    public static let maxUncompressedBytes: Int64 = 1 << 30 // 1 GiB

    private static let eocdSignature: UInt32 = 0x0605_4b50
    private static let centralSignature: UInt32 = 0x0201_4b50
    private static let localSignature: UInt32 = 0x0403_4b50
    private static let descriptorSignature: UInt32 = 0x0807_4b50

    /// What the local header must repeat.
    private struct Central {
        var name: String
        var nameData: Data
        var flags: UInt16
        var method: UInt16
        var crc: UInt32
        var compressed: UInt32
        var uncompressed: UInt32
        var localOffset: UInt64
    }

    public static func inspect(file: URL) throws -> AppUpdateZipSummary {
        let handle: FileHandle
        do {
            handle = try FileHandle(forReadingFrom: file)
        } catch {
            throw AppUpdateZipError("无法读取更新包：\(error.localizedDescription)")
        }
        defer { try? handle.close() }
        let size: UInt64
        do {
            size = try handle.seekToEnd()
        } catch {
            throw AppUpdateZipError("无法读取更新包大小：\(error.localizedDescription)")
        }
        guard size >= 22 else { throw AppUpdateZipError("不是有效的 ZIP 文件") }

        let tailLength = Int(min(size, 22 + 65_535))
        let tail: Data
        do {
            try handle.seek(toOffset: size - UInt64(tailLength))
            tail = try handle.read(upToCount: tailLength) ?? Data()
        } catch {
            throw AppUpdateZipError("无法读取 ZIP 目录：\(error.localizedDescription)")
        }
        guard let eocd = findEOCD(tail) else { throw AppUpdateZipError("找不到 ZIP 中央目录") }
        let commentLength = Int(readU16(tail, eocd + 20))
        guard eocd + 22 + commentLength <= tail.count else {
            throw AppUpdateZipError("ZIP 中央目录结尾被截断")
        }
        let totalEntries = Int(readU16(tail, eocd + 10))
        let cdSize = UInt64(readU32(tail, eocd + 12))
        let cdOffset = UInt64(readU32(tail, eocd + 16))
        if totalEntries == 0xFFFF || cdSize == 0xFFFF_FFFF || cdOffset == 0xFFFF_FFFF {
            throw AppUpdateZipError("暂不支持 ZIP64 更新包")
        }
        guard totalEntries <= maxEntries else {
            throw AppUpdateZipError("条目过多（\(totalEntries) > \(maxEntries)）")
        }
        let absoluteEOCD = size - UInt64(tailLength) + UInt64(eocd)
        guard cdOffset <= absoluteEOCD, cdSize <= absoluteEOCD - cdOffset else {
            throw AppUpdateZipError("ZIP 中央目录超出文件范围")
        }
        let directory: Data
        do {
            try handle.seek(toOffset: cdOffset)
            directory = try handle.read(upToCount: Int(cdSize)) ?? Data()
        } catch {
            throw AppUpdateZipError("无法读取 ZIP 中央目录：\(error.localizedDescription)")
        }
        guard directory.count == Int(cdSize) else { throw AppUpdateZipError("ZIP 中央目录不完整") }

        var entries: [AppUpdateZipEntry] = []
        entries.reserveCapacity(totalEntries)
        var offset = 0
        var total: Int64 = 0
        var names = Set<String>()
        var centrals: [Central] = []
        centrals.reserveCapacity(totalEntries)
        while offset < directory.count {
            guard offset + 46 <= directory.count, readU32(directory, offset) == centralSignature else {
                throw AppUpdateZipError("ZIP 中央目录项损坏")
            }
            let flags = readU16(directory, offset + 8)
            let method = readU16(directory, offset + 10)
            let crc = readU32(directory, offset + 16)
            let compressed32 = readU32(directory, offset + 20)
            let uncompressed32 = readU32(directory, offset + 24)
            let localOffset = UInt64(readU32(directory, offset + 42))
            let nameLength = Int(readU16(directory, offset + 28))
            let extraLength = Int(readU16(directory, offset + 30))
            let commentLength = Int(readU16(directory, offset + 32))
            let external = readU32(directory, offset + 38)
            let end = offset + 46 + nameLength + extraLength + commentLength
            guard end <= directory.count else { throw AppUpdateZipError("ZIP 中央目录项被截断") }
            if flags & 0x0001 != 0 {
                throw AppUpdateZipError("不支持加密的更新包")
            }
            if uncompressed32 == 0xFFFF_FFFF || compressed32 == 0xFFFF_FFFF || localOffset == 0xFFFF_FFFF {
                throw AppUpdateZipError("暂不支持 ZIP64 更新包")
            }
            let nameData = directory.subdata(in: (offset + 46)..<(offset + 46 + nameLength))
            guard let name = String(data: nameData, encoding: .utf8), !name.isEmpty else {
                throw AppUpdateZipError("更新包里有无效的文件名")
            }
            let entry = AppUpdateZipEntry(name: name, uncompressedSize: Int64(uncompressed32),
                                          externalAttributes: external)
            try validate(entry)
            guard names.insert(name).inserted else {
                throw AppUpdateZipError("更新包里有重复条目：\(name)")
            }
            let (sum, overflow) = total.addingReportingOverflow(entry.uncompressedSize)
            guard !overflow else { throw AppUpdateZipError("解压后大小溢出") }
            total = sum
            guard total <= maxUncompressedBytes else {
                throw AppUpdateZipError("解压后总大小超过 \(maxUncompressedBytes / (1 << 20)) MiB")
            }
            entries.append(entry)
            centrals.append(Central(name: name, nameData: nameData, flags: flags, method: method, crc: crc,
                                    compressed: compressed32, uncompressed: uncompressed32, localOffset: localOffset))
            offset = end
        }
        guard entries.count == totalEntries else {
            throw AppUpdateZipError("ZIP 中央目录条目数不一致")
        }
        try checkLocalHeaders(centrals, handle: handle, centralStart: cdOffset)
        return AppUpdateZipSummary(entries: entries, totalUncompressed: total)
    }

    /// Walks the local entries in file order. Each starts exactly where the
    /// previous one ended, the first at byte 0 and the last ends at the
    /// central directory.
    private static func checkLocalHeaders(_ centrals: [Central], handle: FileHandle, centralStart: UInt64) throws {
        var expected: UInt64 = 0
        for c in centrals.sorted(by: { $0.localOffset < $1.localOffset }) {
            guard c.localOffset == expected else {
                throw AppUpdateZipError("更新包里有中央目录以外的数据（偏移 \(min(expected, c.localOffset))）")
            }
            let header = try read(handle, at: c.localOffset, count: 30)
            guard readU32(header, 0) == localSignature else {
                throw AppUpdateZipError("本地文件头与中央目录不一致：\(c.name)")
            }
            let flags = readU16(header, 6), method = readU16(header, 8)
            let crc = readU32(header, 14), compressed = readU32(header, 18), uncompressed = readU32(header, 22)
            let nameLength = UInt64(readU16(header, 26)), extraLength = UInt64(readU16(header, 28))
            let name = try read(handle, at: c.localOffset + 30, count: Int(nameLength))
            // Bits 0 (encrypted), 3 (data descriptor) and 11 (UTF-8) change
            // how an extractor reads the entry; they must agree.
            let mask: UInt16 = 0x0809
            let streamed = c.flags & 0x0008 != 0
            let sizesAgree = streamed
                ? (compressed == 0 || compressed == c.compressed) && (uncompressed == 0 || uncompressed == c.uncompressed)
                : crc == c.crc && compressed == c.compressed && uncompressed == c.uncompressed
            guard name == c.nameData, method == c.method, flags & mask == c.flags & mask, sizesAgree else {
                throw AppUpdateZipError("本地文件头与中央目录不一致：\(c.name)")
            }
            var end = c.localOffset + 30 + nameLength + extraLength + UInt64(c.compressed)
            if streamed {
                let descriptor = try read(handle, at: end, count: 16)
                let signed = readU32(descriptor, 0) == descriptorSignature
                let fields = signed ? 4 : 0
                guard descriptor.count >= fields + 12, readU32(descriptor, fields) == c.crc,
                      readU32(descriptor, fields + 4) == c.compressed, readU32(descriptor, fields + 8) == c.uncompressed else {
                    throw AppUpdateZipError("数据描述与中央目录不一致：\(c.name)")
                }
                end += UInt64(fields + 12)
            }
            guard end <= centralStart else { throw AppUpdateZipError("条目数据越过了中央目录：\(c.name)") }
            expected = end
        }
        guard expected == centralStart else {
            throw AppUpdateZipError("更新包里有中央目录以外的数据（偏移 \(expected)）")
        }
    }

    private static func read(_ handle: FileHandle, at offset: UInt64, count: Int) throws -> Data {
        do {
            try handle.seek(toOffset: offset)
            return try handle.read(upToCount: count) ?? Data()
        } catch {
            throw AppUpdateZipError("无法读取 ZIP 条目：\(error.localizedDescription)")
        }
    }

    /// Absolute and traversal names are rejected on both separators; `ditto`
    /// on macOS would also treat a backslash as an ordinary character, but a
    /// name that is dangerous on another extractor is not worth accepting.
    public static func isUnsafeName(_ name: String) -> Bool {
        if name.hasPrefix("/") || name.hasPrefix("\\") { return true }
        if name.count >= 2 {
            let chars = Array(name)
            if chars[0].isLetter, chars[1] == ":" { return true }
        }
        for segment in name.split(omittingEmptySubsequences: false, whereSeparator: { $0 == "/" || $0 == "\\" }) {
            if segment == ".." { return true }
        }
        return false
    }

    private static func validate(_ entry: AppUpdateZipEntry) throws {
        if isUnsafeName(entry.name) { throw AppUpdateZipError("条目路径不安全：\(entry.name)") }
        if entry.isSymlink { throw AppUpdateZipError("条目是符号链接：\(entry.name)") }
    }

    private static func findEOCD(_ data: Data) -> Int? {
        guard data.count >= 22 else { return nil }
        var i = data.count - 22
        while i >= 0 {
            if readU32(data, i) == eocdSignature {
                let comment = Int(readU16(data, i + 20))
                if i + 22 + comment == data.count { return i }
            }
            i -= 1
        }
        return nil
    }

    private static func readU16(_ data: Data, _ offset: Int) -> UInt16 {
        guard offset >= 0, offset + 2 <= data.count else { return 0 }
        return UInt16(data[offset]) | (UInt16(data[offset + 1]) << 8)
    }

    private static func readU32(_ data: Data, _ offset: Int) -> UInt32 {
        guard offset >= 0, offset + 4 <= data.count else { return 0 }
        return UInt32(data[offset])
            | (UInt32(data[offset + 1]) << 8)
            | (UInt32(data[offset + 2]) << 16)
            | (UInt32(data[offset + 3]) << 24)
    }
}


/// BG116-01: after `ditto -x -k` and before any signature check, every item
/// in the extraction directory is lstat-ed. It must be one of the inspected
/// entries (or a directory leading to one), a regular file or directory, and
/// a file must have the size the directory stated. AppleDouble entries
/// (`__MACOSX/…`, `._name`) may be absent: ditto folds them into extended
/// attributes.
public enum AppUpdateExtractedTree {
    public static func verify(_ root: URL, against summary: AppUpdateZipSummary) throws {
        var files: [String: Int64] = [:]
        var dirs = Set<String>()
        for entry in summary.entries {
            let path = entry.name.hasSuffix("/") ? String(entry.name.dropLast()) : entry.name
            if entry.name.hasSuffix("/") { dirs.insert(path) } else { files[path] = entry.uncompressedSize }
            var parent = (path as NSString).deletingLastPathComponent
            while !parent.isEmpty {
                dirs.insert(parent)
                parent = (parent as NSString).deletingLastPathComponent
            }
        }
        let base = root.standardizedFileURL.path
        guard let walk = FileManager.default.enumerator(atPath: base) else {
            throw AppUpdateZipError("无法读取解压目录")
        }
        var seen = Set<String>()
        while let rel = walk.nextObject() as? String {
            let full = base + "/" + rel
            let attrs: [FileAttributeKey: Any]
            do { attrs = try FileManager.default.attributesOfItem(atPath: full) } // lstat: does not follow links
            catch { throw AppUpdateZipError("无法读取解压出的 \(rel)") }
            switch attrs[.type] as? FileAttributeType {
            case .typeDirectory?:
                guard dirs.contains(rel) else { throw AppUpdateZipError("解压出了不在更新包目录里的目录：\(rel)") }
            case .typeRegular?:
                guard let size = files[rel] else { throw AppUpdateZipError("解压出了不在更新包目录里的文件：\(rel)") }
                guard (attrs[.size] as? NSNumber)?.int64Value == size else {
                    throw AppUpdateZipError("解压出的 \(rel) 大小与更新包目录不一致")
                }
                seen.insert(rel)
            case .typeSymbolicLink?:
                throw AppUpdateZipError("解压出了符号链接：\(rel)")
            default:
                throw AppUpdateZipError("解压出了特殊文件：\(rel)")
            }
        }
        for path in files.keys where !seen.contains(path) && !isAppleDouble(path) {
            throw AppUpdateZipError("解压结果缺少 \(path)")
        }
    }

    static func isAppleDouble(_ path: String) -> Bool {
        path.hasPrefix("__MACOSX/") || (path as NSString).lastPathComponent.hasPrefix("._")
    }
}
