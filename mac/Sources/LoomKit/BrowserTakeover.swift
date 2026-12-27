import Foundation

/// Whether a user's keyboard input means "I am working in this page" and the
/// Agent's write gate must close (D51).
///
/// Read-only shortcuts — find, find next/previous, zoom, copy — and a bare
/// modifier only look at the page. Treating them as page ownership would make
/// the Agent refuse its next write for nothing. Everything else (typing,
/// ⌘R, ⌘[ / ⌘], ⌘V, clicks) still takes the page over.
public enum BrowserTakeover {
    /// `characters` is `NSEvent.charactersIgnoringModifiers`. The decision is a
    /// pure function of the event so it can be tested without a Mac.
    public static func keyDownTakesOver(command: Bool, shift: Bool, option: Bool, control: Bool,
                                        characters: String) -> Bool {
        let key = characters.lowercased()
        // A modifier key on its own has no character; it is not page input.
        guard !key.isEmpty else { return false }
        // Only plain Command shortcuts are view-only. ⌥⌘ / ⌃⌘ combinations
        // belong to the shell or the app and still count as taking over.
        guard command, !option, !control else { return true }
        switch key {
        case "f", "c":
            // ⌘F find, ⌘C copy. ⇧⌘F is the editor's search, not listed in D51.
            return shift
        case "g":
            // ⌘G / ⇧⌘G find next/previous.
            return false
        case "=", "-", "0":
            // ⌘= / ⌘- / ⌘0 zoom.
            return shift
        default:
            return true
        }
    }

    /// Whether a pointer event actually lands on a live browser view's page
    /// rather than a parked/hidden view, a masked overlay hole, a scaled
    /// preview card, or a native overlay placed above the view.
    public static func pointerTargetsView(parked: Bool, hidden: Bool, hasOverlayHoles: Bool,
                                          inPreview: Bool, hitInView: Bool) -> Bool {
        !parked && !hidden && !hasOverlayHoles && !inPreview && hitInView
    }
}

/// When a tab the user took over goes back to its Agent without the user
/// pressing 「交还」 (UD-04).
///
/// A tab the user gave input to within `limit` is in use and never goes back on
/// its own. Otherwise it goes back once the user has been in another tab or
/// pane for `limit`, or as soon as its Agent asks for it. Times are monotonic
/// seconds (`systemUptime`).
public struct BrowserTakeoverIdle: Sendable {
    public static let limit: TimeInterval = 5 * 60

    private var lastInput: [String: TimeInterval] = [:]
    private var leftAt: [String: TimeInterval] = [:]
    private var focused: String?

    public init() {}

    /// User input on the tab's page, including D51's look-only keys and
    /// scrolling: the user is still using it.
    public mutating func input(_ tab: String, now: TimeInterval) {
        lastInput[tab] = now
        focus(tab, now: now)
    }

    /// The tab that has keyboard focus now; nil when another pane does.
    public mutating func focus(_ tab: String?, now: TimeInterval) {
        guard focused != tab else { return }
        if let old = focused { leftAt[old] = now }
        if let tab { leftAt[tab] = nil }
        focused = tab
    }

    /// A taken-over tab with no input seen in this app run (taken before a
    /// restart or reconnect): it counts as idle from now.
    public mutating func observe(_ tab: String, now: TimeInterval) {
        if lastInput[tab] == nil { lastInput[tab] = now }
    }

    public mutating func forget(_ tab: String) {
        lastInput[tab] = nil
        leftAt[tab] = nil
    }

    public func shouldRelease(_ tab: String, now: TimeInterval, agentWaiting: Bool) -> Bool {
        guard let input = lastInput[tab], now - input >= Self.limit else { return false }
        if agentWaiting { return true }
        guard focused != tab else { return false }
        return now - max(input, leftAt[tab] ?? input) >= Self.limit
    }
}

/// The tab Argo's own page last reported the user in (`use`), standing in
/// for keyboard focus while the page holds the keyboard. It belongs to that
/// document and to an existing tab: a page reload or the tab's removal clears
/// it, or a stale value would keep that tab "focused" and its 5-minute
/// hand-back would never fire (BG1-15).
public struct BrowserPageFocus: Equatable, Sendable {
    public private(set) var tab: String?
    public init() {}
    public mutating func use(_ tab: String?) { self.tab = tab }
    public mutating func pageReset() { tab = nil }
    /// Keep it only while the catalog still has the tab.
    public mutating func keep(in tabs: Set<String>) {
        if let tab, !tabs.contains(tab) { self.tab = nil }
    }
}

/// Takeover releases sent to the server and not yet acknowledged (UD04-3).
/// Input during an automatic release takes the tab again once it lands; the
/// mark belongs to that release, so it ends with it, with the connection
/// (`clear`) and with the tab (`forget`), and never applies to the user's own
/// 交还 (BG1-11).
public struct BrowserTakeoverReleases: Sendable {
    private struct Release: Sendable {
        let tab: String
        let automatic: Bool
        var retake = false
    }
    private var requests: [String: Release] = [:]

    public init() {}

    public mutating func sent(request: String, tab: String, automatic: Bool) {
        requests[request] = Release(tab: tab, automatic: automatic)
    }

    public func pending(_ tab: String) -> Bool { requests.values.contains { $0.tab == tab } }

    /// Input on a tab whose release is pending; true when it was absorbed.
    public mutating func input(_ tab: String) -> Bool {
        guard pending(tab) else { return false }
        for (id, r) in requests where r.tab == tab && r.automatic { requests[id]?.retake = true }
        return true
    }

    /// The server's answer; true when the tab must be taken again.
    public mutating func acknowledged(request: String, ok: Bool) -> Bool {
        guard let r = requests.removeValue(forKey: request) else { return false }
        return ok && r.retake
    }

    public mutating func forget(_ tab: String) { requests = requests.filter { $0.value.tab != tab } }

    public mutating func clear() { requests.removeAll() }
}
