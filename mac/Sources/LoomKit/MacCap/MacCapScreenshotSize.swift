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

    private static func isValidRect(_ rect: CGRect) -> Bool {
        rect.origin.x.isFinite && rect.origin.y.isFinite
            && rect.size.width.isFinite && rect.size.height.isFinite
            && rect.size.width > 0 && rect.size.height > 0
    }

    /// Returns the index of the display whose Quartz frame has the largest
    /// finite positive intersection area with `windowFrame`.
    public static func bestDisplayIndex(for windowFrame: CGRect, displays: [CGRect]) -> Int? {
        guard isValidRect(windowFrame) else { return nil }
        let wx0 = Double(windowFrame.minX), wy0 = Double(windowFrame.minY)
        let wx1 = Double(windowFrame.maxX), wy1 = Double(windowFrame.maxY)
        var bestIndex: Int?
        var bestArea: Double = 0
        for (index, display) in displays.enumerated() {
            guard isValidRect(display) else { continue }
            let ix0 = max(wx0, Double(display.minX))
            let iy0 = max(wy0, Double(display.minY))
            let ix1 = min(wx1, Double(display.maxX))
            let iy1 = min(wy1, Double(display.maxY))
            let iw = ix1 - ix0
            let ih = iy1 - iy0
            guard iw > 0, ih > 0 else { continue }
            let area = iw * ih
            guard area.isFinite, area > bestArea else { continue }
            bestArea = area
            bestIndex = index
        }
        return bestIndex
    }

    /// Computes backing scale from CoreGraphics display mode dimensions.
    public static func backingScale(pixelWidth: Int, width: Int, fallback: Double = 2) -> Double {
        guard pixelWidth > 0, width > 0 else { return fallback }
        let scale = Double(pixelWidth) / Double(width)
        guard scale.isFinite, scale > 0 else { return fallback }
        return scale
    }
}
