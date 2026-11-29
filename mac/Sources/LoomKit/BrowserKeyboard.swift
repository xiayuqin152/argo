import Foundation

/// Who holds the keyboard on the page's side while a popup covers a native browser view,
/// as the page reports it with the popup's rectangles (`browserOverlay`).
///
/// A native tab view and Argo's own page share one window with one first responder. When a view
/// goes out of sight while it holds the keyboard, typing goes to a page nobody can see until the
/// user clicks (the first responder stays on the invisible view). The shell hands the keyboard
/// to Argo's page when a view is hidden or closed, and when a popup that took the page's focus
/// (a menu, the command palette) covers it. A popup that took no focus (a toast) leaves the
/// keyboard where it is. When the popup is gone and the page's focus is back on the view's
/// placeholder, the keyboard goes back to the view.
public struct BrowserOverlayFocus: Equatable, Sendable {
    /// The focused element is inside a popup.
    public var overlay: Bool
    /// The focused element is the placeholder of this tab's view.
    public var view: String?

    public init(overlay: Bool = false, view: String? = nil) {
        self.overlay = overlay
        self.view = view
    }

    public init(_ body: [String: Any]) {
        overlay = body["focus"] as? Bool == true
        view = (body["view"] as? String).flatMap { $0.isEmpty || $0.count > 128 ? nil : $0 }
    }

    /// One window shows every host and the shell hands each overlay message to
    /// every host's browser, while tab ids (`t1`, …) repeat between hosts. A
    /// popup holding the page's focus is about the whole page, but the
    /// placeholder named by `view` belongs to the host the message names; for
    /// any other host it names nothing, so that host's view never takes the
    /// keyboard back (S7).
    public init(_ body: [String: Any], hostID: UUID) {
        self.init(body)
        if (body["hostID"] as? String)?.lowercased() != hostID.uuidString.lowercased() { view = nil }
    }

    /// A covered view hands the keyboard to the page only while a popup holds the page's focus.
    public var takesKeyboard: Bool { overlay }

    /// An uncovered view that gave the keyboard up gets it back when the page's focus is on its placeholder.
    public func returnsKeyboard(to tab: String) -> Bool { !overlay && view == tab }
}

/// Keyboard handoffs around a popup. The live view stays mounted and masked;
/// covering it never parks it or changes its navigation state.
public enum BrowserKeyboardStep: Equatable, Sendable {
    case yieldKeyboard
    case reclaimKeyboard
}

public enum BrowserOverlayKeyboard {
    /// What to do to a view that a popup now covers, in order.
    public static func coverSteps(focus: BrowserOverlayFocus, yielded: Bool) -> [BrowserKeyboardStep] {
        var steps: [BrowserKeyboardStep] = []
        if focus.takesKeyboard, !yielded { steps.append(.yieldKeyboard) }
        return steps
    }

    /// What to do to a view the popup no longer covers.
    public static func uncoverSteps(focus: BrowserOverlayFocus, tab: String, yielded: Bool) -> [BrowserKeyboardStep] {
        yielded && focus.returnsKeyboard(to: tab) ? [.reclaimKeyboard] : []
    }
}

