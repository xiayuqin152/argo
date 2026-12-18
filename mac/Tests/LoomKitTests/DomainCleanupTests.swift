import Foundation
#if canImport(FoundationNetworking)
import FoundationNetworking
#endif
import XCTest
@testable import LoomKit

final class DomainCleanupTests: XCTestCase {
    func testScopeRequiresExplicitFlagsAndExactDomains() throws {
        let json = #"{"id":"abc123","version":1,"domains":["corp.example"],"browserData":true,"browserTabs":false,"keychain":false}"#
        let decode = { (s: String) in try JSONDecoder().decode(DomainCleanupRequest.self, from: Data(s.utf8)) }
        let scope = try decode(json)
        XCTAssertTrue(scope.isValid)
        XCTAssertFalse(scope.browserTabs)
        XCTAssertFalse(scope.keychain)
        for host in ["corp.example", "CODE.CORP.EXAMPLE."] {
            XCTAssertTrue(DomainCleanupRequest.matches(host, domains: scope.domains))
        }
        for host in ["evilcorp.example", "corp.example.evil.test", "example.com", ""] {
            XCTAssertFalse(DomainCleanupRequest.matches(host, domains: scope.domains))
        }
        for bad in ["*.corp.example", "com", "evil/corp.example", "CORP.EXAMPLE", "-evil.com"] {
            XCTAssertFalse(try decode(json.replacingOccurrences(of: "corp.example", with: bad)).isValid)
        }
        XCTAssertFalse(try decode(json.replacingOccurrences(of: "abc123", with: "../escape")).isValid)
        XCTAssertThrowsError(try decode(json.replacingOccurrences(of: #","keychain":false"#, with: "")))
        XCTAssertTrue(DomainCleanupRequest.ownsCredential(service: "dev.loom.Loom.internal.code.corp.example"))
        for service in ["corpcli", "dev.loom.Loom.gateway", "code.corp.example", "other.internal.code.corp.example"] {
            XCTAssertFalse(DomainCleanupRequest.ownsCredential(service: service))
        }
    }
    func testLegacyPurgeRemovesOnlyConfirmedDomainsAndKeepsArchiveMetadata() throws {
        let original = Data(#"{"tabs":[{"id":"t1","url":"https://code.corp.example/mr","owner":"user"},{"id":"t2","url":"https://example.com/","owner":"user","extra":"preserve"},{"id":"t3","url":"http://CORP.EXAMPLE./","owner":"agent:r"},{"id":"t4","url":"https://corp.example.evil.test/","owner":"user"},{"id":"t5","url":"about:blank","owner":"user"}],"nextID":28,"activeID":"t1","archiveExtra":true}"#.utf8)
        let result = try LegacyBrowserTabsCleanup.removingDomains(["corp.example"], from: original)
        XCTAssertEqual(result.removed, 2)
        let saved = try XCTUnwrap(JSONSerialization.jsonObject(with: result.data) as? [String: Any])
        let kept = try XCTUnwrap(saved["tabs"] as? [[String: Any]])
        XCTAssertEqual(kept.compactMap { $0["id"] as? String }, ["t2", "t4", "t5"])
        XCTAssertEqual(kept[0]["extra"] as? String, "preserve")
        XCTAssertEqual(saved["nextID"] as? Int, 28)
        XCTAssertEqual(saved["archiveExtra"] as? Bool, true)
        XCTAssertNil(saved["activeID"])
        let repeated = try LegacyBrowserTabsCleanup.removingDomains(["corp.example"], from: result.data)
        XCTAssertEqual(repeated.removed, 0)
        XCTAssertEqual(repeated.data, result.data)
    }
    func testLegacyPurgeNoMatchPreservesBytesAndCorruptionFailsWithoutReplacement() throws {
        for original in [Data(#"{"tabs":[],"nextID":1}"#.utf8), Data(#"{"tabs":[{"id":"t1","url":"https://example.com/"}],"activeID":"t1"}"#.utf8)] {
            let result = try LegacyBrowserTabsCleanup.removingDomains(["corp.example"], from: original)
            XCTAssertEqual(result.removed, 0)
            XCTAssertEqual(result.data, original)
        }
        for bad in ["corrupt", "{}", "{\"tabs\":[42]}"] {
            XCTAssertThrowsError(try LegacyBrowserTabsCleanup.removingDomains(["corp.example"], from: Data(bad.utf8)))
        }
        let host = UUID()
        XCTAssertEqual(LegacyBrowserTabsCleanup.defaultsKey(host: host), "loom.browser.tabs.\(host.uuidString)")
    }
    func testOutcomesPersistAcrossConsumerRestartsAndCorruptionFails() throws {
        let dir = FileManager.default.temporaryDirectory.appendingPathComponent("loom-cleanup-test-\(UUID().uuidString)")
        defer { try? FileManager.default.removeItem(at: dir) }
        let journal = DomainCleanupJournal(file: dir.appendingPathComponent("outcomes.json"))
        XCTAssertTrue(try journal.load().isEmpty)
        let receipt = DomainCleanupReceipt(id: "abc", client: UUID().uuidString, records: 1, cookies: 2, tabs: 3, keychain: 0, error: "keychain unavailable")
        try journal.save([receipt.id: receipt])
        let restored = try DomainCleanupJournal(file: journal.file).load()[receipt.id]
        XCTAssertEqual(restored?.records, 1)
        XCTAssertEqual(restored?.error, "keychain unavailable")
        let mode = try FileManager.default.attributesOfItem(atPath: journal.file.path)[.posixPermissions] as? NSNumber
        XCTAssertEqual(mode?.intValue, 0o600)
        try Data("broken".utf8).write(to: journal.file)
        XCTAssertThrowsError(try journal.load())
    }

    /// N1: deleting a host also drops its interrupted-purge journal.
    func testDeleteJournalIgnoresMissingAndRemovesTheFile() throws {
        let dir = FileManager.default.temporaryDirectory.appendingPathComponent("loom-cleanup-delete-\(UUID().uuidString)")
        defer { try? FileManager.default.removeItem(at: dir) }
        let journal = DomainCleanupJournal(file: dir.appendingPathComponent("outcomes.json"))
        XCTAssertNoThrow(try journal.delete(), "a missing journal is already the desired state")

        try FileManager.default.createDirectory(at: dir, withIntermediateDirectories: true)
        try Data("{}".utf8).write(to: journal.file)
        try journal.delete()
        XCTAssertFalse(FileManager.default.fileExists(atPath: journal.file.path))
    }

    func testJournalFileIsHostScopedUnderTheDomainCleanupDirectory() {
        let host = UUID(uuidString: "AAAAAAAA-0000-4000-8000-000000000001")!
        let file = DomainCleanupJournal.file(host: host)
        XCTAssertEqual(file.lastPathComponent, host.uuidString + ".json")
        XCTAssertEqual(file.deletingLastPathComponent().lastPathComponent, "domain-cleanup")
        XCTAssertEqual(file.deletingLastPathComponent().deletingLastPathComponent().lastPathComponent, "Loom")
    }

    @MainActor
    func testCoordinatorStopThenReconnectRunsSerializedAfterUnwindWithoutCancelError() async {
        for cancelError in [CancellationError() as Error, URLError(.cancelled) as Error] {
            let firstEntered = AsyncGate()
            let releaseFirst = AsyncGate()
            let secondCompleted = AsyncGate()
            var started: [(Int, String)] = []
            var completed: [(Int, String)] = []
            var errors: [String] = []
            var inFlight = 0
            var maxConcurrent = 0
            var firstIsCurrentAfterUnwind: Bool?
            var secondIsCurrent: Bool?

            let coordinator = DomainCleanupDrainCoordinator(
                work: { port, token, isCurrent in
                    inFlight += 1
                    maxConcurrent = max(maxConcurrent, inFlight)
                    defer { inFlight -= 1 }
                    started.append((port, token))
                    if started.count == 1 {
                        firstEntered.signal()
                        await releaseFirst.wait()
                        firstIsCurrentAfterUnwind = isCurrent()
                        throw cancelError
                    }
                    secondIsCurrent = isCurrent()
                    completed.append((port, token))
                    secondCompleted.signal()
                },
                onError: { error in
                    errors.append(error.localizedDescription)
                }
            )

            coordinator.drain(port: 1001, token: "first")
            await firstEntered.wait()

            coordinator.stop()
            coordinator.drain(port: 2002, token: "second")
            // Strict serialization: the reconnect drain must wait until the first run unwinds.
            await Task.yield()
            XCTAssertEqual(started.count, 1)

            releaseFirst.signal()
            await secondCompleted.wait()

            XCTAssertTrue(errors.isEmpty, "cancelled drain must not publish an error")
            XCTAssertEqual(maxConcurrent, 1, "reconnect drain must never overlap an unwinding run")
            XCTAssertEqual(firstIsCurrentAfterUnwind, false)
            XCTAssertEqual(secondIsCurrent, true)
            XCTAssertEqual(started.map(\.0), [1001, 2002])
            XCTAssertEqual(started.map(\.1), ["first", "second"])
            XCTAssertEqual(completed.map(\.0), [2002])
            XCTAssertEqual(completed.map(\.1), ["second"])
        }
    }

    @MainActor
    func testCoordinatorStopThenReconnectAfterNonThrowingPurgeSuppressesStalePublish() async {
        let firstEntered = AsyncGate()
        let releaseFirst = AsyncGate()
        let secondCompleted = AsyncGate()
        var started: [(Int, String)] = []
        var published: [(Int, String)] = []
        var errors: [String] = []
        var inFlight = 0
        var maxConcurrent = 0

        let coordinator = DomainCleanupDrainCoordinator(
            work: { port, token, isCurrent in
                inFlight += 1
                maxConcurrent = max(maxConcurrent, inFlight)
                defer { inFlight -= 1 }
                started.append((port, token))
                if started.count == 1 {
                    firstEntered.signal()
                    await releaseFirst.wait()
                    if isCurrent() { published.append((port, token)) }
                    return
                }
                if isCurrent() { published.append((port, token)) }
                secondCompleted.signal()
            },
            onError: { errors.append($0.localizedDescription) }
        )

        coordinator.drain(port: 1101, token: "old")
        await firstEntered.wait()

        coordinator.stop()
        coordinator.drain(port: 2202, token: "new")
        await Task.yield()
        XCTAssertEqual(started.count, 1)

        releaseFirst.signal()
        await secondCompleted.wait()

        XCTAssertTrue(errors.isEmpty)
        XCTAssertEqual(maxConcurrent, 1)
        XCTAssertEqual(started.map(\.0), [1101, 2202])
        XCTAssertEqual(published.map(\.0), [2202])
        XCTAssertEqual(published.map(\.1), ["new"])
    }

    @MainActor
    func testCoordinatorStopWithoutReconnectSuppressesErrorsAndStaysIdle() async {
        for failure in [URLError(.cancelled) as Error, LoomError.message("connection reset") as Error] {
            let entered = AsyncGate()
            let release = AsyncGate()
            let exited = AsyncGate()
            var runs = 0
            var errors: [String] = []

            let coordinator = DomainCleanupDrainCoordinator(
                work: { _, _, _ in
                    runs += 1
                    entered.signal()
                    await release.wait()
                    defer { exited.signal() }
                    throw failure
                },
                onError: { errors.append($0.localizedDescription) }
            )

            coordinator.drain(port: 3001, token: "tok")
            await entered.wait()
            coordinator.stop()
            release.signal()
            await exited.wait()
            await Task.yield()

            XCTAssertEqual(runs, 1)
            XCTAssertTrue(errors.isEmpty, "stopped drain must not emit errors")
            XCTAssertFalse(coordinator.isRunning)
        }
    }

    @MainActor
    func testCoordinatorPublishesRealErrorWhenCurrentAndSuppressesURLErrorCancelled() async {
        let firstDone = AsyncGate()
        let secondDone = AsyncGate()
        var errors: [String] = []
        var attempt = 0

        let coordinator = DomainCleanupDrainCoordinator(
            work: { _, _, _ in
                attempt += 1
                if attempt == 1 {
                    defer { firstDone.signal() }
                    throw LoomError.message("journal corrupt")
                }
                defer { secondDone.signal() }
                throw URLError(.cancelled)
            },
            onError: { errors.append($0.localizedDescription) }
        )

        coordinator.drain(port: 3101, token: "a")
        await firstDone.wait()
        await Task.yield()
        XCTAssertEqual(errors, ["journal corrupt"])

        coordinator.drain(port: 3101, token: "a")
        await secondDone.wait()
        await Task.yield()
        XCTAssertEqual(errors, ["journal corrupt"])
    }

    @MainActor
    func testCoordinatorShutdownCancelsDropsSubsequentDrainsAndInvalidatesOnce() async {
        let entered = AsyncGate()
        let release = AsyncGate()
        let exited = AsyncGate()
        var runs = 0
        var errors: [String] = []
        var shutdownCount = 0

        let coordinator = DomainCleanupDrainCoordinator(
            work: { _, _, _ in
                runs += 1
                entered.signal()
                await release.wait()
                defer { exited.signal() }
                throw CancellationError()
            },
            onError: { errors.append($0.localizedDescription) },
            onShutdown: { shutdownCount += 1 }
        )

        coordinator.drain(port: 4001, token: "a")
        await entered.wait()

        coordinator.shutdown()
        coordinator.shutdown()
        XCTAssertTrue(coordinator.isClosed)
        XCTAssertEqual(shutdownCount, 1, "shutdown invalidation runs once")

        coordinator.drain(port: 4002, token: "b")
        release.signal()
        await exited.wait()
        await Task.yield()

        coordinator.drain(port: 4003, token: "c")
        await Task.yield()

        XCTAssertEqual(runs, 1, "drains after shutdown must be dropped")
        XCTAssertTrue(errors.isEmpty)
        XCTAssertEqual(shutdownCount, 1)
        XCTAssertFalse(coordinator.isRunning)
    }

    @MainActor
    func testRecordPurgeDoesNotResurrectDeletedJournalAfterShutdown() async throws {
        let dir = FileManager.default.temporaryDirectory.appendingPathComponent("loom-cleanup-resurrect-\(UUID().uuidString)")
        defer { try? FileManager.default.removeItem(at: dir) }
        let journal = DomainCleanupJournal(file: dir.appendingPathComponent("host.json"))
        let hostID = UUID()
        let purgeEntered = AsyncGate()
        let releasePurge = AsyncGate()
        let finished = AsyncGate()
        var errors: [String] = []

        var coordinatorRef: DomainCleanupDrainCoordinator?
        let coordinator = DomainCleanupDrainCoordinator(
            work: { _, _, _ in
                defer { finished.signal() }
                var saved = try journal.load()
                _ = try await journal.recordPurge(
                    scopeID: "req-1",
                    hostID: hostID,
                    into: &saved,
                    isClosed: { coordinatorRef?.isClosed ?? true }
                ) {
                    purgeEntered.signal()
                    await releasePurge.wait()
                    return DomainCleanupReceipt(id: "req-1", client: hostID.uuidString, records: 2, cookies: 3, tabs: 1, keychain: 0, error: nil)
                }
            },
            onError: { errors.append($0.localizedDescription) }
        )
        coordinatorRef = coordinator

        coordinator.drain(port: 5001, token: "tok")
        await purgeEntered.wait()
        XCTAssertTrue(FileManager.default.fileExists(atPath: journal.file.path), "interrupted placeholder is persisted before purge runs")

        // Simulate permanent host deletion while DomainPurge.perform is suspended.
        coordinator.shutdown()
        try journal.delete()
        XCTAssertFalse(FileManager.default.fileExists(atPath: journal.file.path))

        releasePurge.signal()
        await finished.wait()
        await Task.yield()

        XCTAssertFalse(FileManager.default.fileExists(atPath: journal.file.path),
                       "unwinding purge after permanent shutdown must never resurrect the deleted journal")
        XCTAssertTrue(errors.isEmpty, "shutdown cancellation must not publish an error")
    }

    @MainActor
    func testRecordPurgeStillSavesCompletedReceiptOnTransientStopForReconnectAck() async throws {
        let dir = FileManager.default.temporaryDirectory.appendingPathComponent("loom-cleanup-stop-\(UUID().uuidString)")
        defer { try? FileManager.default.removeItem(at: dir) }
        let journal = DomainCleanupJournal(file: dir.appendingPathComponent("host.json"))
        let hostID = UUID()
        let purgeEntered = AsyncGate()
        let releasePurge = AsyncGate()
        let secondDone = AsyncGate()
        var purgeCount = 0
        var ackedReceipts: [DomainCleanupReceipt] = []
        var errors: [String] = []

        var coordinatorRef: DomainCleanupDrainCoordinator?
        let coordinator = DomainCleanupDrainCoordinator(
            work: { port, _, isCurrent in
                var saved = try journal.load()
                let receipt = try await journal.recordPurge(
                    scopeID: "req-2",
                    hostID: hostID,
                    into: &saved,
                    isClosed: { coordinatorRef?.isClosed ?? true }
                ) {
                    purgeCount += 1
                    purgeEntered.signal()
                    await releasePurge.wait()
                    return DomainCleanupReceipt(id: "req-2", client: hostID.uuidString, records: 4, cookies: 5, tabs: 1, keychain: 2, error: nil)
                }
                guard isCurrent() else { throw CancellationError() }
                ackedReceipts.append(receipt)
                if port == 5002 { secondDone.signal() }
            },
            onError: { errors.append($0.localizedDescription) }
        )
        coordinatorRef = coordinator

        coordinator.drain(port: 5001, token: "old")
        await purgeEntered.wait()

        // Transient disconnect (stop leaves isClosed == false) followed by reconnect.
        coordinator.stop()
        XCTAssertFalse(coordinator.isClosed)
        coordinator.drain(port: 5002, token: "new")
        releasePurge.signal()
        await secondDone.wait()
        await Task.yield()

        XCTAssertEqual(purgeCount, 1, "reconnect must reuse persisted receipt instead of replaying deletion")
        XCTAssertEqual(ackedReceipts.count, 1)
        XCTAssertEqual(ackedReceipts.first?.records, 4)
        XCTAssertEqual(ackedReceipts.first?.cookies, 5)
        XCTAssertEqual(ackedReceipts.first?.tabs, 1)
        XCTAssertEqual(ackedReceipts.first?.keychain, 2)
        XCTAssertNil(ackedReceipts.first?.error, "completed receipt must replace the interrupted placeholder on transient stop")
        XCTAssertTrue(errors.isEmpty)
    }

    @MainActor
    func testRecordPurgeWhenAlreadyClosedNeverWritesOrRunsPerform() async throws {
        let dir = FileManager.default.temporaryDirectory.appendingPathComponent("loom-cleanup-closed-\(UUID().uuidString)")
        defer { try? FileManager.default.removeItem(at: dir) }
        let journal = DomainCleanupJournal(file: dir.appendingPathComponent("host.json"))
        var saved: [String: DomainCleanupReceipt] = [:]
        var performed = false

        do {
            _ = try await journal.recordPurge(
                scopeID: "req-3",
                hostID: UUID(),
                into: &saved,
                isClosed: { true }
            ) {
                performed = true
                return DomainCleanupReceipt(id: "req-3", client: "", records: 0, cookies: 0, tabs: 0, keychain: 0, error: nil)
            }
            XCTFail("closed journal recordPurge must throw CancellationError")
        } catch is CancellationError {
            // expected
        }
        XCTAssertFalse(performed)
        XCTAssertFalse(FileManager.default.fileExists(atPath: journal.file.path))
    }

    func testConsumerAndHostSessionDomainCleanupWiring() throws {
        let cleanup = try LoomSource.read("DomainCleanup/Cleanup.swift")
        XCTAssertTrue(cleanup.contains("DomainCleanupDrainCoordinator("))
        XCTAssertTrue(cleanup.contains("private var session: URLSession?"))
        XCTAssertFalse(cleanup.contains("private let session: URLSession"))
        XCTAssertTrue(cleanup.contains("self?.session?.invalidateAndCancel()"))
        XCTAssertTrue(cleanup.contains("self?.session = nil"))
        XCTAssertTrue(cleanup.contains("func shutdown() { coordinator.shutdown() }"))
        XCTAssertTrue(cleanup.contains("coordinator.isClosed || HostStore.shared.host(hostID) == nil"))
        let consume = try LoomSource.slice(cleanup, from: "private func consume(", to: "private func publish(")
        XCTAssertTrue(consume.contains("journal.recordPurge("), consume)
        XCTAssertTrue(consume.contains("DomainPurge.perform(scope, hostID: self.hostID, isClosed: isClosed)"), consume)
        XCTAssertFalse(consume.contains("journal.save("), "consume must persist through journal.recordPurge so shutdown never resurrects deleted journals")
        let guardIdx = try XCTUnwrap(consume.range(of: "guard isCurrent() else { return }", options: .backwards)).lowerBound
        let publishIdx = try XCTUnwrap(consume.range(of: "publish(detail)")).lowerBound
        XCTAssertLessThan(guardIdx, publishIdx, "stale cleanup results must not publish after stop/shutdown")

        let purge = try LoomSource.read("DomainCleanup/Purge.swift")
        let perform = try LoomSource.slice(purge, from: "static func perform(", to: "// MARK: Matching")
        XCTAssertTrue(perform.contains("isClosed: @MainActor () -> Bool = { false }"), perform)
        let fetchIdx = try XCTUnwrap(perform.range(of: "WKWebsiteDataStore.fetchAllDataStoreIdentifiers")).lowerBound
        let postFetchGuardIdx = try XCTUnwrap(perform.range(of: "guard !isClosed() else { return result }", range: fetchIdx..<perform.endIndex)).lowerBound
        let hostStoreIdx = try XCTUnwrap(perform.range(of: "await purge(WKWebsiteDataStore(forIdentifier: hostID)")).lowerBound
        let defaultStoreIdx = try XCTUnwrap(perform.range(of: "await purge(WKWebsiteDataStore.default()")).lowerBound
        let postHostGuardIdx = try XCTUnwrap(perform.range(of: "guard !isClosed() else { return result }", range: hostStoreIdx..<defaultStoreIdx)).lowerBound
        let keychainIdx = try XCTUnwrap(perform.range(of: "purgeKeychainSync(domains)")).lowerBound
        let preKeychainGuardIdx = try XCTUnwrap(perform.range(of: "guard !isClosed() else { return result }", range: defaultStoreIdx..<keychainIdx)).lowerBound
        XCTAssertLessThan(fetchIdx, postFetchGuardIdx, "must check isClosed after fetchAllDataStoreIdentifiers")
        XCTAssertLessThan(postFetchGuardIdx, hostStoreIdx, "must not instantiate deleted host WKWebsiteDataStore after shutdown")
        XCTAssertLessThan(hostStoreIdx, postHostGuardIdx)
        XCTAssertLessThan(postHostGuardIdx, defaultStoreIdx)
        XCTAssertLessThan(defaultStoreIdx, preKeychainGuardIdx)
        XCTAssertLessThan(preKeychainGuardIdx, keychainIdx)

        let purgeStore = try LoomSource.slice(purge, from: "private static func purge(", to: "// MARK: Keychain")
        XCTAssertGreaterThanOrEqual(purgeStore.components(separatedBy: "guard !isClosed() else { return }").count - 1, 5,
                                    "purge helper must check isClosed across every WebKit suspension point")

        let hostStore = try LoomSource.read("HostStore.swift")
        let deleteBody = try LoomSource.slice(hostStore, from: "func delete(_ id: UUID, completion:", to: "/// Local ports")
        let sessionRemoveIdx = try XCTUnwrap(deleteBody.range(of: "HostSessionCenter.shared.remove(id)")).lowerBound
        let journalDeleteIdx = try XCTUnwrap(deleteBody.range(of: "DomainCleanupJournal(file: DomainCleanupJournal.file(host: id)).delete()")).lowerBound
        XCTAssertLessThan(sessionRemoveIdx, journalDeleteIdx, "HostStore.delete must shut down any live session before deleting the cleanup journal")

        let session = try LoomSource.read("HostSession.swift")
        XCTAssertTrue(session.contains("private var domainCleanup: DomainCleanupConsumer?"))
        XCTAssertFalse(session.contains("private lazy var domainCleanup"))
        let shutdownBody = try LoomSource.slice(session, from: "func shutdown(forTermination:", to: "func disconnectByUser()")
        XCTAssertTrue(shutdownBody.contains("domainCleanup?.shutdown()"))
        let disconnectBody = try LoomSource.slice(session, from: "func disconnectByUser()", to: "func remove()")
        XCTAssertTrue(disconnectBody.contains("domainCleanup?.stop()"))
        let removeBody = try LoomSource.slice(session, from: "func remove()", to: "\n}\n")
        XCTAssertTrue(removeBody.contains("domainCleanup?.shutdown()"))
    }
}

@MainActor
private final class AsyncGate {
    private var signaled = false
    private var waiters: [CheckedContinuation<Void, Never>] = []

    func signal() {
        signaled = true
        let pending = waiters
        waiters.removeAll()
        for waiter in pending { waiter.resume() }
    }

    func wait() async {
        if signaled { return }
        await withCheckedContinuation { continuation in
            waiters.append(continuation)
        }
    }
}
