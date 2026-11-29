import Foundation

/// What the shell publishes about one tab: the fields the server catalog and
/// the Argo page show. Takeover and the sequence number are not observed from
/// the page, so they are not part of it.
public struct BrowserTabObservation: Equatable, Sendable {
    public var url: String
    public var title: String
    public var loading: Bool
    public var canGoBack: Bool
    public var canGoForward: Bool

    public init(url: String, title: String, loading: Bool, canGoBack: Bool, canGoForward: Bool) {
        self.url = url; self.title = title; self.loading = loading
        self.canGoBack = canGoBack; self.canGoForward = canGoForward
    }

    fileprivate func sameNavigation(as other: BrowserTabObservation) -> Bool {
        url == other.url && loading == other.loading && canGoBack == other.canGoBack && canGoForward == other.canGoForward
    }
}

/// Decides, per tab, whether a KVO-driven refresh has to reach the server and
/// the Argo page. Every refresh costs a WS frame (the server saves its catalog
/// and broadcasts the tab list) and a page redraw of every browser pane, and a
/// page that rewrites its title many times a second (an unread count, a
/// marquee, playback progress in the title) used to pay that for each change.
///
///  - A state equal to the last published one is dropped.
///  - A change of url, loading, back or forward is published at once: it is
///    navigation, and the page and the Agent act on it.
///  - A change of the title alone is published at once when the last title went
///    out at least `titleInterval` ago (the leading edge). Inside the window the
///    newest title waits for the window's end and is published then, once (the
///    trailing edge), so the final title is never lost.
///
/// A published state carries the latest title, so a navigation change inside
/// the window also ends the wait and the title is never older than the state it
/// rides on. The shell owns one trailing timer per tab: the decision returns
/// `.trailing` exactly once per window and the shell calls back with
/// `.trailing` when the timer fires.
public struct BrowserTabStateCoalescer: Equatable, Sendable {
    public static let titleInterval: TimeInterval = 0.25

    public enum Trigger: Sendable {
        /// A KVO callback: the page changed something.
        case changed
        /// The timer of a held title fired: publish whatever differs now.
        case trailing
        /// Report the current state whether or not it changed (the host just
        /// became ready and the server has not seen the page's state).
        case resync
    }

    public enum Decision: Equatable, Sendable {
        /// Publish this state now.
        case send
        /// Nothing to publish.
        case skip
        /// Publish nothing now; call back with `.trailing` after this long.
        case trailing(after: TimeInterval)
    }

    private struct Entry: Equatable {
        var published: BrowserTabObservation
        var titleSentAt: Double?
        var trailingScheduled = false
    }

    private var entries: [String: Entry] = [:]

    public init() {}

    /// `time` is monotonic seconds. The caller publishes on `.send`.
    public mutating func decide(tab: String, _ observed: BrowserTabObservation, at time: Double,
                                trigger: Trigger = .changed) -> Decision {
        guard var entry = entries[tab] else {
            entries[tab] = Entry(published: observed, titleSentAt: nil)
            return .send
        }
        if trigger == .trailing { entry.trailingScheduled = false }
        if trigger != .resync, observed == entry.published {
            entries[tab] = entry
            return .skip
        }
        if trigger == .changed, observed.sameNavigation(as: entry.published) {
            // Only the title differs.
            let elapsed = entry.titleSentAt.map { time - $0 } ?? .infinity
            if elapsed < Self.titleInterval {
                guard !entry.trailingScheduled else { entries[tab] = entry; return .skip }
                entry.trailingScheduled = true
                entries[tab] = entry
                return .trailing(after: Self.titleInterval - elapsed)
            }
        }
        if observed.title != entry.published.title { entry.titleSentAt = time }
        entry.published = observed
        entry.trailingScheduled = false
        entries[tab] = entry
        return .send
    }

    /// The tab is gone (or has no state to publish): its next state is a first one.
    public mutating func forget(tab: String) {
        entries[tab] = nil
    }
}
