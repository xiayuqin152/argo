import Foundation
#if canImport(Darwin)
import Darwin
#elseif canImport(Glibc)
import Glibc
#endif
#if canImport(Security)
import Security
#endif

/// File-backed local credential store (`0700` directory, `0600` files) with
/// automatic one-time lazy migration from the legacy macOS login keychain.
///
/// Compiled on both macOS and Linux so Linux `swift test` exercises every POSIX
/// permission, symlink, atomic-write, and lazy-migration path.
public final class LocalCredentialStore: @unchecked Sendable {
    public enum Kind: String, Sendable, CaseIterable {
        case gateway = "gateway.cred"
        case tailcat = "tailcat.cred"
    }

    public enum LegacyReadResult: Equatable, Sendable {
        case found(String)
        case missing
        case unavailable(reason: String)
        case failed(String)
    }

    public typealias LegacyRead = @Sendable (_ id: UUID, _ kind: Kind, _ interactive: Bool) -> LegacyReadResult
    public typealias LegacyDelete = @Sendable (_ id: UUID, _ kind: Kind) -> Void

    /// Upper bound on a credential file (Tailcat addresses are at most 32 KiB;
    /// gateway tokens are at most 128 bytes).
    private static let maxCredentialBytes = 64 * 1024

    public static let shared = LocalCredentialStore(
        directory: defaultDirectory(),
        legacyRead: { id, kind, interactive in defaultLegacyRead(id: id, kind: kind, interactive: interactive) },
        legacyDelete: { id, kind in defaultLegacyDelete(id: id, kind: kind) }
    )

    public static func defaultDirectory(fileManager: FileManager = .default) -> URL {
        let base = fileManager.urls(for: .applicationSupportDirectory, in: .userDomainMask).first
            ?? URL(fileURLWithPath: NSHomeDirectory()).appendingPathComponent("Library/Application Support")
        return base.appendingPathComponent("Loom/.loom-credentials", isDirectory: true)
    }

    public let directory: URL
    private let directoryPath: String
    private let legacyRead: LegacyRead
    private let legacyDelete: LegacyDelete
    private let lock = NSLock()
    private var mutations: [String: UInt64] = [:]

    /// Test-only hook invoked inside `writeLocalLocked` right before committing,
    /// so tests can deterministically exercise write-failure legacy preservation.
    var testBeforeWrite: (() throws -> Void)?

    public init(
        directory: URL,
        legacyRead: @escaping LegacyRead = { _, _, _ in .missing },
        legacyDelete: @escaping LegacyDelete = { _, _ in }
    ) {
        let standardized = directory.standardizedFileURL
        self.directory = standardized
        self.directoryPath = Self.trimTrailingSlashes(standardized.path)
        self.legacyRead = legacyRead
        self.legacyDelete = legacyDelete
    }

    public static func fileName(for id: UUID, kind: Kind) -> String {
        "\(id.uuidString.lowercased()).\(kind.rawValue)"
    }

    public func fileURL(for id: UUID, kind: Kind) -> URL {
        directory.appendingPathComponent(Self.fileName(for: id, kind: kind), isDirectory: false)
    }

    /// Atomically saves a credential to `0600` local storage and then
    /// best-effort removes any legacy Keychain item non-interactively.
    public func save(_ value: String, for id: UUID, kind: Kind) throws {
        try lock.withLock {
            try writeLocalLocked(value, for: id, kind: kind)
            bumpMutationLocked(id: id, kind: kind)
        }
        legacyDelete(id, kind)
    }

    /// Reads from local storage first (zero legacy calls when present). When
    /// missing locally, falls back to an interactive legacy read and lazily
    /// migrates valid credentials to local storage, removing the legacy item
    /// only after the local write succeeds.
    public func read(
        _ id: UUID,
        kind: Kind,
        validate: (String) -> Bool = { _ in true }
    ) throws -> String? {
        let (local, gen): (String?, UInt64) = try lock.withLock {
            let value = try readLocalLocked(for: id, kind: kind)
            return (value, mutationLocked(id: id, kind: kind))
        }
        if let local {
            return validate(local) ? local : nil
        }

        switch legacyRead(id, kind, true) {
        case .missing:
            if let raced = try readIfSuperseded(for: id, kind: kind, expectedGeneration: gen, validate: validate) {
                return raced
            }
            return nil
        case .unavailable(let reason), .failed(let reason):
            if let raced = try readIfSuperseded(for: id, kind: kind, expectedGeneration: gen, validate: validate) {
                return raced
            }
            throw LoomError.message("无法从旧钥匙串读取凭据：\(reason)")
        case .found(let token):
            guard validate(token) else { return nil }
            return try migrateLegacy(token, for: id, kind: kind, expectedGeneration: gen, validate: validate)
        }
    }

    /// Reads from local storage first (zero legacy calls when present). When
    /// missing locally, attempts a non-interactive legacy read and lazily
    /// migrates valid credentials, removing the legacy item only after the
    /// local write succeeds.
    public func readNonInteractive(
        _ id: UUID,
        kind: Kind,
        validate: (String) -> Bool = { _ in true }
    ) -> (access: TokenAccess, token: String?) {
        let localResult: Result<(String?, UInt64), Error> = lock.withLock {
            do {
                let value = try readLocalLocked(for: id, kind: kind)
                return .success((value, mutationLocked(id: id, kind: kind)))
            } catch {
                return .failure(error)
            }
        }
        switch localResult {
        case .failure(let error):
            return (.unavailable(reason: error.localizedDescription), nil)
        case .success((let local, let gen)):
            if let local {
                guard validate(local) else { return (.missing, nil) }
                return (.available, local)
            }

            switch legacyRead(id, kind, false) {
            case .missing:
                do {
                    if let raced = try readIfSuperseded(for: id, kind: kind, expectedGeneration: gen, validate: validate) {
                        return raced.map { (.available, $0) } ?? (.missing, nil)
                    }
                    return (.missing, nil)
                } catch {
                    return (.unavailable(reason: error.localizedDescription), nil)
                }
            case .unavailable(let reason), .failed(let reason):
                do {
                    if let raced = try readIfSuperseded(for: id, kind: kind, expectedGeneration: gen, validate: validate) {
                        return raced.map { (.available, $0) } ?? (.missing, nil)
                    }
                    return (.unavailable(reason: reason), nil)
                } catch {
                    return (.unavailable(reason: error.localizedDescription), nil)
                }
            case .found(let token):
                guard validate(token) else { return (.missing, nil) }
                do {
                    if let resolved = try migrateLegacy(
                        token, for: id, kind: kind, expectedGeneration: gen, validate: validate
                    ) {
                        return (.available, resolved)
                    }
                    return (.missing, nil)
                } catch {
                    return (.unavailable(reason: error.localizedDescription), nil)
                }
            }
        }
    }

    /// Removes the local credential file (without following symlinks) and
    /// best-effort removes any legacy Keychain item non-interactively.
    public func delete(_ id: UUID, kind: Kind) {
        lock.withLock {
            deleteLocalLocked(for: id, kind: kind)
            bumpMutationLocked(id: id, kind: kind)
        }
        legacyDelete(id, kind)
    }

    // MARK: - Migration

    /// When a concurrent save/delete/migration ran while `legacyRead` was in
    /// flight, returns `.some(latestValidOrNil)` so the caller honors the newer
    /// local state instead of a stale `.missing`/`.unavailable` legacy result.
    private func readIfSuperseded(
        for id: UUID,
        kind: Kind,
        expectedGeneration: UInt64,
        validate: (String) -> Bool
    ) throws -> String?? {
        try lock.withLock {
            guard mutationLocked(id: id, kind: kind) != expectedGeneration else { return nil }
            let latest = try readLocalLocked(for: id, kind: kind)
            return .some(latest.flatMap { validate($0) ? $0 : nil })
        }
    }

    private func migrateLegacy(
        _ token: String,
        for id: UUID,
        kind: Kind,
        expectedGeneration: UInt64,
        validate: (String) -> Bool
    ) throws -> String? {
        enum Outcome {
            case migrated(String)
            case preservedLegacy(String)
            case superseded(String?)
        }

        let outcome: Outcome = try lock.withLock {
            if mutationLocked(id: id, kind: kind) != expectedGeneration {
                // A concurrent save, delete, or migration won the race: honor
                // the newer local state rather than overwriting or resurrecting.
                let latest = try readLocalLocked(for: id, kind: kind)
                return .superseded(latest.flatMap { validate($0) ? $0 : nil })
            }
            do {
                try writeLocalLocked(token, for: id, kind: kind)
                bumpMutationLocked(id: id, kind: kind)
                return .migrated(token)
            } catch {
                // Preserve the legacy entry when local persistence fails so
                // credentials are never lost.
                return .preservedLegacy(token)
            }
        }

        switch outcome {
        case .migrated(let resolved):
            legacyDelete(id, kind)
            return resolved
        case .preservedLegacy(let resolved):
            return resolved
        case .superseded(let resolved):
            return resolved
        }
    }

    // MARK: - Mutation tracking (lock held)

    private func key(for id: UUID, kind: Kind) -> String {
        Self.fileName(for: id, kind: kind)
    }

    private func mutationLocked(id: UUID, kind: Kind) -> UInt64 {
        mutations[key(for: id, kind: kind)] ?? 0
    }

    private func bumpMutationLocked(id: UUID, kind: Kind) {
        let k = key(for: id, kind: kind)
        mutations[k] = (mutations[k] ?? 0) &+ 1
    }

    // MARK: - Directory validation & creation (lock held)

    /// Ensures the credential directory exists as a real `0700` directory owned
    /// by the current user and returns an open `O_DIRECTORY | O_NOFOLLOW` fd.
    private func ensureDirectoryLocked() throws -> Int32 {
        var st = stat()
        if lstat(directoryPath, &st) == 0 {
            try Self.verifyDirectoryStat(st, action: "访问")
            if (st.st_mode & 0o7777) != 0o700 {
                guard chmod(directoryPath, mode_t(0o700)) == 0 else {
                    throw LoomError.message("无法设置本地凭据目录权限：\(Self.posixMessage(errno))")
                }
            }
        } else {
            let err = errno
            guard err == ENOENT else {
                throw LoomError.message("无法检查本地凭据目录：\(Self.posixMessage(err))")
            }
            let parent = directory.deletingLastPathComponent()
            if !parent.path.isEmpty, parent.path != "/" {
                do {
                    try FileManager.default.createDirectory(at: parent, withIntermediateDirectories: true)
                } catch {
                    throw LoomError.message("无法创建本地凭据上级目录：\(error.localizedDescription)")
                }
            }
            if mkdir(directoryPath, mode_t(0o700)) != 0 && errno != EEXIST {
                throw LoomError.message("无法创建本地凭据目录：\(Self.posixMessage(errno))")
            }
            guard lstat(directoryPath, &st) == 0 else {
                throw LoomError.message("无法检查本地凭据目录：\(Self.posixMessage(errno))")
            }
            try Self.verifyDirectoryStat(st, action: "访问")
            if (st.st_mode & 0o7777) != 0o700 {
                guard chmod(directoryPath, mode_t(0o700)) == 0 else {
                    throw LoomError.message("无法设置本地凭据目录权限：\(Self.posixMessage(errno))")
                }
            }
        }

        let dirFD = Self.sysOpen(directoryPath, O_RDONLY | O_DIRECTORY | O_NOFOLLOW | O_CLOEXEC)
        guard dirFD >= 0 else {
            let err = errno
            if err == ELOOP {
                throw LoomError.message("本地凭据目录是符号链接，已拒绝访问")
            }
            throw LoomError.message("无法打开本地凭据目录：\(Self.posixMessage(err))")
        }

        var opened = stat()
        guard fstat(dirFD, &opened) == 0 else {
            let err = errno
            _ = close(dirFD)
            throw LoomError.message("无法检查本地凭据目录状态：\(Self.posixMessage(err))")
        }
        do {
            try Self.verifyDirectoryStat(opened, action: "访问")
            if (opened.st_mode & 0o7777) != 0o700 {
                guard fchmod(dirFD, mode_t(0o700)) == 0 else {
                    throw LoomError.message("无法设置本地凭据目录权限：\(Self.posixMessage(errno))")
                }
            }
        } catch {
            _ = close(dirFD)
            throw error
        }

        Self.excludeFromBackup(URL(fileURLWithPath: directoryPath, isDirectory: true))
        return dirFD
    }

    /// Opens an existing credential directory for safe reading without creating
    /// it. Returns `nil` when the directory does not exist yet.
    private func openDirectoryForReadLocked() throws -> Int32? {
        var st = stat()
        if lstat(directoryPath, &st) != 0 {
            let err = errno
            if err == ENOENT { return nil }
            throw LoomError.message("无法检查本地凭据目录：\(Self.posixMessage(err))")
        }
        try Self.verifyDirectoryStat(st, action: "读取")

        let dirFD = Self.sysOpen(directoryPath, O_RDONLY | O_DIRECTORY | O_NOFOLLOW | O_CLOEXEC)
        guard dirFD >= 0 else {
            let err = errno
            if err == ENOENT { return nil }
            if err == ELOOP {
                throw LoomError.message("本地凭据目录是符号链接，已拒绝读取")
            }
            throw LoomError.message("无法打开本地凭据目录：\(Self.posixMessage(err))")
        }

        var opened = stat()
        guard fstat(dirFD, &opened) == 0 else {
            let err = errno
            _ = close(dirFD)
            throw LoomError.message("无法检查本地凭据目录状态：\(Self.posixMessage(err))")
        }
        do {
            try Self.verifyDirectoryStat(opened, action: "读取")
            if (opened.st_mode & 0o077) != 0 {
                guard fchmod(dirFD, mode_t(0o700)) == 0 else {
                    throw LoomError.message("本地凭据目录权限不安全且无法收紧：\(Self.posixMessage(errno))")
                }
            }
        } catch {
            _ = close(dirFD)
            throw error
        }
        return dirFD
    }

    private static func verifyDirectoryStat(_ st: stat, action: String) throws {
        let kind = st.st_mode & S_IFMT
        if kind == S_IFLNK {
            throw LoomError.message("本地凭据目录是符号链接，已拒绝\(action)")
        }
        guard kind == S_IFDIR else {
            throw LoomError.message("本地凭据路径不是真实目录，已拒绝\(action)")
        }
        guard st.st_uid == getuid() else {
            throw LoomError.message("本地凭据目录属于其他用户，已拒绝\(action)")
        }
    }

    // MARK: - Atomic file write, safe read, and delete (lock held)

    private func writeLocalLocked(_ value: String, for id: UUID, kind: Kind) throws {
        if let testBeforeWrite {
            try testBeforeWrite()
        }
        let dirFD = try ensureDirectoryLocked()
        defer { _ = close(dirFD) }

        let finalName = Self.fileName(for: id, kind: kind)
        let tmpName = ".\(finalName).tmp.\(UUID().uuidString.lowercased())"
        let fd = tmpName.withCString { namePtr in
            openat(dirFD, namePtr, O_WRONLY | O_CREAT | O_EXCL | O_NOFOLLOW | O_CLOEXEC, mode_t(0o600))
        }
        guard fd >= 0 else {
            throw LoomError.message("无法创建本地凭据临时文件：\(Self.posixMessage(errno))")
        }

        var closed = false
        var committed = false
        defer {
            if !closed { _ = close(fd) }
            if !committed {
                _ = tmpName.withCString { unlinkat(dirFD, $0, 0) }
            }
        }

        guard fchmod(fd, mode_t(0o600)) == 0 else {
            throw LoomError.message("无法设置本地凭据文件权限：\(Self.posixMessage(errno))")
        }

        try Self.writeAll(fd: fd, bytes: Array(value.utf8))

        guard fsync(fd) == 0 else {
            throw LoomError.message("无法同步本地凭据文件：\(Self.posixMessage(errno))")
        }

        closed = true
        guard close(fd) == 0 else {
            throw LoomError.message("无法关闭本地凭据文件：\(Self.posixMessage(errno))")
        }

        Self.excludeFromBackup(URL(fileURLWithPath: directoryPath, isDirectory: true)
            .appendingPathComponent(tmpName, isDirectory: false))

        let renamed = tmpName.withCString { src in
            finalName.withCString { dst in
                renameat(dirFD, src, dirFD, dst)
            }
        }
        guard renamed == 0 else {
            throw LoomError.message("无法保存本地凭据文件：\(Self.posixMessage(errno))")
        }
        committed = true
        _ = fsync(dirFD)
    }

    private func readLocalLocked(for id: UUID, kind: Kind) throws -> String? {
        guard let dirFD = try openDirectoryForReadLocked() else { return nil }
        defer { _ = close(dirFD) }

        let name = Self.fileName(for: id, kind: kind)
        let fd = name.withCString { namePtr in
            openat(dirFD, namePtr, O_RDONLY | O_NOFOLLOW | O_CLOEXEC | O_NONBLOCK)
        }
        guard fd >= 0 else {
            let err = errno
            if err == ENOENT { return nil }
            if err == ELOOP {
                throw LoomError.message("本地凭据文件是符号链接，已拒绝读取")
            }
            throw LoomError.message("无法打开本地凭据文件：\(Self.posixMessage(err))")
        }
        defer { _ = close(fd) }

        var st = stat()
        guard fstat(fd, &st) == 0 else {
            throw LoomError.message("无法检查本地凭据文件状态：\(Self.posixMessage(errno))")
        }
        guard (st.st_mode & S_IFMT) == S_IFREG else {
            throw LoomError.message("本地凭据不是普通文件，已拒绝读取")
        }
        guard st.st_uid == getuid() else {
            throw LoomError.message("本地凭据文件属于其他用户，已拒绝读取")
        }
        guard (st.st_mode & 0o077) == 0 else {
            throw LoomError.message("本地凭据文件权限不安全（允许其他用户访问），已拒绝读取")
        }
        guard st.st_size <= Self.maxCredentialBytes else {
            throw LoomError.message("本地凭据文件过大，已拒绝读取")
        }

        let bytes = try Self.readAll(fd: fd, maxBytes: Self.maxCredentialBytes)
        guard let text = String(bytes: bytes, encoding: .utf8) else {
            throw LoomError.message("本地凭据文件编码损坏")
        }
        return text
    }

    private func deleteLocalLocked(for id: UUID, kind: Kind) {
        var st = stat()
        guard lstat(directoryPath, &st) == 0,
              (st.st_mode & S_IFMT) == S_IFDIR,
              st.st_uid == getuid() else {
            return
        }
        let dirFD = Self.sysOpen(directoryPath, O_RDONLY | O_DIRECTORY | O_NOFOLLOW | O_CLOEXEC)
        guard dirFD >= 0 else { return }
        defer { _ = close(dirFD) }

        var opened = stat()
        guard fstat(dirFD, &opened) == 0,
              (opened.st_mode & S_IFMT) == S_IFDIR,
              opened.st_uid == getuid() else {
            return
        }
        let name = Self.fileName(for: id, kind: kind)
        _ = name.withCString { unlinkat(dirFD, $0, 0) }
    }

    // MARK: - POSIX & platform helpers

    private static func trimTrailingSlashes(_ path: String) -> String {
        var s = path
        while s.count > 1 && s.hasSuffix("/") {
            s.removeLast()
        }
        return s
    }

    private static func sysOpen(_ path: String, _ flags: Int32) -> Int32 {
        #if canImport(Darwin)
        return Darwin.open(path, flags)
        #else
        return Glibc.open(path, flags)
        #endif
    }

    private static func writeAll(fd: Int32, bytes: [UInt8]) throws {
        guard !bytes.isEmpty else { return }
        try bytes.withUnsafeBytes { raw in
            guard let base = raw.baseAddress else { return }
            var offset = 0
            while offset < bytes.count {
                #if canImport(Darwin)
                let written = Darwin.write(fd, base.advanced(by: offset), bytes.count - offset)
                #else
                let written = Glibc.write(fd, base.advanced(by: offset), bytes.count - offset)
                #endif
                if written < 0 {
                    if errno == EINTR { continue }
                    throw LoomError.message("无法写入本地凭据文件：\(posixMessage(errno))")
                }
                if written == 0 {
                    throw LoomError.message("写入本地凭据文件提前结束")
                }
                offset += written
            }
        }
    }

    private static func readAll(fd: Int32, maxBytes: Int) throws -> [UInt8] {
        var out: [UInt8] = []
        var buf = [UInt8](repeating: 0, count: 4096)
        while true {
            let n = buf.withUnsafeMutableBytes { raw -> Int in
                guard let base = raw.baseAddress else { return 0 }
                #if canImport(Darwin)
                return Darwin.read(fd, base, raw.count)
                #else
                return Glibc.read(fd, base, raw.count)
                #endif
            }
            if n < 0 {
                if errno == EINTR { continue }
                throw LoomError.message("无法读取本地凭据文件：\(posixMessage(errno))")
            }
            if n == 0 { break }
            if out.count + n > maxBytes {
                throw LoomError.message("本地凭据文件过大，已拒绝读取")
            }
            out.append(contentsOf: buf[0..<n])
        }
        return out
    }

    private static func excludeFromBackup(_ url: URL) {
        #if canImport(Darwin)
        var target = url
        var values = URLResourceValues()
        values.isExcludedFromBackup = true
        try? target.setResourceValues(values)
        #else
        _ = url
        #endif
    }

    private static func posixMessage(_ code: Int32) -> String {
        if let ptr = strerror(code) {
            return String(cString: ptr)
        }
        return "errno \(code)"
    }

    // MARK: - Default legacy login.keychain-db migration hooks

    #if canImport(Security)
    private static func legacyKeychainQuery(id: UUID, kind: Kind) -> [String: Any] {
        let service: String
        switch kind {
        case .gateway: service = DeviceTokenStore.service
        case .tailcat: service = TailcatCredentialStore.service
        }
        return [
            kSecClass as String: kSecClassGenericPassword,
            kSecAttrService as String: service,
            kSecAttrAccount as String: id.uuidString,
        ]
    }

    static func defaultLegacyRead(id: UUID, kind: Kind, interactive: Bool) -> LegacyReadResult {
        var q = legacyKeychainQuery(id: id, kind: kind)
        q[kSecReturnData as String] = true
        q[kSecMatchLimit as String] = kSecMatchLimitOne
        if !interactive {
            q[kSecUseAuthenticationUI as String] = kSecUseAuthenticationUIFail
        }
        var item: CFTypeRef?
        let status = SecItemCopyMatching(q as CFDictionary, &item)
        if status == errSecItemNotFound { return .missing }
        guard status == errSecSuccess, let data = item as? Data else {
            let reason = (SecCopyErrorMessageString(status, nil) as String?) ?? "OSStatus \(status)"
            return interactive ? .failed(reason) : .unavailable(reason: reason)
        }
        return .found(String(decoding: data, as: UTF8.self))
    }

    static func defaultLegacyDelete(id: UUID, kind: Kind) {
        var q = legacyKeychainQuery(id: id, kind: kind)
        q[kSecUseAuthenticationUI as String] = kSecUseAuthenticationUIFail
        _ = SecItemDelete(q as CFDictionary)
    }
    #else
    static func defaultLegacyRead(id: UUID, kind: Kind, interactive: Bool) -> LegacyReadResult {
        .missing
    }

    static func defaultLegacyDelete(id: UUID, kind: Kind) {}
    #endif
}
