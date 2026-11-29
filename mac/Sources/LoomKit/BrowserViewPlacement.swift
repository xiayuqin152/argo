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

    /// `index` is the view's place among its superview's `count` subviews, nil
    /// when it is not one. Only a view that is not already last has to be raised.
    public static func needsRaise(index: Int?, count: Int) -> Bool {
        guard let index else { return true }
        return index != count - 1
    }
}
