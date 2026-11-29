import Foundation
import XCTest
@testable import LoomKit

/// The Loom (AppKit) target cannot be built or run on Linux, so the perf_audit M2 call-site
/// decision (which thread encodes, which gate runs after it) is pinned by reading the source.
/// Putting the encode back on the main actor, or dropping the gate, turns these red.
final class BrowserScreenshotWiringTests: XCTestCase {
    func testScreenshotEncodesOffTheMainActorAndChecksTheGateAfterIt() throws {
        let body = try LoomSource.slice(try LoomSource.read("BrowserAutomation.swift"),
                             from: "private func screenshot(", to: "private func captureMutationAllowed")
        let detached = try XCTUnwrap(body.range(of: "Task.detached"), "the encode runs in a detached task")
        let value = try XCTUnwrap(body.range(of: "}.value", range: detached.upperBound..<body.endIndex))
        let encode = try XCTUnwrap(body.range(of: "representation(using: .png"))
        XCTAssertTrue(detached.lowerBound < encode.lowerBound && encode.upperBound < value.lowerBound,
                      "representation(using: .png) is inside the detached task, not on the main actor")
        XCTAssertEqual(body.components(separatedBy: "representation(using:").count - 1, 1, "and nowhere else")
        XCTAssertNil(body.range(of: "base64EncodedString"), "base64 is BrowserScreenshotEncoding's, run in the same task")
        XCTAssertTrue(body[detached.lowerBound..<value.lowerBound].contains("BrowserScreenshotEncoding.encode("))
        // The tab may be closed, taken over or the grant revoked while the task runs.
        let after = String(body[value.upperBound...])
        let gate = try XCTUnwrap(after.range(of: "try check(view)"))
        let reply = try XCTUnwrap(after.range(of: "BrowserScreenshotEncoding.reply("))
        XCTAssertTrue(gate.lowerBound < reply.lowerBound, "the gate is checked again before the reply is built or anything is copied")
    }
}
