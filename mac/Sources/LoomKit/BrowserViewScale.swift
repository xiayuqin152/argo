import Foundation

/// How a browser tab's WKWebView scales the page it shows. Two things scale a
/// WKWebView: `pageZoom` (the tab's adaptive or chosen level, BrowserTabZoom)
/// and `magnification` (the trackpad's pinch and smart zoom, which the user owns).
/// Adaptive fitting is paused while `magnification` is not 1 and a new document
/// starts with it reset, so the fit only ever sees `pageZoom`.
public struct BrowserViewScale: Equatable, Sendable {
    public var pageZoom: Double
    public var magnification: Double

    public static let actual = BrowserViewScale(pageZoom: 1, magnification: 1)

    public init(pageZoom: Double, magnification: Double) {
        self.pageZoom = pageZoom
        self.magnification = magnification
    }

    /// The factor the page is drawn at; 1 is Safari's 100%.
    public var factor: Double { pageZoom * magnification }

    /// Both parts at 1, up to the noise AppKit's float conversions leave.
    public var isActual: Bool { abs(pageZoom - 1) < 0.001 && abs(magnification - 1) < 0.001 }

    /// The user zoomed the page with a pinch or a smart zoom; adaptive must wait.
    public var isMagnified: Bool { abs(magnification - 1) >= 0.001 }

    /// The scale a new document starts at: the user's pinch is not carried over,
    /// the page zoom (the fit's or the site's) is.
    public func restored() -> BrowserViewScale { BrowserViewScale(pageZoom: pageZoom, magnification: 1) }
}

/// One browser tab's view as 性能诊断 reports it: how the page is scaled, why,
/// and how big the view is, so "the font is too small" shows up as numbers.
public struct BrowserViewMetrics: Equatable, Sendable {
    public var tab: String
    public var scale: BrowserViewScale
    public var size: CGSize
    public var shown: Bool
    /// Adaptive fit or a level the user chose, and the width the page needs
    /// once it has overflowed (CSS px).
    public var mode: BrowserTabZoom.Mode
    public var fitMinWidth: Double?

    public init(tab: String, scale: BrowserViewScale, size: CGSize, shown: Bool,
                mode: BrowserTabZoom.Mode = .adaptive, fitMinWidth: Double? = nil) {
        self.tab = tab
        self.scale = scale
        self.size = size
        self.shown = shown
        self.mode = mode
        self.fitMinWidth = fitMinWidth
    }

    /// Fixed keys and numbers; the tab id is the only text and is escaped by the
    /// JSON encoder that serializes the whole message.
    var json: [String: Any] {
        var out: [String: Any] = ["tab": String(tab.prefix(64)), "pageZoom": scale.pageZoom, "magnification": scale.magnification,
                                  "w": Int(size.width.rounded()), "h": Int(size.height.rounded()), "shown": shown,
                                  "mode": mode == .manual ? "manual" : "adaptive"]
        if let fitMinWidth, fitMinWidth.isFinite { out["fitMin"] = Int(fitMinWidth.rounded()) }
        return out
    }
}
