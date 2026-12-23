import Foundation
#if canImport(Darwin)
import Darwin
#elseif canImport(Glibc)
import Glibc
#endif

/// The saved dev-machine list `loom.hosts` (D68, BG162-01): a JSON array of
/// hosts, with its schema version in `loom.hosts.version` (absent = 0, the
/// lists older Argo wrote; the 0→1 step only records the version). The array
/// itself keeps its shape so an older Argo after a rollback still reads it.
/// Each entry decodes on its own:
/// - an entry this Argo cannot read — damaged, or carrying a transport/runtime
///   value only a newer Argo knows (a rollback) — is kept exactly as stored,
///   written back on every save and shown in 「连接」 (`unreadable`); the other
///   hosts keep working with their ids, ports, layouts and cookies;
/// - a list with a higher version opens read-only and is never rewritten;
/// - a record that is not a list at all is kept untouched and read-only until
///   the user chooses 「备份并重置」 (`backupAndReset`).
/// Nothing is deleted or reset without the user.
public final class HostArchive {
    public static let version = 1
    public var versionKey: String { key + ".version" }

    /// An entry kept as stored because this Argo cannot read it.
    public struct Unreadable: Equatable {
        public let id: UUID?
        public let name: String
        public let reason: String
        /// It names a value from a newer Argo (it will work again after an upgrade).
        public let newer: Bool
        /// It is the 「本地」 entry (`runtime: "local"`), see `localStandIn`.
        public let isLocal: Bool
    }

    public private(set) var hosts: [LoomHost]
    public private(set) var unreadable: [Unreadable] = []
    public private(set) var loadError: String?
    /// The whole record is not a list (the 「备份并重置」 case), not just newer.
    public private(set) var listUnreadable = false
    public let recoveryNotice: String?
    private var kept: [Any] = []
    /// The id of this run's stand-in for an unreadable 「本地」 entry.
    private var standInID: UUID?
    private let defaults: UserDefaults
    private let key: String
    private let backupDirectory: URL

    public init(defaults: UserDefaults, key: String = "loom.hosts", backupDirectory: URL? = nil) {
        self.defaults = defaults
        self.key = key
        self.backupDirectory = backupDirectory ?? LocalRuntimePaths.applicationSupport().runtime.deletingLastPathComponent()
        hosts = []
        guard let value = defaults.object(forKey: key) else {
            loadError = nil
            recoveryNotice = nil
            return
        }
        let entries: [Any]
        let stored = defaults.integer(forKey: key + ".version")
        let newerVersionError = stored > Self.version
            ? "远程列表由更新版本的 Argo 保存（版本 \(stored)），本版本只读打开；升级 Argo 后才能修改远程"
            : nil
        do {
            guard let data = value as? Data else { throw LoomError.message("记录不是 Data 类型") }
            let root = try JSONSerialization.jsonObject(with: data, options: [.fragmentsAllowed])
            guard let list = root as? [Any] else { throw LoomError.message("不是远程列表") }
            entries = list
        } catch {
            // A newer format may no longer be an array. It remains read-only.
            loadError = newerVersionError ?? "远程列表记录读不懂（\(Self.decodeReason(error))），已原样保留，暂时不能保存远程；在「连接」里可以「备份并重置」"
            listUnreadable = newerVersionError == nil
            recoveryNotice = nil
            return
        }
        // A readable UUID remains reserved even when the remote entry's other
        // fields are damaged or belong to a newer version.
        let remoteIDs = Set(entries.compactMap(Self.remoteID(in:)))
        var needsIndependentLocal = false
        for entry in entries {
            do {
                let bytes = try JSONSerialization.data(withJSONObject: entry, options: [.fragmentsAllowed])
                let host = try JSONDecoder().decode(LoomHost.self, from: bytes)
                if host.isLocal, remoteIDs.contains(host.id) {
                    needsIndependentLocal = true
                } else {
                    hosts.append(host)
                }
            } catch {
                let note = Self.describe(entry, error)
                if note.isLocal, let id = note.id, remoteIDs.contains(id) {
                    needsIndependentLocal = true
                }
                kept.append(entry)
                unreadable.append(note)
            }
        }
        let replacedLocal = needsIndependentLocal && LocalHostIdentity.local(in: hosts) == nil
        if replacedLocal {
            // Save this as a regular local host on the next write, including
            // when the conflicting remote is removed before the broken local.
            hosts.insert(LoomHost.local(), at: 0)
        }
        loadError = newerVersionError
        let notices: [String?] = [
            replacedLocal ? "本地原 ID 已由远程记录使用，本地已获得独立 ID。" : nil,
            unreadable.isEmpty ? nil : "\(unreadable.count) 台远程记录读不懂，已原样保留，其余远程照常可用（在「连接」里查看）",
        ]
        let notice = notices.compactMap { $0 }.joined(separator: " ")
        recoveryNotice = notice.isEmpty ? nil : notice
    }

    public func requireWritable() throws {
        if let loadError { throw LoomError.message(loadError) }
    }

    /// BG187-02: when the 「本地」 entry itself is unreadable, the app must not
    /// create a second local host. A stand-in can reuse an unclaimed id to
    /// retain layouts, cookies and page data. It stays out of saves while the
    /// original is kept, then becomes permanent when the broken entry is removed.
    public func localStandIn() -> LoomHost? {
        guard LocalHostIdentity.local(in: hosts) == nil, let entry = unreadable.first(where: \.isLocal) else { return nil }
        let id = standInID ?? entry.id ?? UUID()
        standInID = id
        return LoomHost.local(id: id)
    }

    /// Writes the hosts and, unchanged, every entry kept as unreadable.
    public func save(_ hosts: [LoomHost]) throws {
        try requireWritable()
        let savedRemoteIDs = self.hosts.lazy.filter { !$0.isLocal }.map(\.id)
        let unreadableRemoteIDs = unreadable.lazy.filter { !$0.isLocal }.compactMap(\.id)
        try Self.requireDistinctLocalIdentity(hosts, reserving: Set(savedRemoteIDs).union(unreadableRemoteIDs))
        let keptLocal = unreadable.contains(where: \.isLocal)
        let written = hosts.filter { !(keptLocal && $0.isLocal && $0.id == standInID) }
        try write(written, preserving: kept)
        self.hosts = hosts
    }

    private func write(_ hosts: [LoomHost], preserving entries: [Any]) throws {
        let encoded = try hosts.map { try JSONSerialization.jsonObject(with: JSONEncoder().encode($0)) }
        let data = try JSONSerialization.data(withJSONObject: encoded + entries, options: [.sortedKeys])
        defaults.set(data, forKey: key)
        defaults.set(Self.version, forKey: versionKey)
    }

    private static func requireDistinctLocalIdentity(_ hosts: [LoomHost], reserving reserved: Set<UUID> = []) throws {
        let remoteIDs = reserved.union(hosts.lazy.filter { !$0.isLocal }.map(\.id))
        guard !hosts.contains(where: { $0.isLocal && remoteIDs.contains($0.id) }) else {
            throw LoomError.message("本地与远程记录使用同一个 ID，请先恢复本地的独立身份。")
        }
    }

    /// The user removes one unreadable entry from 「连接」.
    public func removeUnreadable(at index: Int) throws {
        try requireWritable()
        guard kept.indices.contains(index) else { return }
        // Resolve the stand-in while the original id is still available.
        // A previous save may already have recorded it with a new port.
        var updated = hosts
        if unreadable[index].isLocal, let standIn = localStandIn() {
            updated.insert(standIn, at: 0)
        }
        let entry = kept.remove(at: index)
        let note = unreadable.remove(at: index)
        do { try save(updated) } catch {
            kept.insert(entry, at: index)
            unreadable.insert(note, at: index)
            throw error
        }
    }

    /// 「备份并重置」 for a record that is not a list: the original goes to a
    /// private backup file first. Keep the local host already running against
    /// this read-only archive so its session and layout keep the same UUID.
    @discardableResult
    public func backupAndReset(keepingLocalFrom currentHosts: [LoomHost] = []) throws -> URL {
        guard listUnreadable, let value = defaults.object(forKey: key) else {
            throw LoomError.message("没有可备份并重置的损坏远程列表。")
        }
        try Self.requireDistinctLocalIdentity(currentHosts)
        let url: URL
        do { url = try Self.backup(value, in: backupDirectory) } catch {
            throw LoomError.message("备份远程列表到 \(backupDirectory.path) 失败：\(error.localizedDescription)。原记录保持不变。")
        }
        if let local = LocalHostIdentity.local(in: currentHosts) {
            try write([local], preserving: [])
            hosts = [local]
        } else {
            defaults.removeObject(forKey: key)
            defaults.removeObject(forKey: versionKey)
            hosts = []
        }
        kept = []
        unreadable = []
        loadError = nil
        listUnreadable = false
        return url
    }

    private static func remoteID(in entry: Any) -> UUID? {
        guard let object = entry as? [String: Any], object["runtime"] as? String != "local",
              let id = object["id"] as? String else { return nil }
        return UUID(uuidString: id)
    }

    private static func describe(_ entry: Any, _ error: Error) -> Unreadable {
        let object = entry as? [String: Any]
        let id = (object?["id"] as? String).flatMap(UUID.init(uuidString:))
        let name = (object?["name"] as? String).flatMap { $0.isEmpty ? nil : $0 } ?? (object?["address"] as? String) ?? "未命名"
        var newer = false
        var field = ""
        if case DecodingError.dataCorrupted(let context) = error, let last = context.codingPath.last?.stringValue,
           last == "transport" || last == "runtime" {
            newer = true
            field = "\(last)=\(object?[last] ?? "")"
        }
        let reason = newer
            ? "这条记录由更新版本的 Argo 写入（\(field)），本版本无法使用，已原样保留；升级 Argo 后恢复"
            : "记录损坏（\(decodeReason(error))），已原样保留"
        let isLocal = object?["runtime"] as? String == "local"
        let note = isLocal ? reason + "。本地会使用独立 ID，删除这条记录后会保存本地" : reason
        return Unreadable(id: id, name: name, reason: note, newer: newer, isLocal: isLocal)
    }

    private static func backup(_ value: Any, in directory: URL) throws -> URL {
        let data: Data
        let suffix: String
        if let original = value as? Data {
            data = original
            suffix = "data"
        } else {
            // Preserve the original property-list value, including its type.
            data = try PropertyListSerialization.data(fromPropertyList: value, format: .binary, options: 0)
            suffix = "plist"
        }
        let formatter = DateFormatter()
        formatter.locale = Locale(identifier: "en_US_POSIX")
        formatter.timeZone = TimeZone(secondsFromGMT: 0)
        formatter.dateFormat = "yyyyMMdd'T'HHmmss.SSS'Z'"
        let name = "hosts.invalid-\(formatter.string(from: Date()))-\(UUID().uuidString).\(suffix)"
        let url = directory.appendingPathComponent(name)
        try FileManager.default.createDirectory(at: directory, withIntermediateDirectories: true,
                                                attributes: [.posixPermissions: 0o700])
        // Exclusive creation never overwrites an earlier backup or follows a
        // file symlink. The original preferences remain until sync and close.
        let fd = open(url.path, O_WRONLY | O_CREAT | O_EXCL | O_CLOEXEC, 0o600)
        guard fd >= 0 else { throw NSError(domain: NSPOSIXErrorDomain, code: Int(errno)) }
        let handle = FileHandle(fileDescriptor: fd, closeOnDealloc: true)
        do {
            guard fchmod(fd, 0o600) == 0 else { throw NSError(domain: NSPOSIXErrorDomain, code: Int(errno)) }
            try handle.write(contentsOf: data)
            try handle.synchronize()
            try handle.close()
            return url
        } catch {
            try? handle.close()
            try? FileManager.default.removeItem(at: url)
            throw error
        }
    }

    private static func decodeReason(_ error: Error) -> String {
        switch error {
        case DecodingError.dataCorrupted(let context):
            return "数据无法解析：\(context.debugDescription)"
        case DecodingError.typeMismatch(_, let context):
            return "类型错误：\(context.debugDescription)"
        case DecodingError.valueNotFound(_, let context):
            return "缺少有效值：\(context.debugDescription)"
        case DecodingError.keyNotFound(let key, _):
            return "缺少字段 \(key.stringValue)"
        default:
            return error.localizedDescription
        }
    }
}
