import Foundation

/// B-04: what a pane shows while an Agent acts on its page. The target
/// element gets an outline drawn like the click ring (same color, same fade,
/// inside the pane only, D48) and the pane's top bar names the action
/// (「正在填写：用户名」). Nothing here is a resident panel.
public enum BrowserActionCue {
    /// The outline fades out over the click ring's time.
    public static let duration: TimeInterval = 0.7
    public static let maxLabel = 40

    /// Ops whose target element is outlined once it is actionable. A click
    /// keeps its ring at the click point and is only announced.
    public static func outlines(_ op: String) -> Bool {
        ["hover", "fill", "select", "press", "type", "scroll", "upload", "drag"].contains(op)
    }

    /// The element's name for the top bar: one line, redacted like every
    /// other page text the shell reports, at most `maxLabel` characters.
    public static func label(_ name: String) -> String {
        let line = name.split(whereSeparator: \.isNewline).first.map(String.init) ?? ""
        let text = BrowserRedact.text(line.trimmingCharacters(in: .whitespaces))
        return text.count > maxLabel ? String(text.prefix(maxLabel - 1)) + "…" : text
    }

    /// A main-viewport CSS rect in the view's coordinates (page zoom ×
    /// magnification, flipped unless the view is), clipped to the view. nil
    /// when nothing of it is on screen.
    public static func viewRect(_ css: CGRect, zoom: CGFloat, bounds: CGRect, flipped: Bool) -> CGRect? {
        guard zoom > 0, css.width.isFinite, css.height.isFinite, css.width > 0, css.height > 0 else { return nil }
        var r = CGRect(x: css.minX * zoom, y: css.minY * zoom, width: css.width * zoom, height: css.height * zoom)
        if !flipped { r.origin.y = bounds.height - r.maxY }
        // A little room so the stroke sits around the element, not on it.
        let clipped = r.insetBy(dx: -2, dy: -2).intersection(bounds)
        return clipped.isNull || clipped.width < 1 || clipped.height < 1 ? nil : clipped
    }

    /// The pane-edge flash of a screenshot (or a page scroll without a target).
    public static func edge(_ bounds: CGRect) -> CGRect { bounds.insetBy(dx: 1.5, dy: 1.5) }

    /// The page event for the pane's top bar.
    public static func event(ws: String, tab: String, op: String, target: String) -> [String: Any] {
        ["type": "action", "ws": ws, "tab": tab, "op": op, "target": label(target)]
    }
}

/// One tab shows one outline at a time: a newer cue moves the outline that is
/// still fading instead of stacking a second one, and only the latest cue's
/// fade may remove it (rapid actions do not blink).
public struct BrowserCueGenerations {
    private var current: [String: Int] = [:]
    public init() {}
    public mutating func next(_ tab: String) -> Int {
        let n = (current[tab] ?? 0) + 1
        current[tab] = n
        return n
    }
    public func isCurrent(_ tab: String, _ generation: Int) -> Bool { current[tab] == generation }
    public mutating func forget(_ tab: String) { current[tab] = nil }
}
