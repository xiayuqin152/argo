import Foundation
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
}
