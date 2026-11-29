import Foundation
import XCTest
@testable import LoomKit

/// The screenshot reply must be exactly what the Agent got when the encode ran on
/// the main actor (api.md v1.24): the same bytes, the same fields, the same limit.
final class BrowserScreenshotEncodingTests: XCTestCase {
    private func png(bytes: Int) -> Data {
        // PNG signature, then filler: the encoder looks at the size only.
        var data = Data([137, 80, 78, 71, 13, 10, 26, 10])
        let rest = max(0, bytes - 8)
        // A varied body for the small ones; the 8 MiB ones only need their size (a debug build maps 8 M bytes slowly).
        data.append(rest <= 1 << 16 ? Data((0..<rest).map { UInt8(truncatingIfNeeded: $0 &* 31 &+ 7) }) : Data(repeating: 0x5a, count: rest))
        return data
    }

    func testTheReplyCarriesTheEncodedBytesUnchangedAndTheirBase64() throws {
        let source = png(bytes: 4096)
        let encoded = try BrowserScreenshotEncoding.encode(png: source)
        XCTAssertEqual(encoded.png, source, "the clipboard copy gets the very bytes that were encoded")
        XCTAssertEqual(Data(base64Encoded: encoded.base64), source)
        XCTAssertEqual(encoded.base64, source.base64EncodedString(), "plain RFC 4648 base64, no line breaks")
    }

    func testTheReplyFieldsAreTheDocumentedOnes() throws {
        let encoded = try BrowserScreenshotEncoding.encode(png: png(bytes: 300))
        let reply = BrowserScreenshotEncoding.reply(encoded, width: 2880, height: 1800, dpr: 2,
                                                    rect: [0, 120, 1440, 900], slices: 3)
        XCTAssertEqual(Set(reply.keys), ["png", "width", "height", "bytes", "dpr", "rect", "slices"])
        XCTAssertEqual(reply["png"] as? String, encoded.base64)
        XCTAssertEqual(reply["width"] as? Int, 2880)
        XCTAssertEqual(reply["height"] as? Int, 1800)
        XCTAssertEqual(reply["bytes"] as? Int, 300, "bytes is the PNG's size, not its base64's")
        XCTAssertEqual(reply["dpr"] as? Double, 2)
        XCTAssertEqual(reply["rect"] as? [Double], [0, 120, 1440, 900])
        XCTAssertEqual(reply["slices"] as? Int, 3)
    }

    func testTheEightMiBLimitIsInclusive() throws {
        let limit = BrowserFrames.maxScreenshot
        XCTAssertEqual(limit, 8 * 1024 * 1024)
        let atLimit = try BrowserScreenshotEncoding.encode(png: png(bytes: limit))
        XCTAssertEqual(atLimit.png.count, limit)
        XCTAssertThrowsError(try BrowserScreenshotEncoding.encode(png: png(bytes: limit + 1))) { error in
            guard let e = error as? BrowserError else { return XCTFail("a BrowserError, got \(error)") }
            XCTAssertEqual(e.code, "too_large")
            XCTAssertEqual(e.message, "截图 8 MiB，超过 8 MiB 上限；用 --dpr 1，或用 --clip 分段截")
        }
        XCTAssertThrowsError(try BrowserScreenshotEncoding.encode(png: png(bytes: 9 * 1024 * 1024 + 5))) { error in
            XCTAssertEqual((error as? BrowserError)?.message, "截图 9 MiB，超过 8 MiB 上限；用 --dpr 1，或用 --clip 分段截")
        }
    }

    func testTheEncodeIsPureAndRunsOffTheMainThread() async throws {
        let source = png(bytes: 64 * 1024)
        let (encoded, onMain) = try await Task.detached(priority: .userInitiated) { () -> (BrowserScreenshotEncoding.Encoded, Bool) in
            (try BrowserScreenshotEncoding.encode(png: source), Thread.isMainThread)
        }.value
        XCTAssertFalse(onMain)
        XCTAssertEqual(encoded.png, source)
        XCTAssertEqual(try BrowserScreenshotEncoding.encode(png: source).base64, encoded.base64, "same input, same output")
    }
}
