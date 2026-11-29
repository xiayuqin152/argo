import Foundation

/// Requests from the shell to the page (a menu command from the Dock, text
/// from the Services menu) that may arrive while the page is still loading or
/// is being replaced. They wait here and go out, in order, once the new
/// document is ready, the same way `AttentionDelivery` holds a notification
/// target (C1-07). The queue is short: a user who clicks five times while the
/// window is loading means the last few clicks, not a backlog.
public struct PageCallQueue<Call> {
    public static var limit: Int { 4 }
    private var pageReady = false
    private var held: [Call] = []

    public init() {}

    /// The document that could run a call is going away.
    public mutating func suspend() { pageReady = false }

    /// The new document is ready; returns what waited, oldest first.
    public mutating func ready() -> [Call] {
        pageReady = true
        defer { held = [] }
        return held
    }

    /// Offer a call. Returns it when a ready page can take it now; otherwise
    /// it waits until `ready()`, dropping the oldest beyond `limit`.
    public mutating func offer(_ call: Call) -> Call? {
        if pageReady { return call }
        held.append(call)
        if held.count > Self.limit { held.removeFirst(held.count - Self.limit) }
        return nil
    }

    public var waiting: Int { held.count }
}

/// What the shell asks the page to do on the user's behalf.
public enum PageCall: Equatable, Sendable {
    /// A page command id (`window.loom.command`), e.g. `newAgent`.
    case command(String)
    /// Text that becomes a draft in the visible Agent's input box; never sent.
    case draft(String)
}
