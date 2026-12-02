import Foundation
import XCTest
@testable import LoomKit

/// FT129-03: the panel half of the 「缓存 N 分」 rule; the page half runs the
/// same fixture in web/dev/test/cache-soon.test.mjs.
final class CacheSoonTests: XCTestCase {
    private struct Case: Decodable { let name: String; let state: String; let expiresAt: String; let want: String }
    private struct Fixture: Decodable { let now: String; let cases: [Case] }

    func testSharedCases() throws {
        let f = try JSONDecoder().decode(Fixture.self, from: Data(contentsOf: URL(fileURLWithPath: #filePath)
            .deletingLastPathComponent().appendingPathComponent("Fixtures/cache-soon.json")))
        let now = try XCTUnwrap(CacheSoon.date(f.now))
        XCTAssertGreaterThan(f.cases.count, 10)
        for c in f.cases { XCTAssertEqual(CacheSoon.text(state: c.state, expiresAt: c.expiresAt, now: now), c.want, c.name) }
    }

    func testGoNanosecondsKeepTheirFraction() throws {
        let a = try XCTUnwrap(CacheSoon.date("2026-11-06T10:00:00.123456789Z"))
        let b = try XCTUnwrap(CacheSoon.date("2026-11-06T10:00:00Z"))
        XCTAssertEqual(a.timeIntervalSince(b), 0.123456789, accuracy: 1e-6)
    }

    /// The snapshot field decodes; a loomd without it decodes as nil.
    func testSnapshotCarriesTheExpiry() throws {
        let json = #"{"waiting":[],"errors":0,"agents":[{"run":"a","terminal":"t","ws":"w","workspace":"x","title":"","profile":"p","state":"waiting","interrupted":false,"stateText":"","stateStartedAt":"","cacheExpiresAt":"2026-11-06T10:02:00Z"},{"run":"b","terminal":"t2","ws":"w","workspace":"x","title":"","profile":"p","state":"waiting","interrupted":false,"stateText":"","stateStartedAt":""}]}"#
        let snap = try JSONDecoder().decode(AttentionSnapshot.self, from: Data(json.utf8))
        XCTAssertEqual(snap.agents?.map(\.cacheExpiresAt), ["2026-11-06T10:02:00Z", nil])
    }

    /// Nearest warm cache first; expired and unknown keep their order after.
    func testOrderByNearestWarmExpiry() throws {
        let host = UUID()
        let now = try XCTUnwrap(CacheSoon.date("2026-11-06T10:00:00Z"))
        func entry(_ run: String, agent: String = "") -> AttentionEntry {
            AttentionEntry(host: host, hostName: "h", question: AttentionQuestion(run: run, terminal: "t-" + run, ws: "w", workspace: "x", title: run, agent: agent, question: "?"))
        }
        let expiry: [String: Date] = [
            "a": now.addingTimeInterval(240), "c": now.addingTimeInterval(60),
            "d": now.addingTimeInterval(-30), "e": now.addingTimeInterval(240),
        ]
        let list = [entry("a"), entry("b"), entry("c"), entry("d"), entry("e"), entry("c", agent: "m1")]
        let got = CacheSoon.ordered(list, expiry: { expiry[$0.question.run] }, now: now)
        XCTAssertEqual(got.map { $0.question.run + $0.question.agent }, ["c", "cm1", "a", "e", "b", "d"])
        XCTAssertEqual(CacheSoon.ordered([], expiry: { _ in nil }, now: now), [])
    }
    func testExternalTranscriptEstimatePersistsAfterExpiry() throws {
        let now = try XCTUnwrap(CacheSoon.date("2026-11-12T10:00:00Z"))
        XCTAssertEqual(CacheSoon.externalText(expiresAt: "2026-11-12T10:59:01Z", tokens: 412_000, now: now), "缓存 60 分")
        XCTAssertEqual(CacheSoon.externalText(expiresAt: "2026-11-12T09:00:00Z", tokens: 412_000, now: now), "缓存已过期，下一问会重读约 41.2万")
        XCTAssertEqual(CacheSoon.externalText(expiresAt: "2026-11-12T09:00:00Z", tokens: nil, now: now), "缓存已过期")
        XCTAssertEqual(CacheSoon.externalText(expiresAt: nil, tokens: 1000, now: now), "")
        let json = #"{"run":"external:fixture","terminal":"fixture","ws":"w","workspace":"x","title":"","profile":"claude","state":"waiting","interrupted":false,"stateText":"","stateStartedAt":"","cacheExpiresAt":"2026-11-12T10:02:00Z","cacheTokens":412000,"cacheTTLSeconds":300}"#
        let agent = try JSONDecoder().decode(AttentionAgent.self, from: Data(json.utf8))
        XCTAssertEqual(agent.cacheTokens, 412_000)
        XCTAssertEqual(agent.cacheTTLSeconds, 300)
    }

    func testDateHandlesTimezoneOffsetsAndCutoffWithFraction() throws {
        let utc = try XCTUnwrap(CacheSoon.date("2026-11-06T10:00:00.250Z"))
        let offset = try XCTUnwrap(CacheSoon.date("2026-11-06T18:00:00.250+08:00"))
        XCTAssertEqual(utc.timeIntervalSince1970, offset.timeIntervalSince1970, accuracy: 1e-6)
        XCTAssertNil(CacheSoon.date("2000-01-01T00:00:00.500Z"))
        XCTAssertNotNil(CacheSoon.date("1999-12-31T23:59:59-01:00"))
    }

}
