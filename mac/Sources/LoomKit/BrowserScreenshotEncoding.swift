import Foundation

/// The reply side of a document screenshot (api.md v1.24). The shell stitches
/// the bitmap on the main actor, then hands it to a background task for the
/// PNG encode and the base64 (seconds of deflate at --full) so the window does
/// not stop meanwhile; this is what that task and the main actor do with the
/// encoded bytes. Format, resolution and size are unchanged: only the thread moves.
public enum BrowserScreenshotEncoding {
    public struct Encoded: Sendable {
        public let png: Data
        public let base64: String
    }

    /// Refuses a PNG over the reply limit before it is base64'd.
    public static func encode(png: Data) throws -> Encoded {
        guard png.count <= BrowserFrames.maxScreenshot else {
            throw BrowserError("too_large", "截图 \(png.count / 1024 / 1024) MiB，超过 8 MiB 上限；用 --dpr 1，或用 --clip 分段截")
        }
        return Encoded(png: png, base64: png.base64EncodedString())
    }

    /// The fields every screenshot reply carries. `rect` is the captured region
    /// in page CSS pixels (x, y, width, height); the caller adds `matches`,
    /// `refs`, the idle report and `copied`.
    public static func reply(_ encoded: Encoded, width: Int, height: Int, dpr: Double, rect: [Double], slices: Int) -> [String: Any] {
        ["png": encoded.base64, "width": width, "height": height, "bytes": encoded.png.count, "dpr": dpr,
         "rect": rect, "slices": slices]
    }
}
