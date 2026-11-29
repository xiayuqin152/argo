import Foundation

/// The renderer and the transport recover independently. A renderer that died
/// while its credential was unavailable still needs one navigation when the
/// connection returns. A healthy page with the same cookie keeps its drafts.
public struct WorkspacePageRecovery: Sendable {
    public private(set) var loaded = false
    public private(set) var reloadPending = false
    private var crashes = CrashLimiter(limit: 3, window: 60)
    private struct ServerRevision: Equatable, Sendable {
        let version: String?
        let commit: String?
        let build: Int
    }
    private var serverRevision: ServerRevision?
    private var loadedRevision: ServerRevision?
    private var navigationRevision: ServerRevision?
    private var navigating = false

    public init() {}

    /// A connection pass begins. MAC-04: a loaded page stays on screen,
    /// readable and copyable, with its loaded revision; the pass ends either
    /// with the same credential and server code (the page is kept and follows
    /// the live link) or with one navigation (`afterConnect`).
    public mutating func connecting() {
        crashes = CrashLimiter(limit: 3, window: 60)
        guard !loaded else { return }
        reloadPending = false
        serverRevision = nil
        loadedRevision = nil
        navigationRevision = nil
        navigating = false
    }

    public enum ConnectOutcome: Equatable, Sendable {
        /// Load the page with the verified credential.
        case navigate
        /// The loaded document stays and follows the live link.
        case keep
        /// A navigation (the hello's, for new server code) is already
        /// replacing the document; its didFinish does the post-load work.
        case waitForNavigation
    }

    /// The pass produced a verified port and token. A page that never loaded,
    /// needs new server code, or holds another credential navigates; a
    /// navigation already in flight is only restarted for a new credential,
    /// and otherwise left alone: the document it replaces must not be
    /// treated as kept (BG1-14, C1-07).
    public func afterConnect(credentialChanged: Bool) -> ConnectOutcome {
        if navigating { return credentialChanged ? .navigate : .waitForNavigation }
        return !loaded || reloadPending || credentialChanged ? .navigate : .keep
    }

    /// The same build preserves drafts. Rebuilding one commit can change the
    /// web code; a build change during navigation is reconciled at its finish.
    public mutating func serverHello(_ hello: GatewayHello) -> Bool {
        serverCode(version: hello.version, commit: hello.commit, build: hello.build ?? 0)
    }

    /// Local health probes carry the same revision without a gateway hello.
    public mutating func localEndpoint(_ endpoint: LocalRuntimeEndpoint) -> Bool {
        serverCode(version: endpoint.version, commit: endpoint.commit, build: endpoint.status.serve?.build ?? 0)
    }

    private mutating func serverCode(version: String?, commit: String?, build: Int) -> Bool {
        serverRevision = ServerRevision(version: version, commit: commit, build: build)
        if loaded && loadedRevision != serverRevision { reloadPending = true }
        return reloadPending && !navigating
    }

    public mutating func navigationStarted() {
        navigationRevision = serverRevision
        navigating = true
        loaded = false
        reloadPending = false
    }

    public mutating func didLoad() {
        loaded = true
        loadedRevision = navigating ? navigationRevision : serverRevision
        navigating = false
        navigationRevision = nil
        reloadPending = loadedRevision != serverRevision
    }

    public mutating func navigationFailed() {
        loaded = false
        navigating = false
    }

    public mutating func rendererTerminated(now: Date = Date()) -> Bool {
        loaded = false
        navigating = false
        reloadPending = crashes.shouldReload(now: now)
        return reloadPending
    }

    public func shouldLoadAfterRecovery(credentialChanged: Bool) -> Bool {
        reloadPending || (loaded && credentialChanged)
    }
}
