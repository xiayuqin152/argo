import AppKit
import LoomKit
import SwiftUI

extension Notification.Name {
    /// Posted with `userInfo["host"]` (UUID string) when a host's Mac
    /// capabilities are switched off; port channels close on it.
    static let loomMacCapDisabled = Notification.Name("loom.maccap.disabled")
}

/// Owns the Mac-capability state: per-host policies (UserDefaults), the
/// host bridges, the audit log, activity, the click-through highlight and the kill switch.
@MainActor
final class MacCapCenter: NSObject, ObservableObject, NSMenuDelegate {
    static let shared = MacCapCenter()

    /// Loaded lazily; changes go through `update`, which notifies SwiftUI.
    private var policies: [UUID: MacCapHostPolicy] = [:]
    /// Hosts whose stored policy did not decode: they run all-off, the stored
    /// value is kept and not written until the user backs it up (D68).
    private(set) var unreadablePolicies = Set<UUID>()
    private let policyStore = MacCapPolicyStore()
    let audit: MacCapAuditLog
    let refs = AXRefStore()
    private var bridges: [UUID: MacCapHostBridge] = [:]
    private var indicator: MacCapIndicator?
    private var activityHold = MacCapActivityHold()
    private var activityTimer: Timer?
    @Published private(set) var backgroundClickEnabled = false
    private var settingsWindow: NSWindow?
    private(set) var activity: MacCapabilityActivity = .off
    private(set) var anyEnabled = false
    var onChange: (() -> Void)?
    private let statusMenu = NSMenu(title: "Mac 能力")

    override private init() {
        let base = FileManager.default.urls(for: .applicationSupportDirectory, in: .userDomainMask).first
            ?? FileManager.default.homeDirectoryForCurrentUser.appendingPathComponent("Library/Application Support")
        audit = MacCapAuditLog(directory: base.appendingPathComponent("Loom/audit", isDirectory: true))
        super.init()
    }

    /// Called once at launch: highlight, kill-switch hotkey, app menu entry.
    func start() {
        guard indicator == nil else { return }
        statusMenu.delegate = self
        indicator = MacCapIndicator()
        MacCapHotKey.register { [weak self] in self?.disableAll(reason: "已用 \(MacCapHotKey.display) 一键关闭") }
        installAppMenuItem()
        refreshActivity()
    }

    func stop(forTermination: Bool = false) {
        MacCapHotKey.unregister()
        activityTimer?.invalidate()
        activityTimer = nil
        activityHold.reset()
        backgroundClickEnabled = false
        MacCapCard.dismissAll()
        refs.clear()
        statusMenu.delegate = nil
        statusMenu.removeAllItems()
        onChange = nil
        bridges.values.forEach { $0.stop(forTermination: forTermination) }
        bridges = [:]
        indicator?.stop()
        indicator = nil
    }

    // MARK: Policy

    func policy(_ host: UUID) -> MacCapHostPolicy {
        if let cached = policies[host] { return cached }
        var policy = MacCapHostPolicy()
        switch policyStore.read(host) {
        case .stored(let saved): policy = MacCapPolicyEngine.endSession(saved)
        case .unreadable:
            policy = MacCapHostPolicy(enabled: false, unrestricted: false, allowAllTools: false)
            unreadablePolicies.insert(host)
        case .absent: break
        }
        policies[host] = policy
        return policy
    }

    /// Read-only lookup for callers that must not materialize a default entry in
    /// `policies` for a host that was already forgotten/removed.
    func existingPolicy(_ host: UUID) -> MacCapHostPolicy? {
        if let cached = policies[host] { return cached }
        guard HostStore.shared.host(host) != nil else { return nil }
        return policy(host)
    }

    /// While the stored value is unreadable a change lives only in memory.
    private func persist(_ policy: MacCapHostPolicy, _ host: UUID) {
        if !policyStore.write(policy, host: host) { unreadablePolicies.insert(host) }
    }

    /// 「备份并重置」: keep the unreadable bytes under `<key>.corrupt`, then
    /// store the policy this run uses.
    func resetUnreadablePolicy(_ host: UUID) {
        guard policyStore.resetUnreadable(host) else { return }
        objectWillChange.send()
        unreadablePolicies.remove(host)
        persist(policy(host), host)
    }

    func update(_ host: UUID, _ change: (inout MacCapHostPolicy) -> Void) {
        let before = policy(host)
        var next = before
        change(&next)
        guard next != before else { return }
        objectWillChange.send()
        policies[host] = next
        persist(next, host)
        if before.enabled && !next.enabled { revoke(host, reason: "Mac 能力已关闭") }
        // A grant that went to asking or to 「不允许」 takes back what it allowed.
        let narrowed = { (cap: MacCapability) in MacCapPolicyEngine.narrowed(cap, from: before, to: next) }
        if before.toolRules != next.toolRules || (before.allowAllTools && !next.allowAllTools) || narrowed(.tools) {
            bridges[host]?.abortTools()
        }
        if before.fileRoots != next.fileRoots || before.grant(.files) != next.grant(.files) {
            bridges[host]?.abortFiles("文件授权已变化")
        }
        if narrowed(.channels) {
            bridges[host]?.revokeChannels()
            MacCapChannelService.revokeSaved(host: host)
        }
        if narrowed(.phone) {
            bridges[host]?.revokePhoneChannels()
            MacCapChannelService.revokeSavedPhone(host: host)
        }
        if narrowed(.control) { bridges[host]?.abortControl() }
        for cap in MacCapability.allCases where narrowed(cap) { bridges[host]?.revokeSession(cap) }
        if !before.enabled && next.enabled { MacCapOnboarding.showIfNeeded() }
        bridges[host]?.pushState()
        refreshActivity()
    }

    /// The one-click switch.
    func setEnabled(_ on: Bool, for host: UUID) {
        update(host) { $0 = MacCapPolicyEngine.switched($0, on: on) }
    }

    /// The kill switch: every host off, every running call aborted, every
    /// card dismissed, every channel told to close.
    func disableAll(reason: String) {
        // BG187-01: also hosts the list keeps as unreadable, whose policy is
        // stored but never loaded; they must not come back switched on.
        let hosts = Set(policies.keys).union(HostStore.shared.hosts.map(\.id)).union(policyStore.storedHosts())
        for host in hosts {
            // BG198-01: an unreadable policy runs off here but may be on for
            // the Argo that wrote it; back it up and store off.
            if policyStore.read(host) == .unreadable, policyStore.switchOffUnreadable(host) {
                objectWillChange.send()
                unreadablePolicies.remove(host)
            }
            if policy(host).enabled { setEnabled(false, for: host) }
        }
        activityHold.clearRecent()
        MacCapCard.dismissAll()
        refs.clear()
        refreshActivity()
    }

    private func revoke(_ host: UUID, reason: String) {
        // Session grants end with the switch.
        var policy = MacCapPolicyEngine.endSession(self.policy(host))
        policy.enabled = false
        policies[host] = policy
        persist(policy, host)
        bridges[host]?.abortAll(reason)
        bridges[host]?.revokeChannels()
        MacCapChannelService.revokeSaved(host: host)
        NotificationCenter.default.post(name: .loomMacCapDisabled, object: nil, userInfo: ["host": host.uuidString])
    }

    /// The connection ended: `session` grants go back to asking.
    func endSession(_ host: UUID) {
        guard let current = existingPolicy(host) else { return }
        let next = MacCapPolicyEngine.endSession(current)
        guard next != current else { return }
        objectWillChange.send()
        policies[host] = next
        persist(next, host)
    }

    // MARK: Bridges

    /// A window reached its loomd: open the Mac host connection for it.
    func connect(host: LoomHost, port: Int, token: String, transport: any MacCapChannelTransport, recovery: HostStreamRecovery) {
        bridges[host.id]?.stop()
        let bridge = MacCapHostBridge(hostID: host.id, hostName: host.labeledName, port: port,
                                      token: token, transport: transport, recovery: recovery, center: self)
        bridges[host.id] = bridge
        bridge.start()
        if policy(host.id).enabled && !MacCapOnboarding.done
            && !(MacCapPermissions.accessibility && MacCapPermissions.screenRecording) {
            MacCapOnboarding.showIfNeeded()
        }
    }

    func connect(host: LoomHost, port: Int, token: String, tunnel: Tunnel, recovery: HostStreamRecovery) {
        connect(host: host, port: port, token: token, transport: tunnel, recovery: recovery)
    }

    func link(_ host: UUID, live: Bool) { bridges[host]?.link(live) }

    func disconnect(_ host: UUID, forTermination: Bool = false) {
        bridges[host]?.stop(forTermination: forTermination)
        bridges[host] = nil
        endSession(host)
    }

    /// The saved host was removed: forget its policy, its consent and its saved
    /// channel intent. Removal normally disconnects first; stop again so a
    /// stale bridge cannot write a policy back after this.
    func forget(_ host: UUID) {
        bridges[host]?.stop()
        bridges[host] = nil
        policies.removeValue(forKey: host)
        unreadablePolicies.remove(host)
        policyStore.remove(host)
        MacCapChannelService.revokeSaved(host: host)
        objectWillChange.send()
        refreshActivity()
    }

    func stateJSON(_ host: UUID) -> [String: Any] {
        let policy = policy(host)
        var grants: [String: String] = [:]
        for cap in MacCapability.allCases { grants[cap.rawValue] = policy.grant(cap).rawValue }
        return ["enabled": policy.enabled, "grants": grants, "fileRoots": policy.fileRoots, "activity": activity.protocolActivity,
                "allowAllTools": policy.allowAllTools, "unrestricted": false,
                "computerUse": ["backgroundOnly": true, "backgroundClickEnabled": backgroundClickEnabled],
                "permissions": ["accessibility": MacCapPermissions.accessibility, "screenRecording": MacCapPermissions.screenRecording]]
    }

    // MARK: Audit

    /// Clipboard writes that do not come over the Mac host link — browser
    /// `screenshot --copy` — land in the same audit log as `clip.set`.
    /// Contents are never recorded, only their size.
    func auditBrowserClipboard(_ host: UUID, caller: String, target: String, error: MacCapError?) {
        guard let savedHost = HostStore.shared.host(host) else { return }
        let result: String
        switch error?.code {
        case nil: result = "ok"
        case .denied?, .disabled?: result = "denied"
        default: result = "error"
        }
        let entry = MacCapAuditEntry(host: host.uuidString, hostName: savedHost.displayName, caller: caller,
                                     terminal: nil, capability: MacCapability.clipboard.rawValue, op: "browser.screenshot.copy",
                                     target: String(target.prefix(300)), level: error == nil ? MacCapLevel.l0.rawValue : nil,
                                     via: error == nil ? "pasteboard" : nil, result: result, code: error?.code.rawValue,
                                     error: error?.message, escalated: false)
        let log = audit
        let expectedGeneration = log.generation(for: entry.host)
        Task.detached(priority: .utility) { try? log.append(entry, expectedGeneration: expectedGeneration) }
    }

    // MARK: Activity

    func begin() {
        activityHold.begin()
        refreshActivity()
    }

    func end() {
        activityHold.end(now: ProcessInfo.processInfo.systemUptime)
        refreshActivity()
    }

    var highlighter: MacCapIndicator? { indicator }

    func setBackgroundClickEnabled(_ enabled: Bool) {
        guard backgroundClickEnabled != enabled else { return }
        backgroundClickEnabled = enabled
        if !enabled { bridges.values.forEach { $0.abortControl() } }
        bridges.values.forEach { $0.pushState() }
    }

    private func refreshActivity() {
        let anyOn = policies.values.contains { $0.enabled } || HostStore.shared.hosts.contains { policy($0.id).enabled }
        anyEnabled = anyOn
        let now = ProcessInfo.processInfo.systemUptime
        if !anyOn { activityHold.clearRecent() }
        let state = MacCapabilityActivity(enabled: anyOn, working: anyOn && activityHold.working(now: now) ? 1 : 0, foreground: false)
        activityTimer?.invalidate()
        activityTimer = nil
        if let expiry = activityHold.expiry(now: now) {
            activityTimer = Timer.scheduledTimer(withTimeInterval: max(0.01, expiry - now), repeats: false) { [weak self] _ in
                Task { @MainActor in self?.refreshActivity() }
            }
        }
        let changed = activity != state
        activity = state
        if changed { bridges.values.forEach { $0.pushState() } }
        onChange?()
    }

    // MARK: Menus and windows

    var menu: NSMenu { statusMenu }

    func menuNeedsUpdate(_ menu: NSMenu) {
        menu.removeAllItems()
        let hosts = HostStore.shared.hosts
        if hosts.isEmpty {
            let none = NSMenuItem(title: "还没有主机", action: nil, keyEquivalent: "")
            none.isEnabled = false
            menu.addItem(none)
        }
        for host in hosts {
            let item = NSMenuItem(title: host.displayName, action: #selector(toggleHost(_:)), keyEquivalent: "")
            item.target = self
            item.representedObject = host.id.uuidString
            item.state = policy(host.id).enabled ? .on : .off
            menu.addItem(item)
        }
        // PM-11: which dev machines hold a phone channel on this Mac, each closable.
        let phones = MacCapMenuText.phoneChannels(hosts.compactMap { host in
            bridges[host.id]?.hasPhoneChannel == true ? (host.id, host.displayName) : nil
        })
        if !phones.isEmpty {
            menu.addItem(.separator())
            for item in phones {
                let entry = NSMenuItem(title: item.title, action: #selector(closePhoneChannel(_:)), keyEquivalent: "")
                entry.target = self
                entry.representedObject = item.host.uuidString
                menu.addItem(entry)
            }
        }
        menu.addItem(.separator())
        let settings = NSMenuItem(title: "设置与审计记录…", action: #selector(showSettings(_:)), keyEquivalent: "")
        settings.target = self
        menu.addItem(settings)
        let permissions = NSMenuItem(title: "系统权限…", action: #selector(showPermissions(_:)), keyEquivalent: "")
        permissions.target = self
        menu.addItem(permissions)
    }

    @objc private func toggleHost(_ sender: NSMenuItem) {
        guard let raw = sender.representedObject as? String, let id = UUID(uuidString: raw) else { return }
        setEnabled(!policy(id).enabled, for: id)
    }

    @objc private func closePhoneChannel(_ sender: NSMenuItem) {
        guard let raw = sender.representedObject as? String, let id = UUID(uuidString: raw) else { return }
        bridges[id]?.revokePhoneChannels()
        MacCapChannelService.revokeSavedPhone(host: id)
    }

    func deviceToolsChanged() {
        for bridge in bridges.values { bridge.revokePhoneChannels() }
        let hosts = Set(HostStore.shared.hosts.map(\.id))
            .union(policies.keys)
            .union(MacCapChannelService.storedHosts())
        for host in hosts {
            MacCapChannelService.revokeSavedPhone(host: host)
        }
    }

    @objc func showPermissions(_ sender: Any?) { MacCapOnboarding.show() }

    @objc func showSettings(_ sender: Any?) {
        if settingsWindow == nil {
            let window = NSWindow(contentViewController: NSHostingController(rootView: MacCapSettingsView(center: self)))
            window.title = "Mac 能力"
            window.styleMask = [.titled, .closable, .resizable]
            window.setContentSize(NSSize(width: 760, height: 560))
            window.isReleasedWhenClosed = false
            window.center()
            settingsWindow = window
        }
        settingsWindow?.makeKeyAndOrderFront(nil)
        NSApp.activate(ignoringOtherApps: true)
    }

    func reinstallAppMenuItemIfStarted() {
        guard indicator != nil else { return }
        installAppMenuItem()
    }

    private func installAppMenuItem() {
        guard let appMenu = NSApp.mainMenu?.items.first?.submenu else { return }
        let item = NSMenuItem(title: "Mac 能力…", action: #selector(showSettings(_:)), keyEquivalent: "")
        item.target = self
        // After "管理远程…" (index 2), before the services separator.
        guard !appMenu.items.contains(where: { $0.action == #selector(showSettings(_:)) }) else { return }
        appMenu.insertItem(item, at: min(3, appMenu.numberOfItems))
    }
}
