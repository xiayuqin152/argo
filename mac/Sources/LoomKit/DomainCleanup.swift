import Foundation

/// The immutable scope of a user-confirmed daemon purge. Never infer defaults
/// from a missing field: a malformed request performs no local deletion.
public struct DomainCleanupRequest: Codable, Sendable {
    public let id: String
    public let version: Int
    public let domains: [String]
    public let browserData: Bool
    public let browserTabs: Bool
    public let keychain: Bool

    public var isValid: Bool {
        guard version == 1, id.range(of: "^[A-Za-z0-9][A-Za-z0-9._-]{0,119}$", options: .regularExpression) != nil, !domains.isEmpty else { return false }
        return domains.allSatisfy { domain in
            domain == domain.lowercased() && domain.range(of: "^[a-z0-9]([a-z0-9-]*[a-z0-9])?(\\.[a-z0-9]([a-z0-9-]*[a-z0-9])?)+$", options: .regularExpression) != nil
        }
    }
    /// Internal entries need an explicit Loom service namespace. Other apps'
    /// credentials and Loom's gateway pairing token are outside this cleanup.
    public static func ownsCredential(service: String) -> Bool {
        service.hasPrefix("dev.loom.Loom.internal.")
    }
    public static func matches(_ host: String, domains: [String]) -> Bool {
        var name = host.lowercased()
        if name.hasSuffix(".") { name.removeLast() }
        return !name.isEmpty && domains.contains { name == $0 || name.hasSuffix("." + $0) }
    }
}
public struct DomainCleanupReceipt: Codable, Sendable {
    public let id: String
    public let client: String
    public let records: Int
    public let cookies: Int
    public let tabs: Int
    public let keychain: Int
    public let error: String?

    public init(id: String, client: String, records: Int, cookies: Int, tabs: Int, keychain: Int, error: String?) {
        self.id = id; self.client = client; self.records = records; self.cookies = cookies
        self.tabs = tabs; self.keychain = keychain; self.error = error
    }
}
public struct DomainCleanupState: Codable, Sendable {
    public let pending: [DomainCleanupRequest]
    public let receipts: [DomainCleanupReceipt]
}

/// Private, atomic outcomes. A saved interrupted result prevents replay after
/// a crash during website/keychain deletion, whose effects cannot be rolled back.
public struct DomainCleanupJournal {
    public let file: URL
    public init(file: URL) { self.file = file }

    /// The per-host journal path (`Application Support/Loom/domain-cleanup/<id>.json`).
    /// The same file `DomainCleanupConsumer` writes, so deleting a host removes
    /// the interrupted-purge record with it.
    public static func file(host: UUID, fileManager: FileManager = .default) -> URL {
        let support = (try? fileManager.url(for: .applicationSupportDirectory, in: .userDomainMask,
                                            appropriateFor: nil, create: false))
            ?? fileManager.homeDirectoryForCurrentUser.appendingPathComponent("Library/Application Support")
        return support.appendingPathComponent("Loom/domain-cleanup/\(host.uuidString).json")
    }

    /// Forgets this host's journal. Missing is already the desired state; any
    /// other error is returned so the caller can tell the user.
    public func delete() throws {
        do {
            try FileManager.default.removeItem(at: file)
        } catch let error as NSError where error.domain == NSCocoaErrorDomain
            && error.code == NSFileNoSuchFileError {
            return
        }
    }

    public func load() throws -> [String: DomainCleanupReceipt] {
        guard FileManager.default.fileExists(atPath: file.path) else { return [:] }
        return try JSONDecoder().decode([String: DomainCleanupReceipt].self, from: Data(contentsOf: file))
    }
    public func save(_ receipts: [String: DomainCleanupReceipt]) throws {
        try FileManager.default.createDirectory(at: file.deletingLastPathComponent(), withIntermediateDirectories: true, attributes: [.posixPermissions: 0o700])
        try JSONEncoder().encode(receipts).write(to: file, options: .atomic)
        try FileManager.default.setAttributes([.posixPermissions: 0o600], ofItemAtPath: file.path)
    }
}

/// Edits only the old Mac tab archive during an explicitly confirmed purge.
/// It does not restore tabs, allocate ids, migrate scopes or open a WK runtime.
public enum LegacyBrowserTabsCleanup {
    public static func defaultsKey(host: UUID) -> String { "loom.browser.tabs.\(host.uuidString)" }

    public static func removingDomains(_ domains: [String], from data: Data) throws -> (data: Data, removed: Int) {
        guard var saved = try JSONSerialization.jsonObject(with: data) as? [String: Any],
              let tabs = saved["tabs"] as? [[String: Any]] else {
            throw LoomError.message("旧标签记录格式错误，已保留原数据")
        }
        let selected: ([String: Any]) -> Bool = { tab in
            guard let raw = tab["url"] as? String, let url = URL(string: raw),
                  ["http", "https"].contains(url.scheme?.lowercased() ?? ""), let host = url.host else { return false }
            return DomainCleanupRequest.matches(host, domains: domains)
        }
        let removed = tabs.filter(selected)
        guard !removed.isEmpty else { return (data, 0) }
        // Filter the original objects so unrelated records and archive metadata
        // retain all their fields. Id allocation belongs solely to the server.
        saved["tabs"] = tabs.filter { !selected($0) }
        if let active = saved["activeID"] as? String, removed.contains(where: { $0["id"] as? String == active }) {
            saved.removeValue(forKey: "activeID")
        }
        return (try JSONSerialization.data(withJSONObject: saved), removed.count)
    }
}
