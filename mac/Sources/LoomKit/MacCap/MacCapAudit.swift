import Foundation

/// One audited call. Contents (file data, clipboard text, typed text) are
/// never recorded, only their size; the target is the app, window, path or URL.
public struct MacCapAuditEntry: Codable, Equatable, Sendable {
    public var at: Date
    public var host: String
    public var hostName: String
    /// `agent:<run>` or `cli`.
    public var caller: String
    public var terminal: String?
    public var capability: String
    public var op: String
    public var target: String
    public var level: String?
    public var via: String?
    /// `ok`, `error`, `denied`, `asked-allowed`…
    public var result: String
    public var code: String?
    public var error: String?
    public var escalated: Bool
    public var warning: String?

    public init(at: Date = Date(), host: String, hostName: String, caller: String, terminal: String?, capability: String,
                op: String, target: String, level: String?, via: String?, result: String, code: String?, error: String?,
                escalated: Bool, warning: String? = nil) {
        self.at = at
        self.host = host
        self.hostName = hostName
        self.caller = caller
        self.terminal = terminal
        self.capability = capability
        self.op = op
        self.target = target
        self.level = level
        self.via = via
        self.result = result
        self.code = code
        self.error = error
        self.escalated = escalated
        self.warning = warning
    }
}

/// `~/Library/Application Support/Loom/audit/<host>.jsonl`, one JSON object
/// per line, rotated to `.1` … `.<keep>` once a file passes `maxBytes`.
/// Writes are serialized; reads see only complete lines.
public final class MacCapAuditLog: @unchecked Sendable {
    public let directory: URL
    public let maxBytes: Int
    public let keep: Int
    private let lock = NSLock()
    private var generations: [String: UInt64] = [:]

    public init(directory: URL, maxBytes: Int = 4 << 20, keep: Int = 3) {
        self.directory = directory
        self.maxBytes = maxBytes
        self.keep = max(1, keep)
    }

    private static func hostKey(_ host: String) -> String {
        let safe = String(host.map { $0.isLetter && $0.isASCII || $0.isNumber && $0.isASCII || "._-".contains($0) ? $0 : "_" })
        return safe.isEmpty || safe.hasPrefix(".") ? "_" + safe : safe
    }

    /// The host id becomes the file name; anything but [A-Za-z0-9._-] is replaced.
    public func fileURL(host: String, generation: Int = 0) -> URL {
        let base = Self.hostKey(host)
        return directory.appendingPathComponent(generation == 0 ? "\(base).jsonl" : "\(base).jsonl.\(generation)")
    }

    /// Monotonic per-host generation bumped by `remove(host:)`. Callers that
    /// schedule asynchronous appends capture this before hopping off the main
    /// actor and pass it as `expectedGeneration`, so a write queued before
    /// host deletion cannot recreate the removed log file.
    public func generation(for host: String) -> UInt64 {
        let key = Self.hostKey(host)
        lock.lock()
        defer { lock.unlock() }
        return generations[key] ?? 0
    }

    public func append(_ entry: MacCapAuditEntry, expectedGeneration: UInt64? = nil) throws {
        let encoder = JSONEncoder()
        encoder.dateEncodingStrategy = .iso8601
        encoder.outputFormatting = [.sortedKeys]
        var line = try encoder.encode(entry)
        line.append(0x0A)
        let key = Self.hostKey(entry.host)
        lock.lock()
        defer { lock.unlock() }
        if let expectedGeneration, (generations[key] ?? 0) != expectedGeneration {
            return
        }
        try FileManager.default.createDirectory(at: directory, withIntermediateDirectories: true,
                                                attributes: [.posixPermissions: 0o700])
        let url = fileURL(host: entry.host)
        let size = (try? FileManager.default.attributesOfItem(atPath: url.path)[.size] as? Int) ?? 0
        if size > 0, size + line.count > maxBytes { rotate(host: entry.host) }
        if !FileManager.default.fileExists(atPath: url.path) {
            guard FileManager.default.createFile(atPath: url.path, contents: nil, attributes: [.posixPermissions: 0o600]) else {
                throw MacCapError(.failed, "无法创建审计文件 \(url.path)")
            }
        }
        let handle = try FileHandle(forWritingTo: url)
        defer { try? handle.close() }
        try handle.seekToEnd()
        try handle.write(contentsOf: line)
    }

    private func rotate(host: String) {
        let fm = FileManager.default
        try? fm.removeItem(at: fileURL(host: host, generation: keep))
        if keep > 1 {
            for gen in stride(from: keep - 1, through: 1, by: -1) {
                let from = fileURL(host: host, generation: gen)
                if fm.fileExists(atPath: from.path) { try? fm.moveItem(at: from, to: fileURL(host: host, generation: gen + 1)) }
            }
        }
        try? fm.moveItem(at: fileURL(host: host), to: fileURL(host: host, generation: 1))
    }

    /// Deletes every file of this host, the newest and its rotated copies. The
    /// saved host is gone, so nothing on this Mac can show the log any more.
    public func remove(host: String) throws {
        let key = Self.hostKey(host)
        lock.lock()
        defer { lock.unlock() }
        generations[key] = (generations[key] ?? 0) &+ 1
        var first: Error?
        for generation in 0...keep {
            do {
                try FileManager.default.removeItem(at: fileURL(host: host, generation: generation))
            } catch let error as NSError where error.domain == NSCocoaErrorDomain && error.code == NSFileNoSuchFileError {
                continue
            } catch {
                if first == nil { first = error }
            }
        }
        if let first { throw first }
    }

    /// The newest `limit` entries of a host, newest first, across rotated files.
    public func recent(host: String, limit: Int = 500) -> [MacCapAuditEntry] {
        guard limit > 0 else { return [] }
        let decoder = JSONDecoder()
        decoder.dateDecodingStrategy = .iso8601
        lock.lock()
        defer { lock.unlock() }
        var out: [MacCapAuditEntry] = []
        out.reserveCapacity(min(limit, 64))
        let chunkSize = 64 * 1024
        for gen in 0...keep {
            guard out.count < limit else { break }
            let url = fileURL(host: host, generation: gen)
            guard let handle = try? FileHandle(forReadingFrom: url) else { continue }
            defer { try? handle.close() }
            guard let endOffset = try? handle.seekToEnd(), endOffset > 0 else { continue }
            var pos = endOffset
            var tail = Data()
            while pos > 0 && out.count < limit {
                let readLen = Int(min(UInt64(chunkSize), pos))
                pos -= UInt64(readLen)
                guard (try? handle.seek(toOffset: pos)) != nil,
                      let chunk = try? handle.read(upToCount: readLen), !chunk.isEmpty else { break }
                var combined = chunk
                if !tail.isEmpty { combined.append(tail) }
                let stopAt = pos == 0 ? combined.startIndex : ((combined.firstIndex(of: 0x0A).map { $0 + 1 }) ?? combined.endIndex)
                if pos > 0 && stopAt == combined.endIndex {
                    tail = combined
                    continue
                }
                var scanEnd = combined.endIndex
                while scanEnd > stopAt && out.count < limit {
                    if combined[scanEnd - 1] == 0x0A {
                        scanEnd -= 1
                        continue
                    }
                    var lineStart = scanEnd - 1
                    while lineStart > stopAt && combined[lineStart - 1] != 0x0A {
                        lineStart -= 1
                    }
                    if let entry = try? decoder.decode(MacCapAuditEntry.self, from: Data(combined[lineStart..<scanEnd])) {
                        out.append(entry)
                    }
                    scanEnd = lineStart
                }
                tail = pos > 0 && stopAt > combined.startIndex ? Data(combined[combined.startIndex..<stopAt]) : Data()
            }
        }
        return out
    }
}
