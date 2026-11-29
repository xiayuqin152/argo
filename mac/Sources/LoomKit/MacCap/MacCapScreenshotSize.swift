import Foundation

public struct MacCapScreenshotSize: Equatable, Sendable {
    public let width: Int
    public let height: Int
    public static let defaultMaxSize = 1280

    public static func maxSize(_ request: MacCapRequest) throws -> Int {
        guard request.args["maxSize"] != nil else { return defaultMaxSize }
        guard let value = request.int("maxSize"), (256...2560).contains(value) else {
            throw MacCapError.usage("maxSize 必须是 256...2560 的整数")
        }
        return value
    }

    public static func fit(width: Double, height: Double, maxSize: Int) throws -> Self {
        guard width.isFinite, height.isFinite, width > 0, height > 0,
              (256...2560).contains(maxSize) else { throw MacCapError.usage("截图尺寸无效") }
        let ratio = min(1, Double(maxSize) / max(width, height))
        return Self(width: max(1, Int((width * ratio).rounded())),
                    height: max(1, Int((height * ratio).rounded())))
    }
}
