import AppKit
import ImageIO
import LoomKit
import Network
import QuartzCore
import SwiftUI
import UniformTypeIdentifiers
import WebKit

struct BrowserAdoptRequest {
    let requestId: String
    let provisional: String
    let opener: String?
    let ws: String
    let url: String
    let user: Bool
    /// Top-level tab (group) the page belongs to; sent by the page when the
    /// user opens a URL inside a browser pane that has no current page.
    var group: String?
    /// One-time token of a `loomd ui url` link, carried from the page's open
    /// request to loomd: only an adoption that has it becomes that Agent's tab.
    var claim: String?
}

struct BrowserUIRequest {
    let requestId: String
    let action: String
    let ws: String
    var tab: String?
    var tabs: [String]?
    var name: String?
    var active: Bool?
    var previousTakeover: Bool?
}

struct BrowserDialogNotice {
    let id: String
    let tab: String
    let kind: String
    let message: String
    let defaultPrompt: String?
}

struct BrowserDialogClosed {
    let id: String
    let tab: String
    let accepted: Bool
}

/// How a page dialog or file chooser waiting for the Agent ended.
enum BrowserDialogOutcome {
    case answered(BrowserDialogAnswer)
    case files([URL])
    /// Takeover, revoke or a grant moving away: the user answers natively.
    case native
}

/// Files staged for the next file chooser of one tab (`upload @eN`).
final class BrowserArmedUpload {
    let urls: [URL]
    /// nil until the chooser opens; "" when it took the files, else the reason it could not.
    var outcome: String?
    init(urls: [URL]) { self.urls = urls }
}

struct BrowserDownloadNotice {
    let id: String
    let tab: String
    let name: String
    let state: String
    let received: Int64
    let total: Int64
    /// An Agent download (api.md v1.42): failures carry their reason.
    var agent = false
    var error: String?
}

/// Local WKWebView pages for one host window. The server catalog is the sole
/// authority for tab identity/order/name/workspace/active; this controller only
/// executes the pages and reports state. It never writes a local UserDefaults
/// catalog and never closes catalog tabs on window teardown.
@MainActor
final class BrowserTabsController: NSObject, WKNavigationDelegate, WKUIDelegate {
    static let agentWorld = WKContentWorld.world(name: "loom-agent")
    private static let isoFormatter = ISO8601DateFormatter()

    private struct HostPushKey: Equatable {
        let ws: String
        let connected: Bool
        let ready: Bool
        let available: Bool
        let leaseActive: Bool
        let leaseWorkspace: String
        let reason: String
    }

    let hostID: UUID
    private unowned let page: WKWebView
    private weak var container: NSView?
    private let store: WKWebsiteDataStore
    private(set) var catalog = BrowserCatalog()
    private(set) var epoch = ""
    private var views: [String: LoomBrowserView] = [:]
    private var provisional: [String: LoomBrowserView] = [:]
    private var ephemeralCaptures: [ObjectIdentifier: LoomBrowserView] = [:]
    private var ephemeralDelegates: [ObjectIdentifier: OffscreenCaptureDelegate] = [:]
    private var ephemeralSources: [ObjectIdentifier: String] = [:]
    private var pendingOpens = BrowserPendingOpens()
    private var panes = BrowserPaneModel()
    /// Argo's page (re)load owes the Web side one re-send of every tab's zoom; the
    /// one-shot flag owns its own consumption (F-M3).
    private var zoomRepush = BrowserZoomRepushState()
    /// Native browser views the page currently places on screen (the page-hang record lists it).
    var visiblePaneCount: Int { panes.panes.count }

    struct VisibleBrowserSurface {
        weak var view: LoomBrowserView?
        let frameInContainer: NSRect
        let overlayHolesInView: [CGRect]
        let viewHeight: CGFloat
        let viewFlipped: Bool
        let sleepCoverImage: NSImage?
    }

    func visibleBrowserSurfaces() -> [VisibleBrowserSurface] {
        guard !closed, let container else { return [] }
        var out: [VisibleBrowserSurface] = []
        for (id, view) in views where !view.parked && !view.isHidden && view.isDescendant(of: container) {
            let frame = view.convert(view.bounds, to: container)
            guard frame.width > 1, frame.height > 1 else { continue }
            let scale = frame.width / view.bounds.width
            let holes = view.overlayHoles.map { $0.applying(CGAffineTransform(scaleX: scale, y: scale)) }
            out.append(VisibleBrowserSurface(
                view: view,
                frameInContainer: frame,
                overlayHolesInView: holes,
                viewHeight: frame.height,
                viewFlipped: view.isFlipped,
                sleepCoverImage: sleepCovers[id]?.image
            ))
        }
        return out
    }

    func markVisibleViewsNeedsDisplay() {
        guard !closed else { return }
        for view in views.values where !view.parked && !view.isHidden {
            view.needsDisplay = true
        }
    }
    private var stateSeq: [String: Int] = [:]
    private var lastState: [String: BrowserTabState] = [:]
    /// Which tab state has reached the server and the page: unchanged states are
    /// dropped and a flapping title goes out at most every 250 ms. The timer of
    /// a held title is the tab's entry in `stateTrailing`.
    private var stateCoalescer = BrowserTabStateCoalescer()
    private var stateTrailing: [String: Task<Void, Never>] = [:]
    /// Argo popups over the page, in CSS viewport pixels (same space as
    /// browserFrame.rect). Intersections are cut out of the live native view
    /// so popups show through without replacing the page with an async snapshot.
    private var overlayRects: [CGRect] = []
    private var overlayFocus = BrowserOverlayFocus()
    /// The user picking an element on one tab (toolbar 选取元素).
    private var pick: BrowserPickSession?
    private var demo: BrowserDemo?
    private let assistance = BrowserAssistance()
    let history = BrowserHistory()
    private var demoStopping = false
    /// FT127-01: the session/revision last pushed to the page.
    private var demoPushed = ""
    private var demoStartingTab: String?
    private var demoStartGen: UInt64 = 0
    private var demoStarting: Bool { demoStartingTab != nil }
    private weak var demoContentController: WKUserContentController?
    private var demoStopTimeout: Task<Void, Never>?
    private var demoStopError: String?
    /// B-06: whether this WebKit gave the tabs 「检查元素」 and the in-app inspector.
    private var inspector: BrowserInspectorStatus = .unsupported
    /// B-04: the action outline each tab shows, and which cue may remove it.
    private var cueBoxes: [String: NSView] = [:]
    private var cueGenerations = BrowserCueGenerations()
    /// B-04: `ask-user --point`: the outline each tab keeps while its request
    /// waits, and what the request has shown of it so far.
    private var pointBoxes: [String: NSView] = [:]
    private var pointTracks: [String: BrowserPointTrack] = [:]
    private var demoReleaseAfterStop: String?
    private var hostConnected = false
    private var hostReady = false
    private var grant: BrowserGrant?
    private var closed = false
    var isClosed: Bool { closed }
    private var provisionalSeq = 1
    private var requestSeq = 1
    private var dialogSeq = 0
    private var grantApproval = BrowserGrantApproval()
    private var activePrompts: [UInt: () -> Void] = [:]
    private var promptSeq: UInt = 0
    private var nativePromptEpoch: UInt = 0
    private let sheetPrompts: SheetPromptQueue<NSApplication.ModalResponse>
    private let controllerPromptTag = UUID()
    /// Tabs awaiting a server closedAck; the canonical catalog is unchanged
    /// until the server commits.
    private var pendingClose: Set<String> = []
    /// Provisional popups closed via `webViewDidClose(_:)` before `adopted` or
    /// `adoptError` arrived.
    private var closedProvisionals = BrowserClosedProvisionals()
    private var popupRateGate = BrowserPopupRateGate()
    private var groupClosures = BrowserGroupClosures()
    private var groupCloseTimeouts: [String: Task<Void, Never>] = [:]
    private enum TrackedUIOutcome {
        case pending
        case resolved(ok: Bool, error: String?)
    }
    private var pendingUI: [String: BrowserUIRequest] = [:]
    private var trackedUIOutcomes: [String: TrackedUIOutcome] = [:]
    private var lifecycleObservers: [NSObjectProtocol] = []
    private var downloads: BrowserDownloads?
    private var inputMonitor: Any?
    private var pointerMonitor: Any?
    private var lastPointerMoveUse: Double = 0
    private var lastScrollUse: Double = 0
    /// UD-04: how long the user has left the tabs they took over alone, and
    /// the check that hands them back (runs only while a tab is taken over).
    private var takeoverIdle = BrowserTakeoverIdle()
    private var takeoverTimer: Timer?
    /// Tabs reported idle to the current server connection.
    private var idleReported: Set<String> = []
    /// The tab whose toolbar or pane Argo's page last reported the user in;
    /// nil once the page's focus went elsewhere (UD04-1).
    private var pageFocus = BrowserPageFocus()
    /// FT46-02: what the user closed, for ⌘⇧T; and what a pending close was.
    private var closedTabs = BrowserClosedTabs()
    /// BG51-01: crashes the tab's Agent has not been told about yet.
    private var crashNotes = BrowserCrashNotes()
    private var closingInfo: [String: (ws: String, url: String, title: String, user: Bool)] = [:]
    /// Takeover releases waiting for the server's ack (UD04-3, BG1-11).
    private var takeoverReleases = BrowserTakeoverReleases()
    private(set) var networkSetupError: String?
    private var networkSetupErrorShown = false
    /// What `configureNetwork` actually applied: `true` when navigation goes
    /// through the dev machine's SOCKS listener. Direct egress (`false`) owns
    /// this Mac's network, so a dev machine's loopback URL must not be loaded
    /// here (R2). Conservative until configured.
    private var egressViaDevMachine = true
    /// How many loopback navigations this browser has refused. An Agent action
    /// records the value before it clicks and asks for anything newer: a click
    /// that starts a blocked navigation must not look like a success with the
    /// old page still open (N3).
    private var loopbackRefusalCount = 0
    private var lastLoopbackRefusalMessage: String?

    var loopbackRefusalMark: Int { loopbackRefusalCount }

    func takeLoopbackRefusal(after mark: Int) -> String? {
        guard loopbackRefusalCount > mark else { return nil }
        return lastLoopbackRefusalMessage
    }

    /// Workspace whose tabs record console/network for the Agent: the active
    /// grant's, "" when there is none. Buffers exist only while recording.
    private var observedWorkspace = ""
    private var observeBuffers: [String: BrowserObserveBuffer] = [:]
    /// FT119-02: which hosts' failed responses keep the head of their body.
    var observeBodies = BrowserObserveBodyRule()
    /// FT119-01: tabs the user asked to record (「记录报错」) without an
    /// Agent grant, until the tab closes; and what the page last showed.
    private var userObserved: Set<String> = []
    private var shownProblems: [String: String] = [:]
    private var problemPushes: Set<String> = []
    /// Page dialogs and file choosers waiting for the Agent, and their WebKit
    /// completions (always resumed exactly once).
    private var dialogs = BrowserDialogBook()
    private var dialogWaiters: [String: CheckedContinuation<BrowserDialogOutcome, Never>] = [:]
    /// Who last acted on each tab: Agent commands and the user's own clicks
    /// and keys (BG5-01 dialog/chooser/download routing).
    private var actors = BrowserTabActors()
    private var armedUploads: [String: BrowserArmedUpload] = [:]
    private var uploadReservations = BrowserUploadReservations()
    private let grantPrompts = BrowserGrantPromptModel()
    private var grantBanner: NSHostingView<BrowserGrantBanner>?
    /// Private staging directories of `upload`, removed with their tab.
    private var uploadDirs: [String: [URL]] = [:]
    /// FT65-02: tabs hidden for 30 minutes release their view; the last frame
    /// covers the pane while a woken tab loads again.
    private var sleepBook = BrowserSleepBook()
    private var sleepTimer: Timer?
    private var sleepQueueTail: Task<Void, Never>?
    private var sleepQueueSeq: UInt64 = 0
    private var sleepCovers: [String: BrowserSnapshotView] = [:]
    private let sleepSettings = BrowserSleepSettings()
    /// Tabs evicted by `BrowserMemoryWatchdog` for exceeding the hard 3.5 GB
    /// WebContent footprint ceiling. Suppressed from crash auto-reload and
    /// passive view recreation until the user or Agent explicitly retries/navigates.
    private var memoryEvicted: Set<String> = []
    private var memoryWatchdogTimer: Timer?
    private var memoryPressureObserver: NSObjectProtocol?
    private let darkMode = BrowserDarkModeController()
    private let externalApps = BrowserExternalAppStore()
    private var externalAppDeduper = BrowserExternalAppDeduper()
    private var lastHostPushed: HostPushKey?
    private var lastSleepingPushed: (ws: String, ids: [String])?
    private final class SharedSchedulingHold {
        var holds = 0
        var agentSchedulingPrevious: WKPreferences.InactiveSchedulingPolicy?
    }
    private var schedulingHolds: [ObjectIdentifier: SharedSchedulingHold] = [:]

    private var visibleWorkspace: String { panes.visibleWorkspace ?? "" }
    private var effectiveWorkspace: String {
        visibleWorkspace.isEmpty ? (catalog.active.keys.sorted().first ?? catalog.tabs.first?.ws ?? "") : visibleWorkspace
    }

    var onState: ((String, BrowserTabState) -> Void)?
    var onUserClose: ((String, String) -> Void)?
    var onAdopt: ((BrowserAdoptRequest) -> Void)?
    /// The host's display name for this controller's native confirmations;
    /// one window shows every host, so a sheet must say which one it is about.
    var hostName: () -> String = { "远程" }
    /// Opens an http/https URL in the system browser through the window's
    /// remote-loopback egress policy rather than raw NSWorkspace.open.
    var onOpenExternal: ((URL) -> Void)?
    var onUI: ((BrowserUIRequest) -> Void)?
    /// (tab, idle): a taken-over tab crossed the idle limit, or was used again
    /// after it (UD-04). The server hands an idle tab to an Agent that asks.
    var onTakeoverIdle: ((String, Bool) -> Void)?
    var onGrantRequest: ((String) -> Void)?
    var onGrantRevoke: ((String) -> Void)?
    var onDialog: ((BrowserDialogNotice) -> Void)?
    var onDialogClosed: ((BrowserDialogClosed) -> Void)?
    var onDownload: ((BrowserDownloadNotice) -> Void)?
    /// Streams a finished Agent download to the dev machine (the host's
    /// managed transfer path).
    var onAgentDownload: ((BrowserDownloadNotice, URL, String) async throws -> Void)?
    /// B-08: puts a finished user download into the host's upload directory.
    var onLocalUpload: ((URL, String) async throws -> TransferredFile)?
    /// B-12: the host's managed transfer endpoint, for 「从远程选择…」.
    var onTransferEndpoint: (() -> FileTransferEndpoint?)?
    /// B-12: file choosers waiting for the page's dev-machine pick.
    private var remoteChoosers: [String: (tab: String, ws: String, done: CheckedContinuation<[URL]?, Never>, staging: Bool)] = [:]
    private var remoteChooserSeq = 0
    /// The user allowed a workspace from an Agent's authorization request.
    var onGrantAllow: ((String) -> Void)?
    /// (request id, reason) when a request is denied or dismissed.
    var onGrantDecline: ((String, String) -> Void)?

    /// The host object owned these callbacks; once it is stopped there is no
    /// server to adopt or acknowledge anything, so no provisional tab or UI
    /// request may be left waiting on a dead closure.
    func detachHostCallbacks() {
        KeepAwakeCenter.shared.control(.browser, active: false, owner: self)
        onState = nil
        onUserClose = nil
        onAdopt = nil
        onUI = nil
        onTakeoverIdle = nil
        onGrantRequest = nil
        onGrantRevoke = nil
        onDialog = nil
        onDialogClosed = nil
        onDownload = nil
        onAgentDownload = nil
        onLocalUpload = nil
        onTransferEndpoint = nil
        onGrantAllow = nil
        onGrantDecline = nil
    }

    private static var stores: [UUID: WKWebsiteDataStore] = [:]

    /// The host was removed: drop the cached store so WebKit can delete it.
    static func forgetStore(_ host: UUID) { stores[host] = nil }
    /// One notice per launch when the allowed-by-default third-party cookies
    /// cannot be delivered (BrowserCookies), not one per host.
    private static var cookieNoticeShown = false

    /// The host was removed: drop the cached store reference and let
    /// `HostDataPurge` remain the single owner of deferred WebKit data-store
    /// deletion (500 ms teardown delay + durable next-launch retry), avoiding
    /// an immediate teardown race while terminating WebContent processes still
    /// hold the store.
    static func purgeStore(hostID: UUID, completion: @escaping (Error?) -> Void = { _ in }) {
        stores.removeValue(forKey: hostID)
        let queued = DataStorePurgeQueue().pending
        if !HostDataStores.all(hostID).allSatisfy(queued.contains) {
            HostDataPurge.shared.remove(host: hostID, name: HostStore.shared.host(hostID)?.displayName ?? "远程")
        }
        let error: Error? = nil
        completion(error)
    }

    /// This host's third-party cookie policy and what the store did with it. The
    /// policy is applied here, before any page exists, so the first navigation
    /// already runs under it.
    private let cookieSettings: BrowserCookieSettings
    private var cookieState: BrowserCookieState
    /// The zoom levels the user chose, per site, for this host (U148).
    private let zoomSettings: BrowserZoomCache
    /// Pages visited with this host for the address bar's completion. Mac-local,
    /// bounded; never uploaded and never logged.
    private let addressHistory: BrowserHistoryCache
    /// Titles: at most one write per entry per 10 s, with the latest value
    /// written when the interval ends. The visit itself is written at didFinish.
    private var titleThrottle = BrowserTitleWriteThrottle()
    private var pendingTitles: [String: String] = [:]
    private var titleTasks: [String: Task<Void, Never>] = [:]
    /// Tabs the server restored when this controller first learned the
    /// catalog: their first page load is a restore, not a new visit.
    private var restoredTabs: Set<String> = []
    private var catalogSeeded = false
    private var clearingHistory = false

    init(hostID: UUID, page: WKWebView, sheetPrompts: SheetPromptQueue<NSApplication.ModalResponse>) {
        self.hostID = hostID
        self.page = page
        self.sheetPrompts = sheetPrompts
        let dataStore: WKWebsiteDataStore
        if let existing = Self.stores[hostID] {
            dataStore = existing
        } else {
            dataStore = WKWebsiteDataStore(forIdentifier: HostDataStores.browser(hostID))
            Self.stores[hostID] = dataStore
        }
        store = dataStore
        let settings = BrowserCookieSettings(host: hostID)
        cookieSettings = settings
        zoomSettings = BrowserZoomCache(host: hostID)
        addressHistory = BrowserHistoryCache(host: hostID)
        cookieState = BrowserCookies.apply(allowThirdParty: settings.allowThirdParty,
                                           to: WebKitTrackingPrevention(store: dataStore))
        super.init()
        if cookieState.degraded { NSLog("Argo: 浏览器无法放开第三方 Cookie（%@）", cookieState.status.rawValue) }
    }

    /// Settings › 浏览器 asked for a policy: save it, apply it to this host's
    /// store and tell the page what happened. Open pages keep what they have
    /// until they reload.
    private func setThirdPartyCookies(_ allow: Bool) {
        cookieSettings.allowThirdParty = allow
        cookieState = BrowserCookies.apply(allowThirdParty: allow, to: WebKitTrackingPrevention(store: store))
        if cookieState.degraded { NSLog("Argo: 浏览器无法放开第三方 Cookie（%@）", cookieState.status.rawValue) }
        pushCookies()
        noticeCookieDegradation()
    }

    private func pushCookies() {
        guard !closed else { return }
        page.evaluateJavaScript(NativeBridge.browserCookies(cookieState, hostID: hostID), completionHandler: nil)
    }

    private func pushClosedTabs(_ ws: String) {
        pushEvent(["type": "closedTabs", "ws": ws, "tabs": closedTabs.list(ws).map(\.json)])
    }

    private func pushDownloadSettings() {
        guard !closed else { return }
        page.evaluateJavaScript(NativeBridge.browserDownloads(askLocation: BrowserDownloadSettings().askLocation), completionHandler: nil)
    }

    /// B-07/B-08: a download row's action from the page.
    private func downloadAction(_ body: [String: Any]) {
        guard let id = body["id"] as? String, let action = body["action"] as? String, let downloads else { return }
        let ws = body["ws"] as? String ?? visibleWorkspace
        switch action {
        case "cancel": downloads.cancel(id: id)
        case "clear": downloads.forget(id: id)
        case "reveal", "open":
            guard let file = downloads.finished.file(id), FileManager.default.fileExists(atPath: file.path) else {
                showNativeError("找不到这个下载的文件，可能已被移动或删除。")
                return
            }
            if action == "reveal" { NSWorkspace.shared.activateFileViewerSelecting([file]); return }
            // BG75-01: opening runs code for these; ask first (Gatekeeper still checks the mark).
            guard BrowserDownloadSafety.needsConfirmation(file.lastPathComponent) else {
                NSWorkspace.shared.open(file)
                return
            }
            guard let window = page.window else { return }
            let text = BrowserDownloadSafety.confirmation(file.lastPathComponent, source: "网页下载")
            let alert = NSAlert()
            alert.messageText = text.title
            alert.informativeText = text.detail
            alert.addButton(withTitle: "取消")
            alert.addButton(withTitle: "打开")
            alert.alertStyle = .warning
            let startPromptEpoch = nativePromptEpoch
            Task { @MainActor [weak self, weak window] in
                guard let self, let window, !self.closed, self.nativePromptEpoch == startPromptEpoch else { return }
                let response = await self.presentNativeAlert(alert, on: window)
                if !self.closed, self.nativePromptEpoch == startPromptEpoch, response == .alertSecondButtonReturn { NSWorkspace.shared.open(file) }
            }
        case "agent", "path":
            guard let mode = BrowserDownloadSend(rawValue: action) else { return }
            sendDownload(id: id, mode: mode, ws: ws)
        default: break
        }
    }

    /// B-08 / FT42-01: the file goes to the host's upload directory (a local
    /// host reads it where it is), then into an Agent's draft or the clipboard.
    private func sendDownload(id: String, mode: BrowserDownloadSend, ws: String) {
        let reply = { (fields: [String: Any]) in
            var event: [String: Any] = ["type": "downloadSent", "ws": ws, "id": id, "mode": mode.rawValue]
            for (k, v) in fields { event[k] = v }
            self.pushEvent(event)
        }
        guard let file = downloads?.finished.file(id), FileManager.default.fileExists(atPath: file.path) else {
            reply(["error": "找不到这个下载的文件，可能已被移动或删除"]); return
        }
        let size = (try? FileManager.default.attributesOfItem(atPath: file.path)[.size] as? NSNumber)?.int64Value ?? 0
        if let refusal = BrowserDownloadSend.refusal(size: size) { reply(["error": refusal]); return }
        let local = HostStore.shared.host(hostID)?.isLocal == true
        Task { @MainActor [weak self] in
            guard let self else { return }
            do {
                let path: String
                if local { path = file.path } else {
                    guard let upload = self.onLocalUpload else { throw LoomError.message("远程未连接") }
                    path = try await upload(file, file.lastPathComponent).path
                }
                if mode == .path {
                    NSPasteboard.general.clearContents()
                    NSPasteboard.general.setString(path, forType: .string)
                }
                reply(["path": path])
            } catch {
                reply(["error": "传到远程失败：\(error.localizedDescription)"])
            }
        }
    }

    private func noticeCookieDegradation() {
        guard cookieState.degraded, !Self.cookieNoticeShown, !closed, let window = page.window else { return }
        Self.cookieNoticeShown = true
        let alert = NSAlert()
        alert.messageText = "没能放开第三方 Cookie"
        alert.informativeText = BrowserCookies.degradedNotice(cookieState)
        alert.addButton(withTitle: "好")
        let startPromptEpoch = nativePromptEpoch
        Task { @MainActor [weak self, weak window] in
            guard let self, let window, !self.closed, self.nativePromptEpoch == startPromptEpoch else { return }
            _ = await self.presentNativeAlert(alert, on: window)
        }
    }

    var catalogRevision: Int { catalog.revision }
    func attach(container: NSView) {
        self.container = container
        downloads = BrowserDownloads(window: container.window, sheetPrompts: sheetPrompts, promptTags: [hostID, controllerPromptTag], onEvent: { [weak self] notice in
            guard let self, !self.closed,
                  BrowserAgentDownload.shouldForwardEvent(agent: notice.agent, state: notice.state, tabExists: self.catalog.tab(notice.tab) != nil) else { return }
            self.onDownload?(notice)
        }, onAgentFile: { [weak self] notice, file, workspace in
            guard let self, !self.closed,
                  let ws = BrowserAgentDownload.uploadWorkspace(tabWorkspace: self.catalog.tab(notice.tab)?.ws, capturedWorkspace: workspace),
                  let upload = self.onAgentDownload else {
                throw BrowserError("client_unavailable", "本地浏览器连接已结束")
            }
            try await upload(notice, file, ws)
        })
        guard inputMonitor == nil else { return }
        inputMonitor = NSEvent.addLocalMonitorForEvents(matching: [.leftMouseDown, .rightMouseDown, .otherMouseDown, .keyDown]) { [weak self] event in
            self?.noticeUserInput(event)
            return event
        }
        installLifecycleObservers()
        syncSleepTimer()
        startMemoryWatchdog()
    }

    private func syncSleepTimer() {
        if !closed && container != nil && sleepBook.hasHidden {
            guard sleepTimer == nil else { return }
            let timer = Timer(timeInterval: BrowserSleep.checkInterval, repeats: true) { [weak self] _ in
                MainActor.assumeIsolated { self?.sleepCheck() }
            }
            timer.tolerance = 10
            RunLoop.main.add(timer, forMode: .common)
            sleepTimer = timer
        } else if sleepTimer != nil {
            sleepTimer?.invalidate()
            sleepTimer = nil
        }
    }

    /// `report: false` is for a host that has not connected yet: it has no
    /// reserved port until its first connection picks one, which is not something
    /// to tell the user about. Navigation stays blocked (the error is kept) and the
    /// message appears if the user tries to navigate before the connection pass
    /// configures the port.
    func configureNetwork(socksPort: Int?, report: Bool = true) {
        networkSetupErrorShown = false
        guard let socksPort else {
            // Required dev-machine egress has no valid reserved SOCKS port.
            // Do not invent a fallback port and do not navigate directly.
            egressViaDevMachine = true
            darkMode.configureNetwork(socksPort: nil, remote: hostIsRemote, viaDevMachine: true)
            networkSetupError = "浏览器要求经远程 SOCKS 出网，但本地保留端口不可用；网页导航已暂停。请重新连接或检查远程 gateway。"
            if report { reportNetworkSetupError() }
            return
        }
        networkSetupError = nil
        egressViaDevMachine = socksPort > 0
        darkMode.configureNetwork(socksPort: socksPort, remote: hostIsRemote, viaDevMachine: egressViaDevMachine)
        if socksPort > 0, let port = NWEndpoint.Port(rawValue: UInt16(socksPort)) {
            store.proxyConfigurations = [ProxyConfiguration(socksv5Proxy: .hostPort(host: "127.0.0.1", port: port))]
        } else {
            // The user explicitly turned off dev-machine egress.
            store.proxyConfigurations = []
        }
    }

    /// The Chinese explanation for a navigation this browser must not make: a
    /// dev machine's browser running with direct egress would resolve a
    /// loopback host on this Mac. Returns nil when the URL may be loaded.
    /// The whole decision is LoomKit's `refusesLoopback`, so the app target and
    /// the unit tests cannot disagree about it (X1).
    func loopbackRefusalMessage(for url: URL) -> String? {
        let scheme = url.scheme?.lowercased() ?? ""
        guard scheme == "http" || scheme == "https",
              BrowserEgress.refusesLoopback(url: url, remote: hostIsRemote, viaDevMachine: egressViaDevMachine) else { return nil }
        return "这台远程的浏览器没有经远程出网，不能打开远程上的环回地址（\(url.host ?? url.absoluteString)）。请用系统浏览器经隧道打开。"
    }

    /// Tell the page, which shows a non-modal notice and merges the same
    /// host+URL within 3 s (「另有 N 次被拒」). A window-modal alert here would
    /// stack on every script redirect to a different localhost URL and lock the
    /// window until each sheet is dismissed (N2).
    private func reportLoopbackRefusal(_ message: String, url: URL) {
        loopbackRefusalCount += 1
        lastLoopbackRefusalMessage = message
        page.evaluateJavaScript(NativeBridge.loopbackRefusal(message, hostID: hostID, url: url.absoluteString),
                                completionHandler: nil)
    }

    private var hostIsRemote: Bool { HostStore.shared.host(hostID)?.isLocal == false }

    private func reportNetworkSetupError() {
        guard let error = networkSetupError else { return }
        guard !networkSetupErrorShown, page.window != nil else { return }
        networkSetupErrorShown = true
        showNativeError(error)
    }

    func shutdown() {
        guard !closed else { return }
        cancelGroupCloses()
        closed = true
        onOpenExternal = nil
        stopDemo()
        failPendingTrackedUI(error: "浏览器窗口已关闭")
        darkMode.shutdown()
        for (url, title) in pendingTitles { _ = addressHistory.updateTitle(url: url, title: title) }
        pendingTitles.removeAll()
        for task in titleTasks.values { task.cancel() }
        titleTasks.removeAll()
        for task in stateTrailing.values { task.cancel() }
        stateTrailing.removeAll()
        addressHistory.flushSync()
        KeepAwakeCenter.shared.control(.browser, active: false, owner: self)
        _ = grantPrompts.removeAll()
        updateGrantBanner()
        invalidateGrantPrompts()
        _ = pendingOpens.abandonAll()
        if let inputMonitor { NSEvent.removeMonitor(inputMonitor) }
        inputMonitor = nil
        if let pointerMonitor { NSEvent.removeMonitor(pointerMonitor) }
        pointerMonitor = nil
        lastSleepingPushed = nil
        lastHostPushed = nil
        takeoverTimer?.invalidate(); takeoverTimer = nil
        sleepTimer?.invalidate(); sleepTimer = nil
        sleepQueueTail?.cancel(); sleepQueueTail = nil
        memoryWatchdogTimer?.invalidate(); memoryWatchdogTimer = nil
        if let memoryPressureObserver { NotificationCenter.default.removeObserver(memoryPressureObserver) }
        memoryPressureObserver = nil
        BrowserAgentAccess.shared.stopListening(self)
        for observer in lifecycleObservers { NSWorkspace.shared.notificationCenter.removeObserver(observer) }
        lifecycleObservers = []
        let liveViews = Array(views.values)
        let provisionalViews = Array(provisional.values)
        views.removeAll(); provisional.removeAll()
        for view in liveViews { drop(view) }
        for view in provisionalViews { drop(view) }
        for view in Array(ephemeralCaptures.values) { releaseOffscreenCaptureView(view) }
        closedProvisionals.clearAll()
        popupRateGate.clearAll()
        ephemeralCaptures.removeAll(); ephemeralDelegates.removeAll(); ephemeralSources.removeAll()
        memoryEvicted.removeAll()
        for id in Array(sleepBook.sleeping) { forgetTabState(id) }
        sleepBook = BrowserSleepBook()
        for cover in sleepCovers.values { cover.removeFromSuperview() }
        sleepCovers.removeAll()
        for box in pointBoxes.values { box.removeFromSuperview() }
        pointBoxes.removeAll()
        pointTracks.removeAll()
        for armed in armedUploads.values where armed.outcome == nil { armed.outcome = "浏览器窗口已关闭" }
        armedUploads.removeAll()
        uploadReservations.clearAll()
        for id in Array(uploadDirs.keys) { removeUploadDirs(for: id) }
        overlayRects = []; overlayFocus = BrowserOverlayFocus()
        downloads?.close(); downloads = nil
        // No `closed` frame here: window/app teardown must preserve the server catalog.
    }

    private func invalidateGrantPrompts() {
        grantApproval.invalidate()
        abortNativePrompts()
    }

    private func trackPrompt(_ abort: @escaping () -> Void) -> UInt {
        promptSeq += 1
        activePrompts[promptSeq] = abort
        return promptSeq
    }

    private func untrackPrompt(_ token: UInt) {
        activePrompts[token] = nil
    }

    /// Resolve WKUIDelegate/file-picker continuations on disconnect, revoke or
    /// window teardown. Otherwise WebKit can keep a page's JS blocked forever.
    private func abortNativePrompts() {
        nativePromptEpoch &+= 1
        sheetPrompts.abort(tag: controllerPromptTag)
        let abort = activePrompts.values
        activePrompts.removeAll()
        for close in abort { close() }
        downloads?.cancelPrompts()
    }

    private func installLifecycleObservers() {
        BrowserAgentAccess.shared.listen(self) { [weak self] in
            guard let self, !self.closed, let reason = BrowserAgentAccess.shared.suspension else { return }
            self.invalidateGrantPrompts()
            self.declineGrantRequests(reason: reason)
        }
        let center = NSWorkspace.shared.notificationCenter
        for name in [NSWorkspace.willSleepNotification, NSWorkspace.screensDidSleepNotification,
                     NSWorkspace.sessionDidResignActiveNotification] {
            let observer = center.addObserver(forName: name, object: nil, queue: .main) { [weak self] _ in
                Task { @MainActor in
                    guard let self, !self.closed else { return }
                    guard name == NSWorkspace.willSleepNotification || !BrowserAgentAccess.shared.allowWhenLocked else { return }
                    // Always invalidate a pending approval and any active
                    // grant; a late ack from before sleep cannot authorize a
                    // new connection epoch.
                    self.invalidateGrantPrompts()
                    let reason = name == NSWorkspace.willSleepNotification || name == NSWorkspace.screensDidSleepNotification ? "sleep" : "lock"
                    self.declineGrantRequests(reason: reason)
                    // The live grant itself is suspended by BrowserAgentAccess
                    // (D66 修订) and comes back on wake; the user's choice stays.
                }
            }
            lifecycleObservers.append(observer)
        }
        memoryPressureObserver = NotificationCenter.default.addObserver(
            forName: MemoryPressureCenter.watchdogPressureNotification,
            object: nil,
            queue: .main
        ) { [weak self] note in
            let level = (note.userInfo?["level"] as? MemoryPressureLevel) ?? .warning
            MainActor.assumeIsolated {
                self?.checkMemoryWatchdog(pressure: level)
            }
        }
    }

    // MARK: Catalog

    @discardableResult
    func applyCatalog(_ next: BrowserCatalog, epoch: String) -> Bool {
        guard !closed else { return false }
        let epochChanged = self.epoch != epoch
        guard epochChanged || next.revision >= catalog.revision else { return false }
        groupClosures.reconcile(next, epoch: epoch)
        self.epoch = epoch
        // Idle reports belong to one connection; the next check repeats them.
        if epochChanged { idleReported.removeAll() }
        if epochChanged { closedProvisionals.clearAll() }
        for source in next.tabs where !source.takeover {
            takeoverIdle.forget(source.id)
            idleReported.remove(source.id)
        }
        var oldWSByID: [String: String] = [:]
        oldWSByID.reserveCapacity(catalog.tabs.count)
        for t in catalog.tabs { oldWSByID[t.id] = t.ws }
        for source in next.tabs where oldWSByID[source.id] != nil && oldWSByID[source.id] != source.ws {
            history.clear(source.id)
        }
        let incoming = Set(next.tabs.map(\.id))
        pageFocus.keep(in: incoming)
        // The first catalog of this controller is what the server restored
        // after the Mac restarted; loading those tabs is not a new visit.
        if !catalogSeeded {
            catalogSeeded = true
            restoredTabs = incoming
        }
        var droppedView = false
        for id in Array(views.keys) where !incoming.contains(id) && !pendingOpens.contains(id) || groupClosures.contains(id) {
            if let view = views.removeValue(forKey: id) {
                drop(view)
                droppedView = true
            }
            lastState[id] = nil
            stateSeq[id] = nil
            pendingClose.remove(id)
            takeoverReleases.forget(id)
        }
        // A sleeping tab has no view; it leaves with its record.
        for id in sleepBook.sleeping where !incoming.contains(id) {
            forgetTabState(id)
            takeoverReleases.forget(id)
        }
        for id in Set(uploadDirs.keys).union(sleepCovers.keys).union(armedUploads.keys).union(uploadReservations.tabs)
        where (!incoming.contains(id) && !pendingOpens.contains(id) || groupClosures.contains(id)) && views[id] == nil {
            forgetTabState(id)
        }
        for id in Array(memoryEvicted) where !incoming.contains(id) || groupClosures.contains(id) {
            memoryEvicted.remove(id)
        }
        var merged: [BrowserTab] = []
        merged.reserveCapacity(next.tabs.count)
        for source in next.tabs {
            var tab = source
            if let live = lastState[tab.id] {
                // Catalog metadata wins for ws/order/name/owner; live page wins
                // for page URL/title/loading/back/forward/takeover.
                tab.url = live.url.isEmpty ? tab.url : live.url
                tab.title = live.title
                tab.loading = live.loading
                tab.canGoBack = live.canGoBack
                tab.canGoForward = live.canGoForward
                // Takeover is server-authored (native user input sends ui and
                // the server broadcasts it); do not revert it from a stale
                // local state.
                tab.takeover = source.takeover
                lastState[tab.id]?.takeover = source.takeover
            }
            merged.append(tab)
        }
        let membershipChanged = oldWSByID.count != merged.count || merged.contains { oldWSByID[$0.id] != $0.ws }
        catalog = BrowserCatalog(revision: next.revision, tabs: merged, active: next.active, current: next.current, groups: next.groups)
        for tab in merged { _ = pendingOpens.commit(tab.id) }
        pushTabs()
        for tab in merged where (epochChanged || oldWSByID[tab.id] != tab.ws) && !history.list(tab.id).isEmpty {
            pushHistory(tab.id)
        }
        if epochChanged || droppedView || membershipChanged { layout() }
        return true
    }

    private func updateTab(_ id: String, _ change: (inout BrowserTab) -> Void) {
        guard let i = catalog.tabs.firstIndex(where: { $0.id == id }) else { return }
        change(&catalog.tabs[i])
    }

    func setHostState(connected: Bool, ready: Bool, grant: BrowserGrant?, reason: String) {
        let now = DispatchTime.now().uptimeNanoseconds
        let oldGrant = self.grant
        let oldLeaseActive = oldGrant?.isActive(epoch: epoch, workspace: oldGrant?.workspace ?? "", now: now) ?? false
        let newLeaseActive = grant?.isActive(epoch: epoch, workspace: grant?.workspace ?? "", now: now) ?? false
        let grantUnchanged = oldGrant?.epoch == grant?.epoch
            && oldGrant?.token == grant?.token
            && oldGrant?.workspace == grant?.workspace
            && oldLeaseActive == newLeaseActive
        if connected == hostConnected && ready == hostReady && grantUnchanged {
            // Always update self.grant so expiresAtUptime stays fresh on 5s heartbeat acks.
            self.grant = grant
            let ws = effectiveWorkspace
            if !ws.isEmpty {
                let availability = BrowserHostAvailability(displayedWorkspace: ws, grant: grant, epoch: epoch, now: now)
                let key = HostPushKey(
                    ws: ws, connected: connected, ready: ready,
                    available: availability.available, leaseActive: availability.leaseActive,
                    leaseWorkspace: availability.leaseWorkspace, reason: reason
                )
                if key != lastHostPushed { pushHost(reason: reason) }
            }
            return
        }
        let becameReady = ready && !hostReady
        let revoked = self.grant != nil && grant == nil
        hostConnected = connected
        hostReady = ready
        self.grant = grant
        if revoked {
            invalidateGrantPrompts()
            abandonUncommitted()
        }
        let granted = connected ? grant?.workspace ?? "" : ""
        observe(workspace: granted)
        if granted == BrowserGrant.allWorkspaces {
            _ = grantPrompts.removeAll()
            updateGrantBanner()
        } else if !granted.isEmpty {
            grantPrompts.remove(workspace: granted)
            updateGrantBanner()
        }
        releaseAgentDialogs { !BrowserGrant.scope(granted, covers: self.catalog.tab($0.tab)?.ws ?? "") }
        downloads?.cancelAgent(keeping: granted)
        pushHost(reason: reason)
        if becameReady {
            // Page state changed while the host was offline (user navigation,
            // local tab edits) is reported after readiness without reloading
            // the live page.
            for view in views.values { refresh(view, trigger: .resync) }
        }
    }

    private func pushHost(reason: String) {
        let ws = effectiveWorkspace
        guard !ws.isEmpty else { return }
        let now = DispatchTime.now().uptimeNanoseconds
        let availability = BrowserHostAvailability(displayedWorkspace: ws, grant: grant,
                                                   epoch: epoch, now: now)
        var leaseExpiresAt: Any = NSNull()
        if availability.leaseActive, let grant {
            let seconds = Double(grant.expiresAtUptime > now ? grant.expiresAtUptime - now : 0) / 1_000_000_000
            leaseExpiresAt = Self.isoFormatter.string(from: Date().addingTimeInterval(seconds))
        }
        lastHostPushed = HostPushKey(
            ws: ws, connected: hostConnected, ready: hostReady,
            available: availability.available, leaseActive: availability.leaseActive,
            leaseWorkspace: availability.leaseWorkspace, reason: reason
        )
        let event: [String: Any] = [
            "type": "host", "ws": ws,
            "host": [
                "connected": hostConnected, "ready": hostReady, "stale": !hostConnected,
                "available": availability.available, "leaseActive": availability.leaseActive,
                "leaseWorkspace": availability.leaseWorkspace,
                "leaseExpiresAt": leaseExpiresAt, "reason": reason,
            ],
        ]
        pushEvent(event)
    }

    /// Re-publishes every live tab's current state after a stale-hello
    /// reconciliation `ready` (when `hostReady` was already true so `becameReady`
    /// did not fire again).
    func resyncLiveTabs() {
        guard !closed, hostConnected, hostReady else { return }
        for view in views.values { refresh(view, trigger: .resync) }
    }

    private func pushTabs() {
        KeepAwakeCenter.shared.control(.browser,
            active: catalog.tabs.contains { $0.takeover && $0.isAgent }, owner: self)
        armTakeoverTimer()
        let ws = effectiveWorkspace
        guard !ws.isEmpty else { return }
        let tabs = catalog.tabs(ws: ws)
        var event = BrowserFrames.tabs(tabs, ws: ws, revision: catalog.revision, active: catalog.active[ws])
        if let groups = catalog.groups { event["groups"] = groups.filter { $0.ws == ws }.map { $0.json() } }
        pushEvent(event)
        pushSleeping(ws)
    }

    private func pushEvent(_ event: [String: Any]) {
        // One window shows every host's browser: the page takes only the events of
        // the host whose workspace it is showing.
        var event = event
        event["hostID"] = hostID.uuidString.lowercased()
        guard !closed, let json = BrowserFrames.encode(event) else { return }
        page.evaluateJavaScript("window.loom && typeof window.loom.browser === 'function' && window.loom.browser(\(json))",
                                completionHandler: nil)
    }

    func pushActivity(run: String, tab: String, op: String) {
        let ws = catalog.tab(tab)?.ws ?? visibleWorkspace
        pushEvent(BrowserFrames.activity(run: run, tab: tab, op: op,
                                         at: BrowserFrames.isoNow(), ws: ws))
    }

    /// Host WS stopped/replaced: page tabs stay, all uncommitted provisionals
    /// and pending Agent opens close locally, and Agent control is denied.
    func hostStopped(reason: String) {
        hostConnected = false
        hostReady = false
        grant = nil
        observe(workspace: "")
        releaseAgentDialogs { _ in true }
        downloads?.cancelAgent(keeping: "")
        // The server fails the waiting Agents when this connection ends.
        _ = grantPrompts.removeAll()
        updateGrantBanner()
        invalidateGrantPrompts()
        let provisionalViews = Array(provisional.values)
        provisional.removeAll()
        for view in provisionalViews { drop(view) }
        closedProvisionals.clearAll()
        popupRateGate.clearAll()
        for view in Array(ephemeralCaptures.values) { releaseOffscreenCaptureView(view) }
        ephemeralCaptures.removeAll(); ephemeralDelegates.removeAll(); ephemeralSources.removeAll()
        abandonUncommitted()
        pendingClose.removeAll()
        pendingUI.removeAll()
        failPendingTrackedUI(error: BrowserError.hostNotReady.message)
        takeoverReleases.clear()
        lastSleepingPushed = nil
        lastHostPushed = nil
        pushHost(reason: reason)
        pushTabs()
        layout()
    }

    /// Drop every Agent page whose catalog commit has not happened yet. This is
    /// used by local revoke/expiry/epoch loss as well as disconnect; canonical
    /// tabs and their views are never removed.
    func abandonUncommitted() {
        for tab in pendingOpens.abandonAll() {
            if let view = views.removeValue(forKey: tab.id) { drop(view) }
            lastState[tab.id] = nil
            stateSeq[tab.id] = nil
        }
        layout()
    }

    /// Public push used after the page first loads; no catalog authority changes.
    func push() {
        lastSleepingPushed = nil
        lastHostPushed = nil
        pushCookies()
        pushDownloadSettings()
        pushSleepSettings()
        page.evaluateJavaScript(NativeBridge.browserLockAccess(allowWhenLocked: BrowserAgentAccess.shared.allowWhenLocked), completionHandler: nil)
        pushTabs()
        pushHost(reason: "")
        for tab in catalog.tabs {
            if history.hasEntries(tab.id) { pushHistory(tab.id) }
            if assistance.request(tab.id) != nil { pushAssistance(tab.id) }
            if memoryEvicted.contains(tab.id) {
                pushEvent(BrowserFrames.loadError(tab: tab.id, ws: tab.ws, url: tab.url,
                                                  message: BrowserMemoryWatchdog.evictionLoadError))
            }
        }
        for view in views.values { pushZoom(view) }
        // These zoom events arrive before the page knows its workspace and are dropped.
        // The first browserFrame after the load is the point where the page can take them.
        zoomRepush.pageLoaded()
    }

    /// A terminal link opened in a native tab. The visible workspace is the
    /// page's current workspace; otherwise the first catalog workspace is used.
    func openUserTab(_ url: URL) {
        if let refusal = loopbackRefusalMessage(for: url) {
            reportLoopbackRefusal(refusal, url: url)
            return
        }
        let ws = effectiveWorkspace
        guard onAdopt != nil, !ws.isEmpty,
              let request = openProvisional(url: url, opener: nil, ws: ws, user: true) else {
            showNativeError("本地浏览器尚未连接，未打开新标签。")
            return
        }
        onAdopt?(request)
    }

    // MARK: Views

    private func configuration() -> WKWebViewConfiguration {
        let config = WKWebViewConfiguration()
        config.websiteDataStore = store
        // Isolate each tab's WebProcessPool while sharing `websiteDataStore` so cookies,
        // localStorage, IndexedDB, and SSO sessions remain shared, but WebKit's
        // WebProcessCache / BackForwardCache never hands a bloated WebContent process
        // from an earlier closed or redirected tab to a newly created tab.
        // Popups bypass `configuration()` via `makeView(..., configuration:)` so WebKit's
        // `_relatedWebView` opener configuration remains intact.
        config.processPool = WKProcessPool()
        config.preferences.javaScriptCanOpenWindowsAutomatically = true
        config.preferences.isElementFullscreenEnabled = true
        // B-06: 「检查元素」 in the context menu and a docked Web Inspector.
        // Popups get this configuration (and its preferences) back from WebKit.
        inspector = BrowserInspector.enable(WebKitDeveloperExtras(preferences: config.preferences))
        Self.installBaseScripts(config.userContentController)
        darkMode.install(into: config)
        // Popups get this configuration back from WebKit and share the handler.
        config.userContentController.add(BrowserFrameRelay(tabs: self), contentWorld: Self.agentWorld, name: BrowserFrameRelay.name)
        config.userContentController.add(BrowserDemoRelay(tabs: self), contentWorld: Self.agentWorld, name: BrowserDemoRelay.name)
        return config
    }

    /// Scripts of every page: netidle.js (page world, main frame) and the
    /// frame beacon (Loom's world, every frame, api.md v1.42).
    private static func installBaseScripts(_ content: WKUserContentController) {
        if let netIdle = BrowserResources.netIdle {
            content.addUserScript(WKUserScript(source: netIdle, injectionTime: .atDocumentStart, forMainFrameOnly: true))
        }
        if let frame = BrowserResources.frame {
            content.addUserScript(WKUserScript(source: frame, injectionTime: .atDocumentStart, forMainFrameOnly: false, in: agentWorld))
        }
    }

    /// loom-frame.js: a frame document reported itself (or went away). The
    /// WKFrameInfo of the message is how commands reach that document.
    func frameReported(_ message: WKScriptMessage) {
        guard !closed, let view = message.webView as? LoomBrowserView, let body = message.body as? [String: Any],
              let type = body["type"] as? String, let token = body["token"] as? String,
              token.count == 24, token.allSatisfy(\.isHexDigit) else { return }
        if type == "gone" {
            view.frames.gone(token: token)
            view.frameInfos.removeValue(forKey: token)
            return
        }
        guard type == "frame" else { return }
        let number = { (key: String) in max(0, min(100_000, (body[key] as? NSNumber)?.doubleValue ?? 0)) }
        let previousMain = view.frames.mainToken
        view.frames.report(token: token, isMain: message.frameInfo.isMainFrame,
                           url: String((body["url"] as? String ?? "").prefix(4096)),
                           path: (body["path"] as? [NSNumber])?.prefix(64).map(\.intValue),
                           width: number("width"), height: number("height"))
        if message.frameInfo.isMainFrame && token != previousMain {
            view.frameInfos = view.frameInfos.filter { view.frames.docs[$0.key]?.alive == true }
        }
        view.frameInfos[token] = message.frameInfo
        if let demo, demo.tab == view.tabID, !demoStopping {
            Task { @MainActor [weak self] in
                do { try await self?.armDemo(view, session: demo) }
                catch {
                    guard let self, self.demo === demo else { return }
                    self.stopDemo(error: (error as? BrowserError)?.message ?? error.localizedDescription)
                }
            }
        }
        if view.frameInfos.count > view.frames.docs.count + 200 {
            view.frameInfos = view.frameInfos.filter { view.frames.docs[$0.key] != nil }
        }
    }

    private static let userAgent: String = {
        let v = ProcessInfo.processInfo.operatingSystemVersion
        return SafariUA.userAgent(osMajor: v.majorVersion, osMinor: v.minorVersion)
    }()

    private func makeView(tabID: String, configuration: WKWebViewConfiguration? = nil) -> LoomBrowserView {
        let config = configuration ?? self.configuration()
        let view = LoomBrowserView(frame: parkedFrame(), configuration: config)
        view.tabID = tabID
        view.restoredLoad = restoredTabs.contains(tabID)
        view.customUserAgent = Self.userAgent
        view.allowsBackForwardNavigationGestures = true
        // Pinch and smart zoom are the user's (A package): they magnify without
        // relayout, so the adaptive fit pauses while one is applied (measured()).
        view.allowsMagnification = true
        view.navigationDelegate = self
        view.uiDelegate = self
        view.isInspectable = true
        view.quote = { [weak self] v, kind in self?.quote(v, kind) }
        if cookieState.degraded {
            Task { @MainActor [weak self] in self?.noticeCookieDegradation() }
        }
        let update: (LoomBrowserView) -> Void = { [weak self] v in
            MainActor.assumeIsolated { self?.refresh(v) }
        }
        // A route change inside the page commits no document, but can change its width.
        let routed: (LoomBrowserView) -> Void = { [weak self] v in
            MainActor.assumeIsolated { self?.scheduleFit(v, delays: [BrowserFitSchedule.settle]) }
        }
        // The title often arrives after didFinish: it updates the visited page
        // without counting another visit.
        let titled: (LoomBrowserView) -> Void = { [weak self] v in
            MainActor.assumeIsolated { self?.recordVisitTitle(v) }
        }
        view.observers = [
            view.observe(\.title) { v, _ in update(v); titled(v) },
            view.observe(\.url) { v, _ in update(v); routed(v) },
            view.observe(\.isLoading) { v, _ in update(v) },
            view.observe(\.canGoBack) { v, _ in update(v) },
            view.observe(\.canGoForward) { v, _ in update(v) },
            // The pinch ended (magnification back at 1): the adaptive fit may resume.
            view.observe(\.magnification) { [weak self] v, _ in
                MainActor.assumeIsolated {
                    guard abs(v.magnification - 1) < 0.001 else { return }
                    self?.scheduleFit(v, delays: [BrowserFitSchedule.settle])
                }
            },
        ]
        park(view)
        return view
    }

    func webView(for id: String, load: Bool = true) -> LoomBrowserView? {
        guard !groupClosures.contains(id), !pendingClose.contains(id) else { return nil }
        if let view = views[id] { return view }
        guard !memoryEvicted.contains(id) else { return nil }
        guard !closed, let tab = catalog.tab(id) else { return nil }
        let view = makeView(tabID: id)
        views[id] = view
        syncObservation(view)
        // FT65-02: a sleeping tab comes back where it was, behind its last
        // frame until the page has loaded again. Not a new visit.
        let woken = sleepBook.wake(id)
        if let woken {
            pushSleeping(tab.ws)
            if load {
                view.restoredLoad = true
                var cleanRecord = woken
                cleanRecord.frame = nil
                view.wakeRecord = cleanRecord
                if let frame = woken.frame, let image = NSImage(data: frame) {
                    let cover = BrowserSnapshotView(frame: .zero)
                    cover.image = image
                    sleepCovers[id] = cover
                }
            }
        }
        if load {
            loadInitial(view, tab: tab, url: woken?.url)
            if !view.loaded {
                removeSleepCover(view)
            }
        }
        if panes.shownPane(for: id, ws: tab.ws) != nil { layout() }
        return view
    }

    private func loadInitial(_ view: LoomBrowserView, tab: BrowserTab, url wokenURL: String? = nil) {
        guard networkSetupError == nil else {
            reportNetworkSetupError()
            return
        }
        guard !view.loaded, let url = wokenURL.flatMap(BrowserURL.check) ?? BrowserURL.check(tab.url) else { return }
        view.loaded = true
        view.load(URLRequest(url: url))
    }

    // MARK: Offscreen capture

    /// Allocates an ephemeral WKWebView sharing this host's WKWebsiteDataStore
    /// (preserving login cookies, localStorage, IndexedDB, and SOCKS5 egress)
    /// with its own isolated `WKProcessPool` so it never shares a WebContent
    /// process pool with live tabs, mounted below Argo's opaque page at `size`,
    /// with `pageZoom = 1.0`, `magnification = 1.0`, and `inactiveSchedulingPolicy = .none`.
    /// Never registered in `views`, `provisional`, `catalog`, `sleepBook`, or
    /// KVO `observers`, and never runs `scheduleFit`, so the user's visible
    /// split-pane tab stays untouched.
    func makeOffscreenCaptureView(size: CGSize, sourceTab: String? = nil) throws -> LoomBrowserView {
        guard !closed else { throw BrowserError.hostNotReady }
        if let networkError = networkSetupError {
            throw BrowserError("blocked_egress", networkError)
        }
        guard let container else { throw BrowserError.hostNotReady }
        let activeForSource = sourceTab.map { tab in
            ephemeralSources.values.filter { $0 == tab }.count
        } ?? 0
        if let refusal = BrowserOffscreenCaptureLimit.refusal(
            activeTotal: ephemeralCaptures.count,
            activeForSourceTab: activeForSource
        ) {
            throw refusal
        }
        let config = WKWebViewConfiguration()
        config.websiteDataStore = store
        config.processPool = WKProcessPool()
        config.preferences.javaScriptCanOpenWindowsAutomatically = false
        config.preferences.inactiveSchedulingPolicy = .none
        Self.installBaseScripts(config.userContentController)
        config.userContentController.add(BrowserFrameRelay(tabs: self), contentWorld: Self.agentWorld, name: BrowserFrameRelay.name)
        let view = LoomBrowserView(frame: NSRect(origin: .zero, size: size), configuration: config)
        view.tabID = "offscreen-\(UUID().uuidString.prefix(8))"
        view.customUserAgent = Self.userAgent
        view.pageZoom = 1.0
        view.magnification = 1.0
        view.allowsMagnification = false
        view.allowsBackForwardNavigationGestures = false
        view.parked = true
        view.isHidden = false
        let delegate = OffscreenCaptureDelegate(tabs: self)
        view.navigationDelegate = delegate
        view.uiDelegate = delegate
        let key = ObjectIdentifier(view)
        ephemeralCaptures[key] = view
        ephemeralDelegates[key] = delegate
        if let sourceTab, !sourceTab.isEmpty {
            ephemeralSources[key] = sourceTab
        }
        container.addSubview(view, positioned: .below, relativeTo: page)
        return view
    }

    func releaseOffscreenCaptureView(_ view: LoomBrowserView) {
        let key = ObjectIdentifier(view)
        guard ephemeralCaptures.removeValue(forKey: key) != nil else { return }
        ephemeralDelegates.removeValue(forKey: key)
        ephemeralSources.removeValue(forKey: key)
        let pid = view.webProcessPID()
        let expectedStart = BrowserProcessMemory.processStartTime(pid: pid)
        view.onOffscreenTerminate = nil
        view.frameInfos.removeAll()
        view.quote = nil
        view.stopLoading()
        let content = view.configuration.userContentController
        content.removeScriptMessageHandler(forName: BrowserFrameRelay.name, contentWorld: Self.agentWorld)
        content.removeAllScriptMessageHandlers()
        content.removeAllUserScripts()
        view.navigationDelegate = nil
        view.uiDelegate = nil
        let unsharedPID = pid > 1 && !isWebProcessPIDShared(pid, excluding: view)
        if unsharedPID {
            view.killWebProcess()
        }
        if !view.closeWebPage() {
            view.loadHTMLString("", baseURL: nil)
        }
        if unsharedPID {
            scheduleForceKillWebProcess(pid: pid, expectedStart: expectedStart)
        }
        view.removeFromSuperview()
    }

    private func drop(_ view: LoomBrowserView) {
        yieldKeyboard(of: view, pageFocus: true)
        memoryEvicted.remove(view.tabID)
        let ownedCaptures = ephemeralSources.compactMap { $0.value == view.tabID ? ephemeralCaptures[$0.key] : nil }
        for capture in ownedCaptures { releaseOffscreenCaptureView(capture) }
        let hadHistory = history.hasEntries(view.tabID)
        history.clear(view.tabID)
        if hadHistory { pushHistory(view.tabID) }
        if pick?.tab == view.tabID { stopPick() }
        if demoStartingTab == view.tabID { cancelPendingDemoStart() }
        if demo?.tab == view.tabID { stopDemo(closingView: view) }
        clearPoint(view.tabID)
        // FT119-01: the user's recording ends with the tab.
        userObserved.remove(view.tabID)
        shownProblems[view.tabID] = nil
        // The page is going away: its waiting dialog or chooser is dismissed.
        if let d = dialogs.take(view.tabID) { resume(d, .answered(.dismiss)) }
        for (id, waiting) in remoteChoosers where waiting.tab == view.tabID { finishRemoteChooser(id, nil) }
        view.promptEpoch &+= 1
        sheetPrompts.abort(tag: view.promptTag)
        if let armed = armedUploads.removeValue(forKey: view.tabID), armed.outcome == nil {
            armed.outcome = "标签已关闭"
        }
        uploadReservations.forget(view.tabID)
        removeUploadDirs(for: view.tabID)
        actors.forget(view.tabID)
        crashNotes.forget(view.tabID)
        popupRateGate.forget(view.tabID)
        stateCoalescer.forget(tab: view.tabID)
        sleepBook.forget(view.tabID)
        syncSleepTimer()
        release(view)
    }

    /// What goes with the view itself; the tab's history, recordings and
    /// Agent bookkeeping stay. A sleeping tab (FT65-02) loses only this.
    private func release(_ view: LoomBrowserView) {
        let pid = view.webProcessPID()
        let expectedStart = BrowserProcessMemory.processStartTime(pid: pid)
        yieldKeyboard(of: view, pageFocus: true)
        view.promptEpoch &+= 1
        sheetPrompts.abort(tag: view.promptTag)
        while view.agentSchedulingHolds > 0 { releaseAgentRender(view) }
        while view.reveal.active { releaseRender(view) }
        view.overlayHoles = []
        sleepCovers.removeValue(forKey: view.tabID)?.removeFromSuperview()
        setObserving(view, false, closing: true)
        stateTrailing.removeValue(forKey: view.tabID)?.cancel()
        view.observers = []
        view.fitTask?.cancel()
        view.fitTask = nil
        view.findSeq += 1
        view.findTask?.cancel()
        view.findTask = nil
        view.keyboardPending = false
        view.reloading = false
        view.restoredLoad = false
        view.fitCoordinator.cancelled()
        view.frameInfos.removeAll()
        view.quote = nil
        cueBoxes.removeValue(forKey: view.tabID)?.removeFromSuperview()
        cueGenerations.forget(view.tabID)
        let content = view.configuration.userContentController
        let contentShared = views.values.contains { $0 !== view && $0.configuration.userContentController === content }
            || provisional.values.contains { $0 !== view && $0.configuration.userContentController === content }
        if !contentShared {
            content.removeAllScriptMessageHandlers()
            content.removeAllUserScripts()
        }
        view.navigationDelegate = nil
        view.uiDelegate = nil
        view.stopLoading()
        let unsharedPID = pid > 1 && !isWebProcessPIDShared(pid, excluding: view)
        if unsharedPID {
            view.killWebProcess()
        }
        if !view.closeWebPage() {
            view.loadHTMLString("", baseURL: nil)
        }
        if unsharedPID {
            scheduleForceKillWebProcess(pid: pid, expectedStart: expectedStart)
        }
        view.previewSurface?.removeFromSuperview()
        view.removeFromSuperview()
    }

    private static func uptimeSeconds() -> Double {
        Double(DispatchTime.now().uptimeNanoseconds) / 1_000_000_000
    }

    /// Removes non-view bookkeeping and staged upload directories for a tab
    /// that has no live `WKWebView` (sleeping tab closed/evicted or group/host teardown).
    private func forgetTabState(_ id: String) {
        memoryEvicted.remove(id)
        popupRateGate.forget(id)
        let ownedCaptures = ephemeralSources.compactMap { $0.value == id ? ephemeralCaptures[$0.key] : nil }
        for capture in ownedCaptures { releaseOffscreenCaptureView(capture) }
        cueBoxes.removeValue(forKey: id)?.removeFromSuperview()
        cueGenerations.forget(id)
        clearPoint(id)
        sleepBook.forget(id)
        sleepCovers.removeValue(forKey: id)?.removeFromSuperview()
        if let armed = armedUploads.removeValue(forKey: id), armed.outcome == nil {
            armed.outcome = "标签已关闭"
        }
        uploadReservations.forget(id)
        removeUploadDirs(for: id)
        let hadHistory = history.hasEntries(id)
        history.clear(id)
        if hadHistory { pushHistory(id) }
        userObserved.remove(id)
        shownProblems[id] = nil
        observeBuffers[id] = nil
        if let d = dialogs.take(id) { resume(d, .answered(.dismiss)) }
        for (cid, waiting) in remoteChoosers where waiting.tab == id { finishRemoteChooser(cid, nil) }
        actors.forget(id)
        crashNotes.forget(id)
        stateTrailing.removeValue(forKey: id)?.cancel()
        stateCoalescer.forget(tab: id)
        lastState[id] = nil
        stateSeq[id] = nil
        pendingClose.remove(id)
        closingInfo[id] = nil
        takeoverReleases.forget(id)
        takeoverIdle.forget(id)
        idleReported.remove(id)
        syncSleepTimer()
    }

    private func removeUploadDirs(for id: String) {
        for dir in uploadDirs.removeValue(forKey: id) ?? [] {
            removeStaging(dir)
        }
    }

    private func refresh(_ view: LoomBrowserView, trigger: BrowserTabStateCoalescer.Trigger = .changed) {
        let id = view.tabID
        guard !closed, views[id] === view else { return }
        guard let tab = catalog.tab(id) else {
            stateCoalescer.forget(tab: id)
            return
        }
        let observed = BrowserTabObservation(
            url: String((view.url?.absoluteString ?? tab.url).prefix(8192)),
            title: String((view.title ?? tab.title).prefix(4096)),
            loading: view.isLoading,
            canGoBack: view.canGoBack,
            canGoForward: view.canGoForward)
        switch stateCoalescer.decide(tab: id, observed, at: Self.uptimeSeconds(), trigger: trigger) {
        case .skip:
            return
        case .trailing(let wait):
            // The newest title waits for its window to end; the timer re-reads the view.
            stateTrailing.removeValue(forKey: id)?.cancel()
            stateTrailing[id] = Task { @MainActor [weak self, weak view] in
                try? await Task.sleep(for: .seconds(wait))
                guard !Task.isCancelled, let self, let view else { return }
                self.stateTrailing[id] = nil
                self.refresh(view, trigger: .trailing)
            }
            return
        case .send:
            stateTrailing.removeValue(forKey: id)?.cancel()
        }
        let seq = (stateSeq[id] ?? 0) + 1
        stateSeq[id] = seq
        let state = BrowserTabState(
            url: observed.url,
            title: observed.title,
            loading: observed.loading,
            canGoBack: observed.canGoBack,
            canGoForward: observed.canGoForward,
            takeover: tab.takeover,
            seq: seq)
        lastState[id] = state
        if let demo, demo.tab == id, !demoStopping {
            do { try demo.navigation(state.url); pushDemoProgress(demo) }
            catch { stopDemo(error: (error as? BrowserError)?.message ?? error.localizedDescription) }
        }
        updateTab(id) { t in
            t.url = state.url; t.title = state.title; t.loading = state.loading
            t.canGoBack = state.canGoBack; t.canGoForward = state.canGoForward
        }
        onState?(id, state)
        if tab.ws == effectiveWorkspace { pushTabs() }
    }

    func recordRejectedHistory(tab: String, ws: String, op: String, ref: String, error: String) {
        guard BrowserGrant.scope(observedWorkspace, covers: ws), catalog.tab(tab)?.ws == ws else { return }
        let ticket = history.ticket(tab)
        let startURL = views[tab]?.url?.absoluteString ?? catalog.tab(tab)?.url ?? ""
        Task { @MainActor [weak self] in
            guard let self else { return }
            var raw: [String: Any]?
            if !ref.isEmpty, let view = self.views[tab], self.pendingDialog(tab)?.blocksScript != true {
                do {
                    let f = BrowserPageFrames(view: view, timeout: { 5.0 })
                    try await f.refresh()
                    let target = try f.route(ref).target
                    raw = try await f.agent(target, "return __loomAgent.historyStep('hover', args, key)", ["args": ["ref": ref], "key": target.key]) as? [String: Any]
                } catch { raw = nil }
            }
            self.history.append(tab: tab, op: op, args: ["ref": ref], raw: raw, ok: false, error: error,
                                url: startURL, startURL: startURL, ticket: ticket)
            self.pushHistory(tab)
        }
    }

    func pushHistory(_ tab: String) {
        guard let ws = catalog.tab(tab)?.ws else { return }
        pushEvent(["type": "history", "ws": ws, "tab": tab, "entries": history.uiList(tab)])
    }

    func recordHistory(_ command: BrowserCommand, raw: [String: Any]?, error: BrowserError?,
                       startURL: String, ticket: String) {
        guard !command.caller.user, let tab = command.tab, BrowserGrant.scope(observedWorkspace, covers: command.workspace),
              (catalog.tab(tab)?.ws ?? command.tabMeta?.ws) == command.workspace else { return }
        history.append(tab: tab, op: command.op, args: command.args, raw: raw,
                       ok: error == nil, error: error?.message ?? "", url: views[tab]?.url?.absoluteString ?? catalog.tab(tab)?.url ?? "",
                       startURL: startURL, ticket: ticket)
        pushHistory(tab)
    }

    // MARK: Agent asks for help (v1.49)

    private func pushAssistance(_ tab: String) {
        guard let t = catalog.tab(tab) else { return }
        var event: [String: Any] = ["type": "assistance", "ws": t.ws, "tab": tab]
        event["request"] = assistance.request(tab)?.json ?? NSNull()
        pushEvent(event)
    }

    /// `point` reads where the control the user has to operate is (nil: the page
    /// is not on screen, nothing to look at); it keeps an outline on it for as
    /// long as the request waits, however the request ends.
    func askUser(_ tab: String, message: String, untilURL: String? = nil,
                 point: (@MainActor () async -> BrowserPointSample?)? = nil, gate: BrowserGate) async throws -> [String: Any] {
        guard let t = catalog.tab(tab) else { throw BrowserError("client_unavailable", "浏览器当前不可用：标签已关闭") }
        let request = try assistance.begin(tab: tab, ws: t.ws, message: message)
        stopPick()
        stopDemo()
        setTakeover(tab, true, notify: true)
        pushAssistance(tab)
        let pointing = point.map { startPointing(tab, request: request.id, sample: $0) }
        defer {
            pointing?.cancel()
            clearPoint(tab)
            assistance.remove(tab, id: request.id); pushAssistance(tab)
        }
        var until = BrowserUntilURL(prefix: untilURL, startURL: views[tab]?.url?.absoluteString ?? t.url)
        while true {
            try gate.check()
            guard catalog.tab(tab) != nil else { throw BrowserError("client_unavailable", "浏览器当前不可用：标签已关闭") }
            // B-02: reaching the Agent's target page finishes the request as if
            // the user had clicked 「完成」.
            if let view = views[tab], until?.observe(url: view.url?.absoluteString ?? "", loading: view.isLoading) == true {
                assistance.answer(tab: tab, id: request.id, completed: true, reason: "")
            }
            if let answer = assistance.request(tab), let completed = answer.completed {
                let reason = answer.reason
                // Clear the assistance prompt as soon as the user answers so
                // manual 「交还」 is never locked out while release ack is in flight.
                assistance.remove(tab, id: request.id)
                pushAssistance(tab)
                try await releaseTakeoverAndWait(tab, gate: gate)
                if !completed { throw BrowserError("failed", reason.isEmpty ? "用户无法完成" : "用户无法完成：\(reason)") }
                var done: [String: Any] = ["completed": true]
                if let pointed = pointTracks[tab]?.reply { done.merge(pointed) { _, new in new } }
                return done
            }
            try await gate.sleep(50_000_000)
        }
    }

    private func failPendingTrackedUI(error: String) {
        for id in Array(trackedUIOutcomes.keys) {
            if case .pending = trackedUIOutcomes[id] {
                trackedUIOutcomes[id] = .resolved(ok: false, error: error)
            }
        }
    }

    /// Sends a takeover release for `askUser` and awaits that exact `requestId`'s
    /// `uiResult` bounded by `gate.check()`, retrying once on transient `ok == false`
    /// instead of spinning forever on `catalog.tab(tab)?.takeover == true`.
    private func releaseTakeoverAndWait(_ tab: String, gate: BrowserGate) async throws {
        let maxAttempts = 2
        var lastError = "释放浏览器标签接管失败"
        for attempt in 1...maxAttempts {
            try gate.check()
            guard !closed, let current = catalog.tab(tab) else {
                throw BrowserError("client_unavailable", "浏览器当前不可用：标签已关闭")
            }
            guard current.takeover else { return }
            let requestId = sendUI(action: "takeover", ws: current.ws, tab: tab, active: false,
                                   previousTakeover: current.takeover, automatic: false, track: true)
            defer { trackedUIOutcomes.removeValue(forKey: requestId) }
            while true {
                try gate.check()
                if case .resolved(let ok, let error) = trackedUIOutcomes[requestId] {
                    guard !closed, catalog.tab(tab) != nil else {
                        throw BrowserError("client_unavailable", "浏览器当前不可用：标签已关闭")
                    }
                    if ok { return }
                    lastError = error?.isEmpty == false ? error! : "释放浏览器标签接管失败"
                    break
                }
                guard !closed, catalog.tab(tab) != nil else {
                    throw BrowserError("client_unavailable", "浏览器当前不可用：标签已关闭")
                }
                try await gate.sleep(20_000_000)
            }
            if attempt < maxAttempts {
                try await gate.sleep(100_000_000)
            }
        }
        showNativeError(lastError)
        throw BrowserError("failed", lastError)
    }

    /// Reads the control's box every `BrowserPointCue.interval` until cancelled
    /// and keeps the outline on it. It runs beside the ask loop, never in it: a
    /// page that stops answering must not keep the request from ending.
    private func startPointing(_ tab: String, request: String,
                               sample: @escaping @MainActor () async -> BrowserPointSample?) -> Task<Void, Never> {
        pointTracks[tab] = BrowserPointTrack()
        return Task { @MainActor [weak self] in
            while !Task.isCancelled {
                // A read that returns after the request ended must not draw.
                if let seen = await sample(), !Task.isCancelled { self?.showPoint(tab, request: request, seen) }
                do { try await Task.sleep(nanoseconds: UInt64(BrowserPointCue.interval * 1_000_000_000)) } catch { return }
            }
        }
    }

    /// Puts the tab's outline on the control, or takes it away when there is
    /// nothing to outline, and tells the Argo page when what it shows (outlined,
    /// out of sight, gone) changes. A cue never fails the request.
    private func showPoint(_ tab: String, request: String, _ sample: BrowserPointSample) {
        guard !closed, assistance.request(tab)?.id == request, var track = pointTracks[tab],
              let view = views[tab], !view.parked else { return }
        let placed = BrowserPointCue.place(sample, zoom: view.pageZoom * view.magnification, bounds: view.bounds, flipped: view.isFlipped)
        if let rect = placed.rect {
            let box: NSView
            if let shown = pointBoxes[tab], shown.superview === view {
                box = shown
            } else {
                pointBoxes[tab]?.removeFromSuperview()
                box = BrowserPointOutline(frame: rect)
                view.addSubview(box)
                pointBoxes[tab] = box
            }
            if box.frame != rect { box.frame = rect }
        } else {
            pointBoxes[tab]?.removeFromSuperview()
            pointBoxes[tab] = nil
        }
        let changed = track.record(placed)
        pointTracks[tab] = track
        if changed {
            assistance.setPoint(tab, id: request, placed.state)
            pushAssistance(tab)
        }
    }

    private func clearPoint(_ tab: String) {
        pointBoxes[tab]?.removeFromSuperview()
        pointBoxes[tab] = nil
        pointTracks[tab] = nil
    }

    // MARK: User demonstration (v1.48)

    private static let demoScriptMarker = "// loom-demo-active\n"
    private static let demoStopTimeoutDuration: TimeInterval = 1.5

    private func cancelPendingDemoStart() {
        demoStartGen &+= 1
        demoStartingTab = nil
    }

    private func recordDemoNavigation(_ tab: String, url: URL) {
        guard let demo, demo.tab == tab else { return }
        do { try demo.navigation(url.absoluteString, observe: false, force: true); pushDemoProgress(demo) }
        catch { stopDemo(error: (error as? BrowserError)?.message ?? error.localizedDescription) }
    }

    private func startDemo(_ tab: String) {
        if let demo {
            // A click on the record button must not be silent. This is also the
            // repair when the page asked again after its document was
            // replaced: re-announce the live session so the toolbar shows it.
            let message = demoStopping ? "正在结束上一次演示录制，请稍后再试"
                : demo.tab == tab ? "演示录制已在进行中"
                : "另一个标签正在演示录制，请先结束那次录制"
            pushEvent(["type": "demo", "ws": demo.ws, "tab": demo.tab, "active": true,
                       "count": demo.steps.count, "error": message])
            return
        }
        guard !demoStarting, assistance.request(tab) == nil else { return }
        guard let t = catalog.tab(tab), let view = views[tab], !view.parked,
              view.window != nil, BrowserURL.check(view.url?.absoluteString ?? "") != nil else {
            pushEvent(["type": "demo", "ws": visibleWorkspace, "tab": tab, "active": false, "error": "请先显示要演示的网页"])
            return
        }
        stopPick()
        demoStartGen &+= 1
        let gen = demoStartGen
        demoStartingTab = tab
        let session = BrowserDemo(tab: tab, ws: t.ws, url: view.url?.absoluteString ?? t.url)
        Task { @MainActor [weak self] in
            guard let self else { return }
            defer {
                if self.demoStartGen == gen {
                    self.demoStartingTab = nil
                }
            }
            do {
                let source = await BrowserResources.agent()
                guard self.demoStartGen == gen, !self.closed else { return }
                guard let source,
                      self.demo == nil,
                      !self.demoStopping,
                      self.pick == nil,
                      self.assistance.request(tab) == nil,
                      self.views[tab] === view,
                      !view.parked,
                      view.window != nil,
                      self.catalog.tab(tab)?.ws == self.visibleWorkspace else {
                    throw BrowserError("failed", "无法启动演示录制")
                }
                // Recording is a user operation, and never borrows an Agent
                // grant. Takeover excludes the Agent's trusted native events.
                self.setTakeover(tab, true, notify: true)
                self.demo = session
                let content = view.configuration.userContentController
                self.demoContentController = content
                self.stripDemoUserScript(from: content)
                content.addUserScript(WKUserScript(source: Self.demoScriptMarker + source + "\n;__loomDemo.start('\(session.id)');0",
                                                   injectionTime: .atDocumentStart, forMainFrameOnly: false, in: Self.agentWorld))
                try await self.armDemo(view, session: session)
                guard self.demo === session, !self.demoStopping else { return }
                self.pushEvent(["type": "demo", "ws": t.ws, "tab": tab, "active": true, "count": session.steps.count])
            } catch {
                if self.demo === session { self.stopDemo(error: (error as? BrowserError)?.message ?? error.localizedDescription) }
                else if self.demoStartGen == gen, !self.closed {
                    self.pushEvent(["type": "demo", "ws": t.ws, "tab": tab, "active": false, "error": (error as? BrowserError)?.message ?? error.localizedDescription])
                }
            }
        }
    }

    private func armDemo(_ view: LoomBrowserView, session: BrowserDemo) async throws {
        let f = BrowserPageFrames(view: view, timeout: { 5.0 })
        for t in try await f.allTargets() {
            guard demo === session, !demoStopping else { return }
            _ = try await f.agent(t, "return __loomAgent.demoRecord(id, key)", ["id": session.id, "key": t.key])
        }
    }

    func demoReported(_ message: WKScriptMessage) {
        guard let demo, let view = message.webView as? LoomBrowserView, demo.tab == view.tabID,
              let body = message.body as? [String: Any], body["session"] as? String == demo.id,
              let token = body["token"] as? String, view.frames.docs[token] != nil else { return }
        if body["frames"] as? Bool == true {
            guard !demoStopping else { return }
            Task { @MainActor [weak self] in
                do { try await self?.armDemo(view, session: demo) }
                catch {
                    guard let self, self.demo === demo else { return }
                    self.stopDemo(error: (error as? BrowserError)?.message ?? error.localizedDescription)
                }
            }
            return
        }
        guard let step = body["step"] as? [String: Any] else { return }
        do {
            try demo.append(step, token: token)
            pushDemoProgress(demo)
        } catch { stopDemo(error: (error as? BrowserError)?.message ?? error.localizedDescription) }
    }

    /// FT127-01: each stored step reaches the page's live list once.
    private func pushDemoProgress(_ demo: BrowserDemo) {
        let key = "\(demo.id)/\(demo.revision)"
        guard key != demoPushed else { return }
        demoPushed = key
        pushEvent(demo.progress)
    }

    private func stripDemoUserScript(from content: WKUserContentController?) {
        guard let content else { return }
        let keep = content.userScripts.filter { !$0.source.hasPrefix(Self.demoScriptMarker) }
        guard keep.count != content.userScripts.count else { return }
        content.removeAllUserScripts()
        for script in keep { content.addUserScript(script) }
    }

    private func finishDemoStop(session: BrowserDemo, error: String?) {
        guard demo === session else { return }
        demoStopTimeout?.cancel()
        demoStopTimeout = nil
        demoStopError = nil
        demoContentController = nil
        demo = nil
        demoStopping = false
        if demoReleaseAfterStop == session.tab {
            demoReleaseAfterStop = nil
            if !closed { setTakeover(session.tab, false, notify: true) }
        }
        guard !closed else { return }
        var event: [String: Any] = ["type": "demo", "ws": session.ws, "tab": session.tab, "active": false, "demo": session.json]
        if let error { event["error"] = error }
        pushEvent(event)
        page.window?.makeFirstResponder(page)
    }

    private func stopDemo(error: String? = nil, closingView: LoomBrowserView? = nil) {
        cancelPendingDemoStart()
        guard let session = demo else { return }
        let content = closingView?.configuration.userContentController
            ?? views[session.tab]?.configuration.userContentController
            ?? demoContentController
        stripDemoUserScript(from: content)
        if let saved = demoContentController, saved !== content {
            stripDemoUserScript(from: saved)
        }
        demoContentController = nil
        if demoStopping {
            if closingView != nil || closed {
                finishDemoStop(session: session, error: error ?? demoStopError)
            }
            return
        }
        demoStopping = true
        demoStopError = error
        let view = closingView == nil ? views[session.tab] : nil
        guard !closed,
              let view,
              pendingDialog(session.tab)?.blocksScript != true,
              view.modals == 0 else {
            finishDemoStop(session: session, error: error)
            return
        }
        demoStopTimeout?.cancel()
        demoStopTimeout = Task { @MainActor [weak self] in
            try? await Task.sleep(for: .seconds(Self.demoStopTimeoutDuration))
            guard !Task.isCancelled, let self, self.demo === session else { return }
            self.finishDemoStop(session: session, error: error ?? "页面脚本未及时响应，已保留收到的演示步骤")
        }
        Task { @MainActor [weak self] in
            guard let self else { return }
            var failure = error
            let f = BrowserPageFrames(view: view, check: { [weak self] in
                guard let self, self.demo === session else { throw BrowserError.cancelled }
            }, timeout: { Self.demoStopTimeoutDuration })
            do {
                for t in try await f.allTargets() {
                    guard self.demo === session else { return }
                    _ = try await f.agent(t, "__loomDemo.stop(); return true")
                }
            } catch {
                failure = failure ?? "部分 frame 已离开，已保留收到的演示步骤"
            }
            self.finishDemoStop(session: session, error: failure)
        }
    }

    // MARK: Quote to an Agent (B-05)

    /// The context menu's 「引用给 Agent」/「引用此页」: the page puts the quote
    /// into the composer of the Agent this tab belongs to. The selection is
    /// read in the agent world, main frame first, then the page's frames.
    /// orPage (FT42-02, the page's command): no selection quotes the page.
    private func quote(_ view: LoomBrowserView, _ kind: BrowserQuote.Kind, orPage: Bool = false) {
        let tab = view.tabID
        guard let t = catalog.tab(tab) else { return }
        let title = view.title ?? "", url = view.url?.absoluteString ?? ""
        guard kind == .selection else {
            pushEvent(BrowserQuote.event(ws: t.ws, tab: tab, kind: .page, text: nil, title: title, url: url))
            return
        }
        Task { @MainActor [weak self, weak view] in
            guard let self, let view else { return }
            var answers: [String?] = []
            answers.append(try? await view.callAsyncJavaScript(BrowserQuote.selectionScript, arguments: [:], in: nil, contentWorld: Self.agentWorld, timeout: 2.5) as? String)
            if BrowserQuote.firstSelection(answers) == nil {
                for frame in view.frameInfos.values where !frame.isMainFrame {
                    answers.append(try? await view.callAsyncJavaScript(BrowserQuote.selectionScript, arguments: [:], in: frame, contentWorld: Self.agentWorld, timeout: 2.5) as? String)
                    if BrowserQuote.firstSelection(answers) != nil { break }
                }
            }
            let text = BrowserQuote.firstSelection(answers)
            self.pushEvent(orPage ? BrowserQuote.commandEvent(ws: t.ws, tab: tab, text: text, title: title, url: url)
                : BrowserQuote.event(ws: t.ws, tab: tab, kind: .selection, text: text, title: title, url: url))
        }
    }

    // MARK: Element pick (api.md 2026-11-02)

    private func startPick(_ tab: String) {
        cancelPendingDemoStart()
        stopPick()
        guard let t = catalog.tab(tab), let view = views[tab], !view.parked, view.window != nil else {
            pushEvent(["type": "pick", "ws": visibleWorkspace, "tab": tab, "active": false, "error": "这个标签没有显示，不能选取元素"])
            return
        }
        let session = BrowserPickSession(view: view, ws: t.ws) { [weak self] session, outcome in
            self?.picked(session, outcome)
        }
        pick = session
        session.start()
        pushEvent(["type": "pick", "ws": t.ws, "tab": tab, "active": true])
    }

    private func stopPick() {
        guard let session = pick else { return }
        pick = nil
        session.stop()
        pushEvent(["type": "pick", "ws": session.ws, "tab": session.tab, "active": false])
    }

    private func picked(_ session: BrowserPickSession, _ outcome: BrowserPickSession.Outcome) {
        guard pick === session else { return }
        pick = nil
        var event: [String: Any] = ["type": "pick", "ws": session.ws, "tab": session.tab, "active": false]
        switch outcome {
        case .picked(let selection):
            event["selection"] = selection.json()
            // The Agent draft takes the keyboard next.
            page.window?.makeFirstResponder(page)
        case .failed(let message):
            event["error"] = message
        case .cancelled:
            break
        }
        pushEvent(event)
    }

    // MARK: Console / network records (api.md 2026-11-02)

    private static let observeScriptMarker = "// loom-observe-active\n"

    /// Records console and fetch/XHR only for the granted workspace's tabs;
    /// a grant ending or moving stops recording and clears the buffers.
    private func observe(workspace: String) {
        guard workspace != observedWorkspace else { return }
        let nonEmptyTabs = catalog.tabs.filter { history.hasEntries($0.id) }
        history.clear()
        for tab in nonEmptyTabs { pushHistory(tab.id) }
        observedWorkspace = workspace
        for view in views.values { syncObservation(view) }
    }

    private func syncObservation(_ view: LoomBrowserView) {
        let ws = catalog.tab(view.tabID)?.ws ?? pendingOpens.tabs[view.tabID]?.ws
        let granted = !observedWorkspace.isEmpty && BrowserGrant.scope(observedWorkspace, covers: ws ?? "")
        setObserving(view, !closed && (granted || userObserved.contains(view.tabID)))
    }

    private func setObserving(_ view: LoomBrowserView, _ on: Bool, closing: Bool = false) {
        guard view.observing != on else { return }
        let source = BrowserResources.observe
        if on, source == nil { return }
        let content = view.configuration.userContentController
        // A popup shares its opener's controller: the handler and user script
        // are installed once per controller and removed with its last
        // recording view (WebKit throws on a second handler of one name).
        let shared = views.values.contains {
            $0 !== view && $0.observing && $0.configuration.userContentController === content
        }
        view.observing = on
        if on, let source {
            observeBuffers[view.tabID] = BrowserObserveBuffer()
            if !shared {
                content.removeScriptMessageHandler(forName: BrowserObserveRelay.name, contentWorld: .page)
                content.add(BrowserObserveRelay(tabs: self), contentWorld: .page, name: BrowserObserveRelay.name)
                if !content.userScripts.contains(where: { $0.source.hasPrefix(Self.observeScriptMarker) }) {
                    content.addUserScript(WKUserScript(source: Self.observeScriptMarker + source, injectionTime: .atDocumentStart, forMainFrameOnly: false, in: .page))
                }
            }
            // The current documents start recording now.
            let evalSource = BrowserResources.observeEval ?? (source + "\n;0")
            for frame in [nil] + subframes(view) {
                view.evaluateJavaScript(evalSource, in: frame, in: .page, completionHandler: nil)
            }
            pushProblems(view.tabID)
        } else {
            observeBuffers[view.tabID] = nil
            pushProblems(view.tabID)
            if !shared {
                content.removeScriptMessageHandler(forName: BrowserObserveRelay.name, contentWorld: .page)
                let keep = content.userScripts.filter { !$0.source.hasPrefix(Self.observeScriptMarker) }
                if keep.count != content.userScripts.count {
                    content.removeAllUserScripts()
                    for script in keep { content.addUserScript(script) }
                }
            }
            if !closing {
                for frame in [nil] + subframes(view) {
                    view.evaluateJavaScript("globalThis[Symbol.for('loom.observe')]?.stop(); 0", in: frame, in: .page, completionHandler: nil)
                }
            }
        }
    }

    /// Live subframe documents that reported through loom-frame.js.
    private func subframes(_ view: LoomBrowserView) -> [WKFrameInfo?] {
        view.frames.liveFrames.compactMap { view.frameInfos[$0.token] }
    }

    func observed(_ message: WKScriptMessage) {
        guard !closed, let view = message.webView as? LoomBrowserView,
              view.observing, views[view.tabID] === view else { return }
        var source: BrowserObserveSource?
        if !message.frameInfo.isMainFrame {
            // The frame's name when exactly one live document has its URL.
            let url = message.frameInfo.request.url?.absoluteString ?? ""
            let named = view.frames.liveFrames.filter { $0.url == url }
            source = BrowserObserveSource(frame: named.count == 1 ? "f\(named[0].id)" : nil, url: url)
        }
        observeBuffers[view.tabID]?.ingest(message.body, source: source, bodies: observeBodies)
        scheduleProblems(view.tabID)
    }

    /// FT119-01: the toolbar's count, at most four times a second per tab,
    /// and only when it changed.
    private func scheduleProblems(_ tab: String) {
        guard problemPushes.insert(tab).inserted else { return }
        Task { @MainActor [weak self] in
            try? await Task.sleep(nanoseconds: 250_000_000)
            self?.problemPushes.remove(tab)
            self?.pushProblems(tab)
        }
    }

    private func pushProblems(_ tab: String, force: Bool = false) {
        guard let ws = catalog.tab(tab)?.ws ?? pendingOpens.tabs[tab]?.ws else { return }
        let event = BrowserProblems.state(tab: tab, ws: ws, buffer: observeBuffers[tab])
        let key = "\(event["recording"] ?? false)|\(event["errors"] ?? 0)|\(event["failed"] ?? 0)"
        guard force || shownProblems[tab] != key else { return }
        shownProblems[tab] = key
        pushEvent(event)
    }

    /// The page's 「记录报错」, its list, and a new page document asking for
    /// every tab's count.
    private func problemsAction(_ body: [String: Any], tab: String?) {
        switch body["action"] as? String {
        case "record":
            guard let tab, catalog.tab(tab) != nil else { return }
            userObserved.insert(tab)
            if let view = views[tab] { syncObservation(view) }
            pushProblems(tab, force: true)
        case "list":
            guard let tab, let t = catalog.tab(tab) else { return }
            pushEvent(BrowserProblems.list(tab: tab, ws: t.ws, url: views[tab]?.url?.absoluteString ?? t.url,
                                           title: views[tab]?.title ?? t.title, buffer: observeBuffers[tab]))
        case "state":
            for id in views.keys { pushProblems(id, force: true) }
        default:
            break
        }
    }

    func observeBuffer(_ tab: String) -> BrowserObserveBuffer? { observeBuffers[tab] }

    // MARK: Layout

    private func containerRect(_ css: NSRect) -> NSRect? {
        guard let container else { return nil }
        let zoom = page.pageZoom * page.magnification
        var r = NSRect(x: css.minX * zoom, y: css.minY * zoom, width: css.width * zoom, height: css.height * zoom)
        if !page.isFlipped { r.origin.y = page.bounds.height - r.maxY }
        return page.convert(r, to: container)
    }

    private func layout() {
        guard let container else { return }
        defer {
            // Re-adding a subview takes it out of the window and puts it back; only a
            // banner that is no longer the top view needs that.
            if let grantBanner, BrowserViewPlacement.needsRaise(index: container.subviews.firstIndex(of: grantBanner),
                                                                count: container.subviews.count) {
                container.addSubview(grantBanner, positioned: .above, relativeTo: nil)
            }
        }
        // Popup rectangles arrive in CSS viewport pixels; convert them once
        // into the container's coordinate space and intersect them there.
        let overlayInContainer = overlayRects.compactMap { containerRect($0) }
        let now = Self.uptimeSeconds()
        for (id, view) in views {
            if !pendingClose.contains(id), let tab = catalog.tab(id),
               let pane = panes.shownPane(for: id, ws: tab.ws) {
                let css = NSRect(x: pane.rect.origin.x, y: pane.rect.origin.y,
                                 width: pane.rect.width, height: pane.rect.height)
                if let rect = containerRect(css), rect.width > 1, rect.height > 1 {
                    let area = rect.integral
                    let viewport = pane.preview ? BrowserViewPlacement.previewViewport(for: area.size) : (view.lastShownSize ?? parkedFrame().size)
                    let placed = pane.preview ? BrowserViewPlacement.previewFrame(for: viewport, in: area) : area
                    let covered = BrowserOverlayCoverage.holes(in: placed, overlays: overlayInContainer)
                    sleepBook.shown(id)
                    defer { placeSleepCover(id, over: view, frame: placed, holes: covered, container: container) }
                    // Keep the same WebView at the same frame for menus and tab
                    // activation. Reparent only when bringing back a hidden tab.
                    if pane.preview {
                        // Scale the parent. WebKit renders a widescreen desktop
                        // viewport matching `area`'s aspect ratio so the preview
                        // fills the entire card edge-to-edge without black bars.
                        let surface: BrowserPreviewSurface
                        if let current = view.previewSurface {
                            surface = current
                        } else {
                            yieldKeyboard(of: view, pageFocus: true)
                            surface = BrowserPreviewSurface(frame: placed)
                            container.addSubview(surface, positioned: .above, relativeTo: page)
                            surface.addSubview(view)
                        }
                        let bounds = NSRect(origin: .zero, size: viewport)
                        if surface.frame != placed { surface.frame = placed }
                        if surface.bounds != bounds { surface.bounds = bounds }
                        if view.frame != bounds { view.frame = bounds }
                        if abs(viewport.width - view.fitWidth) > 0.5 {
                            view.fitWidth = viewport.width
                            scheduleFit(view, delays: [Self.fitDebounce])
                        }
                        view.keyboardPending = false
                        view.keyboardYielded = false
                    } else {
                        if view.superview !== container || view.parked {
                            view.previewSurface?.removeFromSuperview()
                            container.addSubview(view, positioned: .above, relativeTo: page)
                        }
                        if BrowserViewPlacement.needsFrame(current: view.frame, target: placed, wasParked: view.parked) {
                            view.frame = placed
                        }
                    }
                    view.parked = false
                    if view.crashPending { reloadAfterCrash(view, tellAgent: false) }
                    if view.isHidden { view.isHidden = false }
                    view.lastShownSize = view.frame.size
                    if !covered.isEmpty {
                        cover(view, id: id, frame: placed, holes: covered, container: container)
                        for step in BrowserOverlayKeyboard.coverSteps(focus: overlayFocus, yielded: view.keyboardYielded) {
                            if step == .yieldKeyboard, yieldKeyboard(of: view, pageFocus: false) {
                                view.keyboardYielded = true
                            }
                        }
                    } else {
                        uncover(id)
                        // A handoff requested while the suggestions dropdown
                        // still covered this view runs now that it is back.
                        if view.keyboardPending {
                            view.keyboardPending = false
                            reclaimKeyboard(for: view)
                        }
                        // The popup is gone: the keyboard goes back when the page's focus is on this view.
                        if !BrowserOverlayKeyboard.uncoverSteps(focus: overlayFocus, tab: view.tabID,
                                                                yielded: view.keyboardYielded).isEmpty {
                            view.keyboardYielded = false
                            reclaimKeyboard(for: view)
                        } else if view.keyboardYielded {
                            view.keyboardYielded = false
                        }
                        // The page is fitted to the width the pane gives it: again once a drag
                        // stops, or when a tab that loaded while hidden is shown.
                        if !pane.preview, abs(placed.width - view.fitWidth) > 0.5 {
                            view.fitWidth = placed.width
                            scheduleFit(view, delays: [Self.fitDebounce])
                        }
                    }
                    continue
                }
            }
            uncover(id)
            sleepBook.hidden(id, now: now)
            sleepCovers[id]?.removeFromSuperview()
            view.keyboardYielded = false
            view.keyboardPending = false
            if !view.parked {
                yieldKeyboard(of: view, pageFocus: true)
                park(view)
            }
        }
        syncSleepTimer()
    }

    /// Cut popup holes directly from the live view's layer. Keeping the view
    /// mounted avoids an empty frame while WKWebView produces a snapshot.
    private func cover(_ view: LoomBrowserView, id: String, frame: NSRect, holes: [CGRect], container: NSView) {
        view.overlayHoles = BrowserOverlayCoverage.disjoint(holes).map { hole in
            view.convert(hole.offsetBy(dx: frame.minX, dy: frame.minY), from: container)
        }
    }

    private func uncover(_ id: String) {
        views[id]?.overlayHoles = []
    }

    /// FT65-02: a woken tab's last frame sits above its loading view, with
    /// the same holes an Argo popup needs, until the page has loaded.
    private func placeSleepCover(_ id: String, over view: LoomBrowserView, frame: NSRect, holes: [CGRect], container: NSView) {
        guard let cover = sleepCovers[id] else { return }
        // Added once per show: a view re-added above the page lands below it.
        if cover.superview !== container {
            container.addSubview(cover, positioned: .above, relativeTo: (view.previewSurface as NSView?) ?? view)
        }
        if cover.frame != frame { cover.frame = frame }
        cover.holes = BrowserOverlayCoverage.disjoint(holes).map { hole in
            cover.convert(hole.offsetBy(dx: frame.minX, dy: frame.minY), from: container)
        }
    }

    private func removeSleepCover(_ view: LoomBrowserView) {
        view.wakeRecord = nil
        sleepCovers.removeValue(forKey: view.tabID)?.removeFromSuperview()
    }

    private func park(_ view: LoomBrowserView) {
        guard let container else { return }
        if pick?.tab == view.tabID { stopPick() }
        view.overlayHoles = []
        view.parked = true
        view.previewSurface?.removeFromSuperview()
        container.addSubview(view, positioned: .below, relativeTo: page)
        view.frame = NSRect(origin: .zero, size: view.lastShownSize ?? parkedFrame().size)
        // A parked page is hidden so WebKit throttles it like any background
        // page (perf_audit M1). An Agent command that still needs it to render
        // holds a reveal and keeps it visible to WebKit; it stays below Argo's
        // opaque page either way, so the user never sees it.
        view.isHidden = !view.reveal.active
    }

    /// A view that goes out of sight while it holds the keyboard must not keep it: typing would
    /// go to a page nobody can see until the user clicked (BrowserOverlayFocus). When the window's
    /// first responder is the view or something in it, Argo's own page takes it. `pageFocus`: the
    /// view is closed or put away, so the page puts its DOM focus where typing makes sense (when a
    /// popup covers it, the popup holds the page's focus already).
    @discardableResult
    private func yieldKeyboard(of view: LoomBrowserView, pageFocus: Bool) -> Bool {
        guard let window = view.window, let responder = window.firstResponder as? NSView,
              responder === view || responder.isDescendant(of: view),
              window.makeFirstResponder(page) else { return false }
        if pageFocus { pushEvent(BrowserFrames.focusReturn(tab: view.tabID)) }
        return true
    }

    /// The popup that covered the view is gone and the page's focus is on the view's placeholder.
    private func reclaimKeyboard(for view: LoomBrowserView) {
        guard let window = view.window, !view.parked, view.previewSurface == nil, view.overlayHoles.isEmpty,
              (window.firstResponder as? NSView).map({ $0 === page || $0.isDescendant(of: page) }) ?? true else { return }
        window.makeFirstResponder(view)
    }

    private func parkedFrame() -> NSRect {
        let size = page.bounds.size
        return NSRect(x: 0, y: 0, width: max(800, size.width * 0.6), height: max(600, size.height - 80))
    }

    /// The page now shows another host's workspace: this host's tab views leave
    /// the screen and nothing is displayed for it, so an Agent cannot drive a page
    /// the user is not looking at. The tabs themselves stay in the catalog.
    func yieldPage() {
        guard !closed, panes != BrowserPaneModel() else { return }
        panes = BrowserPaneModel()
        layout()
    }

    private func setOverlay(_ rects: [CGRect], focus: BrowserOverlayFocus) {
        guard rects != overlayRects || focus != overlayFocus else { return }
        // B-4: a pending keyboard handoff belongs to the view the page's focus
        // is on. A popup that took focus, or another tab's placeholder, means
        // the handoff no longer matches where the user is.
        if focus.overlay || focus.view != nil {
            for (id, view) in views where id != focus.view { view.keyboardPending = false }
        }
        overlayRects = rects
        overlayFocus = focus
        layout()
    }

    /// The page was replaced: a reload, a renderer restart, or a reconnect
    /// that loaded the workspace again. Every pane and popup the old document
    /// reported no longer exists, so the native views must stop covering the
    /// new page. The new document re-sends `browserFrame`, and `layout()`
    /// then restores exactly what it still shows.
    func pageDidReset() {
        guard !closed else { return }
        cancelGroupCloses()
        // The recording lived in the document that just went away: the page
        // lost its `recording` with it. Keeping the native session would leave
        // the tab in takeover with a record button that can no longer stop it
        // (the new document never reports those steps), so end it here.
        stopDemo(error: "页面已重新加载，演示录制已结束")
        // The new document has not said where the user is (BG1-15).
        pageFocus.pageReset()
        // A 「从远程选择文件」 dialog lived in the old document: its chooser
        // gets a cancel instead of waiting for an answer that cannot come.
        for id in Array(remoteChoosers.keys) { finishRemoteChooser(id, nil) }
        panes.reset()
        overlayRects = []
        lastSleepingPushed = nil
        lastHostPushed = nil
        for view in views.values {
            yieldKeyboard(of: view, pageFocus: true)
            park(view)
        }
        for view in provisional.values {
            yieldKeyboard(of: view, pageFocus: true)
            park(view)
        }
        layout()
    }

    // MARK: Sleep (FT65-02)

    /// What may keep `id` awake right now; `unsaved` is the page probe's answer.
    private func sleepFacts(_ id: String, view: LoomBrowserView, unsaved: Bool = false) -> BrowserSleep.Facts {
        let tab = catalog.tab(id)
        let ws = tab?.ws ?? ""
        return BrowserSleep.Facts(
            enabled: sleepSettings.enabled,
            agentGranted: !observedWorkspace.isEmpty && BrowserGrant.scope(observedWorkspace, covers: ws),
            agentActing: actors.agentRecent(id, now: DispatchTime.now().uptimeNanoseconds),
            takeover: tab?.takeover == true,
            demoOrPick: demo?.tab == id || pick?.tab == id || demoStartingTab == id,
            renderHeld: view.reveal.active,
            downloading: downloads?.running(tab: id) == true,
            dialogOpen: view.modals > 0 || dialogs.pending(id) != nil || armedUploads[id] != nil
                || uploadReservations.isReserved(id)
                || remoteChoosers.values.contains { $0.tab == id },
            recording: userObserved.contains(id),
            unsaved: unsaved)
    }

    private func sleepCheck() {
        sleepTabs(hiddenFor: BrowserSleep.idleLimit(for: PerformanceModeCenter.shared.mode))
    }

    func applyPerformanceMode(_ mode: PerformanceMode) {
        darkMode.applyPerformanceMode(mode)
        if sleepSettings.enabled {
            sleepTabs(hiddenFor: BrowserSleep.idleLimit(for: mode))
        }
    }

    /// Tabs hidden for `limit` begin to sleep, through the same holds and
    /// capture. Returns how many began.
    @discardableResult
    func sleepTabs(hiddenFor limit: Double) -> Int {
        guard !closed else { return 0 }
        let now = Self.uptimeSeconds()
        let critical = MemoryPressureCenter.shared.level == .critical
        var begun = 0
        for id in sleepBook.due(now: now, limit: limit) {
            guard let view = views[id], view.parked, !view.crashPending, catalog.tab(id) != nil, !pendingClose.contains(id) else { continue }
            let allowed = critical
                ? BrowserSleep.hold(sleepFacts(id, view: view), underMemoryPressure: true) == nil
                : BrowserSleep.hold(sleepFacts(id, view: view)) == nil
            guard allowed, let ticket = sleepBook.begin(id, now: now, limit: limit) else { continue }
            begun += 1
            enqueueSleep(view, ticket: ticket, underMemoryPressure: critical)
        }
        return begun
    }

    /// Probe, last frame, then the re-check: the user may have shown the tab,
    /// an Agent may have started on it or a dialog opened while this ran.
    private func putToSleep(_ view: LoomBrowserView, ticket: BrowserSleepBook.Ticket, underMemoryPressure: Bool = false) async {
        let id = ticket.tab
        guard !closed, !pendingClose.contains(id), views[id] === view, view.parked, !view.crashPending, catalog.tab(id) != nil else {
            sleepBook.abort(ticket)
            return
        }
        holdRender(view)
        var unsaved = !underMemoryPressure
        var scroll = (x: 0.0, y: 0.0)
        var frame: Data?
        // Without the probe nothing says the page is clean: it stays awake
        // (held as unsaved) under normal idle sleep. Under memory pressure or
        // soft-threshold eviction, a wedged probe or snapshot times out at 2.5 s
        // and never blocks releasing the bloated WebContent process.
        if let script = BrowserResources.sleepProbe {
            do {
                let probe = try await view.callAsyncJavaScript(script, arguments: [:], in: nil, contentWorld: .page, timeout: 2.5)
                unsaved = ((probe as? [String: Any])?["unsaved"] as? Bool) ?? !underMemoryPressure
                scroll = BrowserSleep.scroll(probe)
                if !unsaved {
                    let config = WKSnapshotConfiguration()
                    config.afterScreenUpdates = view.window?.occlusionState.contains(.visible) == true
                    let cg: CGImage?
                    if underMemoryPressure {
                        let snap = try? await view.takeSnapshot(configuration: config, timeout: 2.5)
                        cg = snap?.cgImage(forProposedRect: nil, context: nil, hints: nil)
                    } else {
                        let snap = try await view.takeSnapshot(configuration: config, timeout: 2.5)
                        cg = snap.cgImage(forProposedRect: nil, context: nil, hints: nil)
                    }
                    if let cg {
                        frame = await Task.detached(priority: .utility) { Self.encodeSleepJPEG(cg) }.value
                    }
                }
            } catch {
                if !underMemoryPressure {
                    releaseRender(view)
                    sleepBook.abort(ticket)
                    return
                }
                unsaved = false
            }
        }
        releaseRender(view)
        guard !closed, !pendingClose.contains(id), views[id] === view, let tab = catalog.tab(id) else {
            sleepBook.abort(ticket)
            return
        }
        let record = BrowserSleep.Record(url: view.url?.absoluteString ?? tab.url, title: view.title ?? tab.title,
                                         scrollX: scroll.x, scrollY: scroll.y, frame: frame)
        let hold = underMemoryPressure
            ? BrowserSleep.hold(sleepFacts(id, view: view, unsaved: unsaved), underMemoryPressure: true)
            : BrowserSleep.hold(sleepFacts(id, view: view, unsaved: unsaved))
        guard sleepBook.commit(ticket, hold: hold, record: record, now: Self.uptimeSeconds()) == .slept else { return }
        syncSleepTimer()
        removeUploadDirs(for: id)
        views[id] = nil
        release(view)
        pushSleeping(tab.ws)
    }

    /// The last frame as JPEG: a few hundred KB instead of the bitmap's megabytes.
    private static func sleepFrame(_ image: NSImage) -> Data? {
        guard let cg = image.cgImage(forProposedRect: nil, context: nil, hints: nil) else { return nil }
        return encodeSleepJPEG(cg)
    }

    nonisolated private static func encodeSleepJPEG(_ cg: CGImage) -> Data? {
        autoreleasepool {
            let out = NSMutableData()
            guard let dest = CGImageDestinationCreateWithData(out, UTType.jpeg.identifier as CFString, 1, nil) else {
                return nil
            }
            let options: [CFString: Any] = [kCGImageDestinationLossyCompressionQuality: 0.6]
            CGImageDestinationAddImage(dest, cg, options as CFDictionary)
            guard CGImageDestinationFinalize(dest) else { return nil }
            return out as Data
        }
    }

    private func enqueueSleep(_ view: LoomBrowserView, ticket: BrowserSleepBook.Ticket, underMemoryPressure: Bool) {
        let previous = sleepQueueTail
        sleepQueueSeq &+= 1
        let seq = sleepQueueSeq
        sleepQueueTail = Task { @MainActor [weak self] in
            await previous?.value
            guard let self else { return }
            defer {
                if self.sleepQueueSeq == seq {
                    self.sleepQueueTail = nil
                }
            }
            if self.closed || Task.isCancelled {
                self.sleepBook.abort(ticket)
                return
            }
            await self.putToSleep(view, ticket: ticket, underMemoryPressure: underMemoryPressure)
        }
    }

    private func pushSleeping(_ ws: String) {
        guard !ws.isEmpty else { return }
        if !visibleWorkspace.isEmpty, ws != visibleWorkspace { return }
        let ids = catalog.tabs(ws: ws).map(\.id).filter { sleepBook.isAsleep($0) }
        if let last = lastSleepingPushed, last.ws == ws, last.ids == ids { return }
        lastSleepingPushed = (ws, ids)
        pushEvent(["type": "sleeping", "ws": ws, "tabs": ids])
    }

    private func pushSleepSettings() {
        guard !closed else { return }
        page.evaluateJavaScript(NativeBridge.browserSleep(enabled: sleepSettings.enabled), completionHandler: nil)
    }

    // MARK: Memory watchdog & process teardown

    func isMemoryEvicted(_ id: String) -> Bool {
        memoryEvicted.contains(id)
    }

    @discardableResult
    func clearMemoryEviction(for id: String) -> Bool {
        guard memoryEvicted.remove(id) != nil else { return false }
        if let tab = catalog.tab(id) {
            pushEvent(BrowserFrames.loadError(tab: id, ws: tab.ws, url: tab.url, message: nil))
        }
        return true
    }

    private func isWebProcessPIDShared(_ pid: pid_t, excluding view: LoomBrowserView? = nil) -> Bool {
        guard pid > 1 else { return true }
        if !closed, page.webProcessPID() == pid { return true }
        if views.values.contains(where: { $0 !== view && $0.webProcessPID() == pid }) { return true }
        if provisional.values.contains(where: { $0 !== view && $0.webProcessPID() == pid }) { return true }
        if ephemeralCaptures.values.contains(where: { $0 !== view && $0.webProcessPID() == pid }) { return true }
        return false
    }

    private func scheduleForceKillWebProcess(pid: pid_t, expectedStart: BrowserProcessStartTime?) {
        guard pid > 1, let expectedStart else { return }
        let page = self.page
        Task(priority: .utility) { @MainActor [weak self, weak page] in
            try? await Task.sleep(nanoseconds: 600_000_000)
            if let page, page.webProcessPID() == pid { return }
            if let self, self.isWebProcessPIDShared(pid, excluding: nil) { return }
            Task.detached(priority: .utility) {
                BrowserProcessMemory.forceKillIfSameProcess(pid: pid, expectedStart: expectedStart)
            }
        }
    }

    private func startMemoryWatchdog() {
        guard !closed, memoryWatchdogTimer == nil else { return }
        let timer = Timer(timeInterval: BrowserMemoryWatchdog.pollInterval, repeats: true) { [weak self] _ in
            MainActor.assumeIsolated {
                self?.checkMemoryWatchdog(pressure: MemoryPressureCenter.shared.level)
            }
        }
        timer.tolerance = 0.5
        RunLoop.main.add(timer, forMode: .common)
        memoryWatchdogTimer = timer
    }

    func checkMemoryWatchdog(pressure: MemoryPressureLevel = .normal) {
        guard !closed else { return }
        if pressure == .critical {
            darkMode.clearFetchCache()
        }
        guard !views.isEmpty || !provisional.isEmpty || !ephemeralCaptures.isEmpty else { return }
        let pagePID = page.webProcessPID()
        var footprints: [pid_t: UInt64] = [:]
        func footprint(for pid: pid_t) -> UInt64? {
            guard pid > 1 else { return nil }
            if let cached = footprints[pid] { return cached }
            guard let bytes = BrowserProcessMemory.physicalFootprint(pid: pid) else { return nil }
            footprints[pid] = bytes
            return bytes
        }

        var samples: [BrowserMemoryWatchdog.Sample] = []
        var ephemeralByKey: [UInt64: LoomBrowserView] = [:]

        for (oid, view) in ephemeralCaptures {
            let pid = view.webProcessPID()
            guard let bytes = footprint(for: pid) else { continue }
            let key = UInt64(UInt(bitPattern: oid))
            ephemeralByKey[key] = view
            samples.append(.init(kind: .ephemeral(key: key), pid: pid, footprintBytes: bytes))
        }
        for (id, view) in views {
            let pid = view.webProcessPID()
            guard let bytes = footprint(for: pid) else { continue }
            let idle = view.parked
                && !view.crashPending
                && !pendingClose.contains(id)
                && catalog.tab(id) != nil
                && BrowserSleep.hold(sleepFacts(id, view: view), underMemoryPressure: true) == nil
            samples.append(.init(kind: .tab(id: id, parked: view.parked, idle: idle), pid: pid, footprintBytes: bytes))
        }
        for (id, view) in provisional {
            let pid = view.webProcessPID()
            guard let bytes = footprint(for: pid) else { continue }
            samples.append(.init(kind: .provisional(id: id), pid: pid, footprintBytes: bytes))
        }

        let actions = BrowserMemoryWatchdog.evaluate(samples: samples, pagePID: pagePID, pressure: pressure)
        for action in actions {
            switch action {
            case .releaseEphemeral(let key, let pid, let bytes):
                guard let view = ephemeralByKey[key] else { continue }
                let gb = Double(bytes) / (1024 * 1024 * 1024)
                let note = String(format: "离屏截图（PID %d）内存占用 %.2f GB，超过 1.5 GB 上限已自动中止", pid, gb)
                if ShellDiagnostics.shared.note(note) { NSLog("Argo memory watchdog: %@", note) }
                view.offscreenTerminated = true
                view.lastError = BrowserMemoryWatchdog.ephemeralEvictionError
                view.onOffscreenTerminate?()
                releaseOffscreenCaptureView(view)
            case .evictTab(let id, let pid, let bytes):
                evictTabForMemory(id, pid: pid, footprintBytes: bytes)
            case .dropProvisional(let id, let pid, let bytes):
                guard let view = provisional.removeValue(forKey: id) else { continue }
                let gb = Double(bytes) / (1024 * 1024 * 1024)
                let note = String(format: "未接入标签 %@（PID %d）内存占用 %.2f GB，超过 3.5 GB 上限已中止", id, pid, gb)
                if ShellDiagnostics.shared.note(note) { NSLog("Argo memory watchdog: %@", note) }
                drop(view)
            case .softSleepTab(let id, _, _):
                softSleepTabForMemory(id)
            }
        }
    }

    private func evictTabForMemory(_ id: String, pid: pid_t, footprintBytes: UInt64) {
        guard let view = views.removeValue(forKey: id) else { return }
        memoryEvicted.insert(id)
        let url = view.url?.absoluteString ?? catalog.tab(id)?.url ?? ""
        let gb = Double(footprintBytes) / (1024 * 1024 * 1024)
        let note = String(format: "网页标签 %@（PID %d）内存占用 %.2f GB，超过 3.5 GB 上限已自动中止", id, pid, gb)
        if ShellDiagnostics.shared.note(note) { NSLog("Argo memory watchdog: %@", note) }
        if pick?.tab == id { stopPick() }
        if demoStartingTab == id { cancelPendingDemoStart() }
        if demo?.tab == id { stopDemo(closingView: view) }
        if let d = dialogs.take(id) { resume(d, .answered(.dismiss)) }
        for (cid, waiting) in remoteChoosers where waiting.tab == id { finishRemoteChooser(cid, nil) }
        if let armed = armedUploads.removeValue(forKey: id), armed.outcome == nil {
            armed.outcome = "标签因内存过高已中止"
        }
        uploadReservations.forget(id)
        sleepBook.forget(id)
        syncSleepTimer()
        release(view)
        if let tab = catalog.tab(id) {
            pushEvent(BrowserFrames.loadError(tab: id, ws: tab.ws, url: url,
                                              message: BrowserMemoryWatchdog.evictionLoadError))
        }
        layout()
    }

    private func softSleepTabForMemory(_ id: String) {
        guard !closed, let view = views[id], view.parked, !view.crashPending,
              catalog.tab(id) != nil, !pendingClose.contains(id),
              BrowserSleep.hold(sleepFacts(id, view: view), underMemoryPressure: true) == nil else { return }
        let now = Self.uptimeSeconds()
        sleepBook.hidden(id, now: now)
        guard let ticket = sleepBook.begin(id, now: now, limit: 0) else { return }
        enqueueSleep(view, ticket: ticket, underMemoryPressure: true)
    }

    // MARK: Page bridge

    func handlePage(_ type: String, _ body: [String: Any]) {
        guard !closed else { return }
        switch type {
        case "browserFrame":
            handleFrame(body)
        case "browserOverlay":
            setOverlay(BrowserOverlayCoverage.rects(body["rects"]), focus: BrowserOverlayFocus(body, hostID: hostID))
        case "browserControl":
            handleControl(body)
        case "browserInspect":
            // B-06: the in-app inspector when WebKit offers it, else Safari.
            if inspector == .inApp, let tab = body["tab"] as? String, let view = views[tab], !view.parked,
               BrowserInspection.showInApp(view) { break }
            BrowserInspection.openSafari { _ in }
        case "browser":
            pageCommand(body)
        case "browserCookies":
            if let allow = BrowserCookies.requested(body) { setThirdPartyCookies(allow) }
        case "browserDownloads":
            // B-07 Settings › 浏览器 「每次询问保存位置」.
            if let ask = body["askLocation"] as? Bool { BrowserDownloadSettings().askLocation = ask }
            pushDownloadSettings()
        case "browserSleep":
            // FT65-02 Settings › 浏览器 「长时间未显示的网页休眠」. Tabs already
            // asleep stay so until they are shown.
            if let on = BrowserSleepSettings.requested(body) { sleepSettings.enabled = on }
            pushSleepSettings()
        case "browserDark":
            if let configuration = BrowserDarkModeConfiguration.requested(body) {
                // Pending adoptions already have documents and must receive live theme updates too.
                darkMode.update(configuration, views: Array(views.values) + Array(provisional.values), persist: (body["persist"] as? Bool) ?? true)
            }
        default:
            break
        }
    }

    private func handleFrame(_ body: [String: Any]) {
        guard let ws = body["ws"] as? String else { return }
        let oldWorkspace = visibleWorkspace
        if !oldWorkspace.isEmpty, oldWorkspace != ws {
            invalidateGrantPrompts()
            stopPick()
            stopDemo()
            history.clear()
            for tab in catalog.tabs { pushHistory(tab.id) }
        }
        // The page re-sends its frame after every re-render and listens to the
        // tab list this pushes, so answering a frame that changed nothing (or
        // pushing the tabs for one that only moved a rect) would make the two
        // sides re-render each other without end. Only a frame that changed a
        // view needs layout; only a new workspace (or the first frame after the
        // page reloaded, whose earlier zoom events it had to drop) needs the
        // tabs, prompts and zoom levels re-sent.
        let changed = panes.apply(body) == .changed
        let workspaceMoved = oldWorkspace != ws
        if workspaceMoved {
            lastSleepingPushed = nil
            lastHostPushed = nil
        }
        // A sleeping tab wakes only when a pane shows it (FT65-02); a hidden
        // pane that still names it must not reload it on every re-render.
        // A memory-evicted tab stays unloaded until the user or Agent retries.
        if let tab = body["tab"] as? String, let t = catalog.tab(tab),
           !memoryEvicted.contains(tab),
           !sleepBook.isAsleep(tab) || panes.shownPane(for: tab, ws: t.ws) != nil { _ = webView(for: tab) }
        let actions = BrowserFramePlan.actions(panesChanged: changed, workspaceMoved: workspaceMoved,
                                               repushZooms: zoomRepush.consume(workspaceMoved: workspaceMoved))
        for action in actions {
            switch action {
            case .layout:
                layout()
            case .pushTabs:
                pushTabs()
                for tab in catalog.tabs where tab.ws == ws && memoryEvicted.contains(tab.id) {
                    pushEvent(BrowserFrames.loadError(tab: tab.id, ws: tab.ws, url: tab.url,
                                                      message: BrowserMemoryWatchdog.evictionLoadError))
                }
            case .pushAssistance:
                for tab in catalog.tabs { pushAssistance(tab.id) }
            case .pushZooms:
                for view in views.values { pushZoom(view) }
            }
        }
    }

    private func handleControl(_ body: [String: Any]) {
        guard let action = body["action"] as? String, let ws = body["ws"] as? String else { return }
        switch action {
        case "grant":
            requestNativeGrant(ws: ws)
        case "revoke":
            invalidateGrantPrompts()
            onGrantRevoke?("user")
        case "status":
            pushHost(reason: "")
        default:
            break
        }
    }

    private func requestNativeGrant(ws: String) {
        guard !closed, hostConnected, hostReady, onGrantRequest != nil,
              let window = page.window,
              visibleWorkspace.isEmpty || visibleWorkspace == ws else { return }
        let ticket = grantApproval.begin(epoch: epoch, workspace: ws)
        let alert = NSAlert()
        alert.messageText = BrowserGrantPrompt.globalTitle
        alert.informativeText = BrowserGrantPrompt.globalDetail
        alert.addButton(withTitle: "允许")
        alert.addButton(withTitle: "取消")
        alert.alertStyle = .warning
        let startPromptEpoch = nativePromptEpoch
        Task { @MainActor [weak self, weak window] in
            guard let self, let window, !self.closed,
                  self.nativePromptEpoch == startPromptEpoch,
                  self.grantApproval.accepts(ticket, connected: self.hostConnected,
                                             ready: self.hostReady, epoch: self.epoch,
                                             displayedWorkspace: self.visibleWorkspace) else { return }
            let response = await self.presentNativeAlert(alert, on: window)
            guard response == .alertFirstButtonReturn,
                  !self.closed,
                  self.nativePromptEpoch == startPromptEpoch,
                  self.grantApproval.accepts(ticket, connected: self.hostConnected,
                                             ready: self.hostReady, epoch: self.epoch,
                                             displayedWorkspace: self.visibleWorkspace) else { return }
            self.grantApproval.invalidate()
            self.onGrantRequest?(ws)
        }
    }

    /// Page operations that are the user working in that tab (UD04-1).
    static let tabUseOps: Set<String> = [
        "navigate", "back", "forward", "reload", "stop", "zoom", "find", "keyboard", "activate",
        "pick", "quote", "record", "history", "historySave", "historyHighlight", "takeover",
    ]

    private func pageCommand(_ body: [String: Any]) {
        let op = body["op"] as? String ?? ""
        let ws = body["ws"] as? String ?? visibleWorkspace
        let tab = body["tab"] as? String
        let url = (body["url"] as? String).flatMap(BrowserURL.check)
        if let tab, Self.tabUseOps.contains(op) { noteTabUse(tab) }
        // Navigation from Argo's toolbar is the user's too (a beforeunload confirm).
        if let tab, ["navigate", "back", "forward", "reload", "stop"].contains(op) {
            actors.userUsed(tab, now: DispatchTime.now().uptimeNanoseconds)
        }
        switch op {
        case "download":
            downloadAction(body)
        case "problems":
            problemsAction(body, tab: tab)
        case "use":
            // Argo's page: the user's pointer or keys are in this tab's pane,
            // or (no tab) in something that is not a browser pane.
            pageFocus.use(tab)
            if let tab { noteTabUse(tab) } else { takeoverIdle.focus(nil, now: Self.uptimeSeconds()) }
        case "open":
            if let url, let refusal = loopbackRefusalMessage(for: url) {
                reportLoopbackRefusal(refusal, url: url)
                return
            }
            guard onAdopt != nil, !ws.isEmpty, let url,
                  var request = openProvisional(url: url, opener: nil, ws: ws, user: true) else {
                showNativeError("本地浏览器尚未连接，未打开新标签。")
                return
            }
            if let group = body["group"] as? String, !group.isEmpty { request.group = group }
            if let claim = body["claim"] as? String, !claim.isEmpty { request.claim = claim }
            onAdopt?(request)
        case "close":
            if let tab { userClose(tab, reason: "user_close") }
        case "groupClosed":
            confirmGroupClosed(body)
        case "groupClosePrepare":
            prepareGroupClose(body)
        case "groupCloseCancel":
            cancelGroupClose(body)
        case "remoteChooser":
            remoteChooserAnswer(body)
        case "reopenClosed":
            // FT46-02 ⌘⇧T / 最近关闭: the newest (or the named) closed tab of this workspace.
            guard onAdopt != nil, !ws.isEmpty, let entry = closedTabs.take(ws: ws, key: body["key"] as? String) else { return }
            pushClosedTabs(ws)
            guard let url = BrowserURL.check(entry.url),
                  let request = openProvisional(url: url, opener: nil, ws: ws, user: true) else {
                showNativeError("本地浏览器尚未连接，未重新打开标签。")
                return
            }
            onAdopt?(request)
        case "closedTabs":
            pushClosedTabs(ws)
        case "navigate":
            guard networkSetupError == nil else { reportNetworkSetupError(); return }
            if let tab, let url {
                if let refusal = loopbackRefusalMessage(for: url) { reportLoopbackRefusal(refusal, url: url); return }
                _ = clearMemoryEviction(for: tab)
                if let view = webView(for: tab, load: false) {
                    recordDemoNavigation(tab, url: url)
                    view.loaded = true
                    view.reloading = false
                    view.restoredLoad = false
                    view.load(URLRequest(url: url))
                }
            }
        case "back": if let tab, let view = webView(for: tab) { if let url = view.backForwardList.backItem?.url { recordDemoNavigation(tab, url: url) }; view.reloading = false; view.restoredLoad = false; view.goBack() }
        case "forward": if let tab, let view = webView(for: tab) { if let url = view.backForwardList.forwardItem?.url { recordDemoNavigation(tab, url: url) }; view.reloading = false; view.restoredLoad = false; view.goForward() }
        case "reload":
            if let tab {
                let wasEvicted = clearMemoryEviction(for: tab)
                if let view = webView(for: tab) {
                    if !wasEvicted {
                        if let url = view.url { recordDemoNavigation(tab, url: url) }
                        view.reloading = true
                        // WebKit revalidates resources end-to-end, using conditional requests when possible.
                        if body["hard"] as? Bool == true { view.reloadFromOrigin() } else { view.reload() }
                    }
                }
            }
        case "stop": if let tab { webView(for: tab)?.stopLoading() }
        case "activate":
            if let activeDemoTab = demo?.tab ?? demoStartingTab, tab != activeDemoTab { stopDemo() }
            if let tab { sendUI(action: "activate", ws: ws, tab: tab) }
        case "reorder":
            if let tabs = body["tabs"] as? [String] { sendUI(action: "reorder", ws: ws, tabs: tabs) }
        case "openExternal":
            if let url, let scheme = url.scheme?.lowercased(), scheme == "http" || scheme == "https" {
                onOpenExternal?(url)
            }
        case "zoom":
            if let tab { userZoom(tab, body["action"]) }
        case "quote":
            if let tab, catalog.tab(tab)?.ws == ws, let view = views[tab] { quote(view, .selection, orPage: true) }
        case "pick":
            stopDemo()
            if (body["on"] as? Bool) == true, let tab { startPick(tab) } else { stopPick() }
        case "history":
            if let tab, catalog.tab(tab)?.ws == ws { pushHistory(tab) }
        case "historySave":
            if let tab, catalog.tab(tab)?.ws == ws {
                do { pushEvent(["type": "demo", "ws": ws, "tab": tab, "active": false, "demo": try history.demo(tab)]) }
                catch let e as BrowserError { pushEvent(["type": "historyError", "ws": ws, "message": e.message]) }
                catch { pushEvent(["type": "historyError", "ws": ws, "message": "无法存为演示"]) }
            }
        case "historyHighlight":
            if let tab, catalog.tab(tab)?.ws == ws, let seq = body["seq"] as? Int,
               let entry = history.list(tab).first(where: { $0["seq"] as? Int == seq }),
               let target = entry["target"] as? [String: Any], let view = views[tab] {
                Task { @MainActor [weak self] in
                    do {
                        let f = BrowserPageFrames(view: view, timeout: { 5.0 })
                        let located = try await f.locate(target)
                        if let ref = located["ref"] as? String, let rect = try await f.elementBox(ref: ref),
                           let x = rect["x"] as? Double, let y = rect["y"] as? Double,
                           let w = rect["width"] as? Double, let h = rect["height"] as? Double {
                            let size = try await f.agent(.main, "return __loomAgent.pageSize()") as? [String: Any] ?? [:]
                            let sx = size["scrollX"] as? Double ?? 0, sy = size["scrollY"] as? Double ?? 0
                            let zoom = view.pageZoom * view.magnification
                            self?.flash(view, at: NSPoint(x: (x-sx+w/2)*zoom, y: view.bounds.height-(y-sy+h/2)*zoom))
                        }
                    } catch { self?.pushEvent(["type": "historyError", "ws": ws, "message": "对应元素已离开当前页面"]) }
                }
            }
        case "browserHistory":
            // The page sends only the text it is completing with; matching and
            // the at-most-8 rows happen here, so the page never receives the
            // full per-host history (D47/F6). Clearing needs the user's action
            // in Settings and a native confirmation.
            switch body["action"] as? String {
            case "suggest":
                suggestAddressHistory(ws: ws, query: body["query"] as? String ?? "")
            case "clear":
                confirmClearAddressHistory(ws: ws)
            default:
                break
            }
        case "find":
            let query = String((body["query"] as? String ?? "").prefix(512))
            if let tab, let view = views[tab], !query.isEmpty {
                userFind(view, ws: ws, query: query, backwards: (body["direction"] as? String) == "prev")
            } else if let tab {
                // Do not leave the bar blank: it was a real query for a tab
                // that has no live view (closed or not shown).
                pushEvent(BrowserFrames.find(tab: tab, ws: ws, query: query, found: false, unavailable: true))
            }
        case "keyboard":
            // Argo's page and the native page view share one first responder;
            // the find bar and the address bar move it explicitly (⌘F/⌘L).
            requestKeyboard(body["target"] as? String, tab: tab)
        case "assistAnswer":
            if let tab, let id = body["id"] as? String, let completed = body["completed"] as? Bool, catalog.tab(tab)?.ws == ws {
                _ = assistance.answer(tab: tab, id: id, completed: completed, reason: body["reason"] as? String ?? "")
            }
        case "record":
            if body["on"] as? Bool == true, let tab { startDemo(tab) } else { stopDemo() }
        case "releaseTakeover":
            if let tab { releaseTakeover(tab) }
        case "takeover":
            if let tab { setTakeover(tab, true, notify: true) }
        case "release":
            if let tab { releaseTakeover(tab) }
        default:
            break
        }
    }

    // MARK: Find and keyboard (U149)

    /// Move the shared window first responder between Argo's page (the find
    /// bar, the address bar) and a tab's native view. Only a responder that
    /// actually belongs to the source side is moved, so a stale message can
    /// never take the keyboard from a terminal or the editor.
    private func requestKeyboard(_ target: String?, tab: String?) {
        // B-4: the page's focus moved away from the address/find bar; a handoff
        // requested while the view was parked no longer matches it.
        if target == "cancel" {
            if let tab, let view = views[tab] { view.keyboardPending = false }
            else { for view in views.values { view.keyboardPending = false } }
            return
        }
        guard let window = page.window else { return }
        let responder = window.firstResponder as? NSView
        if target == "page" {
            guard let tab, let view = views[tab],
                  responder === view || responder?.isDescendant(of: view) == true else { return }
            window.makeFirstResponder(page)
        } else if target == "tab", let tab, let view = views[tab], view.window != nil {
            guard responder === page || responder?.isDescendant(of: page) == true else { return }
            // The suggestions dropdown may still be parked while its overlay
            // rectangle is on its way out. Remember the request and hand the
            // keyboard over in layout() once the view is uncovered (F9).
            if view.parked || !view.overlayHoles.isEmpty { view.keyboardPending = true; return }
            view.keyboardPending = false
            window.makeFirstResponder(view)
        }
    }

    /// The page's find bar. WKWebView does the highlighting and stepping; it
    /// reports only whether a match exists (no count and no index), so the bar
    /// says 有匹配/没有匹配 and never a fabricated number. An answer for a find
    /// the user already replaced is dropped by its sequence number.
    private func userFind(_ view: LoomBrowserView, ws: String, query: String, backwards: Bool) {
        guard !closed else { return }
        guard !view.parked, view.overlayHoles.isEmpty, view.window != nil else {
            // An Argo popup covers the page; say so instead of leaving the bar
            // blank (F12.3).
            pushEvent(BrowserFrames.find(tab: view.tabID, ws: ws, query: query,
                                         found: false, unavailable: true))
            return
        }
        view.findSeq += 1
        let seq = view.findSeq
        view.findTask?.cancel()
        view.findTask = Task { @MainActor [weak self, weak view] in
            guard let self, let view else { return }
            let config = WKFindConfiguration()
            config.backwards = backwards
            config.wraps = true
            config.caseSensitive = false
            guard let result = try? await view.find(query, configuration: config, timeout: 5.0) else { return }
            // The document may have committed (findSeq bumped) or the user may
            // have replaced the query while WebKit searched.
            guard !Task.isCancelled, !self.closed, view.findSeq == seq else { return }
            self.pushEvent(BrowserFrames.find(tab: view.tabID, ws: ws, query: query,
                                              found: result.matchFound))
        }
    }

    // MARK: Address history (Mac-local, per host)

    /// The page sends only the text it is completing with; the shell matches
    /// against this host's open tabs and bounded visits and returns at most 8
    /// rows (title, url, source). The full history never crosses the bridge.
    private func suggestAddressHistory(ws: String, query: String) {
        guard !closed, !ws.isEmpty else { return }
        let q = String(query.prefix(BrowserAddressSuggest.maxQueryLength))
        let tabs = catalog.tabs(ws: ws).map {
            BrowserAddressSuggest.Item(url: $0.url, title: $0.title, source: .tab)
        }
        let candidates = addressHistory.suggest(query: q, tabs: tabs)
        pushEvent(["type": "browserHistory", "ws": ws, "query": q,
                   "candidates": candidates.map(\.json)])
    }

    /// Clearing is the Settings button's action, never a page-driven silent
    /// effect: the user confirms in a native sheet and only then is the store
    /// removed.
    private func confirmClearAddressHistory(ws: String) {
        guard !closed, !clearingHistory else { return }
        guard let window = page.window else {
            // The Settings button must do something visible even when the
            // window is going away, not silently do nothing.
            pushEvent(["type": "browserHistory", "ws": ws, "cleared": false,
                       "error": "窗口不可用，没能确认清除浏览历史；稍后再试"])
            return
        }
        clearingHistory = true
        let alert = NSAlert()
        alert.messageText = "清除「\(hostName())」在本地的浏览历史？"
        alert.informativeText = "只清除「\(hostName())」保存在本 Mac 的地址栏补全历史，不影响远程上的任何数据，也不影响其他远程的历史。"
        alert.addButton(withTitle: "清除")
        alert.addButton(withTitle: "取消")
        alert.alertStyle = .warning
        let startPromptEpoch = nativePromptEpoch
        Task { @MainActor [weak self, weak window] in
            guard let self else { return }
            defer { self.clearingHistory = false }
            guard let window, !self.closed, self.nativePromptEpoch == startPromptEpoch else { return }
            let response = await self.presentNativeAlert(alert, on: window)
            guard response == .alertFirstButtonReturn, !self.closed, self.nativePromptEpoch == startPromptEpoch else { return }
            self.addressHistory.removeAll()
            for task in self.titleTasks.values { task.cancel() }
            self.titleTasks.removeAll()
            self.pendingTitles.removeAll()
            self.titleThrottle.reset()
            self.pushEvent(["type": "browserHistory", "ws": ws, "cleared": true])
        }
    }

    /// A finished main-frame document: remember the sanitized URL and title for
    /// the address bar. The caller decides whether it is a new visit.
    private func recordVisit(_ view: LoomBrowserView) {
        guard let url = view.url?.absoluteString else { return }
        addressHistory.record(url: url, title: view.title ?? "", at: Date().timeIntervalSince1970)
    }

    /// The page title often lands after didFinish. The same entry is written at
    /// most once per 10 s; the latest value is written when the interval ends.
    private func recordVisitTitle(_ view: LoomBrowserView) {
        guard let rawURL = view.url?.absoluteString, let title = view.title, !title.isEmpty,
              let url = BrowserRedact.historyURL(rawURL) else { return }
        let now = Date().timeIntervalSince1970
        pendingTitles[url] = String(title.prefix(BrowserVisitPrefs.maxTitleLength))
        if titleThrottle.due(url: url, now: now) {
            flushTitle(url, now: now)
            return
        }
        guard titleTasks[url] == nil else { return }
        let wait = titleThrottle.wait(url: url, now: now)
        titleTasks[url] = Task { @MainActor [weak self] in
            try? await Task.sleep(for: .seconds(wait))
            guard !Task.isCancelled, let self else { return }
            self.titleTasks[url] = nil
            self.flushTitle(url, now: Date().timeIntervalSince1970)
        }
    }

    private func flushTitle(_ url: String, now: Double) {
        guard let title = pendingTitles.removeValue(forKey: url) else { return }
        guard addressHistory.updateTitle(url: url, title: title) else { return }
        titleThrottle.wrote(url: url, now: now)
    }

    @discardableResult
    private func sendUI(action: String, ws: String, tab: String? = nil, tabs: [String]? = nil,
                        name: String? = nil, active: Bool? = nil, previousTakeover: Bool? = nil,
                        automatic: Bool = false, track: Bool = false) -> String {
        requestSeq += 1
        let request = BrowserUIRequest(requestId: "u\(requestSeq)", action: action, ws: ws,
                                       tab: tab, tabs: tabs, name: name, active: active,
                                       previousTakeover: previousTakeover)
        pendingUI[request.requestId] = request
        if track { trackedUIOutcomes[request.requestId] = .pending }
        // Before onUI: a host that is not ready answers synchronously.
        if action == "takeover", active == false, let tab {
            takeoverReleases.sent(request: request.requestId, tab: tab, automatic: automatic)
        }
        onUI?(request)
        if onUI == nil {
            uiResult(requestId: request.requestId, ok: false, error: BrowserError.hostNotReady.message)
        }
        return request.requestId
    }

    /// Server metadata intent result. A failed release must not leave local
    /// state claiming the Agent can write.
    func uiResult(requestId: String, ok: Bool, error: String?) {
        guard let request = pendingUI.removeValue(forKey: requestId) else { return }
        let retakeAfter = takeoverReleases.acknowledged(request: requestId, ok: ok)
        let tracked = trackedUIOutcomes[requestId] != nil
        if request.action == "takeover", let tab = request.tab, catalog.tab(tab) != nil {
            if ok {
                if request.active == false {
                    // Release is applied only after the server ack; until then
                    // the local takeover flag kept Agent writes blocked.
                    updateTab(tab) { $0.takeover = false }
                    lastState[tab]?.takeover = false
                    takeoverIdle.forget(tab)
                    idleReported.remove(tab)
                    if let state = lastState[tab] { onState?(tab, state) }
                    pushEvent(BrowserFrames.takeover(tab: tab, active: false, ws: request.ws))
                    pushTabs(); layout()
                    // Resolve the tracked askUser release before re-evaluating any
                    // retake or subsequent user input.
                    if tracked { trackedUIOutcomes[requestId] = .resolved(ok: true, error: nil) }
                    if !takeoverReleases.pending(tab) {
                        if retakeAfter { setTakeover(tab, true, notify: true) }
                    }
                } else {
                    if let state = lastState[tab] {
                        onState?(tab, state)
                    }
                    if tracked { trackedUIOutcomes[requestId] = .resolved(ok: true, error: nil) }
                }
                return
            }
            if request.active == false {
                // Release failure: remain taken over; never enable Agent input.
                updateTab(tab) { $0.takeover = true }
                lastState[tab]?.takeover = true
                if let state = lastState[tab] { onState?(tab, state) }
                pushEvent(BrowserFrames.takeover(tab: tab, active: true, ws: request.ws))
                pushTabs(); layout()
            } else if let previous = request.previousTakeover {
                updateTab(tab) { $0.takeover = previous }
                lastState[tab]?.takeover = previous
                if let state = lastState[tab] { onState?(tab, state) }
                pushEvent(BrowserFrames.takeover(tab: tab, active: previous, ws: request.ws))
                pushTabs(); layout()
            }
        }
        if tracked { trackedUIOutcomes[requestId] = .resolved(ok: ok, error: error) }
        if !ok, !tracked {
            showNativeError(error?.isEmpty == false ? error! : "浏览器标签状态更新失败，已保留原状态。")
        }
    }

    // MARK: Provisional / adoption

    private func openProvisional(url: URL, opener: String?, ws: String, user: Bool,
                                 configuration: WKWebViewConfiguration? = nil) -> BrowserAdoptRequest? {
        guard networkSetupError == nil else {
            reportNetworkSetupError()
            return nil
        }
        // The one place every new tab (page link, popup, Agent) starts. A caller
        // that can say why it refused does so first; this keeps a path that
        // forgets from ever loading the Mac's port.
        guard loopbackRefusalMessage(for: url) == nil else { return nil }
        let pid = "p\(provisionalSeq)"; provisionalSeq += 1
        let view = makeView(tabID: pid, configuration: configuration)
        view.openerTabID = opener
        view.openerOpenedAt = opener != nil ? DispatchTime.now().uptimeNanoseconds : 0
        provisional[pid] = view
        if configuration == nil {
            view.loaded = true
            view.load(URLRequest(url: url))
        } else {
            // WebKit already navigates the returned popup view with the
            // opener's configuration; do not start a second navigation.
            view.loaded = true
        }
        requestSeq += 1
        if let demo, opener == demo.tab {
            do { try demo.append(["action": "popup", "url": url.absoluteString, "observe": true], token: "native"); pushDemoProgress(demo) }
            catch { stopDemo(error: (error as? BrowserError)?.message ?? error.localizedDescription) }
        }
        return BrowserAdoptRequest(requestId: "a\(requestSeq)", provisional: pid, opener: opener,
                                   ws: ws, url: url.absoluteString, user: user)
    }

    func adopterForPopup(configuration: WKWebViewConfiguration, opener: String?, ws: String, url: URL) -> WKWebView? {
        // A popup is a user/script action too: say why it was refused instead of
        // returning nil silently (X2).
        if let refusal = loopbackRefusalMessage(for: url) {
            reportLoopbackRefusal(refusal, url: url)
            return nil
        }
        guard onAdopt != nil,
              let request = openProvisional(url: url, opener: opener, ws: ws, user: false, configuration: configuration) else {
            return nil
        }
        onAdopt?(request)
        return provisional[request.provisional]
    }

    func adopt(provisional pid: String, tab: BrowserTab, epoch: String) {
        guard !closed, epoch == self.epoch else {
            closedProvisionals.clear(pid)
            if let view = provisional.removeValue(forKey: pid) { drop(view) }
            return
        }
        guard let view = provisional.removeValue(forKey: pid) else {
            if closedProvisionals.consumeForAdopt(pid, closed: closed, epochMatches: epoch == self.epoch) {
                if let existing = views.removeValue(forKey: tab.id) {
                    drop(existing)
                    lastState[tab.id] = nil
                    stateSeq[tab.id] = nil
                }
                if catalog.tab(tab.id) == nil {
                    catalog.tabs.append(tab)
                    catalog.tabs.sort { $0.order < $1.order }
                }
                userClose(tab.id, reason: "web_close")
            }
            return
        }
        closedProvisionals.clear(pid)
        if let existing = views.removeValue(forKey: tab.id), existing !== view {
            drop(existing)
            lastState[tab.id] = nil
        }
        view.tabID = tab.id
        views[tab.id] = view
        panes.rekey(tab: pid, to: tab.id, ws: tab.ws)
        if catalog.tab(tab.id) == nil {
            catalog.tabs.append(tab)
            catalog.tabs.sort { $0.order < $1.order }
        }
        syncObservation(view)
        if view.crashPending {
            // The provisional WebContent crashed before adoption: reset the
            // crash recovery flag and allow loadInitial to load the page again.
            view.crashPending = false
            view.loaded = false
        }
        loadInitial(view, tab: tab)
        refresh(view, trigger: .resync)
        pushTabs()
        layout()
    }

    func rejectProvisional(_ pid: String, epoch: String, code: String, error: String) {
        closedProvisionals.clear(pid)
        guard let view = provisional.removeValue(forKey: pid) else { return }
        drop(view)
        // No local catalog entry is invented; the page will see the server
        // catalog unchanged. Surface the rejection instead of a silent blank tab.
        showNativeError(error.isEmpty ? "新标签没有被服务器接受（\(code)）。" : error)
    }

    func prepareAgentOpen(_ meta: BrowserTab) -> LoomBrowserView? {
        guard !closed, catalog.tab(meta.id) == nil, pendingOpens.begin(meta) else { return nil }
        if let url = BrowserURL.check(meta.url), loopbackRefusalMessage(for: url) != nil {
            _ = pendingOpens.abandon(meta.id)
            return nil
        }
        let view = makeView(tabID: meta.id)
        if let existing = views.removeValue(forKey: meta.id), existing !== view {
            drop(existing)
            lastState[meta.id] = nil
        }
        views[meta.id] = view
        syncObservation(view)
        if let url = BrowserURL.check(meta.url) {
            view.loaded = true
            view.load(URLRequest(url: url))
        }
        return view
    }

    func closeAgentTab(_ id: String) {
        _ = pendingOpens.abandon(id)
        if let view = views.removeValue(forKey: id) { drop(view) } else { forgetTabState(id) }
        lastState[id] = nil
        stateSeq[id] = nil
    }

    /// Close only a page whose Agent open has not been committed to the server
    /// catalog. A canonical tab with the same ID must never be removed here.
    func closeUncommitted(_ id: String) {
        guard catalog.tab(id) == nil, pendingOpens.abandon(id) != nil else { return }
        if let view = views.removeValue(forKey: id) { drop(view) } else { forgetTabState(id) }
        lastState[id] = nil
        stateSeq[id] = nil
        layout()
    }

    func state(for id: String) -> BrowserTabState? {
        if let state = lastState[id] { return state }
        guard let tab = catalog.tab(id) ?? pendingOpens.tabs[id] else { return nil }
        let view = views[id]
        let seq = (stateSeq[id] ?? 0) + 1
        stateSeq[id] = seq
        let state = BrowserTabState(url: String((view?.url?.absoluteString ?? tab.url).prefix(8192)),
                                    title: String((view?.title ?? tab.title).prefix(4096)),
                                    loading: view?.isLoading ?? tab.loading,
                                    canGoBack: view?.canGoBack ?? tab.canGoBack,
                                    canGoForward: view?.canGoForward ?? tab.canGoForward,
                                    takeover: tab.takeover, seq: seq)
        lastState[id] = state
        return state
    }

    // MARK: User close / takeover

    private func groupCloseResult(_ body: [String: Any], error: String? = nil) {
        var result = body
        result.removeValue(forKey: "closure")
        result["type"] = "groupCloseResult"
        result["ok"] = error == nil
        result["error"] = error
        pushEvent(result)
    }

    private func prepareGroupClose(_ body: [String: Any]) {
        guard groupClosures.prepare(body, catalog: catalog), let id = body["requestId"] as? String else {
            groupCloseResult(body, error: "浏览器关闭请求无效或重复")
            return
        }
        // Use the existing local handshake deadline. This bounds metadata
        // retention, never decides whether the HTTP deletion has committed.
        groupCloseTimeouts[id] = Task { @MainActor [weak self] in
            do { try await Task.sleep(for: .seconds(BrowserHostTimeouts.ready)) }
            catch { return } // cancellation is normal completion/reset cleanup
            guard let self, self.groupClosures.cancel(body) else { return }
            self.groupCloseTimeouts[id] = nil
            self.groupCloseResult(body, error: "浏览器关闭确认超时，请刷新核对关闭结果")
        }
        groupCloseResult(body)
    }

    private func cancelGroupClose(_ body: [String: Any]) {
        guard groupClosures.cancel(body), let id = body["requestId"] as? String else { return }
        groupCloseTimeouts.removeValue(forKey: id)?.cancel()
    }

    private func cancelGroupCloses() {
        for task in groupCloseTimeouts.values { task.cancel() }
        groupCloseTimeouts.removeAll()
        groupClosures.cancelAll()
    }

    /// Workspace HTTP already committed this deletion. Use the existing view
    /// release path even if the browser host socket is down; only its next
    /// catalog changes canonical metadata. The window routed the original host.
    private func confirmGroupClosed(_ body: [String: Any]) {
        guard groupClosures.hasSnapshot(body) else {
            groupCloseResult(body, error: "浏览器关闭请求已结束，请刷新核对关闭结果")
            return
        }
        let confirmed = groupClosures.confirm(body, catalog: catalog)
        if let id = body["requestId"] as? String { groupCloseTimeouts.removeValue(forKey: id)?.cancel() }
        guard let ids = confirmed else {
            groupCloseResult(body, error: "浏览器关闭确认失效，请刷新核对关闭结果")
            return
        }
        for id in ids {
            closeAgentTab(id)
            pendingClose.remove(id)
            closingInfo[id] = nil
            takeoverReleases.forget(id)
            takeoverIdle.forget(id)
            idleReported.remove(id)
        }
        pageFocus.keep(in: Set(catalog.tabs.map(\.id).filter { !groupClosures.contains($0) }))
        layout()
        groupCloseResult(body)
    }

    private func userClose(_ id: String, reason: String) {
        guard catalog.tab(id) != nil, !pendingClose.contains(id) else { return }
        guard hostConnected, hostReady, let onUserClose else {
            showNativeError("本地浏览器尚未就绪，关闭没有提交；页面和目录保持不变。")
            return
        }
        // Keep the tab/view in the canonical catalog until the server
        // acknowledges. The pane is hidden locally meanwhile.
        pendingClose.insert(id)
        if let t = catalog.tab(id) {
            closingInfo[id] = (t.ws, views[id]?.url?.absoluteString ?? t.url, views[id]?.title ?? t.title, reason == "user_close")
        }
        layout()
        onUserClose(id, reason)
    }

    /// Server ack for a user/web close. Success removes the local page after
    /// the server committed; failure restores it and reports the error.
    func closedAck(tab: String, ok: Bool, error: String?) {
        guard pendingClose.remove(tab) != nil else { return }
        let info = closingInfo.removeValue(forKey: tab)
        if ok, let info, info.user {
            closedTabs.add(ws: info.ws, url: info.url, title: info.title)
            pushClosedTabs(info.ws)
        }
        if ok {
            if let view = views.removeValue(forKey: tab) {
                drop(view)
            } else {
                forgetTabState(tab)
            }
            lastState[tab] = nil; stateSeq[tab] = nil
            takeoverReleases.forget(tab)
            takeoverIdle.forget(tab)
            idleReported.remove(tab)
            catalog.tabs.removeAll { $0.id == tab }
            for ws in catalog.active.filter({ $0.value == tab }).map(\.key) { catalog.active[ws] = nil }
            catalog.current = catalog.current.filter { $0.value != tab }
            pushTabs(); layout()
        } else {
            layout(); pushTabs()
            showNativeError(error?.isEmpty == false ? error! : "关闭标签失败，页面已保留。")
        }
    }

    private func showNativeError(_ text: String) {
        guard !closed, let window = page.window else { return }
        let alert = NSAlert()
        alert.messageText = "浏览器操作失败"
        alert.informativeText = text
        alert.addButton(withTitle: "好")
        let startPromptEpoch = nativePromptEpoch
        Task { @MainActor [weak self, weak window] in
            guard let self, let window, !self.closed, self.nativePromptEpoch == startPromptEpoch else { return }
            _ = await self.presentNativeAlert(alert, on: window)
        }
    }

    private func setTakeover(_ id: String, _ on: Bool, notify: Bool, automatic: Bool = false) {
        guard let tab = catalog.tab(id) else { return }
        // Input while a release waits for its ack (the tab is still taken here).
        if on, tab.takeover, takeoverReleases.input(id) { return }
        if on, takeoverReleases.input(id) { return }
        guard tab.takeover != on else { return }
        if on {
            releaseAgentDialogs { $0.tab == id }
            takeoverIdle.input(id, now: Self.uptimeSeconds())
            // Enabling takeover is fail-safe to send immediately: it only
            // blocks Agent writes more.
            updateTab(id) { $0.takeover = true }
            lastState[id]?.takeover = true
            if let state = lastState[id] { onState?(id, state) }
            pushEvent(BrowserFrames.takeover(tab: id, active: true, ws: tab.ws))
            pushTabs()
        }
        if notify {
            // For a release, keep the local takeover flag true until uiResult
            // success so a failed release cannot enable Agent writes.
            sendUI(action: "takeover", ws: tab.ws, tab: id, active: on,
                   previousTakeover: tab.takeover, automatic: automatic)
        }
    }

    /// `automatic`: the idle check, not the user's 交还 (BG1-11).
    private func releaseTakeover(_ id: String, automatic: Bool = false) {
        guard assistance.request(id) == nil else { return }
        if demo?.tab == id { demoReleaseAfterStop = id; stopDemo(); return }
        if demoStartingTab == id { cancelPendingDemoStart() }
        setTakeover(id, false, notify: true, automatic: automatic)
    }

    // MARK: Automatic hand-back (UD-04)

    /// Any input on a tab's own view is use of it, including D51's look-only
    /// keys, scrolling, pointer moves, drags and pinches. Input on Argo's page
    /// (the toolbar, a terminal) is the page's to report (`use`, UD04-1).
    private func noticeTakeoverUse(_ event: NSEvent, in window: NSWindow) {
        // Pointer moves are frequent; with no tab taken over there is nothing to time.
        guard takeoverTimer != nil else { return }
        if idleReported.isEmpty {
            switch event.type {
            case .mouseMoved, .leftMouseDragged:
                let now = Self.uptimeSeconds()
                guard now - lastPointerMoveUse >= 1.0 else { return }
                lastPointerMoveUse = now
            case .scrollWheel, .magnify:
                let now = Self.uptimeSeconds()
                guard now - lastScrollUse >= 0.5 else { return }
                lastScrollUse = now
            default:
                break
            }
        }
        let target = inputTargetTab(for: event, in: window)
        guard let target, target != pick?.tab else { return }
        noteTabUse(target)
    }

    private func noteTabUse(_ tab: String) {
        takeoverIdle.input(tab, now: Self.uptimeSeconds())
        // Used again: withdraw an idle report at once, not at the next check.
        if idleReported.remove(tab) != nil { onTakeoverIdle?(tab, false) }
    }

    /// The tab whose page has keyboard focus: its own view, or, while Argo's
    /// page holds the keyboard, the tab the page last reported the user in.
    private func focusedTab() -> String? {
        guard let window = page.window, let responder = window.firstResponder as? NSView else { return nil }
        if responder === page || responder.isDescendant(of: page) { return pageFocus.tab }
        return viewTab(responder)
    }

    private func viewTab(_ responder: NSView) -> String? {
        views.first { !$0.value.parked && !$0.value.isHidden && $0.value.previewSurface == nil && $0.value.window === page.window && responder.isDescendant(of: $0.value) }?.key
    }

    /// A help request and a demonstration recording are the user's until they
    /// end them; a release already sent waits for its acknowledgement.
    private func mayReleaseOnItsOwn(_ id: String) -> Bool {
        guard hostReady, catalog.tab(id)?.takeover == true, assistance.request(id) == nil, demo?.tab != id, demoStartingTab != id else { return false }
        return !takeoverReleases.pending(id)
    }

    private func armTakeoverTimer() {
        let needed = !closed && catalog.tabs.contains { $0.takeover }
        if !needed {
            takeoverTimer?.invalidate(); takeoverTimer = nil
            if let pointerMonitor { NSEvent.removeMonitor(pointerMonitor) }
            pointerMonitor = nil
            lastPointerMoveUse = 0
            lastScrollUse = 0
            return
        }
        if pointerMonitor == nil {
            pointerMonitor = NSEvent.addLocalMonitorForEvents(matching: [.scrollWheel, .mouseMoved, .leftMouseDragged, .magnify]) { [weak self] event in
                self?.noticeUserInput(event)
                return event
            }
        }
        guard takeoverTimer == nil else { return }
        let timer = Timer(timeInterval: 15, repeats: true) { [weak self] _ in
            MainActor.assumeIsolated { self?.releaseIdleTakeovers() }
        }
        timer.tolerance = 5
        RunLoop.main.add(timer, forMode: .common)
        takeoverTimer = timer
    }

    /// Hands back the tabs the user left (or an Agent waits for), and tells
    /// the server which ones an Agent may have the moment it asks.
    private func releaseIdleTakeovers() {
        let now = Self.uptimeSeconds()
        takeoverIdle.focus(focusedTab(), now: now)
        for tab in catalog.tabs where tab.takeover {
            takeoverIdle.observe(tab.id, now: now)
            let may = mayReleaseOnItsOwn(tab.id)
            if may, takeoverIdle.shouldRelease(tab.id, now: now, agentWaiting: tab.agentWaiting == true) {
                releaseTakeover(tab.id, automatic: true)
                continue
            }
            let idle = may && takeoverIdle.shouldRelease(tab.id, now: now, agentWaiting: true)
            if idle != idleReported.contains(tab.id) {
                if idle { idleReported.insert(tab.id) } else { idleReported.remove(tab.id) }
                onTakeoverIdle?(tab.id, idle)
            }
        }
    }

    /// A short ring where the Agent clicks or types, so the user can see it.
    func flash(_ view: LoomBrowserView, at point: NSPoint) {
        guard !closed, !view.parked else { return }
        let size: CGFloat = 26
        let ring = NSView(frame: NSRect(x: point.x - size / 2, y: point.y - size / 2, width: size, height: size))
        ring.wantsLayer = true
        ring.layer?.cornerRadius = size / 2
        ring.layer?.borderWidth = 3
        ring.layer?.borderColor = NSColor.systemOrange.cgColor
        ring.layer?.backgroundColor = NSColor.systemOrange.withAlphaComponent(0.2).cgColor
        view.addSubview(ring)
        NSAnimationContext.runAnimationGroup({ ctx in
            ctx.duration = 0.7
            ring.animator().alphaValue = 0
        }, completionHandler: { ring.removeFromSuperview() })
    }

    /// B-04: the Agent's target element, outlined like the click ring (same
    /// color and fade, inside the pane). A cue that arrives while the last
    /// outline of this tab still fades moves it instead of adding another.
    func outline(_ view: LoomBrowserView, rect: NSRect) {
        guard !closed, !view.parked else { return }
        let tab = view.tabID
        let box: NSView
        if let shown = cueBoxes[tab], shown.superview === view {
            box = shown
            box.layer?.removeAllAnimations()
        } else {
            cueBoxes[tab]?.removeFromSuperview()
            box = NSView(frame: rect)
            box.wantsLayer = true
            box.layer?.cornerRadius = 4
            box.layer?.borderWidth = 3
            box.layer?.borderColor = NSColor.systemOrange.cgColor
            box.layer?.backgroundColor = NSColor.systemOrange.withAlphaComponent(0.12).cgColor
            view.addSubview(box)
            cueBoxes[tab] = box
        }
        box.frame = rect
        box.alphaValue = 1
        let generation = cueGenerations.next(tab)
        NSAnimationContext.runAnimationGroup({ ctx in
            ctx.duration = BrowserActionCue.duration
            box.animator().alphaValue = 0
        }, completionHandler: { [weak self] in
            guard let self, self.cueGenerations.isCurrent(tab, generation) else { return }
            box.removeFromSuperview()
            if self.cueBoxes[tab] === box { self.cueBoxes[tab] = nil }
            self.cueGenerations.forget(tab)
        })
    }

    /// B-04: tells the panes showing this tab what the Agent is doing to it.
    func announceAction(_ view: LoomBrowserView, op: String, target: String) {
        guard let t = catalog.tab(view.tabID) else { return }
        pushEvent(BrowserActionCue.event(ws: t.ws, tab: view.tabID, op: op, target: target))
    }

    func commandFocus(for responder: NSResponder?) -> [String: String]? {
        guard let responder = responder as? NSView,
              let view = views.values.first(where: { responder.isDescendant(of: $0) }) else { return nil }
        return focusEvent(view)
    }

    private func focusEvent(_ view: LoomBrowserView) -> [String: String] {
        let pane = panes.panes.filter { $0.value.visible && $0.value.tab == view.tabID && $0.value.ws == visibleWorkspace }
            .max { $0.value.order < $1.value.order }?.key ?? ""
        return ["type": "focus", "hostID": hostID.uuidString.lowercased(), "pane": pane, "tab": view.tabID, "ws": visibleWorkspace]
    }

    private func inputTargetTab(for event: NSEvent, in window: NSWindow) -> String? {
        if event.type == .keyDown {
            return (window.firstResponder as? NSView).flatMap(viewTab)
        }
        guard let contentView = window.contentView else { return nil }
        let point = contentView.superview?.convert(event.locationInWindow, from: nil) ?? event.locationInWindow
        guard let hit = contentView.hitTest(point) else { return nil }
        return views.first {
            let view = $0.value
            return view.window === window && BrowserTakeover.pointerTargetsView(
                parked: view.parked,
                hidden: view.isHidden,
                hasOverlayHoles: !view.overlayHoles.isEmpty,
                inPreview: view.previewSurface != nil,
                hitInView: hit.isDescendant(of: view))
        }?.key
    }

    private func noticeUserInput(_ event: NSEvent) {
        guard !views.isEmpty || takeoverTimer != nil else { return }
        guard let window = event.window, window === page.window else { return }
        noticeTakeoverUse(event, in: window)
        // Scrolling, pointing and pinching read the page; they never take it over.
        switch event.type {
        case .scrollWheel, .mouseMoved, .leftMouseDragged, .magnify:
            return
        default:
            break
        }
        // D51: find, zoom and copy only look at the page. They must not take
        // it over from the Agent (a bare modifier is not page input either).
        if event.type == .keyDown,
           !BrowserTakeover.keyDownTakesOver(
               command: event.modifierFlags.contains(.command),
               shift: event.modifierFlags.contains(.shift),
               option: event.modifierFlags.contains(.option),
               control: event.modifierFlags.contains(.control),
               characters: event.charactersIgnoringModifiers ?? "") {
            return
        }
        // Picking an element is not using the page: the overlay takes the input.
        guard let id = inputTargetTab(for: event, in: window), id != pick?.tab, let view = views[id] else { return }
        // What this click or key opens (a confirm, a chooser, a
        // download) is the user's, whoever acted before (BG5-01).
        actors.userUsed(id, now: DispatchTime.now().uptimeNanoseconds)
        if event.type != .keyDown { pushEvent(focusEvent(view)) }
        if let tab = catalog.tab(id), tab.isAgent { setTakeover(id, true, notify: true) }
    }

    // MARK: WKNavigationDelegate

    func webView(_ webView: WKWebView, decidePolicyFor action: WKNavigationAction) async -> WKNavigationActionPolicy {
        if networkSetupError != nil, action.targetFrame?.isMainFrame ?? true {
            reportNetworkSetupError()
            return .cancel
        }
        guard let url = action.request.url, let scheme = url.scheme?.lowercased() else { return .cancel }
        // Final boundary: redirects, in-page navigation and any path that did
        // not go through openProvisional must not reach this Mac's loopback in
        // a dev machine's direct-egress browser (R2).
        if let refusal = loopbackRefusalMessage(for: url) {
            reportLoopbackRefusal(refusal, url: url)
            return .cancel
        }
        if ["http", "https"].contains(scheme), action.navigationType == .linkActivated,
           action.targetFrame?.isMainFrame ?? true, action.modifierFlags.contains(.command),
           onAdopt != nil, let view = webView as? LoomBrowserView,
           let tab = catalog.tab(view.tabID),
           let request = openProvisional(url: url, opener: view.tabID, ws: tab.ws, user: true) {
            onAdopt?(request)
            return .cancel
        }
        if ["http", "https", "about", "blob", "data"].contains(scheme) {
            if let view = webView as? LoomBrowserView {
                // Only the main frame can put the pane behind a load-error
                // overlay; subframe failures are not this tab's failure.
                if action.targetFrame?.isMainFrame == true { view.mainFrameIntent = url; view.mainFrameStatus = nil }
                if action.navigationType == .reload, action.targetFrame?.isMainFrame ?? true {
                    view.reloading = true
                } else if action.navigationType == .linkActivated {
                    // A user link is a real visit even if the tab was restored.
                    view.restoredLoad = false
                }
            }
            return .allow
        }
        handleExternalAppScheme(url: url, in: webView, sourceFrameURL: action.sourceFrame.request.url)
        return .cancel
    }

    /// Hand off a custom URL scheme (`feishu://`, `lark://`, `zoommtg://`, ...)
    /// to macOS after confirming the page is user-visible, user-initiated, and
    /// handled by an installed local Mac app. Runs outside WebKit's navigation
    /// policy continuation so showing the confirmation sheet never stalls loads.
    private func handleExternalAppScheme(url: URL, in webView: WKWebView, sourceFrameURL: URL?) {
        guard !closed, BrowserExternalAppPolicy.canOpenExternalScheme(url),
              let view = webView as? LoomBrowserView else { return }
        let now = DispatchTime.now().uptimeNanoseconds
        if view.openerTabID != nil,
           !BrowserExternalAppPolicy.isOpenerFresh(openedAt: view.openerOpenedAt, now: now)
            || actors.agentActed(view.tabID, since: view.openerOpenedAt) {
            view.openerTabID = nil
            view.openerOpenedAt = 0
        }
        let activeView: LoomBrowserView
        if !view.parked && view.window != nil {
            activeView = view
        } else if (provisional[view.tabID] === view || views[view.tabID] === view),
                  let openerID = view.openerTabID,
                  let openerView = views[openerID],
                  !openerView.parked && openerView.window != nil {
            activeView = openerView
        } else {
            return
        }
        let actorTabID = activeView.tabID
        let isAgentTab = catalog.tab(actorTabID)?.isAgent ?? false
        let openerUserInitiated = BrowserExternalAppPolicy.isOpenerUserInitiated(
            openerTabID: view.openerTabID,
            openerOpenedAt: view.openerOpenedAt,
            viewTabID: view.tabID,
            actors: actors,
            now: now
        )
        guard openerUserInitiated || BrowserExternalAppPolicy.isUserInitiated(agentTab: isAgentTab, actors: actors,
                                                                              tab: actorTabID, now: now) else { return }
        guard let appURL = NSWorkspace.shared.urlForApplication(toOpen: url),
              appURL.standardizedFileURL != Bundle.main.bundleURL.standardizedFileURL else { return }
        let urlString = url.absoluteString
        guard externalAppDeduper.begin(tab: actorTabID, url: urlString, now: now) else { return }
        let scheme = url.scheme?.lowercased() ?? ""
        let originHost = BrowserExternalAppPolicy.originHost(pageURL: activeView.url ?? view.url,
                                                             sourceFrameURL: sourceFrameURL)
        if externalApps.isAllowed(originHost: originHost, scheme: scheme) {
            NSWorkspace.shared.open(url)
            externalAppDeduper.end(tab: actorTabID, url: urlString, now: DispatchTime.now().uptimeNanoseconds)
            return
        }
        guard let window = activeView.window ?? page.window else {
            externalAppDeduper.end(tab: actorTabID, url: urlString, now: DispatchTime.now().uptimeNanoseconds)
            return
        }
        let appName = FileManager.default.displayName(atPath: appURL.path)
        let startPromptEpoch = nativePromptEpoch
        let startViewEpoch = activeView.promptEpoch
        Task { @MainActor [weak self, weak activeView, weak window] in
            guard let self else { return }
            defer {
                self.externalAppDeduper.end(tab: actorTabID, url: urlString,
                                            now: DispatchTime.now().uptimeNanoseconds)
            }
            guard !self.closed, let window, let activeView,
                  self.nativePromptEpoch == startPromptEpoch,
                  activeView.promptEpoch == startViewEpoch,
                  self.views[activeView.tabID] === activeView || self.provisional[activeView.tabID] === activeView else { return }
            activeView.modals += 1
            defer { activeView.modals -= 1 }
            let alert = NSAlert()
            alert.messageText = "允许打开「\(appName)」吗？"
            let hostLabel = originHost ?? "当前页面"
            alert.informativeText = "\(hostLabel) 请求打开 Mac 上的「\(appName)」（\(scheme)://…）。"
            alert.addButton(withTitle: "打开「\(appName)」")
            alert.addButton(withTitle: "取消")
            if let originHost {
                alert.showsSuppressionButton = true
                alert.suppressionButton?.title = "总是允许 \(originHost) 打开「\(appName)」"
            }
            let response = await self.presentNativeAlert(alert, on: window, tag: activeView.promptTag)
            guard !self.closed, response == .alertFirstButtonReturn,
                  self.nativePromptEpoch == startPromptEpoch,
                  activeView.promptEpoch == startViewEpoch,
                  self.views[activeView.tabID] === activeView || self.provisional[activeView.tabID] === activeView else { return }
            if let originHost, alert.suppressionButton?.state == .on {
                self.externalApps.allow(originHost: originHost, scheme: scheme)
            }
            NSWorkspace.shared.open(url)
        }
    }

    func webView(_ webView: WKWebView, didCommit navigation: WKNavigation!) {
        guard let view = webView as? LoomBrowserView else { return }
        clearLoadError(view)
        // BG51-01: a new document (the Agent's own goto/reload after a crash)
        // replaces the crashed one; showing the tab must not reload it again.
        view.crashPending = false
        // Dismiss any Agent dialog left over from the replaced document.
        if let d = dialogs.take(view.tabID) { resume(d, .answered(.dismiss)) }
        // BG62-01: the document that opened a 「从远程选择…」 is gone.
        for (id, waiting) in remoteChoosers where waiting.tab == view.tabID { finishRemoteChooser(id, nil) }
        view.promptEpoch &+= 1
        sheetPrompts.abort(tag: view.promptTag)
        view.commits += 1
        // FT119-01: the toolbar counts the new document's problems.
        observeBuffers[view.tabID]?.pageStarted()
        pushProblems(view.tabID)
        // A find result belongs to the document that produced it.
        view.findSeq += 1
        view.findTask?.cancel()
        view.findTask = nil
        // A new document (even the same URL after ⌘R) invalidates the find
        // bar's old verdict; the page keeps the query but clears the result.
        if let tab = catalog.tab(view.tabID) {
            pushEvent(BrowserFrames.findReset(tab: view.tabID, ws: tab.ws))
        }
        // A navigation cancels the previous document's one-shot post-load checks (F-M1).
        view.fitCoordinator.cancelled()
        // A new document starts at its site's level and without the previous page's
        // pinch (A package's restoreActualSize): magnification is the user's, pageZoom
        // is the fit's.
        if abs(view.magnification - 1) > 0.001 { view.magnification = 1 }
        applyZoom(view, view.tabZoom.navigated(host: zoomHost(view), prefs: zoomSettings.prefs))
        // A slow page is wide before it is done: measure once its first layout has settled
        // rather than leaving it cut off until didFinish. didFinish still measures again.
        scheduleFit(view, delays: [BrowserFitSchedule.settle])
        if pick?.tab == view.tabID { stopPick() }
    }

    func webView(_ webView: WKWebView, didFinish navigation: WKNavigation!) {
        guard let view = webView as? LoomBrowserView else { return }
        if view.openerTabID != nil,
           let scheme = view.url?.scheme?.lowercased(),
           scheme == "http" || scheme == "https" {
            view.openerTabID = nil
            view.openerOpenedAt = 0
        }
        // The load is done: an overflow that didCommit's early measurement judged viewport-bound
        // may have been a loading skeleton. Try once more, then keep the result. A trial still
        // in flight is measured after the layout settles, not against the pre-finish layout.
        let trialInFlight = view.tabZoom.finishedLoading()
        // Only a new main-frame document is a visit: ⌘R/form re-posts and the
        // first load of a server-restored tab are not (F11).
        let counts = BrowserVisitPolicy().counts(reload: view.reloading, restored: view.restoredLoad)
        view.restoredLoad = false
        view.reloading = false
        if counts { recordVisit(view) }
        // The load owes two one-shot checks for an SPA that renders its real width late.
        // They live on the view (absolute from now), so a URL change or another measurement
        // request that restarts the loop below does not drop them (F-M1).
        view.fitCoordinator.loaded(now: ProcessInfo.processInfo.systemUptime)
        scheduleFit(view, delays: BrowserFitSchedule.afterFinish(trialInFlight: trialInFlight))
        // FT65-02: a woken page goes back to where the user left it, then its cover goes.
        if let woken = view.wakeRecord, view.url?.absoluteString == woken.url, woken.scrollX > 0 || woken.scrollY > 0 {
            view.evaluateJavaScript(BrowserSleep.restoreScript(woken), completionHandler: nil)
        }
        removeSleepCover(view)
    }

    func webView(_ webView: WKWebView, didFailProvisionalNavigation navigation: WKNavigation!, withError error: Error) {
        // A failed reload/restore must not make the next successful load look
        // like a reload/restore and skip a real visit.
        navigationFailed(webView, error)
    }

    func webView(_ webView: WKWebView, didFail navigation: WKNavigation!, withError error: Error) {
        navigationFailed(webView, error)
    }

    /// A new document committed: the page area is the live page again. The pane
    /// removes its load-error overlay only when the shell says so (OR-016).
    private func clearLoadError(_ view: LoomBrowserView) {
        guard view.lastError != nil else { return }
        view.lastError = nil
        guard let tab = catalog.tab(view.tabID) else { return }
        pushEvent(BrowserFrames.loadError(tab: view.tabID, ws: tab.ws,
                                          url: view.url?.absoluteString ?? "", message: nil))
    }

    /// Records the failure for the pane and the Agent. A cancellation or a
    /// download-driven policy change is not a failure; a subframe failure is
    /// not this tab's failure (`mainFrameIntent` names what the tab asked for).
    private func navigationFailed(_ webView: WKWebView, _ error: Error) {
        guard let view = webView as? LoomBrowserView else { return }
        removeSleepCover(view)
        view.reloading = false
        view.restoredLoad = false
        let ns = error as NSError
        let failing = Self.failingURL(ns)
        if let intent = view.mainFrameIntent, let failing,
           failing != intent, let current = view.url, failing != current {
            return
        }
        let url = failing ?? view.mainFrameIntent ?? view.url
        guard let message = BrowserLoadError.message(domain: ns.domain, code: ns.code, url: url) else { return }
        view.lastError = message
        // A pending Agent `open` has no pane yet and the server rolls it back;
        // the page never learns its provisional id. Committed tabs get the hint.
        guard let tab = catalog.tab(view.tabID) else { return }
        pushEvent(BrowserFrames.loadError(tab: view.tabID, ws: tab.ws,
                                          url: url?.absoluteString ?? "", message: message))
    }

    private static func failingURL(_ error: NSError) -> URL? {
        if let url = error.userInfo[NSURLErrorFailingURLErrorKey] as? URL { return url }
        if let text = error.userInfo[NSURLErrorFailingURLStringErrorKey] as? String {
            return URL(string: text)
        }
        return nil
    }

    /// Every tab's page scale, zoom mode and size for 性能诊断.
    func viewMetrics() -> [BrowserViewMetrics] {
        views.sorted { $0.key < $1.key }.map { id, view in
            BrowserViewMetrics(tab: id, scale: BrowserViewScale(pageZoom: Double(view.pageZoom), magnification: Double(view.magnification)),
                               size: view.frame.size, shown: !view.parked,
                               mode: view.tabZoom.mode, fitMinWidth: view.tabZoom.fitMinWidth)
        }
    }

    // MARK: Page zoom (U148, D42)

    /// A pane beside an Agent terminal is about 800 px wide and a desktop page
    /// needs 1200: the page is shown at the largest of Chrome's levels (90/80/75/67%,
    /// never past 100%) at which it fits, and scrolls past 67%. The user's ⌘= ⌘- ⌘0
    /// and the toolbar's pill take a site over (BrowserTabZoom decides; this measures,
    /// applies and persists). Only the user's own commands write a level to the
    /// preferences; the Agent's commands never do, and hold the fit still.
    private static let fitDebounce = BrowserFitSchedule.debounce
    private static let fitSettle = BrowserFitSchedule.settle
    private static let maxFitSteps = 6

    private func zoomHost(_ view: LoomBrowserView) -> String? { BrowserZoomPrefs.host(of: view.url) }

    private func applyZoom(_ view: LoomBrowserView, _ level: Double) {
        if abs(Double(view.pageZoom) - level) > 0.001 { view.pageZoom = CGFloat(level) }
        pushZoom(view)
    }

    /// The toolbar's pill follows the tab; a tab at 100% and adaptive has none.
    private func pushZoom(_ view: LoomBrowserView) {
        guard let tab = catalog.tab(view.tabID) else { return }
        let zoom = view.tabZoom
        let show = !BrowserZoomLevels.isActual(zoom.level) || zoom.mode == .manual
        guard show || view.zoomShown else { return }
        view.zoomShown = show
        pushEvent(BrowserFrames.zoom(tab: tab.id, ws: tab.ws, level: zoom.level, mode: zoom.mode))
    }

    /// Measures the page after each of `delays` (seconds), again after every change of
    /// level, and at the one-shot post-load checks the view still owes. Every decision is
    /// `BrowserFitLoop`'s; this only sleeps and measures. A newer request replaces this
    /// loop; the coordinator keeps the owed late checks across the restart (only
    /// navigation, closing or a manual zoom cancel them — F-M1/F-N2).
    private func scheduleFit(_ view: LoomBrowserView, delays: [Double]) {
        view.fitTask?.cancel()
        view.fitTask = nil
        guard !closed, let start = view.fitCoordinator.restart(delays: delays, mode: view.tabZoom.mode) else { return }
        view.fitTask = Task { @MainActor [weak self, weak view] in
            var loop = start
            while true {
                guard !Task.isCancelled, let self, let view, !self.closed, view.tabZoom.mode == .adaptive else { return }
                switch loop.next(now: ProcessInfo.processInfo.systemUptime) {
                case .done:
                    return
                case .sleep(let seconds):
                    if seconds > 0 { try? await Task.sleep(for: .seconds(seconds)) }
                case .measure:
                    let changed = await self.fitOnce(view)
                    guard !Task.isCancelled else { return }
                    loop.measured(changed: changed)
                    view.fitCoordinator.adopt(loop)
                }
            }
        }
    }

    /// One measurement; true when it moved the tab to another level.
    private func fitOnce(_ view: LoomBrowserView) async -> Bool {
        guard !view.parked, view.window != nil, view.bounds.width > 1 else {
            view.fitWidth = 0 // not shown: fitted when it is
            return false
        }
        // The user is pinching: the page is theirs until the magnification is 1 again.
        guard abs(Double(view.magnification) - 1) < 0.001 else { return false }
        let commits = view.commits, level = view.tabZoom.level
        guard let measure = await measurePage(view) else { return false }
        // The tab navigated, or the user zoomed, while the script ran.
        guard !closed, view.commits == commits, view.tabZoom.level == level, view.tabZoom.mode == .adaptive,
              let next = view.tabZoom.measured(measure, magnification: Double(view.magnification)) else { return false }
        applyZoom(view, next)
        return true
    }

    /// The page's width at the zoom it is at, in CSS pixels: what its content needs
    /// (`scrollWidth`) and what the viewport shows. A page that cannot run a script
    /// (a PDF, an error page) has no width to fit, so there is no measure.
    private func measurePage(_ view: LoomBrowserView) async -> BrowserFitMeasure? {
        let paneWidth = Double(view.bounds.width)
        guard let values = try? await view.callAsyncJavaScript(BrowserFitMeasure.script, arguments: [:], in: nil, contentWorld: Self.agentWorld, timeout: 2.5) as? [NSNumber],
              values.count == 3 else { return nil }
        return BrowserFitMeasure(contentWidth: values[0].doubleValue, viewportWidth: values[1].doubleValue,
                                 clipsHorizontally: values[2].boolValue,
                                 paneWidth: paneWidth > 1 ? paneWidth : nil)
    }

    /// The user's command (⌘= ⌘- ⌘0, or the pill's menu) for one tab. The site's level
    /// is stored, and the site's other tabs follow it. A tab an Agent holds defers the
    /// command to the end of the command; a held tab ignores a sibling's change.
    private func userZoom(_ tab: String, _ command: Any?) {
        guard let action = BrowserTabZoom.Action(command: command) else { return }
        userZoom(tab, action)
    }

    private func userZoom(_ tab: String, _ action: BrowserTabZoom.Action) {
        guard let view = views[tab] else { return }
        let host = zoomHost(view)
        var prefs = zoomSettings.prefs
        // nil: the tab is held, and the model remembered the command for release().
        guard let level = view.tabZoom.user(action, host: host, prefs: &prefs) else { return }
        applyZoom(view, level)
        zoomSettings.prefs = prefs
        scheduleFit(view, delays: [Self.fitSettle])
        guard let host else { return }
        for other in views.values where other !== view && zoomHost(other) == host {
            guard let level = other.tabZoom.hostChanged(host: host, prefs: prefs) else { continue }
            applyZoom(other, level)
            scheduleFit(other, delays: [Self.fitSettle])
        }
    }

    /// An Agent command is working on this tab: adaptive zoom waits, so its
    /// coordinates, screenshot slices and element positions stay at one zoom.
    func holdZoom(_ tab: String) -> LoomBrowserView? {
        guard let view = views[tab] else { return nil }
        view.tabZoom.hold()
        return view
    }

    /// An Agent command that may render (snapshot, screenshot, trusted input)
    /// keeps this page visible to WebKit even while it is parked (M1). The view
    /// is still below Argo's page, so this is not a visible change.
    func holdRender(_ view: LoomBrowserView) {
        view.reveal.begin()
        if view.isHidden { view.isHidden = false }
    }

    /// Agent control additionally opts this web view out of inactive/occluded
    /// scheduling. This is WebKit's public macOS 14 API, refcounted per shared
    /// `WKPreferences` (popup tabs share their opener's preferences) and per
    /// view so dropping a view restores the policy cleanly.
    func holdAgentRender(_ view: LoomBrowserView) {
        let preferences = view.configuration.preferences
        let key = ObjectIdentifier(preferences)
        let entry = schedulingHolds[key] ?? {
            let created = SharedSchedulingHold()
            schedulingHolds[key] = created
            return created
        }()
        if entry.holds == 0 {
            entry.agentSchedulingPrevious = preferences.inactiveSchedulingPolicy
            preferences.inactiveSchedulingPolicy = .none
        }
        entry.holds += 1
        view.agentSchedulingHolds += 1
        holdRender(view)
    }

    func releaseAgentRender(_ view: LoomBrowserView) {
        releaseRender(view)
        guard view.agentSchedulingHolds > 0 else { return }
        view.agentSchedulingHolds -= 1
        let preferences = view.configuration.preferences
        let key = ObjectIdentifier(preferences)
        guard let entry = schedulingHolds[key], entry.holds > 0 else { return }
        entry.holds -= 1
        if entry.holds == 0 {
            if let previous = entry.agentSchedulingPrevious {
                preferences.inactiveSchedulingPolicy = previous
            }
            schedulingHolds[key] = nil
        }
    }

    func releaseRender(_ view: LoomBrowserView) {
        view.reveal.end()
        if view.parked, !view.reveal.active, !view.isHidden { view.isHidden = true }
    }

    func releaseZoom(_ view: LoomBrowserView?) {
        guard let view else { return }
        let released = view.tabZoom.release()
        // F-N4: a sibling changed the site's level during the hold. Follow it first,
        // so the deferred commands step from the site's level, not the stale one.
        var fitted = false
        if released.catchUp, let level = view.tabZoom.hostChanged(host: zoomHost(view), prefs: zoomSettings.prefs) {
            applyZoom(view, level)
            if released.deferred.isEmpty { scheduleFit(view, delays: [Self.fitSettle]) }
            fitted = true
        }
        if !released.deferred.isEmpty {
            // The user's commands take effect in the order pressed (F-M5). A deferred
            // ⌘0 schedules its own measurement after `settle`; an immediate one here
            // would replace it before the page has relaid out.
            for action in released.deferred { userZoom(view.tabID, action) }
        } else if released.remeasure, !fitted {
            scheduleFit(view, delays: [0])
        }
    }

    func webView(_ webView: WKWebView, decidePolicyFor response: WKNavigationResponse) async -> WKNavigationResponsePolicy {
        // The Agent's navigation reply names the main document's HTTP status.
        if response.isForMainFrame, let view = webView as? LoomBrowserView {
            view.mainFrameStatus = (response.response as? HTTPURLResponse)?.statusCode
        }
        if response.canShowMIMEType { return .allow }
        return .download
    }

    func webView(_ webView: WKWebView, navigationAction: WKNavigationAction, didBecome download: WKDownload) {
        attachDownload(download, webView)
    }
    func webView(_ webView: WKWebView, navigationResponse: WKNavigationResponse, didBecome download: WKDownload) {
        attachDownload(download, webView)
    }

    /// A download in a tab the Agent controls (the dialog routing rule, at
    /// this moment) goes to the Agent's dev machine; any other keeps the
    /// user's save panel (api.md v1.42).
    private func attachDownload(_ download: WKDownload, _ webView: WKWebView) {
        let view = webView as? LoomBrowserView
        let agent = view.flatMap { routeToAgent($0) ? catalog.tab($0.tabID)?.ws : nil }
        downloads?.attach(download, tab: view?.tabID ?? "", agent: agent, origin: view?.url)
    }

    func webViewWebContentProcessDidTerminate(_ webView: WKWebView) {
        guard let view = webView as? LoomBrowserView else { return }
        if let d = dialogs.take(view.tabID) { resume(d, .answered(.dismiss)) }
        for (id, waiting) in remoteChoosers where waiting.tab == view.tabID { finishRemoteChooser(id, nil) }
        view.promptEpoch &+= 1
        sheetPrompts.abort(tag: view.promptTag)
        // A provisional view is not in `views` yet: remember its WebContent
        // crashed so adoption reloads it instead of leaving a white page.
        if provisional[view.tabID] === view {
            view.crashPending = true
            return
        }
        guard !memoryEvicted.contains(view.tabID), views[view.tabID] === view else { return }
        let agentUsing = catalog.tab(view.tabID).map { $0.isAgent || actors.agentRecent($0.id, now: DispatchTime.now().uptimeNanoseconds) } ?? false
        switch BrowserCrashAction.after(crash: view.crashes.shouldReload(), visible: !view.parked && view.window != nil, agentUsing: agentUsing) {
        case .reloadNow:
            // BG73-01: the Agent hears only of reloads under its use; one the
            // user watched is old news by the time the Agent comes back.
            reloadAfterCrash(view, tellAgent: agentUsing)
        case .reloadWhenShown:
            view.crashPending = true
        case .stop:
            showNativeError("网页进程在 60 秒内崩溃了 3 次以上，已停止自动重新加载。")
        }
    }

    /// B-11: reload a crashed page and tell the panes showing it.
    private func reloadAfterCrash(_ view: LoomBrowserView, tellAgent: Bool) {
        view.crashPending = false
        if tellAgent { crashNotes.note(view.tabID) }
        view.reload()
        guard let tab = catalog.tab(view.tabID) else { return }
        pushEvent(["type": "crashed", "ws": tab.ws, "tab": view.tabID, "message": BrowserCrashAction.notice])
    }

    // MARK: WKUIDelegate

    func webView(_ webView: WKWebView, createWebViewWith configuration: WKWebViewConfiguration,
                 for action: WKNavigationAction, windowFeatures: WKWindowFeatures) -> WKWebView? {
        guard let opener = webView as? LoomBrowserView, let tab = catalog.tab(opener.tabID) else { return nil }
        switch BrowserPopupRateGate.classify(action.request.url) {
        case .adopt(let popupURL):
            let automatic = action.navigationType == .other
            guard popupRateGate.allow(tab: opener.tabID, automatic: automatic, now: Self.uptimeSeconds()) else {
                return nil
            }
            return adopterForPopup(configuration: configuration, opener: opener.tabID, ws: tab.ws, url: popupURL)
        case .external(let externalURL):
            handleExternalAppScheme(url: externalURL, in: opener, sourceFrameURL: action.sourceFrame.request.url)
            return nil
        case .reject:
            return nil
        }
    }

    func webViewDidClose(_ webView: WKWebView) {
        guard let view = webView as? LoomBrowserView else { return }
        if let pending = provisional.removeValue(forKey: view.tabID) {
            if !closed { closedProvisionals.markClosed(view.tabID) }
            drop(pending)
        } else {
            userClose(view.tabID, reason: "web_close")
        }
    }

    func webView(_ webView: WKWebView, runJavaScriptAlertPanelWithMessage message: String,
                 initiatedByFrame frame: WKFrameInfo) async {
        // FT65-02: a page waiting on its dialog or chooser does not sleep.
        let modal = webView as? LoomBrowserView
        modal?.modals += 1
        defer { modal?.modals -= 1 }
        let notice = beginDialog(webView, kind: "alert", message: message, defaultPrompt: nil)
        if case .answered? = await agentDialog(webView, kind: "alert", message: message, defaultPrompt: nil, frame: frame) {
            finishDialog(notice, webView: webView, accepted: true)
            return
        }
        _ = await nativeDialog(webView, message: message, kind: .alert, frame: frame, notice: notice)
    }
    func webView(_ webView: WKWebView, runJavaScriptConfirmPanelWithMessage message: String,
                 initiatedByFrame frame: WKFrameInfo) async -> Bool {
        // FT65-02: a page waiting on its dialog or chooser does not sleep.
        let modal = webView as? LoomBrowserView
        modal?.modals += 1
        defer { modal?.modals -= 1 }
        let notice = beginDialog(webView, kind: "confirm", message: message, defaultPrompt: nil)
        if case .answered(let answer)? = await agentDialog(webView, kind: "confirm", message: message, defaultPrompt: nil, frame: frame) {
            finishDialog(notice, webView: webView, accepted: answer != .dismiss)
            return answer != .dismiss
        }
        return await nativeDialog(webView, message: message, kind: .confirm, frame: frame, notice: notice) == .alertFirstButtonReturn
    }
    func webView(_ webView: WKWebView, runJavaScriptTextInputPanelWithPrompt prompt: String,
                 defaultText: String?, initiatedByFrame frame: WKFrameInfo) async -> String? {
        // FT65-02: a page waiting on its dialog or chooser does not sleep.
        let modal = webView as? LoomBrowserView
        modal?.modals += 1
        defer { modal?.modals -= 1 }
        let id = beginDialog(webView, kind: "prompt", message: prompt, defaultPrompt: defaultText)
        if case .answered(let answer)? = await agentDialog(webView, kind: "prompt", message: prompt, defaultPrompt: defaultText, frame: frame) {
            finishDialog(id, webView: webView, accepted: answer != .dismiss)
            if case .accept(let text) = answer { return text ?? "" }
            return nil
        }
        guard !closed, let window = page.window else {
            finishDialog(id, webView: webView, accepted: false)
            return nil
        }
        if let view = webView as? LoomBrowserView,
           views[view.tabID] !== view, provisional[view.tabID] !== view {
            finishDialog(id, webView: webView, accepted: false)
            return nil
        }
        let alert = NSAlert()
        alert.messageText = dialogOriginTitle(frame: frame, webView: webView)
        alert.informativeText = prompt
        let field = NSTextField(frame: NSRect(x: 0, y: 0, width: 320, height: 24))
        field.stringValue = defaultText ?? ""
        alert.accessoryView = field
        alert.addButton(withTitle: "确定")
        alert.addButton(withTitle: "取消")
        let response = await presentNativeAlert(alert, on: window, tag: (webView as? LoomBrowserView)?.promptTag)
        let accepted = response == .alertFirstButtonReturn
        finishDialog(id, webView: webView, accepted: accepted)
        return accepted ? field.stringValue : nil
    }

    private func dialogOriginTitle(frame: WKFrameInfo, webView: WKWebView) -> String {
        BrowserDialogOrigin.title(
            host: frame.securityOrigin.host,
            port: frame.securityOrigin.port,
            scheme: frame.securityOrigin.protocol,
            isMainFrame: frame.isMainFrame,
            pageURL: webView.url
        )
    }

    private enum DialogKind { case alert, confirm }
    private func nativeDialog(_ webView: WKWebView, message: String, kind: DialogKind,
                              frame: WKFrameInfo, notice: String?) async -> NSApplication.ModalResponse {
        guard !closed, let window = page.window else {
            finishDialog(notice, webView: webView, accepted: false)
            return .cancel
        }
        if let view = webView as? LoomBrowserView,
           views[view.tabID] !== view, provisional[view.tabID] !== view {
            finishDialog(notice, webView: webView, accepted: false)
            return .cancel
        }
        let alert = NSAlert()
        alert.messageText = dialogOriginTitle(frame: frame, webView: webView)
        alert.informativeText = message
        alert.addButton(withTitle: kind == .alert ? "好" : "确定")
        if kind == .confirm { alert.addButton(withTitle: "取消") }
        let response = await presentNativeAlert(alert, on: window, tag: (webView as? LoomBrowserView)?.promptTag)
        finishDialog(notice, webView: webView, accepted: response == .alertFirstButtonReturn)
        return response
    }

    private func promptTags(_ tag: UUID? = nil) -> Set<UUID> {
        var tags: Set<UUID> = [hostID, controllerPromptTag]
        if let tag { tags.insert(tag) }
        return tags
    }

    private func presentNativeAlert(_ alert: NSAlert, on window: NSWindow, tag: UUID? = nil) async -> NSApplication.ModalResponse {
        await sheetPrompts.run(
            tags: promptTags(tag),
            cancelledResponse: .abort,
            present: { [weak self, weak window] handle in
                guard let self, !self.closed, let window else {
                    handle.finish(.abort)
                    return
                }
                alert.beginSheetModal(for: window) { response in
                    MainActor.assumeIsolated { handle.finish(response) }
                }
            },
            dismiss: { [weak window, weak alert] in
                guard let sheet = alert?.window else { return }
                if let parent = sheet.sheetParent ?? window {
                    parent.endSheet(sheet, returnCode: .abort)
                }
            }
        )
    }

    private func presentNativeOpenPanel(_ panel: NSOpenPanel, on window: NSWindow, tag: UUID? = nil) async -> NSApplication.ModalResponse {
        await sheetPrompts.run(
            tags: promptTags(tag),
            cancelledResponse: .abort,
            present: { [weak self, weak window] handle in
                guard let self, !self.closed, let window else {
                    handle.finish(.abort)
                    return
                }
                panel.beginSheetModal(for: window) { response in
                    MainActor.assumeIsolated { handle.finish(response) }
                }
            },
            dismiss: { [weak panel] in
                panel?.cancel(nil)
            }
        )
    }

    private func beginDialog(_ webView: WKWebView, kind: String, message: String,
                             defaultPrompt: String?) -> String? {
        guard !closed, let view = webView as? LoomBrowserView,
              catalog.tab(view.tabID) != nil else { return nil }
        dialogSeq += 1
        let id = "d\(dialogSeq)"
        onDialog?(BrowserDialogNotice(id: id, tab: view.tabID, kind: kind,
                                      message: message, defaultPrompt: defaultPrompt))
        return id
    }

    private func finishDialog(_ id: String?, webView: WKWebView, accepted: Bool) {
        guard let id, let view = webView as? LoomBrowserView, !closed else { return }
        onDialogClosed?(BrowserDialogClosed(id: id, tab: view.tabID, accepted: accepted))
    }

    // MARK: Authorization requests (api.md 2026-11-02)

    /// A server `grantRequest`: show (or update) the non-modal card.
    func showGrantRequest(_ object: [String: Any]) {
        guard !closed, hostConnected, hostReady, let p = BrowserGrantPrompt.parse(object) else { return }
        if grantPrompts.upsert(p) { NSApp.requestUserAttention(.informationalRequest) }
        updateGrantBanner()
    }

    /// The server closed a request (granted, timed out, all callers gone).
    func cancelGrantRequest(id: String) {
        guard grantPrompts.remove(id: id) != nil else { return }
        updateGrantBanner()
    }

    private func declineGrantRequests(reason: String) {
        for p in grantPrompts.removeAll() { onGrantDecline?(p.id, reason) }
        updateGrantBanner()
    }

    private func allowGrantRequest(_ p: BrowserGrantPrompt) {
        guard grantPrompts.remove(id: p.id) != nil else { return }
        updateGrantBanner()
        guard !closed, hostConnected, hostReady else { return }
        onGrantAllow?(p.workspace)
    }

    private func denyGrantRequest(_ p: BrowserGrantPrompt) {
        guard grantPrompts.remove(id: p.id) != nil else { return }
        updateGrantBanner()
        onGrantDecline?(p.id, "denied")
    }

    private func updateGrantBanner() {
        guard let container else { return }
        if grantPrompts.prompts.isEmpty || closed {
            grantBanner?.removeFromSuperview()
            grantBanner = nil
            return
        }
        let banner = grantBanner ?? NSHostingView(rootView: BrowserGrantBanner(
            model: grantPrompts,
            allow: { [weak self] p in self?.allowGrantRequest(p) },
            deny: { [weak self] p in self?.denyGrantRequest(p) }))
        grantBanner = banner
        let size = banner.fittingSize
        let bounds = container.bounds
        let top = container.isFlipped ? 44 : bounds.maxY - size.height - 44
        banner.frame = NSRect(x: bounds.maxX - size.width - 16, y: top, width: size.width, height: size.height)
        banner.autoresizingMask = container.isFlipped ? [.minXMargin, .maxYMargin] : [.minXMargin, .minYMargin]
        container.addSubview(banner, positioned: .above, relativeTo: nil)
    }

    // MARK: Agent dialogs and uploads (api.md 2026-11-02)

    /// Whether a dialog of this tab goes to the Agent instead of a native sheet.
    private func routeToAgent(_ view: LoomBrowserView) -> Bool {
        guard !closed, views[view.tabID] === view, let tab = catalog.tab(view.tabID) else { return false }
        let now = DispatchTime.now().uptimeNanoseconds
        let granted = grant?.isActive(epoch: epoch, workspace: tab.ws, now: now) ?? false
        return BrowserDialogRoute.toAgent(granted: granted, takeover: tab.takeover, agentTab: tab.isAgent,
                                          actors: actors, tab: tab.id, now: now)
    }

    /// BG51-01: an Agent command is about to use `tab`. A page that crashed
    /// while hidden is reloaded first and the command waits for the load (at
    /// most 30 s), instead of driving a dead web process.
    func recoverCrashed(_ tab: String, gate: BrowserGate) async throws {
        try gate.check()
        guard let view = views[tab], view.crashPending else { return }
        let before = view.commits
        reloadAfterCrash(view, tellAgent: true)
        // `isLoading` can still be false right after reload(): wait for the
        // new document's commit too, not only for the load to stop.
        let until = DispatchTime.now().uptimeNanoseconds + 30_000_000_000
        while view.commits == before || view.isLoading,
              DispatchTime.now().uptimeNanoseconds < until, !closed, views[tab] === view {
            try await gate.sleep(50_000_000)
        }
    }

    /// true once after the tab's page was reloaded because it crashed.
    func takeCrashNote(_ tab: String) -> Bool { crashNotes.take(tab) }

    /// An Agent command starts or ends on `tab` (BrowserAutomation.run).
    func agentCommandBegan(_ tab: String) {
        actors.agentBegan(tab, now: DispatchTime.now().uptimeNanoseconds)
        if let view = views[tab] {
            view.openerTabID = nil
            view.openerOpenedAt = 0
        }
    }
    func agentCommandEnded(_ tab: String) { actors.agentEnded(tab, now: DispatchTime.now().uptimeNanoseconds) }

    /// Waits for the Agent's answer; nil means the user answers natively.
    private func agentDialog(_ webView: WKWebView, kind: String, message: String, defaultPrompt: String?,
                             frame: WKFrameInfo, multiple: Bool = false) async -> BrowserDialogOutcome? {
        guard let view = webView as? LoomBrowserView, routeToAgent(view),
              let d = dialogs.open(tab: view.tabID, kind: kind, message: message, defaultPrompt: defaultPrompt,
                                   origin: frame.securityOrigin.host, multiple: multiple,
                                   frameURL: frame.isMainFrame ? nil : frame.request.url?.absoluteString ?? "") else { return nil }
        let outcome = await withCheckedContinuation { dialogWaiters[d.id] = $0 }
        if case .native = outcome { return nil }
        return outcome
    }

    private func resume(_ d: BrowserPageDialog, _ outcome: BrowserDialogOutcome) {
        dialogWaiters.removeValue(forKey: d.id)?.resume(returning: outcome)
    }

    private func releaseAgentDialogs(where match: (BrowserPageDialog) -> Bool) {
        for d in dialogs.takeAll(where: match) { resume(d, .native) }
    }

    func pendingDialog(_ tab: String) -> BrowserPageDialog? { dialogs.pending(tab) }

    /// `dialog accept|dismiss`.
    func answerDialog(tab: String, action: String, text: String?) throws -> BrowserPageDialog {
        let (d, answer) = try dialogs.answer(tab: tab, action: action, text: text)
        resume(d, .answered(answer))
        return d
    }

    /// `upload` into a file chooser the page already opened.
    func fulfillChooser(tab: String, urls: [URL]) throws {
        guard let d = dialogs.pending(tab), d.kind == "file" else {
            throw BrowserError("not_found", "这个标签没有打开的文件选择框")
        }
        guard d.multiple || urls.count <= 1 else { throw BrowserError.badArgs("页面的文件选择框只接受一个文件") }
        dialogs.take(tab)
        resume(d, .files(urls))
    }

    func beginUpload(tab: String) throws -> UUID {
        guard armedUploads[tab] == nil else { throw BrowserUploadReservations.busyError }
        return try uploadReservations.reserve(tab)
    }

    func endUpload(tab: String, token: UUID) {
        uploadReservations.release(tab, token: token)
    }

    /// Downloads `upload` files from the dev machine through the managed
    /// /api/download path into a private directory kept until the tab closes
    /// (the page reads the files when it submits).
    func stageUpload(tab: String, files: [BrowserUploadFile], ws: String,
                     endpoint: FileTransferEndpoint) async throws -> (dir: URL, urls: [URL]) {
        guard !closed, views[tab] != nil else {
            throw BrowserError("tab_not_found", "标签 \(tab) 已关闭")
        }
        let dir = FileManager.default.temporaryDirectory.appendingPathComponent("argo-upload-" + UUID().uuidString, isDirectory: true)
        try FileManager.default.createDirectory(at: dir, withIntermediateDirectories: false, attributes: [.posixPermissions: 0o700])
        uploadDirs[tab, default: []].append(dir)
        var urls: [URL] = []
        do {
            for (i, file) in files.enumerated() {
                let sub = dir.appendingPathComponent(String(i), isDirectory: true)
                try FileManager.default.createDirectory(at: sub, withIntermediateDirectories: false, attributes: [.posixPermissions: 0o700])
                let destination = sub.appendingPathComponent(file.name)
                let size = try await FileTransferRelay.download(RemoteTransferFile(ws: ws, path: file.path, terminal: file.terminal),
                                                                from: endpoint, to: destination)
                guard size <= BrowserUploadFile.maxFileBytes else {
                    throw BrowserError("too_large", "\(file.name) 下载后超过 50 MiB")
                }
                urls.append(destination)
            }
        } catch {
            uploadDirs[tab]?.removeAll { $0 == dir }
            if uploadDirs[tab]?.isEmpty == true { uploadDirs[tab] = nil }
            removeStaging(dir)
            if let e = error as? BrowserError { throw e }
            throw BrowserError("failed", "从远程取文件失败：\(error.localizedDescription)")
        }
        guard !closed, views[tab] != nil, uploadDirs[tab]?.contains(dir) == true else {
            uploadDirs[tab]?.removeAll { $0 == dir }
            if uploadDirs[tab]?.isEmpty == true { uploadDirs[tab] = nil }
            removeStaging(dir)
            throw BrowserError("tab_not_found", "标签 \(tab) 已关闭")
        }
        return (dir, urls)
    }

    func armUpload(tab: String, urls: [URL]) throws -> BrowserArmedUpload {
        guard armedUploads[tab] == nil else { throw BrowserUploadReservations.busyError }
        let armed = BrowserArmedUpload(urls: urls)
        armedUploads[tab] = armed
        return armed
    }

    func disarmUpload(tab: String, _ armed: BrowserArmedUpload) {
        if armedUploads[tab] === armed { armedUploads[tab] = nil }
    }

    /// Removes one staged upload directory from bookkeeping and disk when an
    /// upload fails or cancels before WebKit accepts its URLs. Idempotent if
    /// tab teardown already removed it, and leaves earlier uploads untouched.
    func discardStagedUpload(tab: String, dir: URL) {
        uploadDirs[tab]?.removeAll { $0 == dir }
        if uploadDirs[tab]?.isEmpty == true { uploadDirs[tab] = nil }
        removeStaging(dir)
    }

    private func removeStaging(_ dir: URL) {
        guard FileManager.default.fileExists(atPath: dir.path) else { return }
        do { try FileManager.default.removeItem(at: dir) } catch {
            NSLog("Argo: 浏览器上传临时目录清理失败 %@: %@", dir.path, error.localizedDescription)
        }
    }

    func webView(_ webView: WKWebView, runOpenPanelWith parameters: WKOpenPanelParameters,
                 initiatedByFrame frame: WKFrameInfo) async -> [URL]? {
        // FT65-02: a page waiting on its dialog or chooser does not sleep.
        let modal = webView as? LoomBrowserView
        modal?.modals += 1
        defer { modal?.modals -= 1 }
        if let view = webView as? LoomBrowserView, views[view.tabID] === view,
           let armed = armedUploads.removeValue(forKey: view.tabID) {
            guard parameters.allowsMultipleSelection || armed.urls.count <= 1 else {
                armed.outcome = "页面的文件选择框只接受一个文件"
                return nil
            }
            armed.outcome = ""
            return armed.urls
        }
        switch await agentDialog(webView, kind: "file", message: "", defaultPrompt: nil, frame: frame,
                                 multiple: parameters.allowsMultipleSelection) {
        case .files(let urls)?: return urls
        case .answered?: return nil
        case .native?, nil: break
        }
        guard !closed, let window = page.window else { return nil }
        if let view = webView as? LoomBrowserView,
           views[view.tabID] !== view, provisional[view.tabID] !== view {
            return nil
        }
        let panel = NSOpenPanel()
        panel.allowsMultipleSelection = parameters.allowsMultipleSelection
        panel.canChooseDirectories = parameters.allowsDirectories
        // B-12: a file on the dev machine (not for folder choosers).
        let remote = BrowserRemoteChoice()
        if !parameters.allowsDirectories, onTransferEndpoint?() != nil,
           let view = webView as? LoomBrowserView, let tab = catalog.tab(view.tabID) {
            panel.accessoryView = remote.button { [weak panel] in panel?.cancel(nil) }
            panel.isAccessoryViewDisclosed = true
            let response = await presentNativeOpenPanel(panel, on: window, tag: view.promptTag)
            if !closed && response == .OK { return panel.urls }
            guard response != .abort else { return nil }
            guard remote.chosen else { return nil }
            guard !closed, views[view.tabID] === view, onTransferEndpoint?() != nil else { return nil }
            return await remoteChooser(tab: view.tabID, ws: tab.ws, multiple: parameters.allowsMultipleSelection)
        }
        let response = await presentNativeOpenPanel(panel, on: window, tag: (webView as? LoomBrowserView)?.promptTag)
        return (!closed && response == .OK) ? panel.urls : nil
    }

    /// B-12: ask the page to pick dev-machine files; staged like `upload`.
    private func remoteChooser(tab: String, ws: String, multiple: Bool) async -> [URL]? {
        guard !closed, views[tab] != nil else { return nil }
        remoteChooserSeq += 1
        let id = "rc\(remoteChooserSeq)"
        let token = trackPrompt { [weak self] in self?.finishRemoteChooser(id, nil) }
        defer { untrackPrompt(token) }
        // BG62-01: a page that never answers (closed dialog, lost bridge) must
        // not hold the web page's only file chooser forever.
        let timeout = Task { @MainActor [weak self] in
            try? await Task.sleep(nanoseconds: UInt64(Self.remoteChooserTimeout * 1_000_000_000))
            if !Task.isCancelled { self?.finishRemoteChooser(id, nil) }
        }
        defer { timeout.cancel() }
        return await withCheckedContinuation { done in
            remoteChoosers[id] = (tab, ws, done, false)
            pushEvent(["type": "remoteChooser", "ws": ws, "tab": tab, "id": id, "multiple": multiple])
        }
    }

    /// How long 「从远程选择…」 waits for the page's answer (BG62-01).
    static let remoteChooserTimeout: TimeInterval = 10 * 60

    @discardableResult
    private func finishRemoteChooser(_ id: String, _ urls: [URL]?) -> Bool {
        guard let waiting = remoteChoosers.removeValue(forKey: id) else { return false }
        waiting.done.resume(returning: urls)
        return true
    }

    /// The page's answer: files to stage through the managed download path
    /// (the server's scope check decides what may be read), or a cancel.
    private func remoteChooserAnswer(_ body: [String: Any]) {
        guard let id = body["id"] as? String, let waiting = remoteChoosers[id], !waiting.staging else { return }
        guard let files = BrowserRemotePick.files(body["files"]), let endpoint = onTransferEndpoint?() else {
            finishRemoteChooser(id, nil)
            return
        }
        remoteChoosers[id]?.staging = true
        Task { @MainActor [weak self] in
            guard let self else { return }
            do {
                let (dir, urls) = try await self.stageUpload(tab: waiting.tab, files: files, ws: waiting.ws, endpoint: endpoint)
                if !self.finishRemoteChooser(id, urls) {
                    self.discardStagedUpload(tab: waiting.tab, dir: dir)
                }
            } catch {
                if self.finishRemoteChooser(id, nil) {
                    self.showNativeError("没能从远程取到文件：\((error as? BrowserError)?.message ?? error.localizedDescription)")
                }
            }
        }
    }
}

final class LoomBrowserView: WKWebView {
    fileprivate var previewSurface: BrowserPreviewSurface? { superview as? BrowserPreviewSurface }
    let promptTag = UUID()
    var promptEpoch: UInt = 0
    var tabID = ""
    /// Opener tab ID while this view is still a freshly opened popup (`window.open`).
    var openerTabID: String?
    var openerOpenedAt: UInt64 = 0
    var parked = true
    /// The web process crashed while hidden: reload when shown (B-11).
    var crashPending = false
    var loaded = false
    var lastShownSize: NSSize?
    /// Main-frame documents committed, so a write reply can say it navigated.
    var commits = 0
    /// The one-shot post-load checks still owed. Kept on the view across `scheduleFit`
    /// restarts; navigation, closing and a manual zoom cancel them (F-M1/F-N2).
    var fitCoordinator = BrowserFitCoordinator()
    /// loom-observe.js is installed (the tab's workspace has the Agent grant).
    var observing = false
    /// Frame documents that reported through loom-frame.js, and how to reach
    /// each (callAsyncJavaScript in:) by its token (api.md v1.42).
    private(set) lazy var frames = BrowserFrameMap()
    var frameInfos: [String: WKFrameInfo] = [:]
    var observers: [NSKeyValueObservation] = []
    var crashes = CrashLimiter(limit: 3, window: 60)
    /// The page's zoom (BrowserZoom.swift), the fit waiting to run, and the
    /// pane width the last fit was asked for (0: the next layout asks again).
    var tabZoom = BrowserTabZoom()
    var fitTask: Task<Void, Never>?
    var fitWidth: CGFloat = 0
    /// The in-page find running on this tab, and a sequence that drops an
    /// answer for a query the user already replaced.
    var findTask: Task<Void, Never>?
    var findSeq = 0
    /// The first load of a tab the server restored; it is not a new visit.
    var restoredLoad = false
    /// The navigation in flight came from the reload action (⌘R/form re-post).
    var reloading = false
    /// The page asked for the keyboard back while this view was parked behind
    /// an Argo popup; layout() moves it once the view is uncovered.
    var keyboardPending = false
    /// The page was told to show the zoom pill.
    var zoomShown = false
    /// A popup that held the page's focus took the keyboard from this view while it covered it.
    var keyboardYielded = false
    /// Why the last main-frame load failed (OR-016), in Chinese. Cleared by the
    /// next committed document; `waitLoad` reads it so the Agent cannot mistake
    /// a blank page for success.
    var lastError: String?
    /// The URL the delegate allowed for the main frame. WebKit reports subframe
    /// failures through the same callbacks, and a dead iframe must not put the
    /// whole pane behind an error overlay.
    var mainFrameIntent: URL?
    /// HTTP status of the main frame's last response, cleared when the next
    /// main-frame navigation starts; write replies report it (`page.status`).
    var mainFrameStatus: Int?
    /// Agent commands that need rendering hold this while they run (perf_audit M1).
    var reveal = BrowserRenderReveal()
    /// Nested Agent holds of the public inactiveSchedulingPolicy=.none override.
    var agentSchedulingHolds = 0
    var agentSchedulingPrevious: WKPreferences.InactiveSchedulingPolicy?
    /// alert/confirm/prompt or a file chooser of this page still open (FT65-02).
    var modals = 0
    /// Woken from sleep: where to scroll once loaded; its cover is in `sleepCovers`.
    var wakeRecord: BrowserSleep.Record?
    /// Ephemeral offscreen capture state (never used on canonical tabs).
    var offscreenTerminated = false
    var offscreenBlockedEgress: String?
    var onOffscreenTerminate: (@MainActor () -> Void)?

    /// Menus are drawn by Argo's page underneath this native view. Their
    /// holes reveal that page; while a popup is up all pointer events go to
    /// Argo so a click outside the popup dismisses it normally.
    var overlayHoles: [CGRect] = [] {
        didSet { if overlayHoles != oldValue { applyOverlayMask() } }
    }

    override func hitTest(_ point: NSPoint) -> NSView? {
        overlayHoles.isEmpty ? super.hitTest(point) : nil
    }

    override func setFrameSize(_ newSize: NSSize) {
        super.setFrameSize(newSize)
        if !overlayHoles.isEmpty { applyOverlayMask() }
    }

    private func applyOverlayMask() {
        guard !overlayHoles.isEmpty else { layer?.mask = nil; return }
        wantsLayer = true
        guard let layer else { return }
        let path = CGMutablePath()
        path.addRect(bounds)
        for hole in overlayHoles { path.addRect(hole) }
        let mask = CAShapeLayer()
        mask.frame = bounds
        mask.path = path
        mask.fillRule = .evenOdd
        CATransaction.begin()
        CATransaction.setDisableActions(true)
        layer.mask = mask
        CATransaction.commit()
    }

    /// B-05: the controller's handler for the context menu's quote entries.
    var quote: (@MainActor (LoomBrowserView, BrowserQuote.Kind) -> Void)?

    /// B-05: 「引用给 Agent」 (when WebKit's menu has Copy, i.e. text is
    /// selected) and 「引用此页」 on top of the page's own context menu.
    override func willOpenMenu(_ menu: NSMenu, with event: NSEvent) {
        super.willOpenMenu(menu, with: event)
        guard quote != nil else { return }
        let entries = BrowserQuote.entries(identifiers: menu.items.compactMap { $0.identifier?.rawValue },
                                           actions: menu.items.compactMap { $0.action.map(NSStringFromSelector) })
        guard !entries.isEmpty else { return }
        menu.insertItem(.separator(), at: 0)
        for entry in entries.reversed() {
            let item = NSMenuItem(title: entry.title, action: #selector(quoteFromMenu(_:)), keyEquivalent: "")
            item.target = self
            item.representedObject = entry.kind.rawValue
            menu.insertItem(item, at: 0)
        }
    }

    @objc private func quoteFromMenu(_ sender: NSMenuItem) {
        guard let raw = sender.representedObject as? String, let kind = BrowserQuote.Kind(rawValue: raw) else { return }
        quote?(self, kind)
    }
}

/// What `ask-user --point` leaves on the page: the action outline's stroke and
/// fill, kept until the request ends. It takes no mouse input, because the
/// control under it is the one the user has to click.
final class BrowserPointOutline: NSView {
    override init(frame frameRect: NSRect) {
        super.init(frame: frameRect)
        wantsLayer = true
        layer?.cornerRadius = 4
        layer?.borderWidth = 3
        layer?.borderColor = NSColor.systemOrange.cgColor
        layer?.backgroundColor = NSColor.systemOrange.withAlphaComponent(0.12).cgColor
    }

    @available(*, unavailable)
    required init?(coder: NSCoder) { fatalError("init(coder:) is not supported") }

    override func hitTest(_ point: NSPoint) -> NSView? { nil }
}

/// The last live frame of a pane that an Argo popup covers. It is drawn above
/// the page with a hole at every popup intersection, so the popup (drawn by
/// the page) stays visible while the rest of the pane keeps its pixels
/// instead of turning into a blank rectangle. Hit testing is disabled: a click
/// outside the popup must reach the page and close the menu.
final class BrowserSnapshotView: NSImageView {
    var holes: [CGRect] = [] { didSet { if holes != oldValue { applyMask() } } }

    override init(frame frameRect: NSRect) {
        super.init(frame: frameRect)
        imageScaling = .scaleAxesIndependently
        wantsLayer = true
    }

    @available(*, unavailable)
    required init?(coder: NSCoder) { fatalError("init(coder:) is not supported") }

    override func hitTest(_ point: NSPoint) -> NSView? { nil }

    override func setFrameSize(_ newSize: NSSize) {
        super.setFrameSize(newSize)
        applyMask()
    }

    private func applyMask() {
        guard let layer else { return }
        guard !holes.isEmpty else { layer.mask = nil; return }
        let path = CGMutablePath()
        path.addRect(bounds)
        for hole in holes where hole.width > 0 && hole.height > 0 { path.addRect(hole) }
        let mask = CAShapeLayer()
        mask.frame = bounds
        mask.path = path
        mask.fillRule = .evenOdd
        layer.mask = mask
    }
}

enum BrowserResources {
    static func read(_ name: String) -> String? {
        guard let url = Bundle.main.url(forResource: name, withExtension: "js", subdirectory: "browser") else { return nil }
        return try? String(contentsOf: url, encoding: .utf8)
    }
    static let netIdle: String? = read("netidle")
    static let observe: String? = read("loom-observe")
    static let observeEval: String? = observe.map { $0 + "\n;0" }
    static let frame: String? = read("loom-frame")
    static let sleepProbe: String? = read("loom-sleep")
    static let darkReader: String? = read("darkreader")
    static let darkDetector: String? = read("darkreader-detector")
    static let darkMode: String? = read("loom-dark")
    private static var agentTask: Task<String?, Never>?
    @MainActor
    static func agent() async -> String? {
        if let agentTask { return await agentTask.value }
        let task = Task.detached(priority: .userInitiated) { () -> String? in
            guard let injected = read("playwright-injected"), let glue = read("loom-agent") else { return nil }
            guard let demo = read("loom-demo") else { return nil }
            return injected + "\n;\n" + glue + "\n;\n" + demo + "\n;0"
        }
        agentTask = task
        return await task.value
    }
}

/// The "loomFrame" handler in Loom's content world (loom-frame.js). Held
/// weakly like BrowserObserveRelay.
@MainActor
final class BrowserFrameRelay: NSObject, WKScriptMessageHandler {
    static let name = "loomFrame"
    private weak var tabs: BrowserTabsController?
    init(tabs: BrowserTabsController) { self.tabs = tabs }
    func userContentController(_ controller: WKUserContentController, didReceive message: WKScriptMessage) {
        tabs?.frameReported(message)
    }
}

/// The page-world "loomObserve" handler. WKUserContentController retains its
/// handlers, so this holds the controller weakly.
@MainActor
final class BrowserObserveRelay: NSObject, WKScriptMessageHandler {
    static let name = "loomObserve"
    private weak var tabs: BrowserTabsController?
    init(tabs: BrowserTabsController) { self.tabs = tabs }
    func userContentController(_ controller: WKUserContentController, didReceive message: WKScriptMessage) {
        tabs?.observed(message)
    }
}

/// This handler exists only in the isolated loom-agent world. A website
/// cannot forge a recorder message through window.webkit in the page world.
@MainActor
final class BrowserDemoRelay: NSObject, WKScriptMessageHandler {
    static let name = "loomDemo"
    private weak var tabs: BrowserTabsController?
    init(tabs: BrowserTabsController) { self.tabs = tabs }
    func userContentController(_ controller: WKUserContentController, didReceive message: WKScriptMessage) {
        tabs?.demoReported(message)
    }
}

/// Dedicated navigation & UI delegate for ephemeral offscreen capture views:
/// enforces the same egress/loopback policy without showing UI toasts,
/// suppresses downloads/popups/JS dialogs/file choosers, and notifies the
/// in-flight capture immediately if the WebContent process terminates.
@MainActor
private final class OffscreenCaptureDelegate: NSObject, WKNavigationDelegate, WKUIDelegate {
    private weak var tabs: BrowserTabsController?

    init(tabs: BrowserTabsController) {
        self.tabs = tabs
    }

    func webView(_ webView: WKWebView, decidePolicyFor action: WKNavigationAction) async -> WKNavigationActionPolicy {
        guard let tabs, !tabs.isClosed else { return .cancel }
        let isMain = action.targetFrame?.isMainFrame ?? true
        let isMainFrame = action.targetFrame?.isMainFrame == true
        if let networkError = tabs.networkSetupError, isMain {
            if let view = webView as? LoomBrowserView {
                view.offscreenBlockedEgress = networkError
                view.lastError = networkError
            }
            return .cancel
        }
        guard let url = action.request.url, let scheme = url.scheme?.lowercased() else {
            if isMainFrame, let view = webView as? LoomBrowserView, view.commits == 0 {
                view.lastError = "离屏截图遇到无效地址"
            }
            return .cancel
        }
        if let refusal = tabs.loopbackRefusalMessage(for: url) {
            if isMain, let view = webView as? LoomBrowserView {
                view.offscreenBlockedEgress = refusal
                view.lastError = refusal
            }
            return .cancel
        }
        if ["http", "https", "about", "blob", "data"].contains(scheme) {
            if isMain, let view = webView as? LoomBrowserView {
                view.mainFrameIntent = url
                view.mainFrameStatus = nil
            }
            return .allow
        }
        if isMainFrame, let view = webView as? LoomBrowserView, view.commits == 0 {
            view.lastError = "离屏截图被重定向到不支持的协议（\(scheme):）"
        }
        return .cancel
    }

    func webView(_ webView: WKWebView, decidePolicyFor response: WKNavigationResponse) async -> WKNavigationResponsePolicy {
        if response.isForMainFrame, let view = webView as? LoomBrowserView {
            let status = (response.response as? HTTPURLResponse)?.statusCode
            view.mainFrameStatus = status
            if let status, (status == 204 || status == 205), view.commits == 0 {
                view.lastError = "离屏截图页面返回 HTTP \(status)（无页面内容）"
                return .cancel
            }
        }
        if response.canShowMIMEType { return .allow }
        if response.isForMainFrame, let view = webView as? LoomBrowserView {
            view.lastError = "离屏截图页面返回了不可显示的内容类型（触发下载）"
        }
        return .cancel
    }

    func webView(_ webView: WKWebView, didCommit navigation: WKNavigation!) {
        guard let view = webView as? LoomBrowserView else { return }
        view.lastError = nil
        view.offscreenBlockedEgress = nil
        view.commits += 1
    }

    func webView(_ webView: WKWebView, didFailProvisionalNavigation navigation: WKNavigation!, withError error: Error) {
        recordFailure(webView, error)
    }

    func webView(_ webView: WKWebView, didFail navigation: WKNavigation!, withError error: Error) {
        recordFailure(webView, error)
    }

    func webViewWebContentProcessDidTerminate(_ webView: WKWebView) {
        guard let view = webView as? LoomBrowserView else { return }
        view.offscreenTerminated = true
        view.lastError = "离屏截图的网页渲染进程意外退出"
        view.onOffscreenTerminate?()
    }

    private func recordFailure(_ webView: WKWebView, _ error: Error) {
        guard let view = webView as? LoomBrowserView else { return }
        let ns = error as NSError
        let failing = (ns.userInfo[NSURLErrorFailingURLErrorKey] as? URL)
            ?? (ns.userInfo[NSURLErrorFailingURLStringErrorKey] as? String).flatMap(URL.init(string:))
        if let intent = view.mainFrameIntent, let failing,
           failing != intent, let current = view.url, failing != current {
            return
        }
        let url = failing ?? view.mainFrameIntent ?? view.url
        if let message = BrowserLoadError.message(domain: ns.domain, code: ns.code, url: url) {
            view.lastError = message
        }
    }

    func webView(_ webView: WKWebView, createWebViewWith configuration: WKWebViewConfiguration,
                 for action: WKNavigationAction, windowFeatures: WKWindowFeatures) -> WKWebView? {
        nil
    }

    func webView(_ webView: WKWebView, runJavaScriptAlertPanelWithMessage message: String,
                 initiatedByFrame frame: WKFrameInfo) async {}

    func webView(_ webView: WKWebView, runJavaScriptConfirmPanelWithMessage message: String,
                 initiatedByFrame frame: WKFrameInfo) async -> Bool {
        false
    }

    func webView(_ webView: WKWebView, runJavaScriptTextInputPanelWithPrompt prompt: String,
                 defaultText: String?, initiatedByFrame frame: WKFrameInfo) async -> String? {
        nil
    }

    func webView(_ webView: WKWebView, runOpenPanelWith parameters: WKOpenPanelParameters,
                 initiatedByFrame frame: WKFrameInfo) async -> [URL]? {
        nil
    }
}

/// Pointer events go to Argo's preview controls, never to a scaled-down
/// website. Expansion and takeover move the same WebView back in place.
private final class BrowserPreviewSurface: NSView {
    override init(frame frameRect: NSRect) {
        super.init(frame: frameRect)
        wantsLayer = true
        layer?.cornerRadius = 11
        layer?.maskedCorners = [.layerMinXMinYCorner, .layerMaxXMinYCorner]
        layer?.masksToBounds = true
    }

    @available(*, unavailable)
    required init?(coder: NSCoder) { fatalError("init(coder:) is not supported") }

    override func hitTest(_ point: NSPoint) -> NSView? { nil }
}

/// Safe dynamic wrappers over WebKit's private `WKWebView` lifecycle selectors
/// (`_webProcessIdentifier`, `_close`, `_killWebContentProcess`), guarded by
/// `responds(to:)` + `method(for:)` + `unsafeBitCast` (same pattern as
/// `BrowserInspection.swift` / `BrowserCookieSwitch.swift`).
extension WKWebView {
    private static let webProcessIdentifierSelector = NSSelectorFromString("_webProcessIdentifier")
    private static let closeWebPageSelector = NSSelectorFromString("_close")
    private static let killWebContentProcessSelector = NSSelectorFromString("_killWebContentProcess")
    private typealias WebProcessIdentifierFn = @convention(c) (AnyObject, Selector) -> pid_t
    private typealias VoidSelectorFn = @convention(c) (AnyObject, Selector) -> Void

    @MainActor
    func webProcessPID() -> pid_t {
        guard responds(to: Self.webProcessIdentifierSelector),
              let imp = method(for: Self.webProcessIdentifierSelector) else { return 0 }
        return unsafeBitCast(imp, to: WebProcessIdentifierFn.self)(self, Self.webProcessIdentifierSelector)
    }

    @discardableResult
    @MainActor
    func closeWebPage() -> Bool {
        guard responds(to: Self.closeWebPageSelector),
              let imp = method(for: Self.closeWebPageSelector) else { return false }
        unsafeBitCast(imp, to: VoidSelectorFn.self)(self, Self.closeWebPageSelector)
        return true
    }

    @discardableResult
    @MainActor
    func killWebProcess() -> Bool {
        guard responds(to: Self.killWebContentProcessSelector),
              let imp = method(for: Self.killWebContentProcessSelector) else { return false }
        unsafeBitCast(imp, to: VoidSelectorFn.self)(self, Self.killWebContentProcessSelector)
        return true
    }
}
