import AppKit
import Combine
import LoomKit

/// The application's only status item and popover anchor, independent of host
/// and window lifetimes. Producers publish state without owning menu-bar UI.
@MainActor
final class MenuBarCenter: NSObject, NSMenuDelegate {
    static let shared = MenuBarCenter()
    private var item: NSStatusItem?
    private let menu = NSMenu(title: "Argo")
    private var hostObservation: AnyCancellable?
    private var savedHosts: [LoomHost] = []
    private var menuTracking = false
    private var pendingPanel = false
    /// The rows currently in the menu, so a state change while the menu is
    /// open can update titles in place instead of waiting for the next open.
    private var renderedRows: [MenuBarRow] = []
    private var renderedState: MenuBarState?
    /// `NSMenu.update()` can call the delegate again; never rebuild from
    /// inside an update loop.
    private var updatingMenu = false
    /// Cached TCC permissions (AXIsProcessTrusted / CGPreflightScreenCaptureAccess)
    /// refreshed on start, app activation, onboarding change, and menuNeedsUpdate
    /// rather than making two synchronous Mach IPCs on every background refresh.
    private var cachedAccessibility = false
    private var cachedScreenRecording = false
    private var permissionsLoaded = false
    private var activeObserver: NSObjectProtocol?
    private var permissionObserver: NSObjectProtocol?
    private struct RenderedButtonKey: Equatable {
        let symbol: String
        let attentionBadge: Bool
        let faultBadge: Bool
        let foregroundEmphasis: Bool
        let tooltip: String
    }
    private var lastRenderedButton: RenderedButtonKey?

    func start() {
        guard item == nil else { return }
        let item = NSStatusBar.system.statusItem(withLength: NSStatusItem.squareLength)
        self.item = item
        menu.autoenablesItems = false
        menu.delegate = self
        item.menu = menu
        savedHosts = HostStore.shared.hosts
        loadPermissions()
        activeObserver = NotificationCenter.default.addObserver(
            forName: NSApplication.didBecomeActiveNotification, object: nil, queue: .main
        ) { [weak self] _ in
            Task { @MainActor in self?.refreshPermissionsIfChanged() }
        }
        permissionObserver = NotificationCenter.default.addObserver(
            forName: MacCapPermissions.didChangeNotification, object: nil, queue: .main
        ) { [weak self] _ in
            Task { @MainActor in self?.refreshPermissionsIfChanged() }
        }
        Overview.shared.onChange = { [weak self] in self?.refresh() }
        AppUpdateCenter.shared.onChange = { [weak self] in self?.refresh() }
        AppUpdateCenter.shared.start()
        AttentionCenter.shared.onChange = { [weak self] in self?.refresh() }
        AttentionCenter.shared.onShowPanel = { [weak self] in self?.showAttention() }
        MacCapCenter.shared.onChange = { [weak self] in self?.refresh() }
        PresentationMode.shared.onChange = { [weak self] in self?.refresh() }
        KeepAwakeCenter.shared.onChange = { [weak self] in self?.refresh() }
        hostObservation = HostStore.shared.$hosts.dropFirst().sink { [weak self] hosts in
            self?.savedHosts = hosts
            AttentionCenter.shared.hostsOrderChanged(savedOrder: hosts.map(\.id))
            self?.refresh()
        }
        HostSessionCenter.shared.onChange = { [weak self] in self?.refresh() }
        refresh()
    }

    func stop() {
        pendingPanel = false
        menu.cancelTracking()
        menuTracking = false
        AttentionCenter.shared.closePanel()
        if let activeObserver { NotificationCenter.default.removeObserver(activeObserver) }
        activeObserver = nil
        if let permissionObserver { NotificationCenter.default.removeObserver(permissionObserver) }
        permissionObserver = nil
        permissionsLoaded = false
        lastRenderedButton = nil
        Overview.shared.onChange = nil
        AppUpdateCenter.shared.onChange = nil
        AppUpdateCenter.shared.stop()
        AttentionCenter.shared.onChange = nil
        AttentionCenter.shared.onShowPanel = nil
        MacCapCenter.shared.onChange = nil
        PresentationMode.shared.onChange = nil
        KeepAwakeCenter.shared.onChange = nil
        hostObservation?.cancel()
        hostObservation = nil
        HostSessionCenter.shared.onChange = nil
        menu.delegate = nil
        menu.removeAllItems()
        item?.menu = nil
        if let item { NSStatusBar.system.removeStatusItem(item) }
        item = nil
    }

    func cancelTracking() {
        menu.cancelTrackingWithoutAnimation()
        menuTracking = false
    }

    /// FT8-01 复制诊断信息: the same host rows as the status menu.
    var hostRows: [MenuBarHost] { snapshot.hosts }
    /// BG211-01: the host the status menu's jump goes to (see MenuBarState).

    private var snapshot: MenuBarState {
        let counts = Dictionary(uniqueKeysWithValues: Overview.shared.snapshot.map { ($0.id, $0) })
        let savedIDs = Set(savedHosts.map(\.id))
        // The status menu reads the application-owned host sessions directly.
        // A saved host with no session reads "未连接".
        var hosts = savedHosts.map { host -> MenuBarHost in
            var row = MenuBarHost(
                id: host.id, name: host.displayName, isLocal: host.isLocal,
                address: host.address,
                status: HostSessionCenter.shared.status(for: host.id) ?? .offline)
            if let count = counts[host.id] {
                row.waiting = count.waiting
                row.errors = count.errors
            }
            return row
        }
        hosts += HostSessionCenter.shared.all
            .filter { !savedIDs.contains($0.hostID) }
            .map { session in
                var row = MenuBarHost(
                    id: session.hostID, name: session.displayName,
                    isLocal: session.isLocal, address: session.host.address,
                    status: session.menuStatus)
                if let count = counts[session.hostID] {
                    row.waiting = count.waiting
                    row.errors = count.errors
                }
                return row
            }
        return MenuBarState(hosts: MenuBarState.ordered(hosts, savedOrder: savedHosts.map(\.id)),
                            attentionCount: AttentionCenter.shared.waiting, queued: AttentionCenter.shared.queue.count,
                            macActivity: MacCapCenter.shared.activity,
                            macCapabilitiesEnabled: MacCapCenter.shared.anyEnabled,
                            update: AppUpdateCenter.shared.menuStatus,
                            presenting: PresentationMode.shared.on,
                            keepAwake: KeepAwakeCenter.shared.holding,
                            keepAwakeReason: KeepAwakeCenter.shared.reason,
                            stuck: StuckAgents.menuRows(AttentionCenter.shared.stuck, now: Date()))
    }

    private func refresh() {
        guard let button = item?.button else { return }
        if !permissionsLoaded { loadPermissions() }
        let state = snapshot
        // Existing symbols retain Mac on/off feedback; a small attention dot
        // stays inside the square item, including while Mac work has priority.
        let symbol = state.iconSymbol(macEnabled: MacCapCenter.shared.anyEnabled)
        let permissions = "辅助功能\(cachedAccessibility ? "已授权" : "未授权") · 屏幕录制\(cachedScreenRecording ? "已授权" : "未授权")"
        let enabled = MacCapCenter.shared.anyEnabled ? "；Mac 能力已开启" : "；Mac 能力已关闭"
        let shortcuts = "；\(AttentionHotKey.display) 跳到下一个；\(MacCapHotKey.display) 全部关闭"
        let hotKey = MacCapHotKey.registered ? "" : "；全部关闭快捷键未注册，请使用菜单"
        let tooltip = state.tooltip + enabled + "；" + permissions + shortcuts + hotKey
        let key = RenderedButtonKey(
            symbol: symbol,
            attentionBadge: state.needsAttentionBadge,
            faultBadge: state.needsHostFaultBadge,
            foregroundEmphasis: state.emphasis == .foreground,
            tooltip: tooltip
        )
        if key != lastRenderedButton {
            let needsImage = lastRenderedButton == nil
                || lastRenderedButton?.symbol != key.symbol
                || lastRenderedButton?.attentionBadge != key.attentionBadge
                || lastRenderedButton?.faultBadge != key.faultBadge
            if needsImage,
               let image = NSImage(systemSymbolName: symbol, accessibilityDescription: "Argo") {
                if key.attentionBadge || key.faultBadge {
                    button.image = badged(image, attention: key.attentionBadge,
                                          fault: key.faultBadge)
                } else {
                    image.isTemplate = true
                    button.image = image
                }
            }
            button.title = ""
            button.contentTintColor = key.foregroundEmphasis ? .systemOrange : nil
            button.toolTip = tooltip
            button.setAccessibilityLabel(tooltip)
            lastRenderedButton = key
        }

        if menuTracking, renderedState != state { syncMenu(state) }
        AppUpdateCenter.shared.connectionStateChanged()
        AppUpdateCenter.shared.agentsChanged()
    }

    @discardableResult
    private func loadPermissions() -> Bool {
        let ax = MacCapPermissions.accessibility
        let sr = MacCapPermissions.screenRecording
        let changed = !permissionsLoaded || ax != cachedAccessibility || sr != cachedScreenRecording
        permissionsLoaded = true
        cachedAccessibility = ax
        cachedScreenRecording = sr
        return changed
    }

    private func refreshPermissionsIfChanged() {
        if loadPermissions() { refresh() }
    }

    /// Two independent marks share the 18 pt square: a dot for agent work and
    /// a ringed "!" for a host that cannot recover without the user.
    private func badged(_ image: NSImage, attention: Bool, fault: Bool) -> NSImage {
        let badged = NSImage(size: NSSize(width: 18, height: 18))
        badged.lockFocus()
        image.draw(in: NSRect(x: 0, y: 1, width: 15, height: 15))
        NSColor.labelColor.setFill()
        if attention {
            NSBezierPath(ovalIn: NSRect(x: 13, y: 0, width: 5, height: 5)).fill()
        }
        if fault {
            let context = NSGraphicsContext.current
            NSBezierPath(ovalIn: NSRect(x: 11.5, y: 11.5, width: 6.5, height: 6.5)).fill()
            context?.compositingOperation = .clear
            NSBezierPath(rect: NSRect(x: 14.2, y: 14.4, width: 1, height: 2.6)).fill()
            NSBezierPath(ovalIn: NSRect(x: 14.2, y: 13.1, width: 1, height: 1)).fill()
            context?.compositingOperation = .sourceOver
        }
        badged.unlockFocus()
        badged.isTemplate = true
        return badged
    }

    func menuNeedsUpdate(_ menu: NSMenu) {
        guard menu === self.menu else { return }
        loadPermissions()
        refresh()
        rebuildMenu(snapshot)
    }

    func menuWillOpen(_ menu: NSMenu) {
        guard menu === self.menu else { return }
        menuTracking = true
        pendingPanel = false
        AttentionCenter.shared.closePanel()
    }

    func menuDidClose(_ menu: NSMenu) {
        guard menu === self.menu else { return }
        menuTracking = false
        schedulePanel()
    }

    private func rebuildMenu(_ state: MenuBarState) {
        guard !updatingMenu else { return }
        updatingMenu = true
        defer { updatingMenu = false }
        menu.removeAllItems()
        renderedRows = state.menuEntries
        renderedState = state
        for row in renderedRows {
            switch row {
            case .separator:
                menu.addItem(.separator())
            case .item(let entry):
                menu.addItem(makeItem(entry))
            }
        }
    }

    /// While the menu is open, update the existing items when the shape is
    /// unchanged; a structural change (the kill switch appearing or going
    /// away) rebuilds it once.
    private func syncMenu(_ state: MenuBarState) {
        guard !updatingMenu else { return }
        updatingMenu = true
        defer { updatingMenu = false }
        let rows = state.menuEntries
        guard shape(rows) == shape(renderedRows) else {
            updatingMenu = false
            rebuildMenu(state)
            return
        }
        renderedRows = rows
        renderedState = state
        var index = 0
        for row in rows {
            switch row {
            case .separator:
                index += 1
            case .item(let entry):
                if let item = menu.item(at: index) { apply(entry, to: item) }
                index += 1
            }
        }
        menu.update()
    }

    private func shape(_ rows: [MenuBarRow]) -> [String] {
        rows.map { row in
            switch row {
            case .separator: return "-"
            case .item(let entry): return String(describing: entry.command)
            }
        }
    }

    private func makeItem(_ entry: MenuBarEntry) -> NSMenuItem {
        let item = NSMenuItem(title: entry.title, action: #selector(performCommand(_:)), keyEquivalent: "")
        item.target = self
        item.representedObject = entry.command
        switch entry.command {
        case .open:
            item.keyEquivalent = "o"
            item.keyEquivalentModifierMask = [.command]
        case .quit:
            item.keyEquivalent = "q"
            item.keyEquivalentModifierMask = [.command]
        case .macCapabilities:
            item.submenu = MacCapCenter.shared.menu
        default:
            break
        }
        apply(entry, to: item)
        return item
    }

    private func apply(_ entry: MenuBarEntry, to item: NSMenuItem) {
        item.title = entry.title
        item.isEnabled = entry.enabled
        item.image = entry.symbolName.flatMap { NSImage(systemSymbolName: $0, accessibilityDescription: nil) }
        item.image?.isTemplate = true
        item.setAccessibilityLabel(entry.accessibilityLabel)
        switch entry.command {
        case .host, .connectHost, .reconnectHost, .pairHost:
            item.toolTip = entry.accessibilityLabel
        case .attention:
            item.title += "  \(AttentionHotKey.display)"
        case .nextAttention:
            item.title += "  ⌃⌘J"
        case .disableAll:
            item.title += "  \(MacCapHotKey.display)"
        default:
            break
        }
    }

    @objc private func performCommand(_ sender: NSMenuItem) {
        guard let command = sender.representedObject as? MenuBarCommand else { return }
        switch command {
        case .open: AppDelegate.shared?.openArgo()
        case .addHost: AppDelegate.shared?.addHost(nil)
        case .host(let id): AppDelegate.shared?.focusHost(id)
        case .connectHost(let id): AppDelegate.shared?.connectHost(id)
        case .reconnectHost(let id): AppDelegate.shared?.reconnect(id)
        case .pairHost(let id): AppDelegate.shared?.pair(id)
        case .attention: showAttention()
        case .nextAttention: AttentionCenter.shared.focusNext()
        case .disableAll: MacCapCenter.shared.disableAll(reason: "已从 Argo 菜单栏一键关闭")
        case .macCapabilities: break // The capability submenu is attached by makeItem.
        case .checkUpdate: AppUpdateCenter.shared.check(manual: true)
        case .updateNow: AppUpdateCenter.shared.confirmAndInstall()
        case .presentation: PresentationMode.shared.toggle()
        case .leave: AppDelegate.shared?.leaveNow()
        case .stuckHeader: break
        case .stuckAgent(let target): AttentionCenter.shared.focus(target)
        case .quit: NSApp.terminate(nil)
        case .focusAgent(let target): AttentionCenter.shared.focus(target)
        case .newAgent: AppDelegate.shared?.newAgent()
        }
    }

    /// The Dock's right-click menu (MAC-07), built fresh on every open from
    /// the same state as the status menu; the clicks go through
    /// `performCommand` like the status menu's.
    func dockMenu() -> NSMenu {
        let menu = NSMenu(title: "Argo")
        menu.autoenablesItems = false
        let rows = snapshot.dockEntries(agents: DockAgent.from(AttentionCenter.shared.entries),
                                        nextShortcut: AttentionHotKey.display)
        for row in rows {
            switch row {
            case .separator:
                menu.addItem(.separator())
            case .item(let entry):
                let item = NSMenuItem(title: entry.title, action: #selector(performCommand(_:)), keyEquivalent: "")
                item.target = self
                item.representedObject = entry.command
                item.isEnabled = entry.enabled
                item.setAccessibilityLabel(entry.accessibilityLabel)
                menu.addItem(item)
            }
        }
        return menu
    }

    private func showAttention() {
        pendingPanel = true
        if menuTracking { menu.cancelTracking() }
        schedulePanel()
    }

    private func schedulePanel() {
        // AppKit may deliver the action before or after menuDidClose. Defer
        // until tracking ends in either order; consume each request only once.
        DispatchQueue.main.async { [weak self] in
            guard let self, self.pendingPanel, !self.menuTracking, let button = self.item?.button else { return }
            self.pendingPanel = false
            AttentionCenter.shared.showPanel(relativeTo: button)
        }
    }
}
