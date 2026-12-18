import Foundation
#if canImport(FoundationNetworking)
import FoundationNetworking
#endif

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

    /// Runs `perform` for an unrecorded `scopeID`, persisting the interrupted
    /// placeholder beforehand and the completed receipt afterward unless
    /// `isClosed()` became true (permanent host removal or app shutdown), so a
    /// deleted host's journal is never recreated. Transient disconnects
    /// (`stop()`) leave `isClosed() == false`, preserving completed receipt
    /// persistence for the next reconnect ACK.
    @MainActor
    public func recordPurge(
        scopeID: String,
        hostID: UUID,
        into saved: inout [String: DomainCleanupReceipt],
        isClosed: @MainActor () -> Bool,
        perform: @MainActor () async -> DomainCleanupReceipt
    ) async throws -> DomainCleanupReceipt {
        if let previous = saved[scopeID] { return previous }
        guard !isClosed() else { throw CancellationError() }
        saved[scopeID] = DomainCleanupReceipt(
            id: scopeID,
            client: hostID.uuidString,
            records: 0,
            cookies: 0,
            tabs: 0,
            keychain: 0,
            error: "Mac 清理执行中断，部分结果未知；未重复删除。需要再次清理时请重新确认。"
        )
        try save(saved) // abort before any deletion if persistence fails
        let receipt = await perform()
        guard !isClosed() else { throw CancellationError() }
        saved[scopeID] = receipt
        try save(saved)
        return receipt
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

/// Strictly serialized, generation-tracked drain coordinator for
/// `DomainCleanupConsumer`. Keeps at most one `work` invocation in flight so a
/// reconnect drain can never overlap an unwinding non-cancellable purge and read
/// its interrupted journal placeholder, suppresses cancellation and stale
/// generation errors, and permanently closes on `shutdown()`.
@MainActor
public final class DomainCleanupDrainCoordinator {
    public typealias Endpoint = (port: Int, token: String)
    public typealias IsCurrent = @MainActor () -> Bool
    public typealias Work = @MainActor (_ port: Int, _ token: String, _ isCurrent: @escaping IsCurrent) async throws -> Void
    public typealias ErrorHandler = @MainActor (_ error: Error) -> Void
    public typealias ShutdownHandler = @MainActor () -> Void

    private let work: Work
    private let onError: ErrorHandler
    private let onShutdown: ShutdownHandler
    private var generation = 0
    private var closed = false
    private var task: Task<Void, Never>?
    private var requested = false
    private var connection: Endpoint?

    public var isClosed: Bool { closed }
    public var isRunning: Bool { task != nil }

    public init(
        work: @escaping Work,
        onError: @escaping ErrorHandler,
        onShutdown: @escaping ShutdownHandler = {}
    ) {
        self.work = work
        self.onError = onError
        self.onShutdown = onShutdown
    }

    public static func isCancellation(_ error: Error) -> Bool {
        if error is CancellationError { return true }
        if (error as? URLError)?.code == .cancelled { return true }
        let nsError = error as NSError
        return nsError.domain == NSURLErrorDomain && nsError.code == NSURLErrorCancelled
    }

    public func drain(port: Int, token: String) {
        guard !closed else { return }
        connection = (port, token)
        requested = true
        guard task == nil else { return }
        startTask()
    }

    public func stop() {
        generation += 1
        requested = false
        connection = nil
        task?.cancel()
    }

    public func shutdown() {
        let wasClosed = closed
        closed = true
        stop()
        if !wasClosed {
            onShutdown()
        }
    }

    private func startTask() {
        let gen = generation
        task = Task { @MainActor [weak self] in
            defer {
                if let self {
                    self.task = nil
                    if !self.closed && self.requested && self.connection != nil {
                        self.startTask()
                    }
                }
            }
            while true {
                guard let self, !self.closed, self.requested, self.generation == gen, !Task.isCancelled else {
                    return
                }
                self.requested = false
                guard let current = self.connection else { return }
                let work = self.work
                let onError = self.onError
                let isCurrent: IsCurrent = { [weak self] in
                    guard let self else { return false }
                    return !self.closed && self.generation == gen && !Task.isCancelled
                }
                do {
                    try await work(current.port, current.token, isCurrent)
                } catch {
                    if isCurrent() && !Self.isCancellation(error) {
                        onError(error)
                    }
                }
            }
        }
    }
}
