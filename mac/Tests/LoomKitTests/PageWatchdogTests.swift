import Foundation
import XCTest
@testable import LoomKit

final class PageWatchdogTests: XCTestCase {
    private let t0 = Date(timeIntervalSince1970: 1_000_000)
    private func at(_ s: Double) -> Date { t0.addingTimeInterval(s) }

    /// Drives one tick per second, answering every ping after `answerAfter` seconds when it is non-nil.
    private func run(_ w: inout PageWatchdog, from: Double, to: Double, active: Bool = true, answerAfter: Double? = nil,
                     state: String? = "{\"editor\":true}") -> [PageWatchdog.Action] {
        var out: [PageWatchdog.Action] = []
        var inflight: [(id: Int, answerAt: Double)] = []
        var s = from
        while s <= to {
            for a in inflight where a.answerAt <= s { out += w.pong(id: a.id, now: at(a.answerAt), state: state) }
            inflight.removeAll { $0.answerAt <= s }
            let actions = w.tick(now: at(s), active: active)
            for a in actions { if case .ping(let id) = a, let d = answerAfter { inflight.append((id, s + d)) } }
            out += actions
            s += 1
        }
        // answers that fall before the next whole second still arrive
        for a in inflight where a.answerAt < s { out += w.pong(id: a.id, now: at(a.answerAt), state: state) }
        return out
    }

    func testAHealthyPageNeverOpensAnIncident() {
        var w = PageWatchdog()
        let actions = run(&w, from: 0, to: 60, answerAfter: 0.05)
        XCTAssertTrue(actions.allSatisfy { if case .ping = $0 { return true } else { return false } })
        XCTAssertEqual(actions.count, 61, "one ping per second")
        XCTAssertNil(w.incident)
    }

    func testAnAnswerWithinThreeSecondsIsNotAnIncident() {
        var w = PageWatchdog()
        let actions = run(&w, from: 0, to: 30, answerAfter: 2.9)
        XCTAssertFalse(actions.contains { if case .opened = $0 { return true } else { return false } })
    }

    func testSilenceOpensAnIncidentAtThreeSecondsAndThePromptAtTenSeconds() {
        var w = PageWatchdog()
        var all = run(&w, from: 0, to: 1, answerAfter: 0.01) // alive, with a state
        all += run(&w, from: 2, to: 2) // the ping at 2 s is never answered
        var opened: Date?, prompted: Date?
        for s in stride(from: 3.0, through: 14.0, by: 1.0) {
            for a in w.tick(now: at(s), active: true) {
                if case .opened(let i) = a { opened = at(s); XCTAssertEqual(i.startedAt, at(2)); XCTAssertEqual(i.pageState, "{\"editor\":true}"); XCTAssertNotNil(i.lastAliveAt) }
                if case .prompt = a { prompted = at(s) }
            }
        }
        // sent at 2 s: the incident opens at 5 s (3 s unanswered), the prompt at 12 s (10 s after the start)
        XCTAssertEqual(opened, at(5))
        XCTAssertEqual(prompted, at(12))
        XCTAssertEqual(w.incident?.prompted, true)
    }

    func testTheIncidentEndsWhenThePageAnswersAndRecordsTheDuration() {
        var w = PageWatchdog()
        _ = run(&w, from: 0, to: 0)                      // ping 1 sent at 0, unanswered
        _ = run(&w, from: 1, to: 6)
        XCTAssertNotNil(w.incident)
        let actions = w.pong(id: 1, now: at(7.5), state: "{\"browserPanes\":1}")
        guard case .recovered(let i)? = actions.first, actions.count == 1 else { return XCTFail("expected recovered, got \(actions)") }
        XCTAssertEqual(i.startedAt, at(0))
        XCTAssertEqual(i.endedAt, at(7.5))
        XCTAssertTrue(i.recovered)
        XCTAssertEqual(i.pageState, "{\"browserPanes\":1}")
        XCTAssertNil(w.incident)
        // and the next tick pings again
        XCTAssertTrue(w.tick(now: at(8), active: true).contains { if case .ping = $0 { return true } else { return false } })
    }

    func testALateAnswerToAnAbandonedPingIsIgnored() {
        var w = PageWatchdog()
        _ = run(&w, from: 0, to: 0)
        _ = w.tick(now: at(1), active: false) // hidden: the pending ping is forgotten
        XCTAssertTrue(w.pong(id: 1, now: at(2), state: nil).isEmpty)
    }

    func testTheAnswerToAnOldPingDoesNotVouchForTheNewOne() {
        var w = PageWatchdog()
        _ = run(&w, from: 0, to: 0)                              // ping 1
        _ = w.tick(now: at(1), active: false)                    // hidden: ping 1 is forgotten
        let again = w.tick(now: at(2), active: true)             // visible again: ping 2
        XCTAssertTrue(again.contains(.ping(id: 2)))
        XCTAssertTrue(w.pong(id: 1, now: at(2.5), state: nil).isEmpty, "ping 1's answer is not ping 2's")
        let silent = run(&w, from: 3, to: 6)                     // ping 2 is still unanswered
        XCTAssertTrue(silent.contains { if case .opened(let i) = $0 { return i.startedAt == at(2) } else { return false } },
                      "the hang is dated from ping 2, which nothing has answered")
    }

    func testAHiddenWindowIsNotJudgedAndEndsAnOpenIncident() {
        var w = PageWatchdog()
        _ = run(&w, from: 0, to: 6)
        XCTAssertNotNil(w.incident)
        let actions = w.tick(now: at(7), active: false)
        guard case .abandoned(let i)? = actions.first else { return XCTFail("expected abandoned, got \(actions)") }
        XCTAssertFalse(i.recovered)
        XCTAssertEqual(i.endedAt, at(7))
        XCTAssertNil(w.incident)
        // 60 s of hiding opens nothing
        XCTAssertTrue(run(&w, from: 8, to: 68, active: false).isEmpty)
    }

    func testAGapBetweenTicksMeansTheProcessStoodStillNotThatThePageHung() {
        var w = PageWatchdog()
        _ = run(&w, from: 0, to: 0)                       // ping sent at 0
        let actions = w.tick(now: at(600), active: true)   // the Mac slept ten minutes
        XCTAssertFalse(actions.contains { if case .opened = $0 { return true } else { return false } })
        XCTAssertTrue(actions.contains { if case .ping = $0 { return true } else { return false } }, "a fresh ping starts the judgement over")
    }

    func testAnIncidentSurvivesNothingButAnAnswerOrAReset() {
        var w = PageWatchdog()
        _ = run(&w, from: 0, to: 20)
        XCTAssertEqual(w.incident?.prompted, true)
        let actions = w.reset(now: at(21))
        guard case .abandoned(let i)? = actions.first else { return XCTFail("expected abandoned, got \(actions)") }
        XCTAssertFalse(i.recovered)
        XCTAssertTrue(i.prompted)
    }

    func testOnlyOneIncidentAndOnePromptPerHang() {
        var w = PageWatchdog()
        let actions = run(&w, from: 0, to: 300)
        XCTAssertEqual(actions.filter { if case .opened = $0 { return true } else { return false } }.count, 1)
        XCTAssertEqual(actions.filter { if case .prompt = $0 { return true } else { return false } }.count, 1)
    }
}
