import Foundation

/// When the shell has to touch a native browser view while laying out. Setting
/// an unchanged frame, or re-raising a view that is already on top, still makes
/// AppKit re-evaluate cursor rects and tracking areas of the window, and the
/// layout runs on every tab title, URL and loading change.
public enum BrowserViewPlacement {
    /// The frame has to be written only when the view was parked (hidden behind
    /// the page) or its frame differs from where the pane is now.
    public static func needsFrame(current: CGRect, target: CGRect, wasParked: Bool) -> Bool {
        wasParked || current != target
    }

    /// Virtual desktop viewport for a preview card of `area`: keeps a full
    /// desktop width (>= 1280, capped at 1920x1600) while matching `area`'s
    /// aspect ratio so scaling into `area` fills 100% of the card edge-to-edge
    /// without side/top letterbox bars or non-uniform distortion.
    public static func previewViewport(
        for area: CGSize,
        minWidth: CGFloat = 1280,
        minHeight: CGFloat = 720,
        maxWidth: CGFloat = 1920,
        maxHeight: CGFloat = 1600
    ) -> CGSize {
        guard area.width > 0, area.height > 0 else {
            return CGSize(width: minWidth, height: minHeight)
        }
        let aspect = area.height / area.width
        var width = min(maxWidth, max(minWidth, ceil(minHeight / aspect), area.width)).rounded()
        var height = max(1, (width * aspect).rounded())
        if height > maxHeight {
            height = maxHeight
            width = max(1, (height / aspect).rounded())
        }
        return CGSize(width: width, height: height)
    }

    /// Preview surface always fills the full `area` reported by `.bw-view`
    /// because `previewViewport(for:)` already matches `area`'s aspect ratio.
    public static func previewFrame(for viewport: CGSize, in area: CGRect) -> CGRect {
        guard viewport.width > 0, viewport.height > 0, area.width > 0, area.height > 0 else {
            return area
        }
        return area
    }

    /// `index` is the view's place among its superview's `count` subviews, nil
    /// when it is not one. Only a view that is not already last has to be raised.
    public static func needsRaise(index: Int?, count: Int) -> Bool {
        guard let index else { return true }
        return index != count - 1
    }
}
