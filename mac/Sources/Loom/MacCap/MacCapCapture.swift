import AppKit
import CoreGraphics
import ImageIO
import LoomKit
import ScreenCaptureKit
import UniformTypeIdentifiers

/// Screenshots of a single window with ScreenCaptureKit (L1): a
/// desktop-independent window filter captures the window even when it is
/// covered, without raising it. The filter and configuration follow Orca's
/// computer-use-macos captureImageWithScreenCaptureKit (MIT, Copyright (c)
/// 2026 Lovecast Inc.); Loom has no CGWindowListCreateImage fallback, which is
/// deprecated on macOS 14.
enum MacCapCapture {
    static func trusted() -> Bool { CGPreflightScreenCaptureAccess() }

    static func capture(windowID: CGWindowID, maxSize: Int = MacCapScreenshotSize.defaultMaxSize, maxBytes: Int = MacCapLimits.maxPNG) async throws -> [String: Any] {
        guard trusted() else {
            throw MacCapError(.permission, "Argo 没有「屏幕录制」权限：系统设置 → 隐私与安全性 → 屏幕录制里勾选 Argo")
        }
        let content: SCShareableContent
        do {
            content = try await SCShareableContent.excludingDesktopWindows(true, onScreenWindowsOnly: false)
        } catch {
            throw MacCapError(.failed, "读取窗口列表失败：\(error.localizedDescription)")
        }
        guard let window = content.windows.first(where: { $0.windowID == windowID }) else {
            throw MacCapError(.notFound, "没有这个窗口：\(windowID)（用 argo mac windows 查看）")
        }
        let filter = SCContentFilter(desktopIndependentWindow: window)
        let config = SCStreamConfiguration()
        let frame = window.frame
        let scale: Double = {
            guard let index = MacCapScreenshotSize.bestDisplayIndex(for: frame, displays: content.displays.map(\.frame)),
                  let mode = CGDisplayCopyDisplayMode(content.displays[index].displayID) else {
                return 2
            }
            return MacCapScreenshotSize.backingScale(pixelWidth: mode.pixelWidth, width: mode.width)
        }()
        let size = try MacCapScreenshotSize.fit(width: frame.width * scale, height: frame.height * scale, maxSize: maxSize)
        config.width = size.width
        config.height = size.height
        config.scalesToFit = true
        config.preservesAspectRatio = true
        config.showsCursor = false
        config.ignoreShadowsSingleWindow = true
        let image: CGImage
        do {
            image = try await SCScreenshotManager.captureImage(contentFilter: filter, configuration: config)
        } catch {
            throw MacCapError(.failed, "截图失败：\(error.localizedDescription)")
        }
        guard let png = boundedPNG(image, maxBytes: maxBytes) else {
            throw MacCapError(.tooLarge, "截图压到 \(maxBytes >> 20) MiB 以内失败")
        }
        return ["png": png.data.base64EncodedString(), "width": png.width, "height": png.height,
                "window": Int(windowID), "scale": Double(png.width) / max(Double(frame.width), 1)]
    }

    struct PNG {
        let data: Data
        let width: Int
        let height: Int
    }

    /// PNG of the image, scaled down until it fits `maxBytes`.
    static func boundedPNG(_ image: CGImage, maxBytes: Int) -> PNG? {
        var current = image
        for _ in 0..<8 {
            let data: Data? = autoreleasepool {
                let out = NSMutableData()
                guard let dest = CGImageDestinationCreateWithData(out, UTType.png.identifier as CFString, 1, nil) else {
                    return nil
                }
                CGImageDestinationAddImage(dest, current, nil)
                guard CGImageDestinationFinalize(dest) else { return nil }
                return out as Data
            }
            guard let data else { return nil }
            if data.count <= maxBytes { return PNG(data: data, width: current.width, height: current.height) }
            let w = max(1, Int(Double(current.width) * 0.7)), h = max(1, Int(Double(current.height) * 0.7))
            guard let space = current.colorSpace ?? CGColorSpace(name: CGColorSpace.sRGB),
                  let ctx = CGContext(data: nil, width: w, height: h, bitsPerComponent: 8, bytesPerRow: 0, space: space,
                                      bitmapInfo: CGImageAlphaInfo.premultipliedLast.rawValue) else { return nil }
            ctx.interpolationQuality = .high
            ctx.draw(current, in: CGRect(x: 0, y: 0, width: w, height: h))
            guard let smaller = ctx.makeImage() else { return nil }
            current = smaller
        }
        return nil
    }
}
