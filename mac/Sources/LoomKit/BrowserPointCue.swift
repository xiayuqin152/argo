import Foundation

/// B-04: `ask-user --point @eN`. While the Agent waits for the user, the
/// control it names keeps the action outline (same color and stroke, inside
/// the pane only) and follows the element as the page scrolls or lays out
/// again. The outline lives exactly as long as the request; this file holds
/// what needs no window: where the outline goes, what the pane tells the user
/// when there is none, and what the Agent hears afterwards.

/// Where the pointed control is, as `__loomAgent.cueOf` reports it.
public enum BrowserPointSample: Equatable {
    /// The control's box in the main viewport, in CSS pixels.
    case box(CGRect)
    /// Nothing to draw: the ref is gone (the page changed), the control has no
    /// box (hidden) or lives in a frame of another process. `why` is for the Agent.
    case missing(String)
}

/// What the pane shows for the control right now; the Argo page words it.
public enum BrowserPointState: String, Equatable, Sendable {
    /// Outlined.
    case shown
    /// The control exists, but none of it is in the visible part of the pane.
    case offscreen
    /// The control is no longer on the page, or never could be outlined.
    case gone
}

public struct BrowserPointPlacement: Equatable {
    public let state: BrowserPointState
    /// The outline in the view's coordinates; only when `state` is `shown`.
    public let rect: CGRect?
    /// Why there is no outline; empty when there is one.
    public let why: String
}

public enum BrowserPointCue {
    /// How often the control's box is read while the request waits. A scroll
    /// or layout change moves the outline within this time.
    public static let interval: TimeInterval = 0.15
    public static let maxNote = 200

    /// The outline for `sample`, placed like the action outline: the CSS box
    /// scaled by page zoom × magnification, flipped unless the view is, and
    /// clipped to the view.
    public static func place(_ sample: BrowserPointSample, zoom: CGFloat, bounds: CGRect, flipped: Bool) -> BrowserPointPlacement {
        switch sample {
        case .missing(let why):
            return BrowserPointPlacement(state: .gone, rect: nil, why: why)
        case .box(let css):
            guard let rect = BrowserActionCue.viewRect(css, zoom: zoom, bounds: bounds, flipped: flipped) else {
                return BrowserPointPlacement(state: .offscreen, rect: nil, why: "控件在当前可见区域之外（用户没有滚动到它）")
            }
            return BrowserPointPlacement(state: .shown, rect: rect, why: "")
        }
    }
}

/// One request's outline over time: tells the page when what it shows
/// changes, and what the Agent hears when the request ends.
public struct BrowserPointTrack: Equatable {
    public private(set) var state: BrowserPointState?
    public private(set) var shown = false
    private var why = "没有取到控件的位置"

    public init() {}

    /// Notes what the pane shows now; true when that differs from before.
    public mutating func record(_ placement: BrowserPointPlacement) -> Bool {
        if placement.state == .shown { shown = true }
        if !placement.why.isEmpty { why = String(BrowserRedact.text(placement.why).prefix(BrowserPointCue.maxNote)) }
        let changed = state != placement.state
        state = placement.state
        return changed
    }

    /// The part of the `ask-user` reply about the outline. A request that was
    /// served without ever showing the control says so and why: the user got
    /// the words only.
    public var reply: [String: Any] {
        shown ? ["pointed": true] : ["pointed": false, "pointNote": why]
    }
}
