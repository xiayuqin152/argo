import Dispatch
import Foundation
import XCTest
@testable import LoomKit
#if canImport(Darwin)
import Darwin
#elseif canImport(Glibc)
import Glibc
#endif

private final class MockLegacyStore: @unchecked Sendable {
    private let lock = NSLock()
    private var items: [String: String] = [:]
    private var requireInteractionKeys: Set<String> = []
    private var readErrorKeys: [String: String] = [:]
    private var _readCalls: [(id: UUID, kind: LocalCredentialStore.Kind, interactive: Bool)] = []
    private var _deleteCalls: [(id: UUID, kind: LocalCredentialStore.Kind)] = []
    var onRead: (@Sendable (_ id: UUID, _ kind: LocalCredentialStore.Kind, _ interactive: Bool) -> Void)?
    var onDelete: (@Sendable (_ id: UUID, _ kind: LocalCredentialStore.Kind) -> Void)?
    var readBeforeHook = false

    private func key(_ id: UUID, _ kind: LocalCredentialStore.Kind) -> String {
        "\(id.uuidString):\(kind.rawValue)"
    }

    func seed(_ value: String, for id: UUID, kind: LocalCredentialStore.Kind, requiresInteraction: Bool = false) {
        lock.withLock {
            let k = key(id, kind)
            items[k] = value
            if requiresInteraction {
                requireInteractionKeys.insert(k)
            } else {
                requireInteractionKeys.remove(k)
            }
        }
    }

    func setReadError(_ message: String, for id: UUID, kind: LocalCredentialStore.Kind) {
        lock.withLock { readErrorKeys[key(id, kind)] = message }
    }

    func value(for id: UUID, kind: LocalCredentialStore.Kind) -> String? {
        lock.withLock { items[key(id, kind)] }
    }

    var readCount: Int { lock.withLock { _readCalls.count } }
    var deleteCount: Int { lock.withLock { _deleteCalls.count } }
    var readCalls: [(id: UUID, kind: LocalCredentialStore.Kind, interactive: Bool)] {
        lock.withLock { _readCalls }
    }
    var deleteCalls: [(id: UUID, kind: LocalCredentialStore.Kind)] {
        lock.withLock { _deleteCalls }
    }

    private func readLocked(_ id: UUID, _ kind: LocalCredentialStore.Kind, _ interactive: Bool) -> LocalCredentialStore.LegacyReadResult {
        let k = key(id, kind)
        if let err = readErrorKeys[k] {
            return interactive ? .failed(err) : .unavailable(reason: err)
        }
        guard let val = items[k] else { return .missing }
        if !interactive && requireInteractionKeys.contains(k) {
            return .unavailable(reason: "User interaction is not allowed.")
        }
        return .found(val)
    }

    func read(_ id: UUID, _ kind: LocalCredentialStore.Kind, _ interactive: Bool) -> LocalCredentialStore.LegacyReadResult {
        let (hook, earlyResult): ((@Sendable (UUID, LocalCredentialStore.Kind, Bool) -> Void)?, LocalCredentialStore.LegacyReadResult?) = lock.withLock {
            _readCalls.append((id, kind, interactive))
            return (onRead, readBeforeHook ? readLocked(id, kind, interactive) : nil)
        }
        hook?(id, kind, interactive)
        if let earlyResult { return earlyResult }
        return lock.withLock { readLocked(id, kind, interactive) }
    }

    func delete(_ id: UUID, _ kind: LocalCredentialStore.Kind) {
        let hook = lock.withLock { onDelete }
        hook?(id, kind)
        lock.withLock {
            _deleteCalls.append((id, kind))
            let k = key(id, kind)
            items.removeValue(forKey: k)
            requireInteractionKeys.remove(k)
        }
    }
}

final class LocalCredentialStoreTests: XCTestCase {
    private let validGatewayToken = String(repeating: "a", count: 48)
    private let validGatewayToken2 = String(repeating: "b", count: 48)
    private let validTailcatAddress = "tc" + String(repeating: "Z", count: 80)
    private let validTailcatAddress2 = "tc" + String(repeating: "Y", count: 80)

    private func makeTempRoot() throws -> URL {
        let dir = FileManager.default.temporaryDirectory
            .appendingPathComponent("argo-local-cred-test-\(UUID().uuidString)", isDirectory: true)
        try FileManager.default.createDirectory(at: dir, withIntermediateDirectories: true)
        return dir
    }

    private func fileStat(_ path: String) throws -> stat {
        var st = stat()
        guard lstat(path, &st) == 0 else {
            throw NSError(domain: NSPOSIXErrorDomain, code: Int(errno))
        }
        return st
    }

    private func makeStore(directory: URL, legacy: MockLegacyStore) -> LocalCredentialStore {
        LocalCredentialStore(
            directory: directory,
            legacyRead: { id, kind, interactive in legacy.read(id, kind, interactive) },
            legacyDelete: { id, kind in legacy.delete(id, kind) }
        )
    }

    // MARK: - Modes, naming, and default directory

    func testDefaultDirectoryFollowsApplicationSupportConvention() {
        let url = LocalCredentialStore.defaultDirectory()
        let layouts = HostLayoutStore().directory
        XCTAssertEqual(
            url.deletingLastPathComponent().standardizedFileURL,
            layouts.deletingLastPathComponent().standardizedFileURL,
            "credentials dir must share the Application Support/Loom root with HostLayoutStore"
        )
        #if os(macOS)
        XCTAssertTrue(
            url.path.hasSuffix("/Library/Application Support/Loom/.loom-credentials"),
            "unexpected macOS default credential path: \(url.path)"
        )
        #else
        XCTAssertTrue(
            url.path.hasSuffix("/Loom/.loom-credentials"),
            "unexpected default credential path: \(url.path)"
        )
        #endif
    }

    func testModes0700And0600AndFileNamingAndLooseDirTightening() throws {
        let root = try makeTempRoot()
        defer { try? FileManager.default.removeItem(at: root) }

        let credDir = root.appendingPathComponent(".loom-credentials", isDirectory: true)
        let store = LocalCredentialStore(directory: credDir)
        let hostID = UUID()

        try store.save(validGatewayToken, for: hostID, kind: .gateway)
        try store.save(validTailcatAddress, for: hostID, kind: .tailcat)

        let dirStat = try fileStat(credDir.path)
        XCTAssertEqual(dirStat.st_mode & S_IFMT, S_IFDIR)
        XCTAssertEqual(dirStat.st_mode & 0o777, 0o700)

        let gwURL = credDir.appendingPathComponent("\(hostID.uuidString.lowercased()).gateway.cred")
        let tcURL = credDir.appendingPathComponent("\(hostID.uuidString.lowercased()).tailcat.cred")
        XCTAssertEqual(store.fileURL(for: hostID, kind: .gateway).path, gwURL.path)
        XCTAssertEqual(store.fileURL(for: hostID, kind: .tailcat).path, tcURL.path)

        let gwStat = try fileStat(gwURL.path)
        XCTAssertEqual(gwStat.st_mode & S_IFMT, S_IFREG)
        XCTAssertEqual(gwStat.st_mode & 0o777, 0o600)

        let tcStat = try fileStat(tcURL.path)
        XCTAssertEqual(tcStat.st_mode & S_IFMT, S_IFREG)
        XCTAssertEqual(tcStat.st_mode & 0o777, 0o600)

        XCTAssertEqual(try store.read(hostID, kind: .gateway), validGatewayToken)
        XCTAssertEqual(try store.read(hostID, kind: .tailcat), validTailcatAddress)

        // Loosening the directory to 0755 is tightened back to 0700 on next save.
        XCTAssertEqual(chmod(credDir.path, 0o755), 0)
        try store.save(validGatewayToken2, for: hostID, kind: .gateway)
        XCTAssertEqual(try fileStat(credDir.path).st_mode & 0o777, 0o700)

        // Loosening the directory to 0755 is also tightened on read.
        XCTAssertEqual(chmod(credDir.path, 0o755), 0)
        XCTAssertEqual(try store.read(hostID, kind: .gateway), validGatewayToken2)
        XCTAssertEqual(try fileStat(credDir.path).st_mode & 0o777, 0o700)

        #if canImport(Darwin)
        let dirValues = try credDir.resourceValues(forKeys: [.isExcludedFromBackupKey])
        XCTAssertEqual(dirValues.isExcludedFromBackup, true)
        let fileValues = try gwURL.resourceValues(forKeys: [.isExcludedFromBackupKey])
        XCTAssertEqual(fileValues.isExcludedFromBackup, true)
        #endif
    }

    // MARK: - Symlink & non-regular file rejection

    func testSymlinkDirectoryIsRejectedOnSaveReadAndDelete() throws {
        let root = try makeTempRoot()
        defer { try? FileManager.default.removeItem(at: root) }

        let targetDir = root.appendingPathComponent("real-target", isDirectory: true)
        try FileManager.default.createDirectory(at: targetDir, withIntermediateDirectories: true)
        XCTAssertEqual(chmod(targetDir.path, 0o700), 0)

        let hostID = UUID()
        let targetFile = targetDir.appendingPathComponent(LocalCredentialStore.fileName(for: hostID, kind: .gateway))
        try Data(validGatewayToken.utf8).write(to: targetFile)
        XCTAssertEqual(chmod(targetFile.path, 0o600), 0)

        let symlinkDir = root.appendingPathComponent(".loom-credentials", isDirectory: true)
        try FileManager.default.createSymbolicLink(atPath: symlinkDir.path, withDestinationPath: targetDir.path)

        let legacy = MockLegacyStore()
        legacy.seed(validGatewayToken2, for: hostID, kind: .gateway)
        let store = makeStore(directory: symlinkDir, legacy: legacy)

        XCTAssertThrowsError(try store.save(validGatewayToken2, for: hostID, kind: .gateway)) { error in
            XCTAssertTrue(error.localizedDescription.contains("符号链接"), error.localizedDescription)
        }
        XCTAssertThrowsError(try store.read(hostID, kind: .gateway)) { error in
            XCTAssertTrue(error.localizedDescription.contains("符号链接"), error.localizedDescription)
        }
        let nonInteractive = store.readNonInteractive(hostID, kind: .gateway)
        if case .unavailable(let reason) = nonInteractive.access {
            XCTAssertTrue(reason.contains("符号链接"), reason)
        } else {
            XCTFail("expected unavailable for symlink dir, got \(nonInteractive.access)")
        }
        XCTAssertNil(nonInteractive.token)
        XCTAssertEqual(legacy.readCount, 0, "unsafe local dir must not silently fall back to legacy")

        // delete must not traverse the symlink to remove targetFile.
        store.delete(hostID, kind: .gateway)
        XCTAssertTrue(FileManager.default.fileExists(atPath: targetFile.path))
        XCTAssertEqual(try String(contentsOf: targetFile, encoding: .utf8), validGatewayToken)
    }

    func testPreExistingLooseDirectoryTightenedViaFchmodAndSymlinkTargetsNeverChmodded() throws {
        let root = try makeTempRoot()
        defer { try? FileManager.default.removeItem(at: root) }

        let hostID = UUID()

        // 1. Pre-existing loose directory (0755) is tightened to 0700 on first save via fchmod.
        let looseDir = root.appendingPathComponent("preexisting-loose", isDirectory: true)
        try FileManager.default.createDirectory(at: looseDir, withIntermediateDirectories: true)
        XCTAssertEqual(chmod(looseDir.path, 0o755), 0)
        XCTAssertEqual(try fileStat(looseDir.path).st_mode & 0o777, 0o755)

        let looseStore = LocalCredentialStore(directory: looseDir)
        try looseStore.save(validGatewayToken, for: hostID, kind: .gateway)
        XCTAssertEqual(try fileStat(looseDir.path).st_mode & 0o7777, 0o700)
        XCTAssertEqual(try looseStore.read(hostID, kind: .gateway), validGatewayToken)

        // 2. Symlink pointing to a loose directory (0755) is rejected and target mode is untouched.
        let targetDir = root.appendingPathComponent("target-loose-dir", isDirectory: true)
        try FileManager.default.createDirectory(at: targetDir, withIntermediateDirectories: true)
        XCTAssertEqual(chmod(targetDir.path, 0o755), 0)

        let dirSymlink = root.appendingPathComponent("dir-symlink", isDirectory: true)
        try FileManager.default.createSymbolicLink(atPath: dirSymlink.path, withDestinationPath: targetDir.path)

        let dirSymlinkStore = LocalCredentialStore(directory: dirSymlink)
        XCTAssertThrowsError(try dirSymlinkStore.save(validGatewayToken, for: hostID, kind: .gateway))
        XCTAssertThrowsError(try dirSymlinkStore.read(hostID, kind: .gateway))
        _ = dirSymlinkStore.readNonInteractive(hostID, kind: .gateway)
        dirSymlinkStore.delete(hostID, kind: .gateway)
        XCTAssertEqual(try fileStat(targetDir.path).st_mode & 0o777, 0o755, "symlink directory target must never be chmod'd")

        // 3. Symlink pointing to a regular file (0644) is rejected and target mode is untouched.
        let targetFile = root.appendingPathComponent("target-regular-file")
        try Data("do-not-chmod".utf8).write(to: targetFile)
        XCTAssertEqual(chmod(targetFile.path, 0o644), 0)

        let fileSymlink = root.appendingPathComponent("file-symlink", isDirectory: true)
        try FileManager.default.createSymbolicLink(atPath: fileSymlink.path, withDestinationPath: targetFile.path)

        let fileSymlinkStore = LocalCredentialStore(directory: fileSymlink)
        XCTAssertThrowsError(try fileSymlinkStore.save(validGatewayToken, for: hostID, kind: .gateway))
        XCTAssertThrowsError(try fileSymlinkStore.read(hostID, kind: .gateway))
        _ = fileSymlinkStore.readNonInteractive(hostID, kind: .gateway)
        fileSymlinkStore.delete(hostID, kind: .gateway)
        XCTAssertEqual(try fileStat(targetFile.path).st_mode & 0o777, 0o644, "symlink regular-file target must never be chmod'd")

        // 4. LocalCredentialStore must rely solely on fd-based fchmod(), never path-based chmod().
        let source = try LoomSource.read("LocalCredentialStore.swift", target: "LoomKit")
        XCTAssertNil(
            source.range(of: #"(?<![A-Za-z0-9_])chmod\s*\("#, options: .regularExpression),
            "LocalCredentialStore must not call path-based chmod()"
        )
    }

    func testSymlinkAndNonRegularCredentialFilesAreRejectedOnRead() throws {
        let root = try makeTempRoot()
        defer { try? FileManager.default.removeItem(at: root) }

        let credDir = root.appendingPathComponent(".loom-credentials", isDirectory: true)
        try FileManager.default.createDirectory(at: credDir, withIntermediateDirectories: true)
        XCTAssertEqual(chmod(credDir.path, 0o700), 0)

        let outsideFile = root.appendingPathComponent("outside.txt")
        try Data(validGatewayToken.utf8).write(to: outsideFile)
        XCTAssertEqual(chmod(outsideFile.path, 0o600), 0)

        let legacy = MockLegacyStore()
        let store = makeStore(directory: credDir, legacy: legacy)

        // 1. Symlink file
        let symlinkHost = UUID()
        let symlinkFile = store.fileURL(for: symlinkHost, kind: .gateway)
        try FileManager.default.createSymbolicLink(atPath: symlinkFile.path, withDestinationPath: outsideFile.path)

        XCTAssertThrowsError(try store.read(symlinkHost, kind: .gateway)) { error in
            XCTAssertTrue(error.localizedDescription.contains("符号链接"), error.localizedDescription)
        }
        let nonInteractiveSymlink = store.readNonInteractive(symlinkHost, kind: .gateway)
        if case .unavailable(let reason) = nonInteractiveSymlink.access {
            XCTAssertTrue(reason.contains("符号链接"), reason)
        } else {
            XCTFail("expected unavailable for symlink file, got \(nonInteractiveSymlink.access)")
        }
        XCTAssertEqual(legacy.readCount, 0)

        // 2. Subdirectory standing in for credential file
        let dirHost = UUID()
        let dirAsFile = store.fileURL(for: dirHost, kind: .gateway)
        try FileManager.default.createDirectory(at: dirAsFile, withIntermediateDirectories: false)
        XCTAssertEqual(chmod(dirAsFile.path, 0o700), 0)
        XCTAssertThrowsError(try store.read(dirHost, kind: .gateway)) { error in
            XCTAssertTrue(error.localizedDescription.contains("普通文件"), error.localizedDescription)
        }

        // 3. FIFO standing in for credential file (must not block on open!)
        let fifoHost = UUID()
        let fifoFile = store.fileURL(for: fifoHost, kind: .gateway)
        XCTAssertEqual(mkfifo(fifoFile.path, 0o600), 0)
        XCTAssertThrowsError(try store.read(fifoHost, kind: .gateway)) { error in
            XCTAssertTrue(error.localizedDescription.contains("普通文件"), error.localizedDescription)
        }
    }

    // MARK: - Unsafe file permissions rejection

    func testGroupAndWorldAccessibleFilesAreRejected() throws {
        let root = try makeTempRoot()
        defer { try? FileManager.default.removeItem(at: root) }

        let credDir = root.appendingPathComponent(".loom-credentials", isDirectory: true)
        let legacy = MockLegacyStore()
        let store = makeStore(directory: credDir, legacy: legacy)
        let hostID = UUID()
        try store.save(validGatewayToken, for: hostID, kind: .gateway)
        legacy.seed(validGatewayToken2, for: hostID, kind: .gateway)
        let path = store.fileURL(for: hostID, kind: .gateway).path

        for badMode: mode_t in [0o640, 0o604, 0o644, 0o620, 0o602, 0o660, 0o666, 0o601] {
            XCTAssertEqual(chmod(path, badMode), 0)
            XCTAssertThrowsError(try store.read(hostID, kind: .gateway), "mode \(String(badMode, radix: 8)) must be rejected") { error in
                XCTAssertTrue(error.localizedDescription.contains("权限不安全"), error.localizedDescription)
            }
            let nonInteractive = store.readNonInteractive(hostID, kind: .gateway)
            if case .unavailable(let reason) = nonInteractive.access {
                XCTAssertTrue(reason.contains("权限不安全"), reason)
            } else {
                XCTFail("expected unavailable for mode \(String(badMode, radix: 8)), got \(nonInteractive.access)")
            }
            XCTAssertNil(nonInteractive.token)
        }
        XCTAssertEqual(legacy.readCount, 0, "unsafe local file must never fall back to legacy keychain")

        // Restoring 0600 makes the file readable again.
        XCTAssertEqual(chmod(path, 0o600), 0)
        XCTAssertEqual(try store.read(hostID, kind: .gateway), validGatewayToken)
    }

    // MARK: - Atomic overwrite

    func testAtomicOverwriteReplacesInodeKeeps0600AndLeavesNoTempFiles() throws {
        let root = try makeTempRoot()
        defer { try? FileManager.default.removeItem(at: root) }

        let credDir = root.appendingPathComponent(".loom-credentials", isDirectory: true)
        let store = LocalCredentialStore(directory: credDir)
        let hostID = UUID()
        let fileURL = store.fileURL(for: hostID, kind: .gateway)

        try store.save(validGatewayToken, for: hostID, kind: .gateway)
        let firstStat = try fileStat(fileURL.path)
        XCTAssertEqual(firstStat.st_mode & 0o777, 0o600)

        try store.save(validGatewayToken2, for: hostID, kind: .gateway)
        let secondStat = try fileStat(fileURL.path)
        XCTAssertEqual(secondStat.st_mode & 0o777, 0o600)
        XCTAssertNotEqual(firstStat.st_ino, secondStat.st_ino, "atomic rename must create a fresh inode")
        XCTAssertEqual(try store.read(hostID, kind: .gateway), validGatewayToken2)

        let contents = try FileManager.default.contentsOfDirectory(atPath: credDir.path)
        XCTAssertEqual(contents, [LocalCredentialStore.fileName(for: hostID, kind: .gateway)])

        // Atomic rename over a planted file symlink replaces the symlink itself
        // without touching the symlink's victim target.
        let victim = root.appendingPathComponent("victim.txt")
        try Data("original-victim".utf8).write(to: victim)
        try FileManager.default.removeItem(at: fileURL)
        try FileManager.default.createSymbolicLink(atPath: fileURL.path, withDestinationPath: victim.path)

        try store.save(validGatewayToken, for: hostID, kind: .gateway)
        let replacedStat = try fileStat(fileURL.path)
        XCTAssertEqual(replacedStat.st_mode & S_IFMT, S_IFREG)
        XCTAssertEqual(replacedStat.st_mode & 0o777, 0o600)
        XCTAssertEqual(try String(contentsOf: victim, encoding: .utf8), "original-victim")
        XCTAssertEqual(try store.read(hostID, kind: .gateway), validGatewayToken)
    }

    // MARK: - Lazy migration from mock legacy store

    func testLazyMigrationInteractiveAndZeroSubsequentLegacyCalls() throws {
        let root = try makeTempRoot()
        defer { try? FileManager.default.removeItem(at: root) }

        let credDir = root.appendingPathComponent(".loom-credentials", isDirectory: true)
        let legacy = MockLegacyStore()
        let hostID = UUID()
        legacy.seed(validGatewayToken, for: hostID, kind: .gateway, requiresInteraction: true)

        let store = makeStore(directory: credDir, legacy: legacy)

        // 1. Background launch non-interactive read sees locked legacy item -> defers quietly.
        let bg = store.readNonInteractive(hostID, kind: .gateway, validate: GatewayCredential.validToken)
        if case .unavailable = bg.access {
        } else {
            XCTFail("expected unavailable for locked legacy item, got \(bg.access)")
        }
        XCTAssertNil(bg.token)
        XCTAssertEqual(legacy.readCount, 1)
        XCTAssertEqual(legacy.readCalls.last?.interactive, false)
        XCTAssertEqual(legacy.deleteCount, 0)
        XCTAssertFalse(FileManager.default.fileExists(atPath: store.fileURL(for: hostID, kind: .gateway).path))

        // 2. Interactive read performs one-time migration and deletes legacy item.
        let migrated = try store.read(hostID, kind: .gateway, validate: GatewayCredential.validToken)
        XCTAssertEqual(migrated, validGatewayToken)
        XCTAssertEqual(legacy.readCount, 2)
        XCTAssertEqual(legacy.readCalls.last?.interactive, true)
        XCTAssertEqual(legacy.deleteCount, 1)
        XCTAssertNil(legacy.value(for: hostID, kind: .gateway))
        let st = try fileStat(store.fileURL(for: hostID, kind: .gateway).path)
        XCTAssertEqual(st.st_mode & 0o777, 0o600)

        // 3. All future interactive & non-interactive reads hit local store with ZERO legacy calls.
        let againInteractive = try store.read(hostID, kind: .gateway, validate: GatewayCredential.validToken)
        let againNonInteractive = store.readNonInteractive(hostID, kind: .gateway, validate: GatewayCredential.validToken)
        XCTAssertEqual(againInteractive, validGatewayToken)
        XCTAssertEqual(againNonInteractive.access, .available)
        XCTAssertEqual(againNonInteractive.token, validGatewayToken)
        XCTAssertEqual(legacy.readCount, 2, "subsequent reads must make zero legacy calls")
        XCTAssertEqual(legacy.deleteCount, 1)
    }

    func testLazyMigrationNonInteractiveDeletesLegacyOnlyAfterLocalSave() throws {
        let root = try makeTempRoot()
        defer { try? FileManager.default.removeItem(at: root) }

        let credDir = root.appendingPathComponent(".loom-credentials", isDirectory: true)
        let legacy = MockLegacyStore()
        let hostID = UUID()
        legacy.seed(validTailcatAddress, for: hostID, kind: .tailcat, requiresInteraction: false)

        let store = makeStore(directory: credDir, legacy: legacy)

        let first = store.readNonInteractive(hostID, kind: .tailcat, validate: TailcatCode.validAddress)
        XCTAssertEqual(first.access, .available)
        XCTAssertEqual(first.token, validTailcatAddress)
        XCTAssertEqual(legacy.readCount, 1)
        XCTAssertEqual(legacy.deleteCount, 1)
        XCTAssertNil(legacy.value(for: hostID, kind: .tailcat))
        XCTAssertEqual(try fileStat(store.fileURL(for: hostID, kind: .tailcat).path).st_mode & 0o777, 0o600)

        // Second call hits local store with zero legacy calls.
        let second = store.readNonInteractive(hostID, kind: .tailcat, validate: TailcatCode.validAddress)
        XCTAssertEqual(second.access, .available)
        XCTAssertEqual(second.token, validTailcatAddress)
        XCTAssertEqual(legacy.readCount, 1)
    }

    func testLazyMigrationPreservesLegacyWhenLocalWriteFails() throws {
        let root = try makeTempRoot()
        defer {
            _ = chmod(root.path, 0o700)
            try? FileManager.default.removeItem(at: root)
        }

        let hostID = UUID()
        let legacy = MockLegacyStore()
        legacy.seed(validGatewayToken, for: hostID, kind: .gateway, requiresInteraction: false)

        // Part A: deterministic hook failure (works regardless of UID)
        let hookDir = root.appendingPathComponent("hook-creds", isDirectory: true)
        let hookStore = makeStore(directory: hookDir, legacy: legacy)
        hookStore.testBeforeWrite = { throw LoomError.message("模拟磁盘已满") }

        let readWhileFailing = try hookStore.read(hostID, kind: .gateway, validate: GatewayCredential.validToken)
        XCTAssertEqual(readWhileFailing, validGatewayToken)
        XCTAssertEqual(legacy.deleteCount, 0, "legacy entry must be preserved if local write fails")
        XCTAssertEqual(legacy.value(for: hostID, kind: .gateway), validGatewayToken)

        let bgWhileFailing = hookStore.readNonInteractive(hostID, kind: .gateway, validate: GatewayCredential.validToken)
        XCTAssertEqual(bgWhileFailing.access, .available)
        XCTAssertEqual(bgWhileFailing.token, validGatewayToken)
        XCTAssertEqual(legacy.deleteCount, 0, "legacy entry must remain preserved after non-interactive write failure")

        // Once writable, migration completes and legacy entry is deleted.
        hookStore.testBeforeWrite = nil
        let migrated = try hookStore.read(hostID, kind: .gateway, validate: GatewayCredential.validToken)
        XCTAssertEqual(migrated, validGatewayToken)
        XCTAssertEqual(legacy.deleteCount, 1)
        XCTAssertNil(legacy.value(for: hostID, kind: .gateway))

        // Part B: real POSIX EACCES via read-only 0500 parent directory (when non-root)
        if getuid() != 0 {
            let roParent = root.appendingPathComponent("ro-parent", isDirectory: true)
            try FileManager.default.createDirectory(at: roParent, withIntermediateDirectories: true)
            defer { _ = chmod(roParent.path, 0o700) }
            XCTAssertEqual(chmod(roParent.path, 0o500), 0)

            let hostID2 = UUID()
            let legacy2 = MockLegacyStore()
            legacy2.seed(validGatewayToken2, for: hostID2, kind: .gateway, requiresInteraction: false)

            let posixStore = makeStore(
                directory: roParent.appendingPathComponent(".loom-credentials", isDirectory: true),
                legacy: legacy2
            )
            let token = try posixStore.read(hostID2, kind: .gateway, validate: GatewayCredential.validToken)
            XCTAssertEqual(token, validGatewayToken2)
            XCTAssertEqual(legacy2.deleteCount, 0, "POSIX mkdir EACCES must preserve legacy credential")
            XCTAssertEqual(legacy2.value(for: hostID2, kind: .gateway), validGatewayToken2)

            XCTAssertEqual(chmod(roParent.path, 0o700), 0)
            let tokenRetry = try posixStore.read(hostID2, kind: .gateway, validate: GatewayCredential.validToken)
            XCTAssertEqual(tokenRetry, validGatewayToken2)
            XCTAssertEqual(legacy2.deleteCount, 1)
            XCTAssertNil(legacy2.value(for: hostID2, kind: .gateway))
        }
    }

    func testInvalidLegacyTokenIsNotMigratedOrDeleted() throws {
        let root = try makeTempRoot()
        defer { try? FileManager.default.removeItem(at: root) }

        let credDir = root.appendingPathComponent(".loom-credentials", isDirectory: true)
        let legacy = MockLegacyStore()
        let hostID = UUID()
        legacy.seed("not a valid token!", for: hostID, kind: .gateway, requiresInteraction: false)

        let store = makeStore(directory: credDir, legacy: legacy)

        XCTAssertNil(try store.read(hostID, kind: .gateway, validate: GatewayCredential.validToken))
        let bg = store.readNonInteractive(hostID, kind: .gateway, validate: GatewayCredential.validToken)
        XCTAssertEqual(bg.access, .missing)
        XCTAssertNil(bg.token)
        XCTAssertEqual(legacy.deleteCount, 0)
        XCTAssertFalse(FileManager.default.fileExists(atPath: store.fileURL(for: hostID, kind: .gateway).path))
    }

    func testConcurrentSaveAndDeleteWinOverStaleLegacyMigration() throws {
        let root = try makeTempRoot()
        defer { try? FileManager.default.removeItem(at: root) }

        let credDir = root.appendingPathComponent(".loom-credentials", isDirectory: true)
        let hostSaveFound = UUID()
        let hostDeleteFound = UUID()
        let hostSaveMissing = UUID()
        let legacy = MockLegacyStore()
        legacy.seed(validGatewayToken, for: hostSaveFound, kind: .gateway)
        legacy.seed(validGatewayToken, for: hostDeleteFound, kind: .gateway)
        legacy.seed(validGatewayToken, for: hostSaveMissing, kind: .gateway)

        let store = makeStore(directory: credDir, legacy: legacy)
        let token2 = validGatewayToken2

        // Case 1: legacyRead already fetched stale token before concurrent save/delete ran.
        legacy.readBeforeHook = true
        legacy.onRead = { id, _, _ in
            if id == hostSaveFound {
                try? store.save(token2, for: hostSaveFound, kind: .gateway)
            } else if id == hostDeleteFound {
                store.delete(hostDeleteFound, kind: .gateway)
            }
        }

        let resolvedSaveFound = try store.read(hostSaveFound, kind: .gateway, validate: GatewayCredential.validToken)
        XCTAssertEqual(resolvedSaveFound, validGatewayToken2)
        XCTAssertEqual(try store.read(hostSaveFound, kind: .gateway), validGatewayToken2)

        let resolvedDeleteFound = try store.read(hostDeleteFound, kind: .gateway, validate: GatewayCredential.validToken)
        XCTAssertNil(resolvedDeleteFound, "deleted host must not be resurrected by stale legacy read")
        XCTAssertFalse(FileManager.default.fileExists(atPath: store.fileURL(for: hostDeleteFound, kind: .gateway).path))

        // Case 2: concurrent save deleted legacy before legacyRead completed (legacyRead returns .missing).
        legacy.readBeforeHook = false
        legacy.onRead = { id, _, _ in
            if id == hostSaveMissing {
                try? store.save(token2, for: hostSaveMissing, kind: .gateway)
            }
        }
        let resolvedSaveMissing = try store.read(hostSaveMissing, kind: .gateway, validate: GatewayCredential.validToken)
        XCTAssertEqual(resolvedSaveMissing, validGatewayToken2)

        // Case 3: readNonInteractive also honors concurrent delete during legacyRead.
        let hostDeleteNonInteractive = UUID()
        legacy.seed(validTailcatAddress, for: hostDeleteNonInteractive, kind: .tailcat)
        legacy.readBeforeHook = true
        legacy.onRead = { id, _, _ in
            if id == hostDeleteNonInteractive {
                store.delete(hostDeleteNonInteractive, kind: .tailcat)
            }
        }
        let resolvedBGDelete = store.readNonInteractive(
            hostDeleteNonInteractive, kind: .tailcat, validate: TailcatCode.validAddress
        )
        XCTAssertEqual(resolvedBGDelete.access, .missing)
        XCTAssertNil(resolvedBGDelete.token)
        XCTAssertFalse(FileManager.default.fileExists(atPath: store.fileURL(for: hostDeleteNonInteractive, kind: .tailcat).path))
    }

    func testConcurrentReadCannotResurrectCredentialDuringDelete() throws {
        final class OnceFlag: @unchecked Sendable {
            private let lock = NSLock()
            private var fired = false
            func claim() -> Bool {
                lock.withLock {
                    if fired { return false }
                    fired = true
                    return true
                }
            }
        }

        let root = try makeTempRoot()
        defer { try? FileManager.default.removeItem(at: root) }
        let credDir = root.appendingPathComponent(".loom-credentials", isDirectory: true)

        // Case 1: Legacy-only entry exists; delete pauses upon entering legacyDelete
        // while a concurrent interactive read runs. After delete finishes, no local
        // credential file may remain resurrected on disk.
        do {
            let legacy = MockLegacyStore()
            let hostID = UUID()
            legacy.seed(validGatewayToken, for: hostID, kind: .gateway)
            let store = makeStore(directory: credDir, legacy: legacy)

            let enteredLegacyDelete = DispatchSemaphore(value: 0)
            let allowLegacyDelete = DispatchSemaphore(value: 0)
            let deleteDone = DispatchSemaphore(value: 0)
            let pausedOnce = OnceFlag()
            legacy.onDelete = { id, kind in
                guard id == hostID, kind == .gateway, pausedOnce.claim() else { return }
                enteredLegacyDelete.signal()
                _ = allowLegacyDelete.wait(timeout: .now() + 5)
            }

            DispatchQueue.global().async {
                store.delete(hostID, kind: .gateway)
                deleteDone.signal()
            }

            XCTAssertEqual(enteredLegacyDelete.wait(timeout: .now() + 5), .success)
            _ = try store.read(hostID, kind: .gateway, validate: GatewayCredential.validToken)
            allowLegacyDelete.signal()
            XCTAssertEqual(deleteDone.wait(timeout: .now() + 5), .success)

            XCTAssertFalse(
                FileManager.default.fileExists(atPath: store.fileURL(for: hostID, kind: .gateway).path),
                "concurrent read during delete must not leave a resurrected local file on disk"
            )
            XCTAssertNil(legacy.value(for: hostID, kind: .gateway))
            XCTAssertNil(try store.read(hostID, kind: .gateway, validate: GatewayCredential.validToken))
            XCTAssertEqual(store.readNonInteractive(hostID, kind: .gateway, validate: GatewayCredential.validToken).access, .missing)
        }

        // Case 2: Both local file and legacy entry exist; delete must run legacyDelete
        // before removing the local file, so a concurrent readNonInteractive neither
        // falls back to legacy nor resurrects the deleted file on disk.
        do {
            let legacy = MockLegacyStore()
            let hostID = UUID()
            let store = makeStore(directory: credDir, legacy: legacy)
            try store.save(validGatewayToken, for: hostID, kind: .gateway)
            legacy.seed(validGatewayToken, for: hostID, kind: .gateway)

            let enteredLegacyDelete = DispatchSemaphore(value: 0)
            let allowLegacyDelete = DispatchSemaphore(value: 0)
            let deleteDone = DispatchSemaphore(value: 0)
            let pausedOnce = OnceFlag()
            legacy.onDelete = { id, kind in
                guard id == hostID, kind == .gateway, pausedOnce.claim() else { return }
                enteredLegacyDelete.signal()
                _ = allowLegacyDelete.wait(timeout: .now() + 5)
            }

            DispatchQueue.global().async {
                store.delete(hostID, kind: .gateway)
                deleteDone.signal()
            }

            XCTAssertEqual(enteredLegacyDelete.wait(timeout: .now() + 5), .success)
            _ = store.readNonInteractive(hostID, kind: .gateway, validate: GatewayCredential.validToken)
            allowLegacyDelete.signal()
            XCTAssertEqual(deleteDone.wait(timeout: .now() + 5), .success)

            XCTAssertEqual(legacy.readCount, 0, "local file must remain intact until legacyDelete completes")
            XCTAssertFalse(
                FileManager.default.fileExists(atPath: store.fileURL(for: hostID, kind: .gateway).path),
                "concurrent readNonInteractive during delete must not resurrect local file on disk"
            )
            XCTAssertNil(legacy.value(for: hostID, kind: .gateway))
            XCTAssertEqual(store.readNonInteractive(hostID, kind: .gateway, validate: GatewayCredential.validToken).access, .missing)
            XCTAssertNil(try store.read(hostID, kind: .gateway, validate: GatewayCredential.validToken))
        }

        // Case 3: Legacy-only Tailcat entry exists; concurrent readNonInteractive during
        // delete must not leave a resurrected .tailcat.cred file on disk.
        do {
            let legacy = MockLegacyStore()
            let hostID = UUID()
            legacy.seed(validTailcatAddress, for: hostID, kind: .tailcat)
            let store = makeStore(directory: credDir, legacy: legacy)

            let enteredLegacyDelete = DispatchSemaphore(value: 0)
            let allowLegacyDelete = DispatchSemaphore(value: 0)
            let deleteDone = DispatchSemaphore(value: 0)
            let pausedOnce = OnceFlag()
            legacy.onDelete = { id, kind in
                guard id == hostID, kind == .tailcat, pausedOnce.claim() else { return }
                enteredLegacyDelete.signal()
                _ = allowLegacyDelete.wait(timeout: .now() + 5)
            }

            DispatchQueue.global().async {
                store.delete(hostID, kind: .tailcat)
                deleteDone.signal()
            }

            XCTAssertEqual(enteredLegacyDelete.wait(timeout: .now() + 5), .success)
            _ = store.readNonInteractive(hostID, kind: .tailcat, validate: TailcatCode.validAddress)
            allowLegacyDelete.signal()
            XCTAssertEqual(deleteDone.wait(timeout: .now() + 5), .success)

            XCTAssertFalse(
                FileManager.default.fileExists(atPath: store.fileURL(for: hostID, kind: .tailcat).path),
                "concurrent readNonInteractive during delete must not resurrect tailcat credential file"
            )
            XCTAssertNil(legacy.value(for: hostID, kind: .tailcat))
            XCTAssertEqual(store.readNonInteractive(hostID, kind: .tailcat, validate: TailcatCode.validAddress).access, .missing)
            XCTAssertNil(try store.read(hostID, kind: .tailcat, validate: TailcatCode.validAddress))
        }
    }

    // MARK: - DeviceTokenStore & TailcatCredentialStore roundtrip

    func testDeviceTokenStoreAndTailcatCredentialStoreRoundtrip() throws {
        let root = try makeTempRoot()
        defer { try? FileManager.default.removeItem(at: root) }

        let credDir = root.appendingPathComponent(".loom-credentials", isDirectory: true)
        let legacy = MockLegacyStore()
        let store = makeStore(directory: credDir, legacy: legacy)
        let hostID = UUID()

        // Invalid formats are rejected before touching disk or legacy store.
        XCTAssertThrowsError(try DeviceTokenStore.save("short", for: hostID, store: store))
        XCTAssertThrowsError(try TailcatCredentialStore.save("not-a-tailcat-addr", for: hostID, store: store))
        XCTAssertEqual(legacy.deleteCount, 0)
        XCTAssertFalse(FileManager.default.fileExists(atPath: credDir.path))

        // Seed stale legacy entries; saving fresh values writes locally and cleans legacy non-interactively.
        legacy.seed(validGatewayToken, for: hostID, kind: .gateway)
        legacy.seed(validTailcatAddress, for: hostID, kind: .tailcat)

        try DeviceTokenStore.save(validGatewayToken2, for: hostID, store: store)
        try TailcatCredentialStore.save(validTailcatAddress2, for: hostID, store: store)
        XCTAssertEqual(legacy.deleteCount, 2)
        XCTAssertNil(legacy.value(for: hostID, kind: .gateway))
        XCTAssertNil(legacy.value(for: hostID, kind: .tailcat))

        // Roundtrip reads hit local store with zero legacy reads.
        XCTAssertEqual(try DeviceTokenStore.read(hostID, store: store), validGatewayToken2)
        let gwBG = DeviceTokenStore.readNonInteractive(hostID, store: store)
        XCTAssertEqual(gwBG.access, .available)
        XCTAssertEqual(gwBG.token, validGatewayToken2)

        XCTAssertEqual(try TailcatCredentialStore.read(hostID, store: store), validTailcatAddress2)
        let tcBG = TailcatCredentialStore.readNonInteractive(hostID, store: store)
        XCTAssertEqual(tcBG.access, .available)
        XCTAssertEqual(tcBG.token, validTailcatAddress2)
        XCTAssertEqual(legacy.readCount, 0)

        // Deleting gateway credential does not disturb Tailcat credential for the same host.
        DeviceTokenStore.delete(hostID, store: store)
        XCTAssertNil(try DeviceTokenStore.read(hostID, store: store))
        XCTAssertEqual(DeviceTokenStore.readNonInteractive(hostID, store: store).access, .missing)
        XCTAssertEqual(try TailcatCredentialStore.read(hostID, store: store), validTailcatAddress2)

        // Deleting Tailcat credential removes it completely.
        TailcatCredentialStore.delete(hostID, store: store)
        XCTAssertNil(try TailcatCredentialStore.read(hostID, store: store))
        XCTAssertEqual(TailcatCredentialStore.readNonInteractive(hostID, store: store).access, .missing)
    }

    // MARK: - HostLaunch & HostSession Tailcat launch wiring

    func testHostLaunchDefersTailcatHostWhenTailcatCredentialRequiresInteraction() throws {
        let fingerprint = Base64URL.encode(Data(repeating: 7, count: 32))
        var host = LoomHost(
            name: "tc-dev",
            address: "dev.example",
            gatewayPort: 12345,
            fingerprint: fingerprint,
            deviceID: String(repeating: "a", count: 32)
        )
        host.transport = .tailcat

        let deferred = HostLaunch.outcome(for: host, token: { .available }, tailcat: { .unavailable(reason: "locked") })
        if case .deferred(let reason) = deferred {
            XCTAssertTrue(reason.contains("locked"), reason)
        } else {
            XCTFail("expected deferred for locked tailcat credential, got \(deferred)")
        }

        let missing = HostLaunch.outcome(for: host, token: { .available }, tailcat: { .missing })
        XCTAssertEqual(missing, .needsPairing(reason: HostLaunch.missingTailcatReason))

        let ready = HostLaunch.outcome(for: host, token: { .available }, tailcat: { .available })
        XCTAssertEqual(ready, .connect)

        // Direct hosts do not consult the tailcat check.
        host.transport = .direct
        var tailcatChecked = false
        let direct = HostLaunch.outcome(for: host, token: { .available }, tailcat: {
            tailcatChecked = true
            return .unavailable(reason: "unused")
        })
        XCTAssertEqual(direct, .connect)
        XCTAssertFalse(tailcatChecked)

        // Verify AppKit HostSession.launchInBackground wires non-interactive Tailcat check.
        let session = try LoomSource.read("HostSession.swift")
        let launch = try LoomSource.slice(session, from: "func launchInBackground()", to: "func startIfNeeded()")
        XCTAssertTrue(launch.contains("snapshot.transport == .tailcat"), launch)
        XCTAssertTrue(launch.contains("TailcatCredentialStore.readNonInteractive(snapshot.id)"), launch)
    }

    // MARK: - MacCapFilePolicy defense-in-depth

    func testMacCapFilePolicyBlocksLocalCredentialsDirAndCredFiles() throws {
        let root = try makeTempRoot()
        defer { try? FileManager.default.removeItem(at: root) }

        let home = root.appendingPathComponent("home", isDirectory: true)
        let work = home.appendingPathComponent("work", isDirectory: true)
        let credDir = work.appendingPathComponent(".loom-credentials", isDirectory: true)
        try FileManager.default.createDirectory(at: credDir, withIntermediateDirectories: true)
        try Data(validGatewayToken.utf8).write(to: credDir.appendingPathComponent("a.gateway.cred"))
        try Data(validTailcatAddress.utf8).write(to: work.appendingPathComponent("b.tailcat.cred"))

        let policy = MacCapFilePolicy(home: home.path, roots: [work.path])
        XCTAssertTrue(MacCapFilePolicy.excludedComponents.contains(".loom-credentials"))
        XCTAssertTrue(MacCapFilePolicy.excludedExtensions.contains("cred"))

        for blocked in [
            "~/work/.loom-credentials",
            "~/work/.loom-credentials/a.gateway.cred",
            "~/work/b.tailcat.cred",
            "~/work/any.CRED",
            "~/Library/Application Support/Loom/.loom-credentials/x.gateway.cred",
        ] {
            XCTAssertThrowsError(try policy.resolve(blocked, mustExist: false), blocked) { error in
                XCTAssertEqual((error as? MacCapError)?.code, .denied, blocked)
            }
        }
    }

    // MARK: - Thread safety

    func testConcurrentSavesReadsAndDeletesRemainConsistent() throws {
        final class ErrorCollector: @unchecked Sendable {
            private let lock = NSLock()
            private var items: [String] = []
            func append(_ message: String) { lock.withLock { items.append(message) } }
            var values: [String] { lock.withLock { items } }
        }

        let root = try makeTempRoot()
        defer { try? FileManager.default.removeItem(at: root) }

        let store = LocalCredentialStore(directory: root.appendingPathComponent(".loom-credentials", isDirectory: true))
        let hostID = UUID()
        let group = DispatchGroup()
        let queue = DispatchQueue(label: "test.local-cred.concurrent", attributes: .concurrent)
        let errors = ErrorCollector()
        let token1 = validGatewayToken
        let token2 = validGatewayToken2

        for i in 0..<40 {
            group.enter()
            queue.async {
                defer { group.leave() }
                let token = i.isMultiple(of: 2) ? token1 : token2
                do {
                    try store.save(token, for: hostID, kind: .gateway)
                    if let read = try store.read(hostID, kind: .gateway, validate: GatewayCredential.validToken) {
                        if read != token1 && read != token2 {
                            errors.append("corrupt read: \(read)")
                        }
                    }
                    let bg = store.readNonInteractive(hostID, kind: .gateway, validate: GatewayCredential.validToken)
                    if let t = bg.token, t != token1 && t != token2 {
                        errors.append("corrupt bg read: \(t)")
                    }
                } catch {
                    errors.append(error.localizedDescription)
                }
            }
        }
        XCTAssertEqual(group.wait(timeout: .now() + 10), .success)
        XCTAssertEqual(errors.values, [])
        let finalToken = try store.read(hostID, kind: .gateway, validate: GatewayCredential.validToken)
        XCTAssertTrue(finalToken == token1 || finalToken == token2)
    }
}
