import Foundation
import XCTest

/// Reads the AppKit target's sources, which `swift test` on Linux cannot compile, so a test can
/// pin a call-site decision (which thread, which gate, which trigger) by what the code says.
enum LoomSource {
    /// `target` is "LoomKit" for a file Linux compiles out (`#if canImport(Network)`).
    static func read(_ name: String, target: String = "Loom", filePath: String = #filePath) throws -> String {
        let mac = URL(fileURLWithPath: filePath).deletingLastPathComponent().deletingLastPathComponent().deletingLastPathComponent()
        return try String(contentsOf: mac.appendingPathComponent("Sources/\(target)/\(name)"), encoding: .utf8)
    }

    /// The text from the first `start` to the next `end` after it.
    static func slice(_ text: String, from start: String, to end: String, file: StaticString = #filePath, line: UInt = #line) throws -> String {
        let a = try XCTUnwrap(text.range(of: start), "missing \(start)", file: file, line: line)
        let b = try XCTUnwrap(text.range(of: end, range: a.upperBound..<text.endIndex), "missing \(end) after \(start)", file: file, line: line)
        return String(text[a.lowerBound..<b.lowerBound])
    }
}
