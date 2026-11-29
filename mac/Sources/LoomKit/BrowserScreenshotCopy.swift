import Foundation

/// Internal authenticated Mac host adapter, never a public `loomd mac` op.
public enum BrowserScreenshotCopy {
    public static let op = "browser.screenshot.copy"
    public static let maxBytes = 8 * 1024 * 1024

    /// The screenshot copy contract retains the clipboard master switch and
    /// grant. `ask` is refused, as it was for browser screenshot --copy.
    public static func authorize(_ policy: MacCapHostPolicy) throws {
        switch MacCapPolicyEngine.decide(.clipboard, policy: policy) {
        case .allow: return
        case .deny(let error): throw MacCapError(.clipboardOff, error.message)
        case .ask: throw MacCapError(.clipboardOff, "Mac 能力的「剪贴板」设为每次询问；请先在设置中允许截图复制")
        }
    }

    public static func png(_ args: [String: Any]) throws -> Data {
        guard Set(args.keys) == Set(["png", "bytes"]), let bytes = MacCapJSON.int(args["bytes"]), bytes > 0, bytes <= maxBytes,
              let text = args["png"] as? String, text.utf8.count <= ((maxBytes + 2) / 3) * 4,
              let data = Data(base64Encoded: text), data.count == bytes, data.count >= 24,
              data.starts(with: [137, 80, 78, 71, 13, 10, 26, 10]),
              Array(data[12..<16]) == [73, 72, 68, 82] else {
            throw MacCapError(.usage, "截图必须是大小匹配的 PNG，且不超过 8 MiB")
        }
        let width = data[16..<20].reduce(UInt64(0)) { ($0 << 8) | UInt64($1) }
        let height = data[20..<24].reduce(UInt64(0)) { ($0 << 8) | UInt64($1) }
        guard width > 0, height > 0, width * height <= 40_000_000 else { throw MacCapError(.usage, "截图像素尺寸无效或超过 4000 万像素") }
        return data
    }
}
