import Foundation

/// The page-dependent work of one host's session, and when it may run.
///
/// The window's page is served by the local host, but every host has its own
/// browser channel and cleanup consumer. A dev machine can connect long after
/// the page finished loading (it is slower, it upgrades loomd first, or it was
/// paired later), so those must run when *its* connection becomes ready, not
/// only when the page loads. Upgrade notes are the exception: they wait until a
/// page is there to show them.
public struct HostReadyDelivery: Equatable {
    public struct Actions: Equatable {
        public let startBrowserHost: Bool
        public let drainDomainCleanup: Bool
        /// Notes to show now; empty while no page has finished loading.
        public let notes: [String]

        public init(startBrowserHost: Bool, drainDomainCleanup: Bool, notes: [String]) {
            self.startBrowserHost = startBrowserHost
            self.drainDomainCleanup = drainDomainCleanup
            self.notes = notes
        }
    }

    /// The window's page finished loading at least once since it attached.
    public private(set) var pageLoaded = false
    /// Upgrade notes the page has not been able to show yet.
    public private(set) var pendingNotes: [String] = []

    public init() {}

    /// The window closed: a later page must finish loading before notes show.
    public mutating func detach() {
        pageLoaded = false
    }

    /// A new connection pass replaces the previous pass's notes.
    public mutating func beginConnect() {
        pendingNotes = []
    }

    public mutating func setNotes(_ notes: [String]) {
        pendingNotes = notes
    }

    public mutating func appendNote(_ note: String) {
        pendingNotes.append(note)
    }

    /// This host's connection pass succeeded.
    /// - Parameters:
    ///   - hasToken: the verified HTTP token exists.
    ///   - hasBrowserTabs: the window's browser tabs are attached.
    ///   - browserHostLive: this host's browser connection is already running.
    public mutating func connected(hasToken: Bool, hasBrowserTabs: Bool,
                                   browserHostLive: Bool) -> Actions {
        Actions(startBrowserHost: hasToken && hasBrowserTabs && !browserHostLive,
                drainDomainCleanup: hasToken,
                notes: takeNotes())
    }

    /// The window's page finished loading: notes that waited can be shown now,
    /// and a host that connected before the page did still gets its browser
    /// channel and cleanup.
    public mutating func pageDidLoad(hasToken: Bool, hasBrowserTabs: Bool,
                                     browserHostLive: Bool) -> Actions {
        pageLoaded = true
        return connected(hasToken: hasToken, hasBrowserTabs: hasBrowserTabs,
                         browserHostLive: browserHostLive)
    }

    private mutating func takeNotes() -> [String] {
        guard pageLoaded, !pendingNotes.isEmpty else { return [] }
        defer { pendingNotes = [] }
        return pendingNotes
    }
}
