import Foundation

/// Notes the Mac shell adds to 性能诊断. A damaged local preference is not a
/// crash, but it must not disappear: the key is backed up, logged once and
/// reported with the other numbers the page's performance sample collects.
public final class ShellDiagnostics: @unchecked Sendable {
    public static let shared = ShellDiagnostics()
    public static let maxNotes = 20

    private let lock = NSLock()
    private var notes: [String] = []

    public init() {}

    /// Keeps `text` once. Returns true when it was new, which is when the
    /// caller writes its one NSLog line.
    @discardableResult
    public func note(_ text: String) -> Bool {
        guard !text.isEmpty else { return false }
        lock.lock(); defer { lock.unlock() }
        guard !notes.contains(text) else { return false }
        notes.append(text)
        if notes.count > Self.maxNotes { notes.removeFirst(notes.count - Self.maxNotes) }
        return true
    }

    public func snapshot() -> [String] {
        lock.lock(); defer { lock.unlock() }
        return notes
    }

    public func removeAll() {
        lock.lock(); defer { lock.unlock() }
        notes.removeAll()
    }
}

/// UserDefaults values decoded from JSON. A value that does not decode is
/// backed up byte-for-byte under `<key>.corrupt`, logged once and reported to
/// 性能诊断, then read as empty (S-12: a decode failure is not silently the
/// default value).
public enum CorruptPreference {
    public static func decode<T: Decodable>(_ type: T.Type, raw: Data?, key: String,
                                            defaults: UserDefaults,
                                            diagnostics: ShellDiagnostics = .shared) -> T? {
        guard let raw else { return nil }
        do {
            return try JSONDecoder().decode(T.self, from: raw)
        } catch {
            let backupKey = key + ".corrupt"
            defaults.set(raw, forKey: backupKey)
            // The bytes are safe in the backup; drop the unreadable value so
            // every later read does not decode (and diagnose) it again.
            defaults.removeObject(forKey: key)
            let message = "本地偏好 \(key) 解码失败，原值已备份到 \(backupKey)；本次按空值继续。"
            if diagnostics.note(message) { NSLog("Argo: %@", message) }
            return nil
        }
    }
}
