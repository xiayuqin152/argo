import AppKit
import LoomKit
import WebKit

/// The one Argo window: a web view showing the page the local loomd serves, which
/// lists the projects of this Mac and of every paired dev machine. Each dev
/// machine has its own session (tunnel, registration at the local router,
/// browser tabs); the window binds all of them and routes each page message to
/// the host the page names. Closing the window only detaches; terminals and
/// agents keep running in their loomd.
///
/// There is one window, not one per host: the page switches between hosts,
/// workspaces and contexts itself, and a second window would need a second page
/// origin, which would split the saved layout.
@MainActor
final class LoomWindowController: NSWindowController, NSWindowDelegate, NSMenuItemValidation, WKNavigationDelegate, WKUIDelegate, WKScriptMessageHandler, WKScriptMessageHandlerWithReply {
    /// The single open Argo window, if any.
    private(set) static weak var current: LoomWindowController?

    /// The host that serves the page: the local one.
    let hostID: UUID
    /// The page host's application-owned connection. The window shows its page
    /// and keeps focus/layout state; closing the window detaches, it does not end
    /// the session.
    let session: HostSession
    let attention = AttentionNavigation()
    /// Dock and Services requests that wait for the page's boot (MAC-07, MAC-14).
    private var pageCalls = PageCallQueue<PageCall>()
    var onClose: ((LoomWindowController) -> Void)?
    /// MAC-10: the window was put away (or brought back) instead of closed.
    var onHiddenChange: ((LoomWindowController) -> Void)?
    /// Closed by the user less than `WindowRetention.keep` ago: ordered out,
    /// page and native tabs alive, back at once when opened again.
    private(set) var retainedHidden = false
    private var hiddenSince: Date?
    private var retentionTimer: Timer?
    private var screenObserver: NSObjectProtocol?

    private var lastForegroundProbe = Date.distantPast
    /// One coalesced AppKit display request per reveal, cancelled on close.
    private var displayRecoveryTask: Task<Void, Never>?
    /// Retains a local CGImage snapshot over `webView` ONLY while the window is
    /// occluded (`!occlusionState.contains(.visible)`), preventing Mission Control /
    /// Spaces / Show Desktop from rendering a black rectangle after WebKit purges
    /// idle `RemoteLayerTree` IOSurface tiles.
    private struct OcclusionSnapshotMeta: Equatable {
        let size: CGSize
        let scale: CGFloat
        let appearance: String
        let fullScreen: Bool
    }
    private let occlusionCover = OcclusionSnapshotView()
    private var occlusionSnapshotImage: CGImage?
    private var occlusionSnapshotMeta: OcclusionSnapshotMeta?
    private var occlusionSnapshotAt = Date.distantPast
    private var occlusionSnapshotStale = false
    private var occlusionSnapshotSeq: UInt64 = 0
    private var occlusionSnapshotTask: Task<Void, Never>?
    private var occlusionSnapshotInFlightVisible = false
    private var occlusionRevealEpoch: UInt64 = 0
    private var occlusionRevealTimerTask: Task<Void, Never>?
    private var occlusionRevealHoldingRender = false
    private var occlusionSchedulingHolds = 0
    private var occlusionSchedulingPrevious: WKPreferences.InactiveSchedulingPolicy?
    private var resignActiveObserver: NSObjectProtocol?
    private var wakeObservers: [NSObjectProtocol] = []
    private var closed = false
    private var pageRecovery = WorkspacePageRecovery()
    private var pageLoaded: Bool { pageRecovery.loaded }
    private var pageTitle = ""
    /// Credential the loaded page authenticated with (local runtime or
    /// remote tunnel). Native token rebinds do not refresh its HttpOnly auth
    /// cookie, so a reconnect with another port or token navigates once.
    private var pageCredential: LocalRuntimePageCredential?
    /// Last committed main-frame local origin in `webView`, so a local runtime
    /// reconnect to a new port can transition the main frame from the old port
    /// to the new one without weakening subframe or cross-origin isolation.
    private var committedLocalOrigin: String?
    /// MAC-04: the hosts whose shell reconnect/upgrade status the page is
    /// showing in its strip, tracked per host so clears and switches never leak.
    private var pageStatusHosts: Set<UUID> = []
    /// v1.26: the page asked for the host resource rows before this page
    /// finished loading; ask again once it has (the first push would be lost).
    private var wantsHostResources = false
    private let artifacts: ArtifactPreviewController
    /// Every session this window shows, and each one's browser tabs. A host's
    /// browser is its own (profile, proxy, tabs); page messages reach the one the
    /// message names.
    private var bound: [UUID: HostSession] = [:]
    private var browsers: [UUID: BrowserTabsController] = [:]
    /// The host the page last said it is showing (a title or browser frame).
    private var focusedHost: UUID
    /// Shell requests that arrived before the page booted (menu-bar host row,
    /// notification, 管理远程…). Delivered once the page can take them.
    private var pendingNavigation = PendingShellNavigation()
    private var hostsPushPending = false
    private lazy var browserDownloads = BrowserDownloads(window: window)

    private let webView: WKWebView
    private var approvalClients: [UUID: NativeAgentApprovalClient] = [:]
    private var approvalEpochs: [UUID: Int] = [:]
    private var approvalDocument = NativeApprovalDocument()
    private let layoutStore = HostLayoutStore()
    /// D68: the page's user keys (settings, sidebar folds, recently closed, …)
    /// under the host id, so a changed tunnel port does not reset them.
    private let pageStateStore = HostPageStateStore()
    private lazy var layoutWriter = HostLayoutWriter(store: layoutStore, pageStates: pageStateStore, onFailure: { [weak self] in
        MainActor.assumeIsolated {
            self?.evaluate("window.dispatchEvent(new CustomEvent('loom:native',{detail:{type:'layoutError'}}))")
        }
    }, onPageStateFailure: { [weak self] in
        MainActor.assumeIsolated {
            self?.evaluate("window.dispatchEvent(new CustomEvent('loom:native',{detail:{type:'pageStateError'}}))")
        }
    })
    private let userContentController = WKUserContentController()
    private static let bootstrapMarker = "/* loom-host-layout-bootstrap */"
    private let flushCoordinator = LayoutFlushCoordinator()
    private let sheetPrompts = SheetPromptQueue<NSApplication.ModalResponse>()
    private var closeFlushPending = false
    private var allowClose = false
    private let overlay = NSVisualEffectView()
    private let spinner = NSProgressIndicator()
    private let statusLabel = NSTextField(wrappingLabelWithString: "")
    private let localBanner = NSVisualEffectView()
    private let localBannerLabel = NSTextField(wrappingLabelWithString: "")
    private let retryButton = NSButton(title: "重新连接", target: nil, action: nil)
    private let dragLeft = TitlebarDragView()
    private let dragMiddle = TitlebarDragView()
    // Page watchdog (freeze_s): the shell pings the page once a second; a page that does not answer
    // is recorded at 3 s and gets the native 「页面无响应 · 重新载入」 prompt at 10 s.
    private var watchdog = PageWatchdog()
    private var watchdogTimer: Timer?
    /// Active JS modal panels (`alert`/`confirm`/`prompt`) block WebContent's JS
    /// main thread while open; pause the watchdog so reading a sheet never trips it.
    private var jsModalPanelCount = 0
    /// N3: a reload for new server code waits for the prefetch and a pause in
    /// typing (the last key typed in this window, uptime seconds).
    private var reloadGate = ReloadGate()
    private var reloadTimer: Timer?
    private var openInAppsTask: Task<Void, Never>?
    private var openInAppsSeq: UInt64 = 0
    private var lastKeyInput: TimeInterval?
    private var keyMonitor: Any?
    private let hangStore = PageHangStore()
    private var reloadedIncidents = Set<String>()
    private let hangBanner = NSVisualEffectView()
    /// MAC-02: ⌃V presses this window saw; a page's clipboard image request
    /// is answered with data only against one of them.
    private var pasteKeys = PasteKeyGate()
    /// FT22-03: one `screencapture -i` at a time per window.
    private var capturing = false

    /// Height of the title bar strip the page keeps free of controls.
    static let titlebarHeight: CGFloat = 28
    /// Width at the left of that strip (the traffic lights) the page keeps free.
    static let titlebarLeftInset: CGFloat = 78

    /// The integer build this Mac reports to the page as `window.loom.shell.build`.
    /// A package without CFBundleVersion (a bare Xcode run) is 0, the same
    /// value the update comparison uses for a missing build.
    static var shellBuild: Int {
        guard let value = Bundle.main.object(forInfoDictionaryKey: "CFBundleVersion") as? String,
              let first = value.split(separator: ".").first, let build = Int(first) else { return 0 }
        return max(0, build)
    }

    /// The current configuration: edits apply on the next connect.
    var host: LoomHost { session.host }

    init(session: HostSession) {
        self.session = session
        self.hostID = session.hostID
        self.focusedHost = session.hostID

        let config = WKWebViewConfiguration()
        // Each host's page has a data store of its own (BG117-02): cookies
        // are not port-scoped, so a shared store sent one host's session cookie
        // to every other host's loomd. The page's user state is mirrored by
        // host id anyway (D68); the store goes with the host (HostDataPurge).
        config.websiteDataStore = WKWebsiteDataStore(forIdentifier: HostDataStores.page(session.hostID))
        config.preferences.javaScriptCanOpenWindowsAutomatically = false
        // FT27-02: 体检's 「打开网页检查器」 gives the page 「检查元素」 and the docked
        // inspector the same way the browser tabs get them (B-06).
        if Self.inspectable { _ = BrowserInspector.enable(WebKitDeveloperExtras(preferences: config.preferences)) }
        // The page's stable layout mirror is host-id-scoped; it is injected
        // before page scripts so a changed tunnel port still restores it.
        config.userContentController = userContentController
        config.userContentController.addUserScript(WKUserScript(source: FileTransferScripts.capture, injectionTime: .atDocumentStart, forMainFrameOnly: false))
        webView = WKWebView(frame: .zero, configuration: config)
        webView.allowsBackForwardNavigationGestures = false
        webView.underPageBackgroundColor = AppearanceCenter.shared.windowBackground

        let window = NSWindow(
            contentRect: NSRect(x: 0, y: 0, width: 1440, height: 900),
            styleMask: [.titled, .closable, .miniaturizable, .resizable, .fullSizeContentView],
            backing: .buffered,
            defer: false)
        window.titlebarAppearsTransparent = true
        window.titleVisibility = .hidden
        window.title = "Argo — \(session.displayName)"
        // The window has no appearance of its own: it follows NSApp's (界面外观).
        window.backgroundColor = AppearanceCenter.shared.windowBackground
        window.minSize = NSSize(width: 720, height: 480)
        window.isReleasedWhenClosed = false
        window.tabbingMode = .disallowed
        artifacts = ArtifactPreviewController(page: webView)
        super.init(window: window)

        userContentController.add(WeakMessageHandler(self), name: "loom")
        userContentController.addScriptMessageHandler(WeakApprovalMessageHandler(self), contentWorld: .page, name: "loomApproval")
        webView.navigationDelegate = self
        webView.uiDelegate = self
        if #available(macOS 13.3, *) { webView.isInspectable = Self.inspectable }
        window.delegate = self
        buildContent()
        // Restore the saved frame (or center a first window); no cascading,
        // so a reopened window comes back exactly where it was.
        shouldCascadeWindows = false
        let frameName = "loom.window.\(session.hostID.uuidString)"
        if !window.setFrameUsingName(frameName) { window.center() }
        windowFrameAutosaveName = frameName
        // MAC-09: a frame saved on a display that is gone comes back on screen,
        // now and whenever the displays change.
        rescueFrame()
        screenObserver = NotificationCenter.default.addObserver(
            forName: NSApplication.didChangeScreenParametersNotification, object: nil, queue: .main) { [weak self] _ in
            MainActor.assumeIsolated { self?.rescueFrame() }
        }
        HostSessionCenter.shared.onHostsChanged = { [weak self] in self?.scheduleHostsPush() }
        // The page asks the local router for a dev machine's editor origin; the
        // router answers the page with public metadata and this connection with
        // the HttpOnly cookie. Installing it here is the only way a cross-origin
        // editor iframe can authenticate.
        HostSessionCenter.shared.onEditor = { [weak self] credentials in self?.installEditorCookie(credentials) }
        // Removing, re-registering or losing a host retires its E_host; drop
        // the editor cookie it may have left in the shared store.
        HostSessionCenter.shared.onEditorOriginRetired = { [weak self] _, origin in self?.deleteEditorCookie(origin) }
        // The page host first, then every other saved host that has a session.
        bind(session)
        for other in HostSessionCenter.shared.orderedSessions where other.hostID != session.hostID { bind(other) }
        // One page, one watchdog: the page is the whole window, whatever host
        // it is showing (freeze_s).
        startWatchdog()
        keyMonitor = NSEvent.addLocalMonitorForEvents(matching: .keyDown) { [weak self] event in
            MainActor.assumeIsolated {
                if event.window === self?.window { self?.lastKeyInput = Self.uptime() }
            }
            self?.notePasteKey(event)
            return event
        }
        // 界面外观: the colors the shell paints before the page does follow it.
        appearanceObserver = NotificationCenter.default.addObserver(forName: .loomAppearanceChanged, object: nil, queue: .main) { [weak self] _ in
            MainActor.assumeIsolated {
                guard let self else { return }
                self.window?.backgroundColor = AppearanceCenter.shared.windowBackground
                self.webView.underPageBackgroundColor = AppearanceCenter.shared.windowBackground
                self.invalidateMismatchedOcclusionSnapshot()
            }
        }
        // FT124-02: the page's status bar shows 「演示中」 while it is on.
        presentationObserver = NotificationCenter.default.addObserver(forName: .loomPresentationChanged, object: nil, queue: .main) { [weak self] _ in
            MainActor.assumeIsolated { self?.evaluate(NativeBridge.presentation(on: PresentationMode.shared.on)) }
        }
        browserLockAccessObserver = NotificationCenter.default.addObserver(forName: .loomBrowserLockAccessChanged, object: nil, queue: .main) { [weak self] _ in
            MainActor.assumeIsolated {
                self?.evaluate(NativeBridge.browserLockAccess(allowWhenLocked: BrowserAgentAccess.shared.allowWhenLocked))
            }
        }
        performanceModeObserver = NotificationCenter.default.addObserver(forName: .loomPerformanceModeChanged, object: nil, queue: .main) { [weak self] _ in
            MainActor.assumeIsolated {
                guard let self, !self.closed else { return }
                let mode = PerformanceModeCenter.shared.mode
                if self.pageLoaded { self.evaluate(NativeBridge.performanceMode(mode)) }
                for tabs in self.browsers.values { tabs.applyPerformanceMode(mode) }
                self.updateRetentionTimer(for: mode)
            }
        }
        resignActiveObserver = NotificationCenter.default.addObserver(forName: NSApplication.willResignActiveNotification, object: nil, queue: .main) { [weak self] _ in
            MainActor.assumeIsolated { self?.captureOcclusionSnapshotIfVisible() }
        }
        let wsCenter = NSWorkspace.shared.notificationCenter
        for name in [NSWorkspace.didWakeNotification, NSWorkspace.screensDidWakeNotification, NSWorkspace.sessionDidBecomeActiveNotification] {
            let obs = wsCenter.addObserver(forName: name, object: nil, queue: .main) { [weak self] _ in
                MainActor.assumeIsolated { self?.handleWorkspaceWake() }
            }
            wakeObservers.append(obs)
        }
        Self.current = self
    }

    private func notePasteKey(_ event: NSEvent) {
        guard event.window === window else { return }
        let flags = event.modifierFlags
        if PasteKeyGate.isControlV(characters: event.charactersIgnoringModifiers, control: flags.contains(.control),
                                   command: flags.contains(.command), option: flags.contains(.option),
                                   shift: flags.contains(.shift)) {
            pasteKeys.pressed(at: Date())
        }
    }

    // MARK: Screenshot for an Agent (FT22-03)

    /// The page's 「截图发给当前 Agent…」. Without the Screen Recording
    /// permission macOS prompts once; later requests open the privacy pane.
    /// The page decides where the image goes once it arrives.
    private func captureScreen(_ body: [String: Any]) {
        guard let id = (body["id"] as? NSNumber)?.intValue else { return }
        guard !capturing else { evaluate(NativeBridge.screenCapture(id: id, .busy)); return }
        let defaults = UserDefaults.standard
        switch ScreenCapturePermission.next(granted: CGPreflightScreenCaptureAccess(),
                                            asked: defaults.bool(forKey: ScreenCapturePermission.askedKey)) {
        case .request:
            defaults.set(true, forKey: ScreenCapturePermission.askedKey)
            _ = CGRequestScreenCaptureAccess()
            evaluate(NativeBridge.screenCapture(id: id, .denied))
        case .openSettings:
            NSWorkspace.shared.open(ScreenCapturePermission.settingsURL)
            evaluate(NativeBridge.screenCapture(id: id, .denied))
        case .capture:
            capturing = true
            Task { @MainActor [weak self] in
                let outcome = await ScreenCapture.run()
                guard let self else { return }
                self.capturing = false
                self.evaluate(NativeBridge.screenCapture(id: id, .outcome(outcome)))
            }
        }
    }

    // MARK: Mac clipboard (MAC-01, MAC-02)

    /// OSC 52 text from the page. Written only while this window is key in
    /// the active app, so a background window's program cannot change the
    /// clipboard; never read back.
    private func writeClipboard(_ body: [String: Any]) {
        guard let text = ClipboardWrite.text(body["text"]), NSApp.isActive, window?.isKeyWindow == true else { return }
        NSPasteboard.general.clearContents()
        NSPasteboard.general.setString(text, forType: .string)
    }

    /// ⌃V in an Agent terminal: answer whether the clipboard holds an image,
    /// with its PNG. The types are checked first, so a clipboard without an
    /// image is never read; data goes out only against a ⌃V this window saw.
    private func answerClipboardImage(_ body: [String: Any]) {
        guard let id = (body["id"] as? NSNumber)?.intValue else { return }
        let board = NSPasteboard.general
        guard pasteKeys.consume(at: Date()), window?.isKeyWindow == true else {
            evaluate(NativeBridge.clipboardImage(id: id, .denied))
            return
        }
        guard let kind = ClipboardImage.pick(types: (board.types ?? []).map(\.rawValue)) else {
            evaluate(NativeBridge.clipboardImage(id: id, .none))
            return
        }
        let isPNG = (kind == .png)
        let raw: Data? = isPNG ? board.data(forType: .png) : board.data(forType: .tiff)
        DispatchQueue.global(qos: .userInitiated).async { @Sendable [weak self] in
            let png: Data? = isPNG ? raw : raw.flatMap { NSBitmapImageRep(data: $0)?.representation(using: .png, properties: [:]) }
            let script = NativeBridge.clipboardImage(id: id, ClipboardImage.result(png: png))
            DispatchQueue.main.async { MainActor.assumeIsolated { self?.evaluate(script) } }
        }
    }

    private var presentationObserver: NSObjectProtocol?
    private var browserLockAccessObserver: NSObjectProtocol?
    private var appearanceObserver: NSObjectProtocol?
    private var performanceModeObserver: NSObjectProtocol?
    /// Starts the page host's session if it is not already connected. Reopening
    /// the window for a live session only attaches the page. Other hosts are not
    /// started here: each one connects on its own (launch, or its action).
    func connect() {
        session.startIfNeeded()
    }

    @available(*, unavailable)
    required init?(coder: NSCoder) { fatalError("init(coder:) is not supported") }

    /// Web Inspector only in debug builds, or with 体检's 「打开网页检查器」
    /// (`defaults write dev.loom.Loom loom.inspectable -bool true`).
    private static var inspectable: Bool {
        #if DEBUG
        return true
        #else
        return WebInspectorPreference.isOn()
        #endif
    }

    // MARK: Layout

    private func buildContent() {
        guard let content = window?.contentView else { return }
        webView.translatesAutoresizingMaskIntoConstraints = false
        content.addSubview(webView)
        occlusionCover.translatesAutoresizingMaskIntoConstraints = false
        occlusionCover.isHidden = true
        content.addSubview(occlusionCover)

        overlay.material = .underWindowBackground
        overlay.blendingMode = .behindWindow
        overlay.state = .active
        overlay.translatesAutoresizingMaskIntoConstraints = false
        content.addSubview(overlay)

        spinner.style = .spinning
        spinner.controlSize = .regular
        statusLabel.alignment = .center
        statusLabel.textColor = .secondaryLabelColor
        statusLabel.font = .systemFont(ofSize: 13)
        statusLabel.preferredMaxLayoutWidth = 460
        statusLabel.isSelectable = true
        retryButton.target = self
        retryButton.action = #selector(retryPage(_:))
        retryButton.bezelStyle = .rounded
        retryButton.keyEquivalent = "\r"
        let title = NSTextField(labelWithString: session.displayName)
        title.font = .systemFont(ofSize: 20, weight: .semibold)
        let stack = NSStackView(views: [title, spinner, statusLabel, retryButton])
        stack.orientation = .vertical
        stack.alignment = .centerX
        stack.spacing = 14
        stack.translatesAutoresizingMaskIntoConstraints = false
        overlay.addSubview(stack)

        localBanner.material = .hudWindow
        localBanner.blendingMode = .withinWindow
        localBanner.state = .active
        localBanner.wantsLayer = true
        localBanner.layer?.cornerRadius = 10
        localBanner.isHidden = true
        localBanner.translatesAutoresizingMaskIntoConstraints = false
        localBannerLabel.font = .systemFont(ofSize: 12)
        localBannerLabel.textColor = .labelColor
        localBannerLabel.lineBreakMode = .byWordWrapping
        localBannerLabel.preferredMaxLayoutWidth = 520
        let bannerStack = NSStackView(views: [localBannerLabel])
        bannerStack.orientation = .horizontal
        bannerStack.alignment = .centerY
        bannerStack.spacing = 10
        bannerStack.translatesAutoresizingMaskIntoConstraints = false
        localBanner.addSubview(bannerStack)
        content.addSubview(localBanner)

        // The hung-page prompt: native, so it still answers when the page's thread is stuck.
        hangBanner.material = .hudWindow
        hangBanner.blendingMode = .withinWindow
        hangBanner.state = .active
        hangBanner.wantsLayer = true
        hangBanner.layer?.cornerRadius = 10
        hangBanner.isHidden = true
        hangBanner.translatesAutoresizingMaskIntoConstraints = false
        let hangLabel = NSTextField(labelWithString: "页面无响应 · 终端和 Agent 仍在远程上运行")
        hangLabel.font = .systemFont(ofSize: 12)
        hangLabel.textColor = .labelColor
        let hangButton = NSButton(title: "重新载入", target: self, action: #selector(reloadHungPage(_:)))
        hangButton.bezelStyle = .rounded
        hangButton.controlSize = .small
        let hangStack = NSStackView(views: [hangLabel, hangButton])
        hangStack.orientation = .horizontal
        hangStack.alignment = .centerY
        hangStack.spacing = 12
        hangStack.translatesAutoresizingMaskIntoConstraints = false
        hangBanner.addSubview(hangStack)
        content.addSubview(hangBanner)

        // Native drag strips over the page's title bar area: the left one
        // around the traffic lights, the middle one over the centered third.
        // The page keeps both free of controls (window.loomNative tells it the sizes).
        for strip in [dragLeft, dragMiddle] {
            strip.translatesAutoresizingMaskIntoConstraints = false
            content.addSubview(strip)
        }

        NSLayoutConstraint.activate([
            webView.leadingAnchor.constraint(equalTo: content.leadingAnchor),
            webView.trailingAnchor.constraint(equalTo: content.trailingAnchor),
            webView.topAnchor.constraint(equalTo: content.topAnchor),
            webView.bottomAnchor.constraint(equalTo: content.bottomAnchor),
            occlusionCover.leadingAnchor.constraint(equalTo: content.leadingAnchor),
            occlusionCover.trailingAnchor.constraint(equalTo: content.trailingAnchor),
            occlusionCover.topAnchor.constraint(equalTo: content.topAnchor),
            occlusionCover.bottomAnchor.constraint(equalTo: content.bottomAnchor),
            overlay.leadingAnchor.constraint(equalTo: content.leadingAnchor),
            overlay.trailingAnchor.constraint(equalTo: content.trailingAnchor),
            overlay.topAnchor.constraint(equalTo: content.topAnchor),
            overlay.bottomAnchor.constraint(equalTo: content.bottomAnchor),
            stack.centerXAnchor.constraint(equalTo: overlay.centerXAnchor),
            stack.centerYAnchor.constraint(equalTo: overlay.centerYAnchor),
            stack.widthAnchor.constraint(lessThanOrEqualToConstant: 480),

            dragLeft.leadingAnchor.constraint(equalTo: content.leadingAnchor),
            dragLeft.topAnchor.constraint(equalTo: content.topAnchor),
            dragLeft.widthAnchor.constraint(equalToConstant: Self.titlebarLeftInset),
            dragLeft.heightAnchor.constraint(equalToConstant: Self.titlebarHeight),
            dragMiddle.centerXAnchor.constraint(equalTo: content.centerXAnchor),
            dragMiddle.topAnchor.constraint(equalTo: content.topAnchor),
            dragMiddle.widthAnchor.constraint(equalTo: content.widthAnchor, multiplier: 1.0 / 3.0),
            dragMiddle.heightAnchor.constraint(equalToConstant: Self.titlebarHeight),

            localBanner.centerXAnchor.constraint(equalTo: content.centerXAnchor),
            localBanner.bottomAnchor.constraint(equalTo: content.bottomAnchor, constant: -16),
            localBanner.leadingAnchor.constraint(greaterThanOrEqualTo: content.leadingAnchor, constant: 16),
            localBanner.trailingAnchor.constraint(lessThanOrEqualTo: content.trailingAnchor, constant: -16),
            localBanner.widthAnchor.constraint(lessThanOrEqualToConstant: 700),
            hangBanner.centerXAnchor.constraint(equalTo: content.centerXAnchor),
            hangBanner.topAnchor.constraint(equalTo: content.topAnchor, constant: Self.titlebarHeight + 8),
            hangStack.leadingAnchor.constraint(equalTo: hangBanner.leadingAnchor, constant: 14),
            hangStack.trailingAnchor.constraint(equalTo: hangBanner.trailingAnchor, constant: -14),
            hangStack.topAnchor.constraint(equalTo: hangBanner.topAnchor, constant: 8),
            hangStack.bottomAnchor.constraint(equalTo: hangBanner.bottomAnchor, constant: -8),
            bannerStack.leadingAnchor.constraint(equalTo: localBanner.leadingAnchor, constant: 12),
            bannerStack.trailingAnchor.constraint(equalTo: localBanner.trailingAnchor, constant: -12),
            bannerStack.topAnchor.constraint(equalTo: localBanner.topAnchor, constant: 8),
            bannerStack.bottomAnchor.constraint(equalTo: localBanner.bottomAnchor, constant: -8),
        ])
    }

    /// MAC-04: a loaded page stays readable and copyable while the session
    /// reconnects; the status goes to the page's title-bar strip (with
    /// 「重新连接」 when `retry`) and the page refuses writes until the link is
    /// live. Only a window without a page, or a page being replaced, gets the
    /// full-window overlay.
    private func showStatus(_ text: String, busy: Bool, retry: Bool, hostID: UUID? = nil) {
        let target = hostID ?? self.hostID
        guard !pageLoaded else {
            pageStatusHosts.insert(target)
            evaluate(NativeBridge.shellStatus(text, busy: busy, retry: retry, hostID: target))
            return
        }
        guard target == self.hostID else { return }
        showOverlay(text, busy: busy, retry: retry)
    }

    private func clearPageStatus(hostID: UUID? = nil) {
        let target = hostID ?? self.hostID
        guard pageStatusHosts.remove(target) != nil else { return }
        evaluate(NativeBridge.shellStatus(nil, hostID: target))
    }

    private func showOverlay(_ text: String, busy: Bool, retry: Bool) {
        clearOcclusionSnapshot()
        overlay.isHidden = false
        statusLabel.stringValue = text
        spinner.isHidden = !busy
        if busy { spinner.startAnimation(nil) } else { spinner.stopAnimation(nil) }
        retryButton.isHidden = !retry
    }

    // MARK: Session wiring

    /// The window shows this session: its browser tabs live in the window, and
    /// the session's callbacks reach the window. Only the page host's session
    /// drives the overlay and the page load; every other host reports through the
    /// host list the page shows.
    func bind(_ session: HostSession) {
        guard !closed, bound[session.hostID] == nil, let content = window?.contentView else { return }
        let id = session.hostID
        bound[id] = session
        let tabs = BrowserTabsController(hostID: id, page: webView)
        tabs.hostName = { [weak self] in self?.hostName(id) ?? "远程" }
        tabs.attach(container: content)
        browsers[id] = tabs
        installCallbacks(session, isPage: id == hostID)
        session.attach(tabs: tabs)
        // The notification switches are the window's (see notifySettings): a
        // host bound later starts with the page host's pair unless it has its own.
        if id != hostID {
            AttentionCenter.shared.adoptNotificationSettings(AttentionCenter.shared.notificationSettings(host: hostID), host: id)
        }
        // A host bound after the page loaded (just paired): the page learns its
        // browser state, among it the third-party cookie policy of its store, now.
        if pageLoaded {
            session.pageDidLoad()
            tabs.push()
        }
        // A background pass that met an older loomd waited for a window to ask
        // about the upgrade. The window is here now.
        if session.isOnline, session.core.upgradeDeferred { session.startIfNeeded() }
        scheduleHostsPush()
    }

    /// Nothing of any host is on screen in this window any more (a new document,
    /// minimized, obscured, closed). One window shows every host, so every bound
    /// host's visible set of this window goes.
    private func clearVisibleAgents() {
        for id in bound.keys { AttentionCenter.shared.clearVisible(host: id, window: ObjectIdentifier(self)) }
    }

    /// A host was removed: its browser and callbacks go; the page learns from the
    /// next host list.
    func unbind(_ id: UUID) {
        guard id != hostID, let session = bound.removeValue(forKey: id) else { return }
        clearPageStatus(hostID: id)
        sheetPrompts.abort(tag: id)
        retireApprovalClient(id)
        AttentionCenter.shared.clearVisible(host: id, window: ObjectIdentifier(self))
        browsers.removeValue(forKey: id)?.shutdown()
        session.detach()
        if focusedHost == id { setFocusedHost(hostID) }
        updateTitle()
        scheduleHostsPush()
    }

    private func installCallbacks(_ session: HostSession, isPage: Bool) {
        let id = session.hostID
        session.onChange = { [weak self] in self?.sessionChanged(id) }
        session.onEvaluate = { [weak self] js in self?.evaluate(js) }
        session.onRTT = { [weak self] ms in self?.pushRTT(ms, hostID: id) }
        session.onBrowserFailure = { [weak self] in self?.showBrowserHostFailure(id) }
        session.onNotes = { [weak self] notes in self?.showNotes(notes, host: id) }
        session.confirmUpgrade = { [weak self] live in await self?.confirmPtydUpgrade(live, host: id) ?? false }
        session.confirmDowngrade = { [weak self] skew in await self?.confirmDowngrade(skew, host: id) ?? false }
        session.onBackgroundStatus = { [weak self] text in
            guard let self, !self.closed, self.pageLoaded else { return }
            if let text { self.showStatus(text, busy: true, retry: false, hostID: id) } else { self.clearPageStatus(hostID: id) }
        }
        guard isPage else { return }
        session.onStatus = { [weak self] text, busy, retry in
            guard let self, !self.closed else { return }
            self.showStatus(text, busy: busy, retry: retry)
        }
        session.onBeginConnect = { [weak self] in
            guard let self else { return }
            self.pageRecovery.connecting()
            // A kept page keeps answering notification clicks and shell
            // requests; a page that will be replaced holds them until the new
            // document is ready.
            guard !self.pageLoaded else { return }
            self.attention.suspend(); self.pageCalls.suspend()
            self.overlay.isHidden = false
        }
        session.onPage = { [weak self] port, token in
            guard let self, !self.closed else { return }
            let changed = self.pageCredential?.requiresReauth(port: port, token: token) ?? true
            switch self.pageRecovery.afterConnect(credentialChanged: changed) {
            case .navigate:
                self.load()
            case .keep:
                // Same cookie, same server code: the page follows the live
                // link by itself (its sockets reconnect on link live). A
                // stopped transport parked notification clicks; this document
                // takes them again.
                self.clearPageStatus()
                self.attention.ready(self.webView)
                self.session.pageDidLoad()
            case .waitForNavigation:
                // The hello's reload is replacing this document: parked
                // clicks wait for the new one's didFinish (BG1-14).
                break
            }
        }
        session.onHello = { [weak self] hello in
            guard let self, self.pageRecovery.serverHello(hello), self.session.token != nil else { return }
            self.reloadForServerCode()
        }
        session.onLocalEndpoint = { [weak self] endpoint in
            guard let self, !self.closed else { return }
            // The page's HttpOnly auth cookie still belongs to the old
            // port/token; navigate once with the verified credential.
            // Same-credential transient recovery keeps layout and drafts.
            let changed = self.pageCredential?.requiresReauth(for: endpoint) ?? true
            let codeChanged = self.pageRecovery.localEndpoint(endpoint)
            if codeChanged || self.pageRecovery.shouldLoadAfterRecovery(credentialChanged: changed) { self.load() }
        }
        session.onTransportNotice = { [weak self] text in
            // The page keeps its view and waits for the live link; only a page
            // that never loaded shows the overlay (showStatus decides).
            guard let self, !self.closed else { return }
            self.showStatus(text, busy: true, retry: false)
        }
        session.onTransportStopped = { [weak self] in self?.attention.suspend(); self?.pageCalls.suspend() }
        session.onBanner = { [weak self] text in self?.showLocalBanner(text) }
    }

    private func sessionChanged(_ id: UUID) {
        guard !closed else { return }
        if bound[id]?.isOnline != true || bound[id]?.link != .live { retireApprovalClient(id) }
        if id == focusedHost { updateTitle() }
        if id == hostID, session.isOnline, pageLoaded { overlay.isHidden = true }
    }

    /// The title names the host the page is showing, as the old per-host windows
    /// did: "<workspace> — <host>". When the page moves to another host, the
    /// other hosts' native browser views leave the screen even if the page did
    /// not send their hide frame.
    private func setFocusedHost(_ id: UUID) {
        guard focusedHost != id else { return }
        focusedHost = id
        let others = BrowserFocus.hostsToYield(focused: id, all: Array(browsers.keys))
        for other in others { browsers[other]?.yieldPage() }
    }

    private func updateTitle() {
        let name = bound[focusedHost]?.displayName ?? session.displayName
        window?.title = pageTitle.isEmpty ? "Argo — \(name)" : "\(pageTitle) — \(name)"
    }

    /// One host-list push per turn however many sessions changed.
    private func scheduleHostsPush() {
        guard !hostsPushPending else { return }
        hostsPushPending = true
        Task { @MainActor [weak self] in
            guard let self else { return }
            self.hostsPushPending = false
            guard !self.closed else { return }
            self.evaluate(NativeBridge.hosts(HostSessionCenter.shared.hostRows()))
        }
    }

    /// The page should show this host (menu bar row, notification, attention).
    /// The request waits if the page has not booted: its listener is registered
    /// during boot, which is after `didFinish`.
    func focusHost(_ id: UUID, ws: String? = nil) {
        guard !closed, bound[id] != nil else { return }
        pendingNavigation.focusHost(id, ws: ws)
        flushShellNavigation()
    }

    /// The page should open this settings category.
    func openSettings(_ section: String) {
        guard !closed else { return }
        pendingNavigation.openSettings(section)
        flushShellNavigation()
    }

    /// Delivers what waited for the page, host switch first, then settings.
    /// Focus itself is driven only by the page's `setTitle`/`browserFrame`: this
    /// must not move `focusedHost` before the page has accepted the request.
    private func flushShellNavigation() {
        guard pageLoaded, !closed, !pendingNavigation.isEmpty else { return }
        let pending = pendingNavigation.take()
        if let focus = pending.focus {
            deliverShellEvent(NativeBridge.focusHost(focus.hostID, ws: focus.ws)) { [weak self] delivered in
                guard let self, !delivered, !self.closed else { return }
                self.pendingNavigation.restoreFocus(focus)
            }
        }
        if let settings = pending.settings {
            deliverShellEvent(NativeBridge.openSettings(settings)) { [weak self] delivered in
                guard let self, !delivered, !self.closed else { return }
                self.pendingNavigation.restoreSettings(settings)
            }
        }
    }

    /// Runs a `loom:native` event after the page boot, not merely after its
    /// document loaded. A failed delivery (the page navigated while waiting)
    /// goes back to the queue and is retried at the next `didFinish`.
    private func deliverShellEvent(_ event: String, delivered: @escaping (Bool) -> Void) {
        webView.callAsyncJavaScript(NativeBridge.afterBoot(event), arguments: [:],
                                    in: nil, in: .page) { result in
            switch result {
            case .success: delivered(true)
            case .failure: delivered(false)
            }
        }
    }

    private func showLocalBanner(_ text: String?) {
        localBannerLabel.stringValue = text ?? ""
        localBanner.isHidden = (text?.isEmpty ?? true)
    }

    private func hostName(_ id: UUID) -> String { bound[id]?.displayName ?? "远程" }

    private func showNotes(_ notes: [String], host id: UUID) {
        guard let window, !closed, !notes.isEmpty else { return }
        let alert = NSAlert()
        alert.messageText = "「\(hostName(id))」部分组件没有全部装好"
        alert.informativeText = notes.joined(separator: "\n\n")
        alert.addButton(withTitle: "好")
        alert.beginSheetModal(for: window)
    }

    /// Asks before pushing a bundled loomd; the session can outlive the window,
    /// in which case no upgrade prompt is shown and the existing daemon is used.
    private func confirmPtydUpgrade(_ text: String, host id: UUID) async -> Bool {
        guard window != nil, !closed else { return false }
        let alert = NSAlert()
        alert.alertStyle = .warning
        alert.messageText = "升级会结束「\(hostName(id))」上的终端"
        // UD-02 / D68: name the terminals and Agents the upgrade leaves behind.
        alert.informativeText = text
        // K-3/U154: Return must not perform the destructive action.
        alert.addButton(withTitle: "暂不升级")
        alert.addButton(withTitle: "升级")
        return await showAlert(alert, host: id) { $0 == .alertSecondButtonReturn }
    }

    /// S-1: the dev machine already runs a newer loomd. Pushing this Mac's
    /// copy takes features away from it, and the next Mac that connects will
    /// push the newer one back.
    /// IN-05: the same build from another commit gets the same guarded
    /// dialog with its own wording.
    private func confirmDowngrade(_ skew: LoomdSkew, host id: UUID) async -> Bool {
        guard window != nil, !closed else { return false }
        let alert = NSAlert()
        alert.alertStyle = .warning
        let action: String
        if skew.isSameBuildConflict {
            alert.messageText = "替换「\(hostName(id))」上的 Argo？"
            alert.informativeText = "远程上的 Argo 和这台 Mac 自带的 build 号相同（build \(skew.runningBuild)），"
                + "但来自不同的提交（\(LoomdSkew.short(skew.runningCommit)) → \(LoomdSkew.short(skew.bundledCommit))），多半是另一台 Mac 推送的。"
                + "替换后，那台 Mac 连上时会再询问是否换回，不会自动覆盖。确实要换成这台 Mac 自带的版本时再选「确定替换」。"
            action = "确定替换"
        } else {
            alert.messageText = "降级「\(hostName(id))」上的 Argo？"
            alert.informativeText = "远程上的 Argo 比这台 Mac 自带的新（build \(skew.runningBuild) > \(skew.bundledBuild)）。"
                + "降级会让远程少掉新功能，其他 Mac 连上时还会再升回去。建议先把这台 Mac 上的 Argo 升级到新版本；确实要降级时再选「确定降级」。"
            action = "确定降级"
        }
        // K-3/U154: Return must not perform the destructive action.
        alert.addButton(withTitle: "取消")
        alert.addButton(withTitle: action)
        alert.buttons[0].keyEquivalent = "\r"
        alert.buttons[1].keyEquivalent = ""
        return await showAlert(alert, host: id) { $0 == .alertSecondButtonReturn }
    }

    private func load() {
        guard !closed, let token = session.token,
              let url = URL(string: "http://127.0.0.1:\(session.localPort)/?t=\(token)") else { return }
        retireApprovalDocument()
        // This call replaces the document. A notification click before the new
        // page is ready would run in the old one and be lost with it, so hold
        // it (the new document's `ready` replays it, C1-07).
        attention.suspend()
        pageCalls.suspend()
        // The document that reported visible runs is going away; the new one
        // reports again when it boots.
        clearVisibleAgents()
        if session.host.isLocal {
            pageCredential = LocalRuntimePageCredential(port: session.localPort, token: token)
        }
        // A reconnect may have changed the port/origin; refresh the injected
        // record now so this page starts with the host's latest layout.
        installBootstrapScript()
        // The document is replaced: this is the one case a loaded page is covered.
        showOverlay("正在打开工作区…", busy: true, retry: false)
        reloadGate.reset()
        reloadTimer?.invalidate(); reloadTimer = nil
        handleWatchdog(watchdog.reset(now: Date()))
        // The protocol's own caching is right for every load: index.html is
        // no-cache and every other file sits at a content-hashed URL, so a
        // reload for new server code reads what N3 prefetched.
        pageRecovery.navigationStarted()
        approvalDocument.begin(navigation: webView.load(URLRequest(url: url)), port: session.localPort)
    }

    /// N3: the shown page needs new server code. It first caches the files
    /// that changed (the old page fetches the new index.html and its import
    /// map), and the reload waits while the user types; ReloadGate bounds
    /// both. A page that is not shown reloads at once.
    private func reloadForServerCode() {
        guard pageLoaded else { load(); return }
        if reloadGate.needed(now: Self.uptime()) {
            webView.callAsyncJavaScript("return await (window.loom?.prefetchUpdate?.() ?? false);",
                                        arguments: [:], in: nil, in: .page) { [weak self] _ in
                MainActor.assumeIsolated {
                    self?.reloadGate.prefetchFinished()
                    self?.checkServerReload()
                }
            }
        }
        checkServerReload()
    }

    private func checkServerReload() {
        reloadTimer?.invalidate(); reloadTimer = nil
        guard !closed else { return }
        switch reloadGate.decide(now: Self.uptime(), lastInput: lastKeyInput) {
        case .idle:
            return
        case .reload:
            load()
        case .wait(let until):
            let timer = Timer(timeInterval: max(0.05, until - Self.uptime()), repeats: false) { [weak self] _ in
                MainActor.assumeIsolated { self?.checkServerReload() }
            }
            RunLoop.main.add(timer, forMode: .common)
            reloadTimer = timer
        }
    }

    private nonisolated static func uptime() -> TimeInterval {
        Double(DispatchTime.now().uptimeNanoseconds) / 1_000_000_000
    }

    // MARK: Page watchdog (freeze_s)

    private func startWatchdog() {
        guard watchdogTimer == nil, !closed else { return }
        let timer = Timer(timeInterval: PageWatchdog.interval, repeats: true) { [weak self] _ in MainActor.assumeIsolated { self?.watchdogTick() } }
        // MAC-12: let the system batch this wakeup with others.
        timer.tolerance = PageWatchdog.interval * 0.1
        RunLoop.main.add(timer, forMode: .common)
        watchdogTimer = timer
    }

    /// MAC-12: a window nobody can see does not wake once a second; it could
    /// not be judged anyway (`watchdogActive`). The inactive tick closes what
    /// an incident had open, as a tick while hidden always did.
    private func stopWatchdog() {
        guard let timer = watchdogTimer else { return }
        handleWatchdog(watchdog.tick(now: Date(), active: false))
        timer.invalidate()
        watchdogTimer = nil
    }

    /// Only a visible window with a loaded page and no open JS modal panel can be
    /// judged: a hidden window is throttled on purpose, and alert/confirm/prompt
    /// sheets synchronously block WebContent's JS main thread until dismissed.
    private var watchdogActive: Bool {
        guard !closed, pageLoaded, jsModalPanelCount == 0, let window, webView.url != nil else { return false }
        return window.occlusionState.contains(.visible) && !window.isMiniaturized && !NSApp.isHidden
    }

    private func watchdogTick() {
        handleWatchdog(watchdog.tick(now: Date(), active: watchdogActive))
    }

    private func handleWatchdog(_ actions: [PageWatchdog.Action]) {
        for action in actions {
            switch action {
            case .ping(let id):
                // The handler runs when the page's main thread gets to it. An error means the page
                // ran (and threw); a dead renderer is reset in webViewWebContentProcessDidTerminate.
                webView.evaluateJavaScript("window.loomPing ? window.loomPing() : ''") { [weak self] result, _ in
                    guard let self, !self.closed else { return }
                    self.handleWatchdog(self.watchdog.pong(id: id, now: Date(), state: result as? String))
                }
            case .opened(let incident):
                recordHang(incident)
            case .prompt:
                showHangBanner()
            case .recovered(let incident):
                hideHangBanner()
                recordHang(incident)
                deliverHangReports()
            case .abandoned(let incident):
                hideHangBanner()
                recordHang(incident)
            }
        }
    }

    /// Writes the incident down at once and again when it ends: a page that never comes back, a
    /// rebuilt window or a quit must not take the evidence with it.
    private func recordHang(_ incident: PageWatchdog.Incident) {
        let size = webView.frame.size
        let facts = PageHangStore.WindowFacts(
            visible: window?.occlusionState.contains(.visible) ?? false, key: window?.isKeyWindow ?? false,
            occluded: !(window?.occlusionState.contains(.visible) ?? false),
            webViewWidth: Int(size.width.rounded()), webViewHeight: Int(size.height.rounded()),
            // One page can show any host's browser pane, so count every host's.
            nativeBrowserViews: browsers.values.reduce(0) { $0 + $1.visiblePaneCount },
            scale: Double(window?.backingScaleFactor ?? 1))
        let version = Bundle.main.object(forInfoDictionaryKey: "CFBundleShortVersionString") as? String
        let build = Bundle.main.object(forInfoDictionaryKey: "CFBundleVersion") as? String
        hangStore.save(PageHangStore.Record(incident: incident, window: facts, reloadedByUser: reloadedIncidents.contains(incident.id),
                                            appVersion: [version, build].compactMap { $0 }.joined(separator: " build ")),
                       hostID: hostID)
    }

    /// Hands the page what the shell kept: incidents that have ended, and any left over from an earlier
    /// run of the app. The page uploads each and answers with `hangReportsAck`.
    private func deliverHangReports() {
        guard pageLoaded, !closed else { return }
        let open = watchdog.incident?.id
        let ready = hangStore.pending(hostID: hostID).filter { $0.incident.endedAt != nil || $0.incident.id != open }
        if !ready.isEmpty { evaluate(NativeBridge.hangReports(ready)) }
    }

    private func showHangBanner() {
        guard !closed, let content = window?.contentView else { return }
        content.addSubview(hangBanner, positioned: .above, relativeTo: nil) // above any native browser view added since
        hangBanner.isHidden = false
    }

    private func hideHangBanner() { hangBanner.isHidden = true }

    /// 「重新载入」: a new window for the same host, which means a new web view and a new web content
    /// process. A plain reload would queue behind the very JavaScript that is stuck. The terminals and
    /// Agents live in loomd/ptyd and the layout in the host's layout store, so they come back as they were.
    @objc private func reloadHungPage(_ sender: Any?) {
        if let id = watchdog.incident?.id { reloadedIncidents.insert(id) }
        AppDelegate.shared?.rebuildWindow(for: hostID)
    }

    /// Settings › Agent's 「防止 Mac 休眠」 mode and real assertion state.
    func pushKeepAwake(_ script: String) { evaluate(script) }

    /// FT23-01: another host's page left or came back.
    func pushAway(_ script: String) { evaluate(script) }

    /// FT45-03: the idle-update reminder fired; deliver the toast once to this window.
    func pushAppUpdateIdle(_ script: String) { evaluate(script) }

    /// A page command from outside the page (the menu bar's 「我先走了…」). A
    /// window that is still loading runs it once the page has finished.
    private var pendingPageCommand: String?
    func runPageCommand(_ id: String) {
        guard pageLoaded else { pendingPageCommand = id; return }
        webView.evaluateJavaScript(CommandMenu.script(id, keyDown: false, command: false, control: false))
    }

    // MARK: Host resources (api.md v1.26 item 6)

    /// Pushes the rows for every connected host, ordered by HostStore. If
    /// the page is still loading its script, remember the request and retry
    /// in didFinish rather than waiting for the next 30 s tick.
    func pushHostResources(_ entries: [HostResourceEntry], local: LocalResourceSnapshot?) {
        guard !closed else { return }
        if !pageLoaded { wantsHostResources = true; return }
        wantsHostResources = false
        evaluate(NativeBridge.hostResources(entries, local: local))
    }

    private func evaluate(_ script: String) {
        guard pageLoaded, !closed else { return }
        webView.evaluateJavaScript(script, completionHandler: nil)
    }

    /// Suppresses periodic 15 s RTT JavaScript evaluations while the window is
    /// hidden, minimized, or fully occluded (e.g. display asleep), preventing
    /// unnecessary WebContent process wakeups; cached `lastRTT` values flush
    /// when the window becomes visible again.
    private func pushRTT(_ ms: Int, hostID: UUID) {
        guard !retainedHidden, window?.occlusionState.contains(.visible) == true else { return }
        evaluate(NativeBridge.rtt(ms, hostID: hostID))
    }

    private func flushBoundRTTs() {
        guard pageLoaded, !closed, !retainedHidden else { return }
        for bound in bound.values {
            if let rtt = bound.lastRTT { evaluate(NativeBridge.rtt(rtt, hostID: bound.hostID)) }
        }
    }

    private func showBrowserHostFailure(_ id: UUID) {
        guard !closed, let window else { return }
        let alert = NSAlert()
        alert.messageText = "「\(hostName(id))」的本地浏览器连接已停止"
        alert.informativeText = BrowserReconnectPolicy.exhaustedMessage
        alert.addButton(withTitle: "重试")
        alert.addButton(withTitle: "关闭")
        alert.alertStyle = .warning
        alert.beginSheetModal(for: window) { [weak self] response in
            Task { @MainActor in
                guard let self, response == .alertFirstButtonReturn else { return }
                self.bound[id]?.retryBrowserHost()
            }
        }
    }

    private func installBootstrapScript() {
        // WKUserContentController exposes userScripts/addUserScript/
        // removeAllUserScripts but no removeUserScript. Keep every non-bootstrap
        // script (FileTransferScripts.capture and anything added later), then
        // install exactly one fresh bootstrap before the next navigation.
        let others = userContentController.userScripts.filter { !$0.source.hasPrefix(Self.bootstrapMarker) }
        userContentController.removeAllUserScripts()
        // Every saved host's layout mirror, the host list and the links the shell
        // knows go in before the page's first script, so the first paint already
        // lists every host with its state.
        let saved = HostStore.shared.hosts.map(\.id)
        let layoutBundle = layoutStore.bootstrapBundle(hostIDs: saved)
        let script = WKUserScript(
            source: HostLayoutBootstrap.script(
                hostID: hostID,
                hostLayouts: layoutBundle.layouts,
                hostsJSON: NativeBridge.hostsJSON(HostSessionCenter.shared.hostRows()),
                linksJSON: NativeBridge.linksJSON(bound.values.map(\.linkSnapshot)),
                titlebarHeight: Int(Self.titlebarHeight),
                titlebarLeftInset: Int(Self.titlebarLeftInset),
                build: Self.shellBuild,
                caps: ShellCapability.all,
                layoutState: layoutBundle.states[hostID] ?? layoutStore.fileState(hostID: hostID),
                pageStateJSON: pageStateStore.bootstrapJSON(hostID: hostID),
                layoutStates: layoutBundle.states),
            injectionTime: .atDocumentStart,
            forMainFrameOnly: true)
        userContentController.addUserScript(script)
        for other in others { userContentController.addUserScript(other) }
    }

    var needsLayoutFlush: Bool { pageLoaded && !closed }

    /// Ask the page to save and send an ordered native barrier. AppKit close
    /// and quit wait for this bounded result; the layout handler stays able to
    /// receive the queued saves until `closed` is set after the wait.
    func flushLayout(completion: @escaping (Bool) -> Void) {
        guard needsLayoutFlush else { completion(false); return }
        guard let id = flushCoordinator.begin(completion: completion) else { return }
        let js = "window.__loomFlushLayout && window.__loomFlushLayout(\(jsString(id)))"
        webView.evaluateJavaScript(js) { [weak self] result, error in
            guard let self else { return }
            if error != nil || (result as? Bool) != true {
                self.flushCoordinator.ack(id, ok: false)
            }
        }
    }

    /// The File menu's 重新连接 and the page-load retry button: a new recovery
    /// cycle for the host the page is showing (the local one on the overlay).
    @objc func reconnect(_ sender: Any?) {
        (bound[focusedHost] ?? session).manualReconnect()
    }

    /// The overlay's button is about the page host: the page cannot load without it.
    @objc private func retryPage(_ sender: Any?) {
        session.manualReconnect()
    }

    /// App termination and host removal end the session from
    /// `HostSessionCenter`; the window detaches in `windowWillClose`.
    func forceClose() {
        allowClose = true
        sheetPrompts.abortAll(closing: true)
        retentionTimer?.invalidate(); retentionTimer = nil
        window?.close()
    }

    // MARK: Hide instead of close (MAC-10)

    /// The red button or ⌘⇧W on a loaded page: put the window away and keep
    /// the page, its terminals' streams and the native tabs. Opening the host
    /// again within `WindowRetention.keep` shows it as it was.
    private func hideForReuse() {
        guard let window, !closed else { return }
        retainedHidden = true
        hiddenSince = Date()
        window.isExcludedFromWindowsMenu = true
        window.orderOut(nil)
        clearOcclusionSnapshot()
        // Nothing of this window is on screen: its runs notify again (D54).
        clearVisibleAgents()
        stopWatchdog()
        retentionTimer?.invalidate()
        let keep = WindowRetention.keep(for: PerformanceModeCenter.shared.mode)
        let timer = Timer(timeInterval: keep, repeats: false) { [weak self] _ in
            MainActor.assumeIsolated { self?.endRetention() }
        }
        timer.tolerance = 30
        RunLoop.main.add(timer, forMode: .common)
        retentionTimer = timer
        onHiddenChange?(self)
    }

    private func updateRetentionTimer(for mode: PerformanceMode) {
        guard retainedHidden, !closed else { return }
        retentionTimer?.invalidate()
        retentionTimer = nil
        let elapsed = Date().timeIntervalSince(hiddenSince ?? Date())
        let remaining = WindowRetention.keep(for: mode) - elapsed
        if remaining <= 0 {
            endRetention()
            return
        }
        let timer = Timer(timeInterval: remaining, repeats: false) { [weak self] _ in
            MainActor.assumeIsolated { self?.endRetention() }
        }
        timer.tolerance = min(30, remaining * 0.1)
        RunLoop.main.add(timer, forMode: .common)
        retentionTimer = timer
    }

    /// Opened again: an ordinary window from here on.
    func revealIfHidden() {
        guard retainedHidden else { return }
        retainedHidden = false
        hiddenSince = nil
        retentionTimer?.invalidate(); retentionTimer = nil
        window?.isExcludedFromWindowsMenu = false
        startWatchdog()
        onHiddenChange?(self)
    }

    /// The keep time is over, or memory is short: the close the user asked for.
    func endRetention() {
        guard retainedHidden else { return }
        forceClose()
    }

    // MARK: Placement (MAC-09)

    private func rescueFrame() {
        guard let window, !closed, !window.styleMask.contains(.fullScreen) else { return }
        let screens = NSScreen.screens
        guard let frame = WindowPlacement.rescue(frame: window.frame, screens: screens.map(\.visibleFrame),
                                                 main: screens.first?.visibleFrame) else {
            invalidateMismatchedOcclusionSnapshot()
            return
        }
        window.setFrame(frame, display: true)
        invalidateMismatchedOcclusionSnapshot()
    }

    /// A window that was in full screen when it was last seen goes back into it.
    func restoreFullScreen() {
        guard let window, UserDefaults.standard.bool(forKey: WindowPlacement.fullScreenKey(host: hostID)),
              !window.styleMask.contains(.fullScreen) else { return }
        window.toggleFullScreen(nil)
    }

    // MARK: Memory pressure (MAC-11)

    /// Returns what was released, for the log line.
    func relieveMemory(_ level: MemoryPressureLevel, mode: PerformanceMode? = nil) -> String {
        let mode = mode ?? PerformanceModeCenter.shared.mode
        if MemoryPressurePlan.clearsOcclusionSnapshot(level, mode: mode) && (retainedHidden || occlusionCover.isHidden) {
            clearOcclusionSnapshot()
        }
        var done: [String] = []
        for relief in MemoryPressurePlan.reliefs(level, mode: mode) {
            switch relief {
            case .sleepIdleBrowserTabs(let idle):
                let n = browsers.values.reduce(0) { $0 + $1.sleepTabs(hiddenFor: idle) }
                if n > 0 { done.append("让 \(n) 个长时间没看的网页标签休眠") }
            case .notifyPage:
                if let data = try? JSONSerialization.data(withJSONObject: MemoryPressurePlan.pageMessage(level)) {
                    evaluate("window.dispatchEvent(new CustomEvent('loom:native',{detail:\(String(decoding: data, as: UTF8.self))}))")
                }
            case .releaseHiddenWindows:
                break // AppDelegate ends hidden windows; a window does not end itself here
            }
        }
        return done.joined(separator: "、")
    }

    /// Back in front: refresh the existing window surface and probe the link
    /// (3 s); the session rebuilds only if the link is dead.
    func windowDidBecomeKey(_ notification: Notification) {
        revealIfHidden()
        pushWindowKey(true)
        requestDisplayRecovery()
        revealOcclusionSurface()
        guard pageLoaded, Date().timeIntervalSince(lastForegroundProbe) > 2 else { return }
        lastForegroundProbe = Date()
        for bound in bound.values { bound.probe() }
    }

    func windowDidResignKey(_ notification: Notification) {
        pushWindowKey(false)
        captureOcclusionSnapshotIfVisible()
    }

    /// Tell the page whether this window is key. The page uses it together
    /// with document.hasFocus() to decide which view owns a shared terminal's
    /// geometry: a native browser pane can hold the first responder and make
    /// hasFocus false without this window (the user's client) going away.
    /// FT16-03: what macOS allows for Argo's notifications, for 设置 › 通知.
    func pushNotifyAuth(_ permission: NotificationPermission) {
        evaluate(NativeBridge.notifyAuth(permission))
    }

    /// FT16-03 ③: true when a loaded, visible page took the one-time hint.
    func showNotifyDroppedHint() -> Bool {
        guard pageLoaded, !closed, !retainedHidden, window?.isVisible == true else { return false }
        evaluate(NativeBridge.notifyDropped())
        return true
    }

    private func pushWindowKey(_ key: Bool) {
        evaluate(NativeBridge.windowFocus(key))
    }

    // MARK: Window visibility

    /// Every reveal signal funnels into one AppKit display request on the
    /// next main-actor turn for the dirty views. It never navigates,
    /// reconnects, resizes, toggles responders or evaluates page script.
    ///
    /// Whether this reaches WKWebView's remote layers or recovers a missing
    /// GPU surface is unverified; see docs/mac-window-visibility.md.
    private func requestDisplayRecovery() {
        guard !closed, pageLoaded, displayRecoveryTask == nil else { return }
        displayRecoveryTask = Task { @MainActor [weak self] in
            guard let self else { return }
            self.displayRecoveryTask = nil
            guard !Task.isCancelled, !self.closed, self.pageLoaded,
                  let window = self.window, !window.isMiniaturized, window.isVisible else { return }
            self.webView.needsDisplay = true
            for tabs in self.browsers.values { tabs.markVisibleViewsNeedsDisplay() }
            window.contentView?.needsDisplay = true
            window.displayIfNeeded()
        }
    }

    private func handleWorkspaceWake() {
        guard !closed, !retainedHidden, let window, !window.isMiniaturized,
              window.occlusionState.contains(.visible) else { return }
        requestDisplayRecovery()
        revealOcclusionSurface()
    }

    private func currentOcclusionMeta() -> OcclusionSnapshotMeta? {
        guard let window else { return nil }
        let bounds = webView.bounds
        guard bounds.width > 1, bounds.height > 1 else { return nil }
        return OcclusionSnapshotMeta(
            size: CGSize(width: bounds.width.rounded(), height: bounds.height.rounded()),
            scale: window.backingScaleFactor,
            appearance: NSApp.effectiveAppearance.name.rawValue,
            fullScreen: window.styleMask.contains(.fullScreen)
        )
    }

    private func invalidateMismatchedOcclusionSnapshot() {
        guard occlusionSnapshotImage != nil || !occlusionCover.isHidden else { return }
        guard let meta = occlusionSnapshotMeta, meta == currentOcclusionMeta() else {
            clearOcclusionSnapshot()
            return
        }
    }

    private func cancelOcclusionSnapshotTask() {
        occlusionSnapshotSeq &+= 1
        occlusionSnapshotTask?.cancel()
        occlusionSnapshotTask = nil
        occlusionSnapshotInFlightVisible = false
    }

    private func cancelOcclusionReveal() {
        occlusionRevealEpoch &+= 1
        occlusionRevealTimerTask?.cancel()
        occlusionRevealTimerTask = nil
        if occlusionRevealHoldingRender {
            occlusionRevealHoldingRender = false
            releaseOcclusionRender()
        }
    }

    private func captureOcclusionSnapshotIfVisible() {
        guard !closed, pageLoaded, !retainedHidden, overlay.isHidden,
              window?.occlusionState.contains(.visible) == true else { return }
        captureOcclusionSnapshot(onlyWhenEmpty: false)
    }

    private func captureOcclusionSnapshot(onlyWhenEmpty: Bool, forceRefresh: Bool = false) {
        guard !closed, pageLoaded, !retainedHidden, overlay.isHidden,
              let startMeta = currentOcclusionMeta() else { return }
        if onlyWhenEmpty && occlusionSnapshotImage != nil && occlusionSnapshotMeta == startMeta { return }
        if !forceRefresh && !occlusionSnapshotStale
            && Date().timeIntervalSince(occlusionSnapshotAt) < 1.0
            && occlusionSnapshotImage != nil && occlusionSnapshotMeta == startMeta {
            return
        }
        let visibleAtStart = window?.occlusionState.contains(.visible) == true
        if occlusionSnapshotTask != nil {
            if onlyWhenEmpty { return }
            if occlusionSnapshotInFlightVisible && !forceRefresh { return }
            cancelOcclusionSnapshotTask()
        }
        occlusionSnapshotSeq &+= 1
        let seq = occlusionSnapshotSeq
        occlusionSnapshotInFlightVisible = visibleAtStart
        let bounds = CGRect(origin: webView.bounds.origin, size: webView.bounds.size)
        let width = max(1, Int(bounds.width))
        let browserSurfaces = browsers.values.flatMap { $0.visibleBrowserSurfaces() }
        let containerFlipped = window?.contentView?.isFlipped ?? false
        occlusionSnapshotTask = Task { @MainActor [weak self] in
            defer {
                if let self, self.occlusionSnapshotSeq == seq {
                    self.occlusionSnapshotTask = nil
                    self.occlusionSnapshotInFlightVisible = false
                }
            }
            @MainActor func isStillValid(_ controller: LoomWindowController) -> Bool {
                !Task.isCancelled
                    && !controller.closed
                    && controller.pageLoaded
                    && !controller.retainedHidden
                    && controller.overlay.isHidden
                    && controller.occlusionSnapshotSeq == seq
                    && controller.currentOcclusionMeta() == startMeta
            }
            guard let self, isStillValid(self) else { return }
            let config = WKSnapshotConfiguration()
            config.afterScreenUpdates = false
            config.snapshotWidth = NSNumber(value: width)
            guard let snap = try? await self.webView.takeSnapshot(configuration: config),
                  isStillValid(self),
                  let baseCG = snap.cgImage(forProposedRect: nil, context: nil, hints: nil) else { return }
            let baseDark = await Self.runDetachedCancellable {
                guard !Task.isCancelled else { return true }
                return Self.isUniformDarkFrame(baseCG)
            }
            guard isStillValid(self), !baseDark else { return }
            var cg = baseCG
            var incompleteBrowserOverlays = false
            if !browserSurfaces.isEmpty {
                var overlays: [OcclusionBrowserOverlay] = []
                for surface in browserSurfaces {
                    guard isStillValid(self) else { return }
                    guard !surface.view.isHidden, !surface.view.parked, surface.view.superview != nil else { continue }
                    if let sleepImg = surface.sleepCoverImage,
                       let scg = sleepImg.cgImage(forProposedRect: nil, context: nil, hints: nil) {
                        overlays.append(OcclusionBrowserOverlay(
                            cg: scg,
                            frame: surface.frameInContainer,
                            holes: surface.overlayHolesInView,
                            viewHeight: surface.viewHeight,
                            viewFlipped: surface.viewFlipped,
                            checkUniformDark: false
                        ))
                    } else {
                        let subCfg = WKSnapshotConfiguration()
                        subCfg.afterScreenUpdates = false
                        subCfg.snapshotWidth = NSNumber(value: max(1, Int(surface.frameInContainer.width)))
                        let subSnap = try? await surface.view.takeSnapshot(configuration: subCfg)
                        guard isStillValid(self) else { return }
                        if let subSnap,
                           let scg = subSnap.cgImage(forProposedRect: nil, context: nil, hints: nil) {
                            overlays.append(OcclusionBrowserOverlay(
                                cg: scg,
                                frame: surface.frameInContainer,
                                holes: surface.overlayHolesInView,
                                viewHeight: surface.viewHeight,
                                viewFlipped: surface.viewFlipped,
                                checkUniformDark: true
                            ))
                        }
                    }
                }
                guard isStillValid(self) else { return }
                let expectedCount = browserSurfaces.count
                let capturedOverlays = overlays
                let composited: (image: CGImage?, incomplete: Bool) = await Self.runDetachedCancellable {
                    var valid: [OcclusionBrowserOverlay] = []
                    valid.reserveCapacity(capturedOverlays.count)
                    for overlay in capturedOverlays {
                        if Task.isCancelled { return (nil, true) }
                        if overlay.checkUniformDark && Self.isUniformDarkFrame(overlay.cg) {
                            continue
                        }
                        valid.append(overlay)
                    }
                    if Task.isCancelled { return (nil, true) }
                    var incomplete = valid.count < expectedCount
                    guard !valid.isEmpty else {
                        return (baseCG, incomplete)
                    }
                    if let merged = Self.compositeBrowserSnapshots(
                        base: baseCG,
                        baseBounds: bounds,
                        containerFlipped: containerFlipped,
                        overlays: valid
                    ) {
                        return (merged, incomplete)
                    }
                    incomplete = true
                    return (baseCG, incomplete)
                }
                guard isStillValid(self), let resultCG = composited.image else { return }
                cg = resultCG
                incompleteBrowserOverlays = composited.incomplete
            }
            let visibleNow = self.window?.occlusionState.contains(.visible) == true
            if !visibleNow && self.occlusionSnapshotImage != nil && (onlyWhenEmpty || (incompleteBrowserOverlays && self.occlusionSnapshotMeta == startMeta)) {
                return
            }
            self.occlusionSnapshotImage = cg
            self.occlusionSnapshotMeta = startMeta
            self.occlusionSnapshotAt = Date()
            self.occlusionSnapshotStale = false
            if !visibleNow {
                self.occlusionCover.show(cg)
            }
        }
    }

    private func enterOccludedState() {
        cancelOcclusionReveal()
        guard !closed, pageLoaded, !retainedHidden, overlay.isHidden else { return }
        invalidateMismatchedOcclusionSnapshot()
        if let cg = occlusionSnapshotImage {
            occlusionCover.show(cg)
            if occlusionSnapshotStale {
                captureOcclusionSnapshot(onlyWhenEmpty: false, forceRefresh: true)
            }
        } else {
            captureOcclusionSnapshot(onlyWhenEmpty: true)
        }
    }

    private func holdOcclusionRender() {
        let preferences = webView.configuration.preferences
        if occlusionSchedulingHolds == 0 {
            occlusionSchedulingPrevious = preferences.inactiveSchedulingPolicy
            preferences.inactiveSchedulingPolicy = .none
        }
        occlusionSchedulingHolds += 1
    }

    private func releaseOcclusionRender() {
        guard occlusionSchedulingHolds > 0 else { return }
        occlusionSchedulingHolds -= 1
        if occlusionSchedulingHolds == 0, let previous = occlusionSchedulingPrevious {
            webView.configuration.preferences.inactiveSchedulingPolicy = previous
            occlusionSchedulingPrevious = nil
        }
    }

    private func revealOcclusionSurface() {
        guard !closed else { return }
        if !pageLoaded || !overlay.isHidden {
            clearOcclusionSnapshot()
            return
        }
        invalidateMismatchedOcclusionSnapshot()
        cancelOcclusionReveal()
        let isKeyInitially = window?.isKeyWindow == true
        if isKeyInitially || !occlusionSnapshotInFlightVisible {
            cancelOcclusionSnapshotTask()
        }
        let epoch = occlusionRevealEpoch
        holdOcclusionRender()
        occlusionRevealHoldingRender = true
        let budgetNs: UInt64 = isKeyInitially ? 350_000_000 : 1_600_000_000
        let jsTimeoutMs = isKeyInitially ? 300 : 1400
        occlusionRevealTimerTask = Task { @MainActor [weak self] in
            try? await Task.sleep(nanoseconds: budgetNs)
            guard !Task.isCancelled, let self, !self.closed, self.occlusionRevealEpoch == epoch else { return }
            self.cancelOcclusionReveal()
            let keyNow = self.window?.isKeyWindow == true
            if keyNow {
                self.cancelOcclusionSnapshotTask()
                self.occlusionCover.hide()
                self.occlusionSnapshotImage = nil
                self.occlusionSnapshotMeta = nil
                self.occlusionSnapshotStale = false
            } else if isKeyInitially && self.window?.isVisible == true && self.window?.isMiniaturized == false {
                self.occlusionCover.hide()
            }
        }
        Task { @MainActor [weak self] in
            guard let self, !self.closed, self.occlusionRevealEpoch == epoch else { return }
            let res = try? await self.webView.callAsyncJavaScript(
                "return window.__loomRepaintSurface ? !!(await window.__loomRepaintSurface(\(jsTimeoutMs))) : true;",
                arguments: [:], in: nil, contentWorld: .page)
            let repainted = (res as? Bool) == true
            guard !self.closed, self.occlusionRevealEpoch == epoch else { return }
            let keyNow = self.window?.isKeyWindow == true
            let visibleNow = self.window?.occlusionState.contains(.visible) == true
            if keyNow {
                self.cancelOcclusionReveal()
                self.cancelOcclusionSnapshotTask()
                self.occlusionCover.hide()
                self.occlusionSnapshotImage = nil
                self.occlusionSnapshotMeta = nil
                self.occlusionSnapshotStale = false
                return
            }
            guard visibleNow, repainted else {
                self.cancelOcclusionReveal()
                return
            }
            let probe = WKSnapshotConfiguration()
            probe.afterScreenUpdates = true
            probe.snapshotWidth = 64
            let snap = try? await self.webView.takeSnapshot(configuration: probe)
            guard !self.closed, self.occlusionRevealEpoch == epoch else { return }
            self.cancelOcclusionReveal()
            if self.window?.isKeyWindow == true {
                self.cancelOcclusionSnapshotTask()
                self.occlusionCover.hide()
                self.occlusionSnapshotImage = nil
                self.occlusionSnapshotMeta = nil
                self.occlusionSnapshotStale = false
                return
            }
            guard self.window?.occlusionState.contains(.visible) == true,
                  let cg = snap?.cgImage(forProposedRect: nil, context: nil, hints: nil),
                  !Self.isUniformDarkFrame(cg) else { return }
            self.occlusionCover.hide()
            self.occlusionSnapshotStale = true
        }
    }

    private func clearOcclusionSnapshot() {
        cancelOcclusionSnapshotTask()
        cancelOcclusionReveal()
        while occlusionSchedulingHolds > 0 { releaseOcclusionRender() }
        occlusionSnapshotImage = nil
        occlusionSnapshotMeta = nil
        occlusionSnapshotStale = false
        occlusionCover.clear()
    }

    private struct OcclusionBrowserOverlay: Sendable {
        let cg: CGImage
        let frame: CGRect
        let holes: [CGRect]
        let viewHeight: CGFloat
        let viewFlipped: Bool
        let checkUniformDark: Bool
    }

    private static func runDetachedCancellable<T: Sendable>(
        _ operation: @escaping @Sendable () -> T
    ) async -> T {
        let work = Task.detached(priority: .userInitiated, operation: operation)
        return await withTaskCancellationHandler {
            await work.value
        } onCancel: {
            work.cancel()
        }
    }

    nonisolated private static func compositeBrowserSnapshots(
        base: CGImage,
        baseBounds: CGRect,
        containerFlipped: Bool,
        overlays: [OcclusionBrowserOverlay]
    ) -> CGImage? {
        guard !Task.isCancelled,
              baseBounds.width > 1, baseBounds.height > 1,
              let space = base.colorSpace ?? CGColorSpace(name: CGColorSpace.sRGB),
              let ctx = CGContext(data: nil, width: base.width, height: base.height,
                                  bitsPerComponent: 8, bytesPerRow: base.width * 4,
                                  space: space, bitmapInfo: CGImageAlphaInfo.premultipliedLast.rawValue) else { return nil }
        let fullRect = CGRect(x: 0, y: 0, width: base.width, height: base.height)
        ctx.draw(base, in: fullRect)
        let sx = CGFloat(base.width) / baseBounds.width
        let sy = CGFloat(base.height) / baseBounds.height
        for item in overlays {
            if Task.isCancelled { return nil }
            let f = item.frame
            let cgY = containerFlipped ? (baseBounds.height - f.maxY) : f.minY
            let dest = CGRect(x: f.minX * sx, y: cgY * sy, width: f.width * sx, height: f.height * sy)
            ctx.saveGState()
            if !item.holes.isEmpty {
                let path = CGMutablePath()
                path.addRect(fullRect)
                for hole in item.holes {
                    let hyInViewBottom = item.viewFlipped ? (item.viewHeight - hole.maxY) : hole.minY
                    let holeRect = CGRect(
                        x: dest.minX + hole.minX * sx,
                        y: dest.minY + hyInViewBottom * sy,
                        width: hole.width * sx,
                        height: hole.height * sy
                    )
                    path.addRect(holeRect)
                }
                ctx.addPath(path)
                ctx.clip(using: .evenOdd)
            }
            ctx.draw(item.cg, in: dest)
            ctx.restoreGState()
        }
        guard !Task.isCancelled else { return nil }
        return ctx.makeImage()
    }

    /// Rejects an already-purged all-black/transparent surface so a stale dark
    /// capture can never overwrite a valid UI snapshot.
    nonisolated private static func isUniformDarkFrame(_ cg: CGImage) -> Bool {
        let w = 16, h = 16
        guard cg.width > 0, cg.height > 0,
              let space = CGColorSpace(name: CGColorSpace.sRGB),
              let ctx = CGContext(data: nil, width: w, height: h, bitsPerComponent: 8, bytesPerRow: w * 4,
                                  space: space, bitmapInfo: CGImageAlphaInfo.premultipliedLast.rawValue),
              let ptr = ctx.data?.assumingMemoryBound(to: UInt8.self) else { return false }
        ctx.draw(cg, in: CGRect(x: 0, y: 0, width: w, height: h))
        let r0 = ptr[0], g0 = ptr[1], b0 = ptr[2], a0 = ptr[3]
        var allTransparent = true
        var maxDiff = 0
        for i in 0..<(w * h) {
            let off = i * 4
            let r = ptr[off], g = ptr[off + 1], b = ptr[off + 2], a = ptr[off + 3]
            if a > 8 { allTransparent = false }
            let d = max(abs(Int(r) - Int(r0)), max(abs(Int(g) - Int(g0)), max(abs(Int(b) - Int(b0)), abs(Int(a) - Int(a0)))))
            if d > maxDiff { maxDiff = d }
        }
        return allTransparent || maxDiff <= 2
    }

    // MARK: Commands

    /// Forwards a menu shortcut to the page. When the page does not handle the
    /// command, the system default runs instead (Cmd+W closes the window).
    @objc func runWebCommand(_ sender: NSMenuItem) {
        guard let id = sender.representedObject as? String else { return }
        if let input = window?.firstResponder as? NSTextInputClient, input.hasMarkedText() { return }
        guard pageLoaded else {
            fallback(id)
            return
        }
        let event = NSApp.currentEvent
        let js = CommandMenu.script(id, keyDown: event?.type == .keyDown,
                                    command: event?.modifierFlags.contains(.command) == true,
                                    control: event?.modifierFlags.contains(.control) == true,
                                    browserFocus: browsers.values.lazy.compactMap { $0.commandFocus(for: self.window?.firstResponder) }.first)
        webView.evaluateJavaScript(js) { [weak self] result, error in
            if error != nil || (result as? Bool) != true { self?.fallback(id) }
        }
    }

    /// A request from the Dock menu or the Services menu. It runs once the
    /// page has booted (a window opened for it is still loading), in the
    /// window's own page; nothing is sent to an Agent from here.
    func requestPage(_ call: PageCall) {
        if let call = pageCalls.offer(call) { perform(call) }
    }

    private func perform(_ call: PageCall) {
        guard !closed else { return }
        // Wait for the page's own boot (workspace and context read) before a
        // command that needs a context; bounded so a broken page answers.
        let boot = """
        if (document.documentElement.dataset.ready !== '1') {
            await new Promise((resolve) => {
                let done = false;
                const finish = () => {
                    if (done) return;
                    done = true;
                    clearTimeout(timer);
                    observer.disconnect();
                    resolve();
                };
                const observer = new MutationObserver(() => {
                    if (document.documentElement.dataset.ready === '1') finish();
                });
                const timer = setTimeout(finish, 15000);
                observer.observe(document.documentElement, { attributes: true, attributeFilter: ['data-ready'] });
                if (document.documentElement.dataset.ready === '1') finish();
            });
        }
        """
        let js: String
        let args: [String: Any]
        switch call {
        case .command(let id):
            js = boot + " return window.loom?.command?.(id) === true;"
            args = ["id": id]
            webView.callAsyncJavaScript(js, arguments: args, in: nil, in: .page) { [weak self] result in
                guard let self, !self.closed else { return }
                switch result {
                case .success(let handled): if (handled as? Bool) != true { self.fallback(id) }
                case .failure(let error): self.showPageCallError(error.localizedDescription)
                }
            }
            return
        case .draft(let text):
            js = boot + " if (typeof window.loom?.draft !== 'function') throw new Error('远程上的 Argo 版本较旧，还不能接收「服务」菜单的文字，请先升级'); return await window.loom.draft(text);"
            args = ["text": text]
        }
        webView.callAsyncJavaScript(js, arguments: args, in: nil, in: .page) { [weak self] result in
            guard let self, !self.closed else { return }
            if case .failure(let error) = result { self.showPageCallError(error.localizedDescription) }
        }
    }

    private func showPageCallError(_ text: String) {
        guard let window else { return }
        let alert = NSAlert()
        alert.messageText = "没有完成"
        alert.informativeText = text
        alert.addButton(withTitle: "好")
        alert.beginSheetModal(for: window)
    }

    private func fallback(_ id: String) {
        if id == "closeTab" { window?.performClose(nil) }
        // FT8-01: a page from before the built-in 使用说明 (FT8-05) has no such command.
        if id == "userGuide" { showPageCallError("这台远程上的 Argo 还没有内置使用说明，升级远程上的 Argo 组件后再打开。") }
    }

    private func jsString(_ text: String) -> String {
        let data = (try? JSONSerialization.data(withJSONObject: [text])) ?? Data("[\"\"]".utf8)
        return String(decoding: data, as: UTF8.self) + "[0]"
    }

    func validateMenuItem(_ item: NSMenuItem) -> Bool {
        if item.action == #selector(runWebCommand(_:)) { return true }
        if item.action == #selector(reconnect(_:)) { return !(bound[focusedHost] ?? session).isConnecting }
        return true
    }

    // MARK: Native bridge

    /// Install one editor credential and tell the page only after the store
    /// accepted it: the iframe must not start before its first request would
    /// authenticate. The page waits for `editorCookie` with the same hostID and
    /// origin; a failure carries a message and no credential.
    private func installEditorCookie(_ credentials: EditorCredentials) {
        guard credentials.origin != "http://127.0.0.1:\(session.localPort)" else {
            evaluate(EditorCookieScript.event(hostID: credentials.hostID, credentials: nil, ok: false,
                                              message: "编辑器来源不能是本地页面"))
            return
        }
        let install = EditorCookieInstall(cookie: credentials.cookie)
        var properties: [HTTPCookiePropertyKey: Any] = [
            .domain: install.domain,
            .path: install.path,
            .name: install.name,
            .value: install.value,
            .expires: install.expires,
        ]
        if install.httpOnly { properties[HTTPCookiePropertyKey("HttpOnly")] = "TRUE" }
        #if os(macOS)
        switch install.sameSite {
        case .strict: properties[.sameSitePolicy] = HTTPCookieStringPolicy.sameSiteStrict
        case .lax: properties[.sameSitePolicy] = HTTPCookieStringPolicy.sameSiteLax
        case .none: break
        }
        #endif
        // `install.secure` is false, so no `.secure` key is ever set.
        guard let cookie = HTTPCookie(properties: properties) else {
            evaluate(EditorCookieScript.event(hostID: credentials.hostID, credentials: nil, ok: false,
                                              message: "无法生成远程编辑器 Cookie"))
            return
        }
        webView.configuration.websiteDataStore.httpCookieStore.setCookie(cookie) { [weak self] in
            DispatchQueue.main.async {
                self?.evaluate(EditorCookieScript.event(hostID: credentials.hostID, credentials: credentials, ok: true))
            }
        }
    }

    /// Deletes the editor credential for one retired E_host. Cookies are not
    /// port-scoped, so the name (which contains the port) is the identity; the
    /// server has already invalidated the value by closing the listener.
    private func deleteEditorCookie(_ origin: String) {
        guard let port = URL(string: origin)?.port else { return }
        let name = "loom_editor_\(port)"
        let store = webView.configuration.websiteDataStore.httpCookieStore
        store.getAllCookies { cookies in
            for cookie in cookies where cookie.name == name && cookie.domain == "127.0.0.1" {
                store.delete(cookie, completionHandler: nil)
            }
        }
    }

    /// The optional sound group in notifySettings/notifySettingsQuery. New pages
    /// send all four fields together; an old page sends none and must not reset
    /// choices already stored by the shell. Malformed groups are rejected.
    private func pageNotificationSounds(_ body: [String: Any]) -> (settings: AgentNotificationSettings, present: Bool)? {
        let keys = ["needsYouSound", "needsYouVolume", "doneSound", "doneVolume"]
        guard keys.contains(where: { body[$0] != nil }) else { return (.init(), false) }
        guard let needsRaw = body["needsYouSound"] as? String, let doneRaw = body["doneSound"] as? String,
              let needsSound = AgentNotificationSound(rawValue: needsRaw), let doneSound = AgentNotificationSound(rawValue: doneRaw),
              let needsVolume = body["needsYouVolume"] as? Int, let doneVolume = body["doneVolume"] as? Int,
              (0...100).contains(needsVolume), (0...100).contains(doneVolume) else { return nil }
        return (AgentNotificationSettings(needsYouSound: needsSound, needsYouVolume: needsVolume,
                                          doneSound: doneSound, doneVolume: doneVolume), true)
    }

    private func retireApprovalClient(_ id: UUID) {
        approvalEpochs[id, default: 0] += 1
        approvalClients.removeValue(forKey: id)?.close()
    }

    private func retireApprovalDocument() {
        approvalDocument.invalidate()
        retireApprovalClients()
    }

    private func retireApprovalClients() {
        for id in Array(approvalClients.keys) { retireApprovalClient(id) }
    }

    /// WebKit supplies the full frame request and binds this reply to the
    /// caller. Only a committed workspace document from our native load has
    /// approval authority; other same-origin documents do not.
    func userContentController(_ controller: WKUserContentController, didReceive message: WKScriptMessage,
                               replyHandler: @escaping (Any?, String?) -> Void) {
        let origin = message.frameInfo.securityOrigin
        let frameRequest = message.frameInfo.request
        guard !closed, message.name == "loomApproval", message.webView === webView, controller === userContentController,
              LayoutBridgePolicy.accepts(isMainFrame: message.frameInfo.isMainFrame, scheme: origin.protocol,
                                         host: origin.host, originPort: origin.port, localPort: session.localPort),
              approvalDocument.accepts(frameRequest: frameRequest, documentURL: webView.url, localPort: session.localPort),
              let body = message.body as? [String: Any], let request = NativeAgentApprovalRequest(body: body),
              let target = bound[request.hostID], target.isOnline, target.link == .live, let token = target.token else {
            replyHandler(NativeAgentApprovalReply.error(403, "审批需要当前 Argo 用户页面和已连接的目标宿主").message, nil)
            return
        }
        let port = target.localPort
        if let previous = approvalClients[request.hostID], !previous.matches(port: port, token: token) {
            retireApprovalClient(request.hostID)
        }
        let client = approvalClients[request.hostID] ?? NativeAgentApprovalClient(hostID: request.hostID, port: port, token: token)
        approvalClients[request.hostID] = client
        let document = approvalDocument.epoch
        let epoch = approvalEpochs[request.hostID, default: 0]
        Task { [weak self, weak target] in
            let reply = await client.decide(request) { [weak self, weak target] in
                guard let self, let target else { return false }
                return !self.closed && self.approvalDocument.epoch == document && self.approvalEpochs[request.hostID, default: 0] == epoch
                    && self.approvalDocument.accepts(frameRequest: frameRequest, documentURL: self.webView.url, localPort: self.session.localPort)
                    && self.bound[request.hostID] === target && target.isOnline && target.link == .live && target.localPort == port && target.token == token
            }
            replyHandler(reply.message, nil)
        }
    }

    func userContentController(_ controller: WKUserContentController, didReceive message: WKScriptMessage) {
        // Only the page the local loomd serves may use the bridge.
        let origin = message.frameInfo.securityOrigin
        guard !closed,
              LayoutBridgePolicy.accepts(isMainFrame: message.frameInfo.isMainFrame, scheme: origin.protocol,
                                         host: origin.host, originPort: origin.port, localPort: session.localPort),
              let body = message.body as? [String: Any], let type = body["type"] as? String else { return }
        // The host this message is about. A message without one, or with one that
        // is not shown here, gets no host: it is never handed to the local host.
        let target = HostRoute.target(body["hostID"], known: Set(bound.keys))
        let routed = target.flatMap { bound[$0] }
        switch type {
        case "artifact":
            if let routed, let token = routed.token { artifacts.handle(body, port: routed.localPort, token: token) }
        case "browserFrame", "browserOverlay", "browserControl", "browserInspect", "browser", "browserCookies", "browserDownloads", "browserSleep", "browserDark", "browserLockAccess":
            routeBrowser(type, body, host: target)
        case "away":
            // FT23-01: this page's 「我先走了」 or its return. The hold is per
            // Mac; every other host's page leaves or comes back with it.
            guard let request = AwayRequest(body: body) else { return }
            KeepAwakeCenter.shared.setAway(request.on && request.keepAwake)
            AppDelegate.shared?.relayAway(NativeBridge.away(request), from: self)
        case "keepAwake":
            // One page reports every online host it knows, so this is not a
            // host-routed operation. The window itself owns the contribution.
            guard let request = KeepAwakeRequest(body: body) else { return }
            switch request {
            case .mode(let mode): KeepAwakeCenter.shared.setMode(mode)
            case .page(let page): KeepAwakeCenter.shared.update(self, page: page)
            }
        case "fileDrag", "fileTransfer", "fileTransferCancel":
            guard let target else { return }
            FileTransferCenter.shared.handle(type, body: body, host: target) { [weak self] message in
                self?.evaluate(FileTransferCenter.script(message))
            }
        case "fileDownload":
            FileTransferCenter.shared.download(body, host: target, hostName: routed?.displayName ?? "远程", window: window) { [weak self] message in
                self?.evaluate(FileTransferCenter.script(message))
            }
        case "pastedPath":
            FileTransferCenter.shared.pastedPath(body, host: target, isLocal: routed?.isLocal ?? true) { [weak self] message in
                self?.evaluate(FileTransferCenter.script(message))
            }
        case "pastedPathUpload":
            FileTransferCenter.shared.uploadPastedPath(body, host: target, isLocal: routed?.isLocal ?? true, hostName: routed?.displayName ?? "远程", window: window) { [weak self] message in
                self?.evaluate(FileTransferCenter.script(message))
            }
        case "notify":
            guard let routed else { return }
            let title = (body["title"] as? String) ?? "Argo"
            let text = (body["body"] as? String) ?? ""
            Notifier.post(title: String(title.prefix(200)), body: String(text.prefix(1000)), hostName: routed.displayName, hostID: routed.hostID)
        case "visibleAgents":
            // D54: the page says which runs are on screen in this focused
            // window. One window shows one host at a time: the runs are the
            // named host's, and every other host has nothing on screen here.
            // The shell suppresses their Agent notifications; closing or
            // minimizing the window clears the set.
            guard let target else { return }
            if retainedHidden { clearVisibleAgents(); return }
            let runs = Set((body["runs"] as? [String]) ?? [])
            let terminals = Set((body["terminals"] as? [String]) ?? [])
            for other in bound.keys where other != target {
                AttentionCenter.shared.clearVisible(host: other, window: ObjectIdentifier(self))
            }
            AttentionCenter.shared.setVisible(runs, terminals: terminals, host: target,
                                              window: ObjectIdentifier(self))
        case "notifySettings":
            // The notification settings are the window's, as in the window per
            // host: one page shows them for every host it lists, so they apply
            // to every bound host (N-2: the page cannot single one out).
            let needsYou = (body["needsYou"] as? Bool) ?? true
            let done = (body["done"] as? Bool) ?? true
            let asking = (body["asking"] as? Bool) ?? true
            let reply = (body["reply"] as? Bool) ?? true
            guard let sounds = pageNotificationSounds(body) else { return }
            for id in bound.keys {
                var settings = AttentionCenter.shared.notificationSettings(host: id)
                settings.needsYou = needsYou; settings.done = done; settings.asking = asking; settings.reply = reply
                if sounds.present { settings.applySounds(from: sounds.settings) }
                AttentionCenter.shared.setNotificationSettings(settings, host: id)
            }
        case "notifySoundPreview":
            guard let target, let kind = AgentNotificationKind(rawValue: (body["kind"] as? String) ?? ""), kind != .error else { return }
            let choice = AttentionCenter.shared.notificationSettings(host: target).sound(for: kind)
            Notifier.preview(sound: choice.sound, volume: choice.volume)
        case "notifyTest":
            guard let routed, let kind = AgentNotificationKind(rawValue: (body["kind"] as? String) ?? "") else { return }
            Notifier.test(kind: kind, settings: AttentionCenter.shared.notificationSettings(host: routed.hostID),
                          hostName: routed.displayName, hostID: routed.hostID)
        case "nextAttention":
            guard let target else { return }
            let current = (body["current"] as? String).map { "\(target.uuidString)/\($0)" }
            AttentionCenter.shared.focusNext(current: current, from: target, activate: false)
        case "agentNotice":
            // N-6/R2-3: a page event (automatic continuation stopped) is
            // posted by the shell under its fixed id, event identity and
            // visible/withdraw rules.
            guard let target, let kind = body["kind"] as? String, let run = body["run"] as? String else { return }
            if kind == AgentExternalNoticeKind.scmBuild.rawValue {
                // FT108-01: `at` is the build id, the text comes with it.
                AttentionCenter.shared.scmBuildNotice(run: run, build: (body["at"] as? String) ?? "",
                                                      ok: (body["ok"] as? Bool) ?? false,
                                                      title: (body["title"] as? String) ?? "SCM 编译",
                                                      body: (body["body"] as? String) ?? "", host: target)
                return
            }
            AttentionCenter.shared.agentNotice(kind: kind, run: run, at: (body["at"] as? String) ?? "", host: target)
        case "terminalSignal":
            // D58/R2-2: a hand-started CLI's waiting/done signal of the named
            // host's terminal; the shell chooses the switch and applies the
            // same notification rules.
            guard let target, let signal = TerminalSignalMessage(body: body) else { return }
            AttentionCenter.shared.terminalSignal(signal, host: target)
        case "openNotificationSettings":
            // FT16-03: 设置 › 通知 「打开系统设置」, straight to Argo's row.
            let id = Bundle.main.bundleIdentifier ?? ""
            if let url = URL(string: "x-apple.systempreferences:com.apple.Notification-Settings-extension?id=\(id)") {
                NSWorkspace.shared.open(url)
            }
        case "shortcutOverrides":
            // feat/custom-shortcuts: the page's id → key map rebuilds the one
            // app-level menu. App-level state, so the focused window's page
            // owns it and every bound window shares the result.
            ShortcutOverrideStore.shared.apply(raw: body["overrides"])
        case "notifySettingsQuery":
            // R2-4: the page proposes its localStorage values at boot; an
            // existing shell value wins. Every bound host adopts them; the
            // page host's settings are the authoritative answer.
            var proposed = AgentNotificationSettings(needsYou: (body["needsYou"] as? Bool) ?? true,
                                                     done: (body["done"] as? Bool) ?? true,
                                                     asking: (body["asking"] as? Bool) ?? true,
                                                     reply: (body["reply"] as? Bool) ?? true)
            guard let sounds = pageNotificationSounds(body) else { return }
            if sounds.present { proposed.applySounds(from: sounds.settings) }
            for id in bound.keys where id != hostID {
                var seed = AttentionCenter.shared.notificationSettings(host: id)
                seed.needsYou = proposed.needsYou; seed.done = proposed.done; seed.asking = proposed.asking; seed.reply = proposed.reply
                if sounds.present { seed.applySounds(from: proposed) }
                AttentionCenter.shared.adoptNotificationSettings(seed, host: id)
            }
            let settings = AttentionCenter.shared.adoptNotificationSettings(proposed, host: hostID)
            evaluate("window.dispatchEvent(new CustomEvent('loom:native',{detail:{type:'notifySettings',needsYou:\(settings.needsYou),done:\(settings.done),asking:\(settings.asking),reply:\(settings.reply),needsYouSound:'\(settings.needsYouSound.rawValue)',needsYouVolume:\(settings.needsYouVolume),doneSound:'\(settings.doneSound.rawValue)',doneVolume:\(settings.doneVolume)}}))")
        case "clipboardWrite":
            writeClipboard(body)
        case "clipboardImage":
            answerClipboardImage(body)
        case "screenCapture":
            captureScreen(body)
        case "openExternal":
            if let raw = body["url"] as? String {
                if let url = URL(string: raw), ["http", "https"].contains(url.scheme?.lowercased() ?? "") {
                    // X5/N1: a dev machine's loopback belongs to that machine.
                    // Three outcomes; a loopback we cannot forward is refused,
                    // never handed to this Mac's default browser. A loopback
                    // from a message naming no known host is nobody's: it is
                    // not opened on this Mac either (U159).
                    if routed == nil, BrowserEgress.isLoopback(url) { return }
                    switch BrowserEgress.systemOpen(url: url, remote: routed.map { !$0.isLocal } ?? false) {
                    case .notRemoteLoopback:
                        NSWorkspace.shared.open(url)
                    case .forward(let target):
                        routed?.openWorkspacePort(target.port, path: target.path, secure: target.secure)
                    case .refused(let reason):
                        if let routed { reportSystemOpenRefusal(reason, hostID: routed.hostID, url: url) }
                    }
                } else if raw == "~" || raw.hasPrefix("~/") || raw.hasPrefix("/") {
                    // D39: local mode has no embedded editor; file links use
                    // the Mac's default application. Only absolute/~ paths are
                    // handed to NSWorkspace, never custom URL schemes. A path of a
                    // dev machine is not a path on this Mac, so only the local
                    // host's workspaces may ask.
                    guard routed?.isLocal == true else { return }
                    let expanded = (raw as NSString).expandingTildeInPath
                    if expanded.hasPrefix("/") { NSWorkspace.shared.open(URL(fileURLWithPath: expanded)) }
                }
            }
        case "openInAppsQuery":
            // 「在 Mac 上打开」: which of the preset/custom apps this Mac has.
            guard let id = (body["id"] as? NSNumber)?.intValue else { return }
            enqueueOpenInApps(id: id) {
                (OpenInAppService.catalog(), nil)
            }
        case "openInAppsSave":
            // 设置 › 外部 App: the whole custom list, validated before storing.
            guard let id = (body["id"] as? NSNumber)?.intValue else { return }
            let drafts = OpenInAppService.parseDrafts((body["apps"] as? [[String: Any]]) ?? [])
            enqueueOpenInApps(id: id, allowAfterClose: true) {
                do {
                    return (try OpenInAppService.save(drafts: drafts), nil)
                } catch {
                    return (OpenInAppService.catalog(), error.localizedDescription)
                }
            }
        case "openInApp":
            // The path belongs to the named host; a remote host is matched to
            // the user's ssh config alias, a local one opens on this Mac.
            guard let id = (body["id"] as? NSNumber)?.intValue else { return }
            guard let host = HostRoute.target(body["hostID"], known: Set(bound.keys)) else {
                evaluate(OpenInAppMessage.result(id: id, ok: false, message: "找不到这台主机（可能已删除）；刷新后再试"))
                return
            }
            let appID = (body["appId"] as? String) ?? ""
            let paths = ((body["paths"] as? [Any]) ?? []).compactMap { $0 as? String }
            let line = (body["line"] as? NSNumber)?.intValue
            Task { @MainActor [weak self] in
                do {
                    try await OpenInAppService.open(appID: appID, paths: paths, line: line, hostID: host)
                    self?.evaluate(OpenInAppMessage.result(id: id, ok: true))
                } catch {
                    self?.evaluate(OpenInAppMessage.result(id: id, ok: false, message: error.localizedDescription))
                }
            }
        case "openPort":
            // The page asks for the system browser; this side decides whether
            // localhost is the dev machine itself or needs a tunnel forward.
            guard let routed, let number = body["port"] as? NSNumber, (1...65535).contains(number.intValue) else { return }
            routed.openWorkspacePort(number.intValue,
                                     path: body["path"] as? String,
                                     secure: body["secure"] as? Bool == true)
        case "diagBundle":
            // FT27-01: the palette's 「导出诊断包…」; the shell owns the export.
            DiagExportCenter.shared.request()
        case "setTitle":
            pageTitle = String(((body["title"] as? String) ?? "").prefix(200))
            if let target { setFocusedHost(target) }
            updateTitle()
        case "domainCleanup": // Wake only: the shell reads the confirmed scope from loomd.
            routed?.drainDomainCleanup()
        case "badge":
            guard let target, let routed else { return }
            let waiting = (body["waiting"] as? Int) ?? Int((body["waiting"] as? Double) ?? Double((body["count"] as? Int) ?? 0))
            let error = (body["error"] as? Int) ?? Int((body["error"] as? Double) ?? 0)
            if !routed.supportsNativeAttention { Overview.shared.update(target, waiting: waiting, error: error) }
        case "perfSnapshot":
            // 性能诊断 ping (every 2 s while the page samples): reply at once with
            // this window's own sizes. The page times the answer.
            guard let id = (body["id"] as? NSNumber)?.intValue, let window else { return }
            evaluate(NativeBridge.perfSnapshot(
                id: id, window: window.frame.size, content: window.contentView?.bounds.size ?? .zero,
                webView: webView.frame.size, scale: Double(window.backingScaleFactor),
                screen: window.screen?.frame.size, key: window.isKeyWindow,
                occluded: !window.occlusionState.contains(.visible),
                browserViews: browsers.values.flatMap { $0.viewMetrics() },
                diagnostics: ShellDiagnostics.shared.snapshot()))
        case "pageError":
            // FT27-02: one of the page's script errors, already redacted by the page; the
            // window's own host is stamped here. Appended off the main thread.
            guard let error = body["error"] as? [String: Any],
                  let entry = PageErrorLog.entry(from: error, host: hostID, hostName: session.displayName) else { return }
            PageErrorLog.shared.append(entry)
        case "hangReportsAck":
            // The page has uploaded these incidents to /api/diag/perf; the shell forgets them.
            if let ids = body["ids"] as? [String] { hangStore.remove(ids: Array(ids.prefix(PageHangStore.maxRecords)), hostID: hostID) }
        case "hostResources":
            // The page's visible-only 30 s tick (or its first load). The
            // aggregator coalesces, reads every open tunnel, and pushes back.
            HostResourceCenter.shared.request(from: self)
        case "checkAppUpdate":
            AppUpdateCenter.shared.check(manual: true, reconfirm: true, requestedHost: routed?.isLocal == false ? routed?.hostID : nil)
        case "deviceTools":
            guard let requestID = (body["id"] as? NSNumber)?.intValue, let op = body["op"] as? String else { return }
            let config: [String: Any]? = (body["config"] as? [String: Any]).map {
                ["id": $0["id"] as? String ?? "", "enabled": $0["enabled"] as? Bool ?? false, "path": $0["path"] as? String ?? ""]
            }
            Task { @MainActor [weak self] in
                do {
                    let local = HostStore.shared.hosts.first(where: \.isLocal) ?? LoomHost.local()
                    let endpoint = try await LocalRuntimeCenter.shared.start(hostID: local.id, preferredPort: nil, progress: { _ in })
                    let result = try await DeviceToolsRequest.request(port: endpoint.port, token: endpoint.token, op: op, config: config)
                    if op == "configure" || op == "update" { MacCapCenter.shared.deviceToolsChanged() }
                    if op == "update" || (op == "configure" && config?["id"] as? String == "adb" && config?["enabled"] as? Bool == true) { try await MacCapPhone.restartServer() }
                    self?.evaluate(NativeBridge.deviceTools(id: requestID, result: result))
                } catch {
                    let reason = (error as? Health.Failure)?.reason ?? (error as? MacCapError)?.message ?? error.localizedDescription
                    self?.evaluate(NativeBridge.deviceTools(id: requestID, error: reason))
                }
            }
        case "hostAction":
            // The page asks for what only the shell can do for a host: connect
            // it, reconnect it, pair it, add or remove one.
            HostActions.shared.perform(body["op"] as? String ?? "", host: target, window: window)
        case "hostMetrics":
            // U164/U165: the page's machine monitor shows another host (a
            // remote dev machine or this Mac's own loomd). Relay one GET
            // through that host's own port (its token only goes there). The page owns the cadence: every
            // 5 s while the monitor is open on that host, never otherwise.
            // `what` picks metrics or processes (U166) from a fixed list.
            let id = body["host"] as? String ?? ""
            let requestID = body["requestID"] as? String ?? ""
            let since = (body["since"] as? NSNumber)?.int64Value ?? 0
            let what = body["what"] as? String ?? "metrics"
            let step = (body["step"] as? NSNumber)?.intValue ?? 0
            guard HostMetrics.paths[what] != nil else {
                evaluate(NativeBridge.hostMetrics(host: id, what: what, requestID: requestID, json: nil, error: "不支持的读取"))
                break
            }
            guard let uuid = UUID(uuidString: id),
                  let request = HostSessionCenter.shared.all.first(where: { $0.hostID == uuid })?.metricsRequest else {
                evaluate(NativeBridge.hostMetrics(host: id, what: what, requestID: requestID, json: nil, error: "这台主机没有连接"))
                break
            }
            Task { @MainActor [weak self] in
                let data = await HostMetrics.fetch(port: request.port, token: request.token, what: what, since: since, step: step)
                guard let self else { return }
                // BG46-01: another host reaches this page as numbers only.
                let body = HostMetrics.relayBody(data, own: uuid == self.focusedHost)
                self.evaluate(NativeBridge.hostMetrics(host: id, what: what, requestID: requestID, json: body))
            }
        case "localPorts":
            guard let target, let routed else { return }
            if let remotePort = (body["closeForward"] as? NSNumber)?.intValue { routed.closeForwardedPort(remotePort) }
            if body["disconnect"] as? Bool == true, !routed.isLocal { routed.disconnectByUser() }
            let rows: [[String: Any]] = ArgoLocalPorts.shared.listening(host: target).map { entry in
                var row: [String: Any] = ["port":entry.port,"service":entry.owner.service]
                if let name=entry.owner.channel {row["channel"]=name}
                if let port=entry.owner.remotePort {row["remotePort"]=port}
                row["disconnect"] = !routed.isLocal && entry.owner.channel == nil && entry.owner.remotePort == nil
                return row
            }
            if let data = try? JSONSerialization.data(withJSONObject:["type":"localPorts","hostID":target.uuidString.lowercased(),"ports":rows],options:[.sortedKeys]) {
                evaluate(NativeBridge.localPorts(String(decoding:data,as:UTF8.self)))
            }
        case "showConnections":
            // WOW-04: 「连接远程…」 on the page's first-run state.
            AppDelegate.shared?.showHostSettings(nil)
        case "appearance":
            // 界面外观 (设置 › 外观): the whole app's NSAppearance follows the page's setting.
            if let request = AppearanceRequest(body: body) { AppearanceCenter.shared.apply(request) }
        case "performanceMode":
            // 性能模式 (设置 › 终端与显示): high (default) or eco.
            if let request = PerformanceModeRequest(body: body) { PerformanceModeCenter.shared.apply(request) }
        case "presentation":
            // FT124-02: the page's palette command; the state comes back to every window.
            if let on = body["on"] as? Bool { PresentationMode.shared.set(on) }
        case "allowDowngrade":
            // K-3: the status bar's 「降级…」 (or IN-05 「替换…」) entry forgets
            // a remembered decline and runs one new connection cycle, which
            // asks again.
            routed?.allowDowngradeNow()
        case "configExport":
            // FT28-01: the saved host list (no credentials) and every other
            // connected host's export; the page reads its own host itself.
            guard let id = (body["id"] as? NSNumber)?.intValue, let routed else { return }
            exportConfiguration(id: id, currentSession: routed)
        case "layoutSave":
            // The frame/origin/port checks above and the host id here make an
            // untrusted iframe or another origin unable to read or write a
            // host's layout; only a saved host has one. Atomic failure keeps the
            // previous file.
            guard let raw = body["hostID"] as? String, let id = UUID(uuidString: raw), HostStore.shared.host(id) != nil,
                  let snapshot = body["snapshot"] as? [String: Any] else { return }
            // Validation, merge, JSON and the atomic write run on the layout queue; a
            // rejected or failed save reaches the page as `layoutError`, and the next
            // `layoutFlush` barrier waits for every save queued before it.
            layoutWriter.save(hostID: id, snapshot: snapshot, merge: (body["merge"] as? Bool) == true)
        case "pageStateSave":
            // Same origin/frame checks as layoutSave; the window's host, and only
            // the keys `PageStateKeys` lists, reach the store (checked again there).
            guard let host = body["hostID"] as? String,
                  let id = UUID(uuidString: host), bound[id] != nil,
                  let key = body["key"] as? String, PageStateKeys.accepts(key),
                  let at = (body["at"] as? NSNumber)?.int64Value else { return }
            let value = body["value"] as? String
            guard value != nil || body["value"] is NSNull else { return }
            layoutWriter.savePageState(hostID: id, key: key, value: value, at: at)
        case "layoutFlush":
            // Sent after every preceding layoutSave from the page, so this is
            // the ordered acknowledgement normal close/quit waits for.
            guard let raw = body["hostID"] as? String, let id = UUID(uuidString: raw), HostStore.shared.host(id) != nil,
                  let flush = body["flushID"] as? String else { return }
            let pageOK = (body["ok"] as? Bool) ?? false
            layoutWriter.barrier { [weak self] writesOK in
                MainActor.assumeIsolated { _ = self?.flushCoordinator.ack(flush, ok: pageOK && writesOK) }
            }
        default:
            break
        }
    }

    /// Browser messages go to the browser of the host they name. A browser frame
    /// means the page now shows that host's workspace, so the other hosts' native
    /// tab views leave the screen. A page overlay covers every host's views.
    private func routeBrowser(_ type: String, _ body: [String: Any], host: UUID?) {
        switch type {
        case "browserLockAccess":
            if let allow = BrowserAgentAccessStore.requestedAllowWhenLocked(body) {
                BrowserAgentAccess.shared.setAllowWhenLocked(allow)
            }
            evaluate(NativeBridge.browserLockAccess(allowWhenLocked: BrowserAgentAccess.shared.allowWhenLocked))
        case "browserOverlay", "browserDark":
            // Overlay geometry and the page-owned global dark-mode setting
            // apply to every host's native browser in this window.
            for tabs in browsers.values { tabs.handlePage(type, body) }
        default:
            guard let host, let tabs = browsers[host] else { return }
            if type == "browserFrame" {
                setFocusedHost(host)
            }
            tabs.handlePage(type, body)
        }
    }

    // MARK: WKNavigationDelegate

    private static func frameOrigin(_ frame: WKFrameInfo) -> String? {
        let origin = frame.securityOrigin
        return EditorOrigins.origin(protocol: origin.protocol, host: origin.host, port: origin.port)
    }

    func webView(_ webView: WKWebView, decidePolicyFor action: WKNavigationAction) async -> WKNavigationActionPolicy {
        guard let url = action.request.url else { return .cancel }
        let pageOrigin = "http://127.0.0.1:\(session.localPort)"
        let local = EditorOrigins.canonical(pageOrigin)
        let registered = HostSessionCenter.shared.editorFrameOrigins()
        let targetIsMain = action.targetFrame?.isMainFrame ?? true
        // Derive origins from WKFrameInfo.securityOrigin without falling back to
        // request.url, so about:blank children of E_host retain E_host and
        // sandboxed / blob: frames remain opaque (nil).
        let current = action.targetFrame.flatMap(Self.frameOrigin)
        let source = Self.frameOrigin(action.sourceFrame)
        let sourceEditor = source.flatMap { registered.contains($0) ? $0 : nil }
        let currentEditor = current.flatMap { registered.contains($0) ? $0 : nil }

        if url.scheme?.lowercased() == "about" {
            return EditorOrigins.allowsAboutFrame(
                url: url,
                targetIsMainFrame: targetIsMain,
                sourceIsMainFrame: action.sourceFrame.isMainFrame,
                sourceOrigin: source,
                sourceEditor: sourceEditor,
                currentOrigin: current,
                pageOrigin: pageOrigin
            ) ? .allow : .cancel
        }
        // A dev-machine editor frame stays inside its own E_host and never
        // navigates this page. This also keeps it from reaching the local UI.
        if let sourceEditor {
            guard !targetIsMain, current == nil || current == sourceEditor,
                  let destination = EditorOrigins.origin(of: url), destination == sourceEditor else {
                return .cancel
            }
            return .allow
        }
        // A frame already showing E_x may only stay on E_x (about: handled above).
        if let currentEditor {
            guard let destination = EditorOrigins.origin(of: url), destination == currentEditor else { return .cancel }
            return .allow
        }
        // The local UI origin is for the main page and its own same-origin
        // frames only. An editor frame was handled above; any other foreign or
        // opaque frame cannot steer the page or a sibling into the local daemon.
        if url.scheme == "http", url.host == "127.0.0.1", url.port == session.localPort {
            guard let local else { return .cancel }
            if targetIsMain && !NativeApprovalDocument.allowsNavigation(action.request, port: session.localPort, token: session.token) {
                return .cancel
            }
            // The workspace's layout-recovery button uses location.reload().
            // Replace that trusted reload with our own tracked navigation.
            if targetIsMain, action.navigationType == .reload, action.sourceFrame.isMainFrame,
               approvalDocument.accepts(frameRequest: action.sourceFrame.request, documentURL: webView.url, localPort: session.localPort) {
                load()
                return .cancel
            }
            let sameLocal = source == local
            if targetIsMain {
                return (action.sourceFrame.isMainFrame && (source == nil || sameLocal || source == committedLocalOrigin)) ? .allow : .cancel
            }
            return sameLocal ? .allow : .cancel
        }
        // A first `src` set by the main page may fill a fresh subframe with a
        // registered E_host. A subframe may not create or redirect another one
        // into a different host.
        if !targetIsMain,
           EditorOrigins.acceptsFrame(isMainFrame: false, url: url, registered: registered, pageOrigin: pageOrigin) {
            return (action.sourceFrame.isMainFrame && local != nil && source == local) ? .allow : .cancel
        }
        // The page's own <a download href="blob:…"> (保存输出为文件, v1.41)
        // becomes a WKDownload with a save panel instead of being cancelled.
        if url.scheme == "blob", action.shouldPerformDownload,
           action.sourceFrame.isMainFrame, let local, source == local,
           url.absoluteString.hasPrefix("blob:\(local)/") { return .download }
        // FilePane creates inert HTML/PDF blob frames from the trusted page.
        // Only that main page may fill a child; preview frames cannot navigate
        // the main page or create further frames through this exception.
        if FilePreviewNavigation.allowsBlobFrame(url: url, pageOrigin: pageOrigin,
                                                sourceOrigin: source, sourceIsMainFrame: action.sourceFrame.isMainFrame,
                                                targetIsMainFrame: targetIsMain, shouldPerformDownload: action.shouldPerformDownload) {
            return .allow
        }
        if ["http", "https"].contains(url.scheme?.lowercased() ?? ""), action.navigationType == .linkActivated,
           action.sourceFrame.isMainFrame, let local, source == local,
           !EditorOrigins.targetsLocalPort(url, port: session.localPort) {
            openLink(url, action.modifierFlags)
        }
        return .cancel
    }

    func webView(_ webView: WKWebView, navigationAction: WKNavigationAction, didBecome download: WKDownload) { browserDownloads.attach(download, tab: "") }
    func webView(_ webView: WKWebView, navigationResponse: WKNavigationResponse, didBecome download: WKDownload) { browserDownloads.attach(download, tab: "") }

    /// v1.8 links: Cmd/Ctrl+click → a Loom browser tab, Cmd+Option+click (or
    /// no modifier) → the Mac's browser; `loom.browser.swapLinkModifiers` swaps them.
    private func openLink(_ url: URL, _ flags: NSEvent.ModifierFlags, host: UUID? = nil) {
        let targetHost = host ?? focusedHost
        let swap = UserDefaults.standard.bool(forKey: "loom.browser.swapLinkModifiers")
        switch LinkRule.target(command: flags.contains(.command), control: flags.contains(.control), option: flags.contains(.option), swap: swap) {
        case .loom:
            // U159: the target host's own browser only. Another host's browser
            // (this Mac's) would resolve its localhost here.
            browsers[targetHost]?.openUserTab(url)
        case .system, .none:
            // Links in the target host's page (Agent output, diffs) or editor
            // follow the same rule as openExternal; a loopback the tunnel cannot
            // forward is refused instead of reaching this Mac (N1). With no
            // session for the target host nothing is opened rather than treating
            // it as this Mac.
            guard let routed = bound[targetHost] else { return }
            switch BrowserEgress.systemOpen(url: url, remote: !routed.isLocal) {
            case .notRemoteLoopback:
                NSWorkspace.shared.open(url)
            case .forward(let target):
                routed.openWorkspacePort(target.port, path: target.path, secure: target.secure)
            case .refused(let reason):
                reportSystemOpenRefusal(reason, hostID: routed.hostID, url: url)
            }
        }
    }

    func webView(_ webView: WKWebView, didStartProvisionalNavigation navigation: WKNavigation!) {
        approvalDocument.didStart(navigation: navigation)
        retireApprovalClients()
    }

    /// A new document has committed (a reload, a reconnect, or the reload
    /// after a renderer crash): nothing the previous page reported about its
    /// panes or popups is true any more. The page is shared by every host, so
    /// every host's browser forgets it. The new page re-sends its frames.
    func webView(_ webView: WKWebView, didCommit navigation: WKNavigation!) {
        approvalDocument.didCommit(navigation: navigation, url: webView.url)
        if let origin = webView.url.flatMap(EditorOrigins.origin(of:)) {
            committedLocalOrigin = origin
        }
        retireApprovalClients()
        guard !closed else { return }
        KeepAwakeCenter.shared.detach(self)
        for tabs in browsers.values { tabs.pageDidReset() }
    }

    /// A dev machine loopback that cannot be forwarded: show the reason in the
    /// page (a toast), never open this Mac's port (N1/N2).
    private func reportSystemOpenRefusal(_ reason: String, hostID: UUID, url: URL) {
        evaluate(NativeBridge.loopbackRefusal("这个远程本地地址无法经隧道打开：\(reason)", hostID: hostID, url: url.absoluteString))
    }

    func webView(_ webView: WKWebView, didFinish navigation: WKNavigation!) {
        guard !closed else { return }
        pageRecovery.didLoad()
        pageStatusHosts.removeAll() // a new document has no strip
        if pageRecovery.reloadPending { load(); return }
        attention.ready(webView)
        for call in pageCalls.ready() { perform(call) }
        flushShellNavigation()
        // The page learns what it missed while it loaded: every host's link and
        // round trip, the host list, and each host's browser tabs.
        for bound in bound.values {
            bound.pageDidLoad()
            if let rtt = bound.lastRTT { evaluate(NativeBridge.rtt(rtt, hostID: bound.hostID)) }
        }
        evaluate(NativeBridge.hosts(HostSessionCenter.shared.hostRows()))
        if wantsHostResources {
            wantsHostResources = false
            HostResourceCenter.shared.request(from: self)
        }
        evaluate(NativeBridge.presentation(on: PresentationMode.shared.on))
        evaluate(NativeBridge.browserLockAccess(allowWhenLocked: BrowserAgentAccess.shared.allowWhenLocked))
        evaluate(NativeBridge.performanceMode(PerformanceModeCenter.shared.mode))
        if let id = pendingPageCommand { pendingPageCommand = nil; runPageCommand(id) }
        pushWindowKey(window?.isKeyWindow == true)
        if let permission = Notifier.permission { pushNotifyAuth(permission) }
        KeepAwakeCenter.shared.attach(self)
        for tabs in browsers.values { tabs.push() }
        overlay.isHidden = true
        spinner.stopAnimation(nil)
        if window?.occlusionState.contains(.visible) == false {
            enterOccludedState()
        }
        window?.makeFirstResponder(webView)
        deliverHangReports()
    }

    func webView(_ webView: WKWebView, didFailProvisionalNavigation navigation: WKNavigation!, withError error: Error) {
        if approvalDocument.didFail(navigation: navigation) { retireApprovalClients() }
        navigationFailed(error)
    }

    func webView(_ webView: WKWebView, didFail navigation: WKNavigation!, withError error: Error) {
        if approvalDocument.didFail(navigation: navigation) { retireApprovalClients() }
        navigationFailed(error)
    }

    private func navigationFailed(_ error: Error) {
        // A newer load or our own policy cancel supersedes the navigation.
        let nsError = error as NSError
        guard !closed, !(nsError.domain == NSURLErrorDomain && nsError.code == NSURLErrorCancelled) else { return }
        KeepAwakeCenter.shared.detach(self)
        pageRecovery.navigationFailed()
        showStatus("页面打开失败：\(error.localizedDescription)", busy: false, retry: true)
        attention.suspend()
        pageCalls.suspend()
    }

    func webViewWebContentProcessDidTerminate(_ webView: WKWebView) {
        retireApprovalDocument()
        guard !closed else { return }
        KeepAwakeCenter.shared.detach(self)
        // BH-NEXT-08: the document that reported visible runs died with the
        // renderer. A page that is not reloaded (link down, crash loop) shows
        // only a status overlay, so its report must not keep suppressing.
        clearVisibleAgents()
        // The document and its panes died with the renderer; do not leave a
        // native view or a stale popup snapshot over the page that follows.
        for tabs in browsers.values { tabs.pageDidReset() }
        handleWatchdog(watchdog.reset(now: Date()))
        attention.suspend()
        pageCalls.suspend()
        // The page renderer crashed; reload it, the daemon still has every
        // terminal. A page that keeps crashing stops being reloaded.
        if pageRecovery.rendererTerminated() {
            if session.link == .live, session.token != nil {
                load()
            } else {
                var exhausted = false
                if case .reconnectStopped = session.state { exhausted = true }
                showStatus(exhausted ? "连接已停止，请点「重新连接」重新加载工作区。"
                                    : "页面进程已退出，等待连接恢复后重新加载工作区…",
                           busy: !exhausted, retry: exhausted)
            }
        } else {
            showStatus("页面进程在 60 秒内崩溃了 3 次以上，已停止自动重新加载。", busy: false, retry: true)
        }
    }

    /// Reads every other online host's `/api/config/export` in parallel and
    /// answers the page once (ConfigTransfer).
    private func exportConfiguration(id: Int, currentSession: HostSession) {
        let own = currentSession.hostID
        let jobs = HostSessionCenter.shared.orderedSessions.compactMap { other -> (String, Int, String)? in
            guard other.hostID != own, let request = other.metricsRequest else { return nil }
            return (HostStore.shared.host(other.hostID)?.displayName ?? other.displayName, request.port, request.token)
        }
        let hosts = ConfigTransfer.portableHosts(HostStore.shared.hosts)
        let currentName = HostStore.shared.host(own)?.displayName ?? currentSession.displayName
        Task { @MainActor [weak self] in
            var machines: [ConfigTransfer.Machine] = []
            await withTaskGroup(of: (Int, ConfigTransfer.Machine).self) { group in
                for (index, job) in jobs.enumerated() {
                    group.addTask {
                        let (data, error) = await ConfigTransfer.fetch(port: job.1, token: job.2)
                        return (index, ConfigTransfer.Machine(name: job.0, config: data, error: error))
                    }
                }
                var found: [(Int, ConfigTransfer.Machine)] = []
                for await row in group { found.append(row) }
                machines = found.sorted { $0.0 < $1.0 }.map { $0.1 }
            }
            self?.evaluate(ConfigTransfer.script(id: id, currentName: currentName, hosts: hosts, machines: machines))
        }
    }

    // MARK: WKUIDelegate

    /// Main-frame file picker: honors each `<input type="file">` control's
    /// selection flags (Chat attachments, image restore, config import).
    func webView(_ webView: WKWebView, runOpenPanelWith parameters: WKOpenPanelParameters,
                 initiatedByFrame frame: WKFrameInfo) async -> [URL]? {
        guard !closed, frame.isMainFrame, let window else { return nil }
        let panel = NSOpenPanel()
        panel.allowsMultipleSelection = parameters.allowsMultipleSelection
        panel.canChooseDirectories = parameters.allowsDirectories
        panel.canChooseFiles = !parameters.allowsDirectories
        let response = await sheetPrompts.run(
            cancelledResponse: .cancel,
            present: { [weak self, weak window] handle in
                guard let self, !self.closed, let window else {
                    handle.finish(.cancel)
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
        return (!closed && response == .OK) ? panel.urls : nil
    }

    func webView(_ webView: WKWebView, createWebViewWith configuration: WKWebViewConfiguration, for action: WKNavigationAction, windowFeatures: WKWindowFeatures) -> WKWebView? {
        guard let url = action.request.url,
              ["http", "https"].contains(url.scheme?.lowercased() ?? ""),
              !EditorOrigins.targetsLocalPort(url, port: session.localPort) else {
            return nil
        }
        let pageOrigin = "http://127.0.0.1:\(session.localPort)"
        let sourceOrigin = Self.frameOrigin(action.sourceFrame)
        switch EditorOrigins.resolvePopupHost(
            sourceIsMainFrame: action.sourceFrame.isMainFrame,
            sourceOrigin: sourceOrigin,
            pageOrigin: pageOrigin,
            editorHostID: { HostSessionCenter.shared.editorHostID(forOrigin: $0) }
        ) {
        case .focusedHost:
            openLink(url, action.modifierFlags)
        case .editorHost(let targetHost):
            openLink(url, action.modifierFlags, host: targetHost)
        case .reject:
            break
        }
        return nil
    }

    private func jsPanelMessage(_ message: String, initiatedByFrame frame: WKFrameInfo) -> String? {
        EditorOrigins.resolvePanelMessage(
            message,
            sourceOrigin: Self.frameOrigin(frame),
            pageOrigin: "http://127.0.0.1:\(session.localPort)",
            editorHostName: { HostSessionCenter.shared.editorHostName(forOrigin: $0) }
        )
    }

    func webView(_ webView: WKWebView, runJavaScriptAlertPanelWithMessage message: String, initiatedByFrame frame: WKFrameInfo) async {
        guard let text = jsPanelMessage(message, initiatedByFrame: frame) else { return }
        let alert = NSAlert()
        alert.messageText = text
        alert.addButton(withTitle: "好")
        _ = await showJSModalAlert(alert)
    }

    func webView(_ webView: WKWebView, runJavaScriptConfirmPanelWithMessage message: String, initiatedByFrame frame: WKFrameInfo) async -> Bool {
        guard let text = jsPanelMessage(message, initiatedByFrame: frame) else { return false }
        let alert = NSAlert()
        alert.messageText = text
        alert.addButton(withTitle: "确定")
        alert.addButton(withTitle: "取消")
        return await showJSModalAlert(alert) == .alertFirstButtonReturn
    }

    func webView(_ webView: WKWebView, runJavaScriptTextInputPanelWithPrompt prompt: String, defaultText: String?, initiatedByFrame frame: WKFrameInfo) async -> String? {
        guard let text = jsPanelMessage(prompt, initiatedByFrame: frame) else { return nil }
        let alert = NSAlert()
        alert.messageText = text
        let field = NSTextField(frame: NSRect(x: 0, y: 0, width: 320, height: 24))
        field.stringValue = defaultText ?? ""
        alert.accessoryView = field
        alert.addButton(withTitle: "确定")
        alert.addButton(withTitle: "取消")
        alert.window.initialFirstResponder = field
        return await showJSModalAlert(alert) == .alertFirstButtonReturn ? field.stringValue : nil
    }

    private func showJSModalAlert(_ alert: NSAlert) async -> NSApplication.ModalResponse {
        jsModalPanelCount += 1
        if jsModalPanelCount == 1 {
            handleWatchdog(watchdog.tick(now: Date(), active: false))
        }
        defer { jsModalPanelCount = max(0, jsModalPanelCount - 1) }
        return await showAlert(alert)
    }

    private func showAlert(_ alert: NSAlert, host: UUID? = nil) async -> NSApplication.ModalResponse {
        guard let window, !closed else { return .abort }
        return await sheetPrompts.run(
            tag: host,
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

    private func showAlert<T>(_ alert: NSAlert, host: UUID? = nil, transform: (NSApplication.ModalResponse) -> T) async -> T {
        transform(await showAlert(alert, host: host))
    }

    // MARK: NSWindowDelegate

    func windowDidResize(_ notification: Notification) {
        invalidateMismatchedOcclusionSnapshot()
    }

    func windowDidChangeBackingProperties(_ notification: Notification) {
        invalidateMismatchedOcclusionSnapshot()
    }

    func windowWillEnterFullScreen(_ notification: Notification) {
        // No title bar in full screen: give the strip back to the page.
        dragLeft.isHidden = true
        dragMiddle.isHidden = true
        clearOcclusionSnapshot()
    }

    func windowWillExitFullScreen(_ notification: Notification) {
        clearOcclusionSnapshot()
    }

    func windowDidEnterFullScreen(_ notification: Notification) {
        UserDefaults.standard.set(true, forKey: WindowPlacement.fullScreenKey(host: hostID))
        clearOcclusionSnapshot()
        if !closed && window?.occlusionState.contains(.visible) == true {
            requestDisplayRecovery()
            revealOcclusionSurface()
        }
    }

    func windowDidExitFullScreen(_ notification: Notification) {
        dragLeft.isHidden = false
        dragMiddle.isHidden = false
        // Leaving full screen on the way to closing still counts as the user's choice.
        if !closed { UserDefaults.standard.set(false, forKey: WindowPlacement.fullScreenKey(host: hostID)) }
        rescueFrame()
        clearOcclusionSnapshot()
        if !closed && window?.occlusionState.contains(.visible) == true {
            requestDisplayRecovery()
            revealOcclusionSurface()
        }
    }

    /// Visible again after being fully obscured (another Space, a Mission
    /// Control overlay or a full-screen transition).
    func windowDidChangeOcclusionState(_ notification: Notification) {
        guard window?.occlusionState.contains(.visible) == true else {
            // Fully obscured: nothing is being read, so Agent notifications
            // are not suppressed by a stale visibility report.
            enterOccludedState()
            clearVisibleAgents()
            stopWatchdog()
            return
        }
        revealIfHidden()
        startWatchdog()
        requestDisplayRecovery()
        revealOcclusionSurface()
        flushBoundRTTs()
        evaluate("window.__loomPublishVisible && window.__loomPublishVisible()")
    }

    /// Restored from the Dock.
    func windowDidDeminiaturize(_ notification: Notification) {
        requestDisplayRecovery()
        revealOcclusionSurface()
        flushBoundRTTs()
        // The page may have stayed focusable while the window was minimized;
        // ask it to recompute and report which runs are on screen again.
        evaluate("window.__loomPublishVisible && window.__loomPublishVisible()")
    }

    func windowDidMiniaturize(_ notification: Notification) {
        clearVisibleAgents()
    }

    func windowShouldClose(_ sender: NSWindow) -> Bool {
        if allowClose || closed { return true }
        if closeFlushPending { return false }
        closeFlushPending = true
        flushLayout { [weak self] _ in
            Task { @MainActor in
                guard let self else { return }
                self.closeFlushPending = false
                let action = WindowRetention.onClose(
                    forced: false, fullScreen: self.window?.styleMask.contains(.fullScreen) == true,
                    pageLoaded: self.pageLoaded, memoryPressure: MemoryPressureCenter.shared.level,
                    mode: PerformanceModeCenter.shared.mode)
                if action == .hide { self.hideForReuse(); return }
                self.allowClose = true
                self.window?.close()
            }
        }
        return false
    }

    private func enqueueOpenInApps(id: Int, allowAfterClose: Bool = false, work: @escaping @Sendable () -> ([OpenInApp], String?)) {
        let previous = openInAppsTask
        openInAppsSeq &+= 1
        let seq = openInAppsSeq
        openInAppsTask = Task { @MainActor [weak self] in
            await previous?.value
            if !allowAfterClose {
                guard let self, !self.closed else { return }
            }
            let (apps, errorText) = await Task.detached(priority: .userInitiated) {
                work()
            }.value
            guard let self, !self.closed else { return }
            self.evaluate(OpenInAppMessage.catalog(id: id, apps: apps, error: errorText))
            if self.openInAppsSeq == seq { self.openInAppsTask = nil }
        }
    }

    func windowWillClose(_ notification: Notification) {
        closed = true
        openInAppsTask = nil
        sheetPrompts.abortAll(closing: true)
        retireApprovalDocument()
        KeepAwakeCenter.shared.detach(self)
        retainedHidden = false
        retentionTimer?.invalidate(); retentionTimer = nil
        if let screenObserver { NotificationCenter.default.removeObserver(screenObserver) }
        screenObserver = nil
        if let presentationObserver { NotificationCenter.default.removeObserver(presentationObserver) }
        presentationObserver = nil
        if let browserLockAccessObserver { NotificationCenter.default.removeObserver(browserLockAccessObserver) }
        browserLockAccessObserver = nil
        if let appearanceObserver { NotificationCenter.default.removeObserver(appearanceObserver) }
        appearanceObserver = nil
        if let performanceModeObserver { NotificationCenter.default.removeObserver(performanceModeObserver) }
        performanceModeObserver = nil
        if let resignActiveObserver { NotificationCenter.default.removeObserver(resignActiveObserver) }
        resignActiveObserver = nil
        for obs in wakeObservers { NSWorkspace.shared.notificationCenter.removeObserver(obs) }
        wakeObservers.removeAll()
        clearOcclusionSnapshot()
        clearVisibleAgents()
        watchdogTimer?.invalidate()
        watchdogTimer = nil
        reloadTimer?.invalidate(); reloadTimer = nil
        if let keyMonitor { NSEvent.removeMonitor(keyMonitor) }
        keyMonitor = nil
        for case .abandoned(let incident) in watchdog.reset(now: Date()) { recordHang(incident) }
        displayRecoveryTask?.cancel()
        displayRecoveryTask = nil
        artifacts.close()
        browserDownloads.close()
        // Close only detaches the UI: every host session keeps its tunnel,
        // registration, U049 budgets and native capability connections alive.
        for tabs in browsers.values { tabs.shutdown() }
        browsers.removeAll()
        for bound in bound.values { bound.detach() }
        bound.removeAll()
        HostSessionCenter.shared.onHostsChanged = nil
        webView.stopLoading()
        if Self.current === self { Self.current = nil }
        onClose?(self)
    }
}

/// Non-interactive local CALayer surface shown over `WKWebView` solely while
/// the window is occluded, keeping Mission Control / Spaces / Show Desktop
/// thumbnails populated even after WebKit purges idle remote IOSurface tiles.
private final class OcclusionSnapshotView: NSView {
    override init(frame frameRect: NSRect) {
        super.init(frame: frameRect)
        wantsLayer = true
        layer?.contentsGravity = .resize
        setAccessibilityHidden(true)
    }

    required init?(coder: NSCoder) { fatalError() }

    override func hitTest(_ point: NSPoint) -> NSView? { nil }
    override var acceptsFirstResponder: Bool { false }

    func show(_ cg: CGImage) {
        wantsLayer = true
        layer?.contents = cg
        isHidden = false
    }

    func hide() {
        isHidden = true
        layer?.contents = nil
    }

    func clear() {
        isHidden = true
        layer?.contents = nil
    }
}

/// Delivers progress text from background threads to the main actor in
/// order: a late update never overwrites a newer one.
final class StatusRelay: @unchecked Sendable {
    private let lock = NSLock()
    private var posted = 0
    private var shown = 0
    private let target: @MainActor @Sendable (String) -> Void

    init(target: @escaping @MainActor @Sendable (String) -> Void) {
        self.target = target
    }

    func post(_ text: String) {
        lock.lock()
        posted += 1
        let seq = posted
        lock.unlock()
        Task { @MainActor in self.show(seq, text) }
    }

    @MainActor private func show(_ seq: Int, _ text: String) {
        lock.lock()
        let stale = seq <= shown
        if !stale { shown = seq }
        lock.unlock()
        if !stale { target(text) }
    }
}

/// At most one progress update every 200 ms.
final class ProgressThrottle: @unchecked Sendable {
    private let lock = NSLock()
    private var last = Date.distantPast

    func due() -> Bool {
        lock.lock(); defer { lock.unlock() }
        let now = Date()
        guard now.timeIntervalSince(last) >= 0.2 else { return false }
        last = now
        return true
    }
}

/// A transparent strip that moves the window like a title bar; a double
/// click zooms or minimizes, following the system setting.
final class TitlebarDragView: NSView {
    override var mouseDownCanMoveWindow: Bool { true }

    override func mouseDown(with event: NSEvent) {
        guard let window else { return }
        if event.clickCount == 2 {
            let action = UserDefaults.standard.string(forKey: "AppleActionOnDoubleClick") ?? "Maximize"
            switch action {
            case "Minimize": window.performMiniaturize(nil)
            case "None": break
            default: window.performZoom(nil)
            }
        } else {
            window.performDrag(with: event)
        }
    }

    override func acceptsFirstMouse(for event: NSEvent?) -> Bool { true }
}

/// Breaks the retain cycle between WKUserContentController and the window controller.
final class WeakMessageHandler: NSObject, WKScriptMessageHandler {
    weak var target: WKScriptMessageHandler?

    init(_ target: WKScriptMessageHandler) { self.target = target }

    func userContentController(_ controller: WKUserContentController, didReceive message: WKScriptMessage) {
        target?.userContentController(controller, didReceive: message)
    }
}

final class WeakApprovalMessageHandler: NSObject, WKScriptMessageHandlerWithReply {
    weak var target: WKScriptMessageHandlerWithReply?

    init(_ target: WKScriptMessageHandlerWithReply) { self.target = target }

    func userContentController(_ controller: WKUserContentController, didReceive message: WKScriptMessage,
                               replyHandler: @escaping (Any?, String?) -> Void) {
        guard let target else {
            replyHandler(nil, "Argo window closed")
            return
        }
        target.userContentController(controller, didReceive: message, replyHandler: replyHandler)
    }
}
