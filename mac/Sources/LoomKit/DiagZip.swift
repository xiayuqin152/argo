import Foundation

/// The zip writer of 导出诊断包 (FT27-01). The shell's own files are stored
/// uncompressed; each host's zip from loomd is merged entry by entry with its
/// compressed bytes copied as they are, under `hosts/<name>/`. Nothing is
/// extracted to disk and no process is started (the shell's process allowlist
/// stays as it is). ZIP64 is refused: loomd's parts are far below 4 GiB.
public struct DiagZip {
    public static let regularFileExternal: UInt32 = 0o100600 << 16
    public static let maxMergedUncompressedBytes: Int64 = 256 << 20
    public static let maxMergedEntries = 10_000

    public private(set) var data = Data()
    private var central = Data()
    private var count = 0
    private var mergedUncompressedBytes: Int64 = 0
    private let time: UInt16
    private let date: UInt16

    public init(now: Date, calendar: Calendar = Calendar(identifier: .gregorian)) {
        var gregorian = Calendar(identifier: .gregorian)
        gregorian.timeZone = calendar.timeZone
        let c = gregorian.dateComponents([.era, .year, .month, .day, .hour, .minute, .second], from: now)
        let rawYear = (c.era ?? 1) <= 0 ? 1980 : (c.year ?? 1980)
        let year = min(max(rawYear, 1980), 2107) - 1980
        let month = min(max(c.month ?? 1, 1), 12)
        let day = min(max(c.day ?? 1, 1), 31)
        let hour = min(max(c.hour ?? 0, 0), 23)
        let minute = min(max(c.minute ?? 0, 0), 59)
        let second = min(max(c.second ?? 0, 0), 59)
        time = UInt16((hour << 11) | (minute << 5) | (second / 2))
        date = UInt16((year << 9) | (month << 5) | day)
    }

    /// Adds one stored entry.
    public mutating func add(_ name: String, _ body: Data) {
        entry(name: name, flags: 0x0800, method: 0, time: time, date: date, crc: Self.crc32(body),
              compressed: body, size: UInt32(body.count), external: Self.regularFileExternal)
    }

    /// Copies every entry of `zip` under `prefix` (which ends in "/"). An
    /// unsafe or unsupported zip is refused before anything is added.
    public mutating func merge(_ zip: Data, prefix: String) throws {
        let bytes = [UInt8](zip)
        func u16(_ i: Int) throws -> Int {
            guard i >= 0, i + 2 <= bytes.count else { throw LoomError.message("诊断包 zip 被截断") }
            return Int(bytes[i]) | Int(bytes[i + 1]) << 8
        }
        func u32(_ i: Int) throws -> Int { try u16(i) | u16(i + 2) << 16 }
        // The end record: the last signature within the 64 KiB comment window.
        var eocd = -1
        for i in stride(from: bytes.count - 22, through: max(0, bytes.count - 22 - 0xffff), by: -1) where try u32(i) == 0x0605_4b50 {
            eocd = i
            break
        }
        guard eocd >= 0 else { throw LoomError.message("诊断包不是完整的 zip") }
        let total = try u16(eocd + 10)
        var at = try u32(eocd + 16)
        guard total != 0xffff, at != 0xffff_ffff else { throw LoomError.message("诊断包用了不支持的 ZIP64") }
        guard total <= Self.maxMergedEntries, count + total <= 0xfffe else {
            throw LoomError.message("诊断包条目数过多")
        }
        var pending: [(name: String, flags: Int, method: Int, time: Int, date: Int, crc: Int, body: Data, size: Int)] = []
        var names = Set<String>()
        var totalUncompressed = mergedUncompressedBytes
        var totalCompressed: Int64 = 0
        for _ in 0..<total {
            guard try u32(at) == 0x0201_4b50 else { throw LoomError.message("诊断包目录损坏") }
            let flags = try u16(at + 8), method = try u16(at + 10), time = try u16(at + 12), date = try u16(at + 14)
            let crc = try u32(at + 16), compressedSize = try u32(at + 20), size = try u32(at + 24)
            let nameLength = try u16(at + 28), extraLength = try u16(at + 30), commentLength = try u16(at + 32)
            let external = try u32(at + 38), local = try u32(at + 42)
            guard at + 46 + nameLength <= bytes.count, let name = String(bytes: bytes[(at + 46)..<(at + 46 + nameLength)], encoding: .utf8) else {
                throw LoomError.message("诊断包目录损坏")
            }
            let fileType = (external >> 16) & 0xF000
            guard !name.isEmpty,
                  prefix.utf8.count + name.utf8.count <= Int(UInt16.max),
                  !AppUpdateZipInspector.isUnsafeName(name), !name.hasSuffix("/"), names.insert(name).inserted,
                  method == 0 || method == 8, flags & 0x1 == 0,
                  compressedSize != 0xffff_ffff, size != 0xffff_ffff,
                  method != 0 || size == compressedSize,
                  fileType == 0 || fileType == 0x8000 else {
                throw LoomError.message("诊断包里有不安全或不支持的条目：\(name)")
            }
            let (nextUncompressed, uOverflow) = totalUncompressed.addingReportingOverflow(Int64(size))
            guard !uOverflow, nextUncompressed <= Self.maxMergedUncompressedBytes else {
                throw LoomError.message("诊断包解压体积超过限制")
            }
            totalUncompressed = nextUncompressed
            let (nextCompressed, cOverflow) = totalCompressed.addingReportingOverflow(Int64(compressedSize))
            guard !cOverflow, nextCompressed <= Int64(bytes.count) else {
                throw LoomError.message("诊断包压缩数据异常")
            }
            totalCompressed = nextCompressed
            guard try u32(local) == 0x0403_4b50 else { throw LoomError.message("诊断包条目损坏：\(name)") }
            let start = local + 30 + (try u16(local + 26)) + (try u16(local + 28))
            guard start >= 0, start + compressedSize <= eocd else { throw LoomError.message("诊断包条目被截断：\(name)") }
            let body = Data(bytes[start..<(start + compressedSize)])
            pending.append((prefix + name, flags, method, time, date, crc, body, size))
            at += 46 + nameLength + extraLength + commentLength
        }
        // The sizes and CRC come from the directory, so a data descriptor
        // (flag bit 3, Go's archive/zip) is not carried over.
        mergedUncompressedBytes = totalUncompressed
        for e in pending {
            entry(name: e.name, flags: UInt16(e.flags & ~0x8 | 0x0800), method: UInt16(e.method), time: UInt16(e.time),
                  date: UInt16(e.date), crc: UInt32(e.crc), compressed: e.body, size: UInt32(e.size), external: Self.regularFileExternal)
        }
    }

    /// The finished archive.
    public func finish() -> Data {
        var out = data
        out.append(central)
        var end = Data()
        end.le32(0x0605_4b50)
        end.le16(0); end.le16(0)
        end.le16(UInt16(count)); end.le16(UInt16(count))
        end.le32(UInt32(central.count)); end.le32(UInt32(data.count))
        end.le16(0)
        out.append(end)
        return out
    }

    private mutating func entry(name: String, flags: UInt16, method: UInt16, time: UInt16, date: UInt16,
                                crc: UInt32, compressed: Data, size: UInt32, external: UInt32) {
        let nameBytes = Data(name.utf8)
        let offset = UInt32(data.count)
        data.le32(0x0403_4b50)
        data.le16(20); data.le16(flags); data.le16(method); data.le16(time); data.le16(date)
        data.le32(crc); data.le32(UInt32(compressed.count)); data.le32(size)
        data.le16(UInt16(nameBytes.count)); data.le16(0)
        data.append(nameBytes)
        data.append(compressed)
        central.le32(0x0201_4b50)
        central.le16(0x0314); central.le16(20); central.le16(flags); central.le16(method); central.le16(time); central.le16(date)
        central.le32(crc); central.le32(UInt32(compressed.count)); central.le32(size)
        central.le16(UInt16(nameBytes.count)); central.le16(0); central.le16(0); central.le16(0); central.le16(0)
        central.le32(external); central.le32(offset)
        central.append(nameBytes)
        count += 1
    }

    private static let table: [UInt32] = (0..<256).map { n in
        var c = UInt32(n)
        for _ in 0..<8 { c = c & 1 == 1 ? 0xEDB8_8320 ^ (c >> 1) : c >> 1 }
        return c
    }

    static func crc32(_ data: Data) -> UInt32 {
        var c: UInt32 = 0xffff_ffff
        for b in data { c = table[Int((c ^ UInt32(b)) & 0xff)] ^ (c >> 8) }
        return c ^ 0xffff_ffff
    }
}

private extension Data {
    mutating func le16(_ v: UInt16) { append(contentsOf: [UInt8(v & 0xff), UInt8(v >> 8)]) }
    mutating func le32(_ v: UInt32) { le16(UInt16(v & 0xffff)); le16(UInt16(v >> 16)) }
}
