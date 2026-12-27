import AppKit
import LoomKit
import SwiftUI

struct AttentionFailedReply: Identifiable {
    let entry: AttentionEntry
    let text: String
    let error: String
    var id: String { entry.id }
}

/// Menu bar, Dock, notification actions and the fixed global shortcut share
/// the same host-qualified targets and message-delivery client.
@MainActor
final class AttentionCenter: NSObject, ObservableObject, NSPopoverDelegate {
    static let shared = AttentionCenter()
    private(set) var hosts: [UUID: AttentionHost] = [:]
    private var cursor = AttentionCursor()
    /// FT62-04 「回到刚才」: the jumped-to question and the App the user left.
    private var back = AttentionReturn()
    private var started = false
    private var popover: NSPopover?
    private(set) var hotKeyError: String?
    private(set) var navigationError: String?
    private(set) var sending = Set<String>()
    private(set) var notes: [String: String] = [:]
    private(set) var failures: [String: AttentionFailedReply] = [:]
    /// Not `@Published`: typing in AttentionQuestionRow edits row-local `@State`
    /// while mirroring here so keystrokes never broadcast `objectWillChange`.
    var drafts: [String: String] = [:]
    /// Bumped only on external draft updates (`argo://attention` reply link / discard).
    private(set) var draftRevision: Int = 0
    // Derived snapshots rebuilt once per `update()` so menu bar and panel reads are O(1).
    private var cachedOrderedHosts: [AttentionHost]?
    private var cachedAgentsByHost: [UUID: [String: AttentionAgent]] = [:]
    private var cachedNameTagsByHost: [UUID: [String: String]] = [:]
    private var cachedEntries: [AttentionEntry] = []
    private var cachedWaitingCount = 0
    private var cachedQueue: [AttentionTarget] = []
    private var cachedErrors = 0
    private var cachedUpstream: [AttentionUpstreamHint] = []
    private var cachedStuck: [StuckAgent] = []
    private var cachedDetachedFailures: [AttentionFailedReply] = []
    /// Notification state per host, owned here rather than by AttentionHost:
    /// a reconnect, a loomd restart or an exhausted stream rebuilds the host
    /// monitor but must not reset pending/delivered notices (N-1). It is
    /// released only when the host is removed (N-4).
    private var notifications = AgentNotificationCenter()
    private var tickTasks: [UUID: Task<Void, Never>] = [:]
    /// The two switches persisted per host (N-2). The page may only write the
    /// host of the window that sent the message.
    private let settingsStore = AgentNotificationSettingsStore()
    /// Bounded per-host LRU of waiting `questionID`s already handled so
    /// updating and relaunching the Mac app never re-posts prior prompts.
    private let notifiedStore = NotifiedWaitingQuestionStore()
    /// Which runs each window reports as on screen and focused, per host.
    /// Several windows of one host contribute a union; the notification
    /// itself is produced once per host.
    private var visibleByWindow: [UUID: [ObjectIdentifier: Set<String>]] = [:]
    private var visibleTerminalsByWindow: [UUID: [ObjectIdentifier: Set<String>]] = [:]
    var onFocus: ((AttentionTarget) -> Void)?
    /// D81: a 「下一个等你处理的 Agent」 step: the target (nil: nothing needs
    /// the user), the host whose page asked (⌃⌘J) and whether to bring Argo
    /// to the front (⌃⌥Space, the panel, the status menu).
    var onJump: ((AttentionTarget?, UUID?, Bool) -> Void)?
    /// FT62-04: a jumped-to question was answered: (it, how many are left,
    /// the App to go back to, "" if none).
    var onHandled: ((AttentionTarget, Int, String) -> Void)?
    var onChange: (() -> Void)?
    var onShowPanel: (() -> Void)?

    /// The panel, 「下一个」 and the counts list hosts in the saved host order,
    /// like the menu bar (review L4).
    var orderedHosts: [AttentionHost] {
        if let cachedOrderedHosts { return cachedOrderedHosts }
        return MenuBarState.ordered(Array(hosts.values), id: \.id, name: \.name,
                                    savedOrder: HostStore.shared.hosts.map(\.id))
    }
    /// FT129-03: a warm prompt cache that expires first comes first, so the
    /// panel and the shortcut reach it before it goes cold.
    var entries: [AttentionEntry] { cachedEntries }
    private func agent(_ entry: AttentionEntry) -> AttentionAgent? {
        cachedAgentsByHost[entry.host]?[entry.question.run]
            ?? hosts[entry.host]?.snapshot?.agents?.first { $0.run == entry.question.run }
    }
    /// 「缓存 N 分」 while the entry's cache goes cold within five minutes.
    func cacheHint(_ entry: AttentionEntry, now: Date) -> String {
        guard let a = agent(entry) else { return "" }
        if a.cacheTTLSeconds != nil {
            return CacheSoon.externalText(expiresAt: a.cacheExpiresAt, tokens: a.cacheTokens, now: now)
        }
        return CacheSoon.text(state: a.state, expiresAt: a.cacheExpiresAt, now: now)
    }
    func cacheHelp(_ entry: AttentionEntry) -> String {
        guard let ttl = agent(entry)?.cacheTTLSeconds else { return "在提示缓存过期前回复，这一问直接读缓存" }
        return "按最后一条 assistant usage 时间 + \(ttl == 3600 ? "1 小时（有 1h 写入）" : "5 分钟（无 1h 写入）")估算；重读量是最近一次输入 token，含缓存读写、不含输出。混合档位、服务端提前清除及未落盘请求可能使实际过期时间不同。"
    }
    var waiting: Int { cachedWaitingCount }
    /// D81: the one queue across every connected host (LoomKit AttentionQueue).
    var queue: [AttentionTarget] { cachedQueue }
    /// FT67-02: the suffix that tells this entry's Agent from a same-titled one
    /// in its workspace ("" when the title is unique).
    func nameTag(_ entry: AttentionEntry) -> String {
        cachedNameTagsByHost[entry.host]?[entry.question.run] ?? ""
    }
    var errors: Int { cachedErrors }
    /// One merged upstream-health line per online host, shown above questions.
    /// The host id/name stay attached so identical texts from two hosts remain
    /// distinct rows and name the machine they came from.
    var upstream: [AttentionUpstreamHint] { cachedUpstream }
    /// EX1-03: suspected stuck runs of the online hosts, listed only.
    var stuck: [StuckAgent] { cachedStuck }
    var detachedFailures: [AttentionFailedReply] { cachedDetachedFailures }

    private func computeQueue(now: Date) -> [AttentionTarget] {
        AttentionQueue.order(orderedHosts.filter(\.online).map {
            ($0.id, settingsStore.settings(for: $0.id).asking, $0.snapshot?.agents ?? [], $0.snapshot?.waiting ?? [])
        }, now: now)
    }

    private func rebuildDerived(now: Date = Date(), savedOrder: [UUID]? = nil) {
        let order = savedOrder ?? HostStore.shared.hosts.map(\.id)
        let ordered = MenuBarState.ordered(Array(hosts.values), id: \.id, name: \.name,
                                           savedOrder: order)
        cachedOrderedHosts = ordered
        let onlineHosts = ordered.filter(\.online)

        var agentsByHost: [UUID: [String: AttentionAgent]] = [:]
        var nameTagsByHost: [UUID: [String: String]] = [:]
        var allEntries: [AttentionEntry] = []
        var totalErrors = 0
        var upstreamHints: [AttentionUpstreamHint] = []
        var queueInput: [(UUID, Bool, [AttentionAgent], [AttentionQuestion])] = []
        agentsByHost.reserveCapacity(onlineHosts.count)
        nameTagsByHost.reserveCapacity(onlineHosts.count)
        queueInput.reserveCapacity(onlineHosts.count)

        for host in onlineHosts {
            let agents = host.snapshot?.agents ?? []
            if !agents.isEmpty {
                var byRun: [String: AttentionAgent] = [:]
                byRun.reserveCapacity(agents.count)
                for a in agents where byRun[a.run] == nil { byRun[a.run] = a }
                agentsByHost[host.id] = byRun
                nameTagsByHost[host.id] = AgentNameTags.tags(for: agents)
            }
            for q in host.snapshot?.waiting ?? [] where q.needsReminder {
                allEntries.append(AttentionEntry(host: host.id, hostName: host.name, question: q))
            }
            totalErrors += host.snapshot?.errors ?? 0
            if let text = host.snapshot?.upstream?.text {
                upstreamHints.append(AttentionUpstreamHint(hostID: host.id, hostName: host.name, text: text))
            }
            queueInput.append((host.id, settingsStore.settings(for: host.id).asking, agents, host.snapshot?.waiting ?? []))
        }

        cachedAgentsByHost = agentsByHost
        cachedNameTagsByHost = nameTagsByHost
        let sortedEntries = CacheSoon.ordered(allEntries, expiry: {
            CacheSoon.date(agentsByHost[$0.host]?[$0.question.run]?.cacheExpiresAt)
        }, now: now)
        cachedEntries = sortedEntries
        cachedWaitingCount = Set(sortedEntries.map { $0.target.id }).count
        cachedQueue = AttentionQueue.order(queueInput, now: now)
        cachedErrors = totalErrors
        cachedUpstream = upstreamHints
        cachedStuck = StuckAgents.list(orderedHosts.filter(\.online).map { ($0.id, $0.name, $0.snapshot?.agents ?? []) })
        let visible = Set(sortedEntries.map(\.id))
        cachedDetachedFailures = failures.values.filter { !visible.contains($0.id) }.sorted { $0.id < $1.id }
    }

    func hostsOrderChanged(savedOrder: [UUID]) {
        rebuildDerived(savedOrder: savedOrder)
        if popover?.isShown == true { objectWillChange.send() }
    }

    func start() {
        guard !started else { return }
        started = true
        let status = AttentionHotKey.register { [weak self] in self?.focusNext() }
        if status != 0 { hotKeyError = "\(AttentionHotKey.display) 注册失败（\(status)），请检查其他 App 是否占用" }
        update()
    }

    func stop() {
        started = false
        AttentionHotKey.unregister()
        tickTasks.values.forEach { $0.cancel() }
        tickTasks = [:]
        hosts.values.forEach { $0.stop() }
        hosts = [:]
        cachedOrderedHosts = nil
        cachedAgentsByHost = [:]
        cachedNameTagsByHost = [:]
        cachedEntries = []
        cachedWaitingCount = 0
        cachedQueue = []
        cachedErrors = 0
        cachedUpstream = []
        cachedStuck = []
        cachedDetachedFailures = []
        visibleByWindow = [:]
        visibleTerminalsByWindow = [:]
        popover?.close(); popover = nil
        onShowPanel = nil
        onChange = nil
        onFocus = nil
    }

    func connect(host: LoomHost, port: Int, token: String, supported: Bool, recovery: HostStreamRecovery) {
        hosts[host.id]?.stop()
        let monitor = AttentionHost(host: host, port: port, token: token, supported: supported, recovery: recovery)
        hosts[host.id] = monitor
        monitor.onSnapshot = { [weak self] _, fresh in self?.reevaluate(host: host.id, fresh: fresh) }
        monitor.onChange = { [weak self] in self?.update() }
        monitor.start()
        update()
    }

    /// The page reports its on-screen, focused runs. A minimal or closed
    /// window reports the empty set (and the shell also clears it itself).
    func setVisible(_ runs: Set<String>, terminals: Set<String>, host: UUID, window: ObjectIdentifier) {
        if let prevRuns = visibleByWindow[host]?[window],
           let prevTerms = visibleTerminalsByWindow[host]?[window],
           prevRuns == runs, prevTerms == terminals {
            return
        }
        visibleByWindow[host, default: [:]][window] = runs
        visibleTerminalsByWindow[host, default: [:]][window] = terminals
        // R2-5/R2-6: never release a suppressed question or error from the
        // cached snapshot; refresh first and let the new snapshot evaluate.
        hosts[host]?.refreshSnapshot()
    }

    func clearVisible(host: UUID, window: ObjectIdentifier) {
        var changed = false
        if var windows = visibleByWindow[host], windows.removeValue(forKey: window) != nil {
            changed = true
            if windows.isEmpty { visibleByWindow.removeValue(forKey: host) } else { visibleByWindow[host] = windows }
        }
        if var windows = visibleTerminalsByWindow[host], windows.removeValue(forKey: window) != nil {
            changed = true
            if windows.isEmpty { visibleTerminalsByWindow.removeValue(forKey: host) } else { visibleTerminalsByWindow[host] = windows }
        }
        guard changed else { return }
        hosts[host]?.refreshSnapshot()
    }

    /// The window that sent the bridge message decides the host; the page
    /// never names a host itself (N-2).
    func setNotificationSettings(_ settings: AgentNotificationSettings, host: UUID) {
        guard settings != settingsStore.settings(for: host) else { return }
        settingsStore.set(settings, for: host)
        update()
        // A newly enabled switch applies on the next fresh snapshot; never
        // release suppressed notices from a cached one.
        hosts[host]?.refreshSnapshot()
    }

    /// A page event delivered under the shell's notification rules (N-6).
    /// `at` is the event identity the page reports; the same event after a
    /// page reload is not delivered twice (R2-3).
    func agentNotice(kind: String, run: String, at: String, host: UUID) {
        guard kind == AgentExternalNoticeKind.autoResumeStopped.rawValue,
              let agent = hosts[host]?.snapshot?.agents?.first(where: { $0.run == run }) else { return }
        apply(notifications.externalNotice(host: host, kind: .autoResumeStopped, agent: agent,
                                           identity: at, settings: settingsStore.settings(for: host)),
              host: host)
    }

    /// A budget notice's 「打断」: POST the run's interrupt through the same
    /// authenticated client the attention stream uses. false means it could
    /// not be sent (an unknown host, an offline loomd); the caller then opens
    /// the run so the terminal can be used instead. The Mac never stops an
    /// Agent any other way.
    func interrupt(_ target: AttentionTarget) async -> Bool {
        guard !target.run.isEmpty, let host = hosts[target.host] else { return false }
        do {
            try await host.client.interrupt(run: target.run)
            return true
        } catch {
            return false
        }
    }

    /// An SCM build the run's Agent submitted itself ended (FT108-01); the
    /// page sends the build id and the text, the shell its rules.
    func scmBuildNotice(run: String, build: String, ok: Bool, title: String, body: String, host: UUID) {
        guard let agent = hosts[host]?.snapshot?.agents?.first(where: { $0.run == run }) else { return }
        apply(notifications.scmBuild(host: host, agent: agent, build: build, ok: ok, title: title, body: body,
                                     settings: settingsStore.settings(for: host)), host: host)
    }

    /// A plain terminal signal from the page (D58/R2-2). The shell owns the
    /// switch, fixed id, visible suppression and withdrawal.
    func terminalSignal(_ message: TerminalSignalMessage, host: UUID) {
        if message.manualAgent {
            hosts[host]?.refreshSnapshot()
            return
        }
        apply(notifications.terminalSignal(host: host, message: message,
                                           visibleTerminals: visibleTerminals(host: host),
                                           settings: settingsStore.settings(for: host)), host: host)
    }

    /// The stored pair of a host (defaults when it has none).
    func notificationSettings(host: UUID) -> AgentNotificationSettings { settingsStore.settings(for: host) }

    /// R2-4: the page proposes localStorage values at boot; only a host with
    /// no stored value adopts them. The shell's value is returned for display.
    @discardableResult
    func adoptNotificationSettings(_ proposed: AgentNotificationSettings, host: UUID) -> AgentNotificationSettings {
        let had = settingsStore.hasValue(for: host)
        let settings = settingsStore.adopt(proposed, for: host)
        if !had { update() }
        hosts[host]?.refreshSnapshot()
        return settings
    }

    private func visibleRuns(host: UUID) -> Set<String> {
        (visibleByWindow[host] ?? [:]).values.reduce(into: Set<String>()) { $0.formUnion($1) }
    }

    private func visibleTerminals(host: UUID) -> Set<String> {
        (visibleTerminalsByWindow[host] ?? [:]).values.reduce(into: Set<String>()) { $0.formUnion($1) }
    }

    /// Only an arriving snapshot evaluates state. Visibility and switch
    /// changes request one first (R2-5/R2-6); they never release from the
    /// cache, and a snapshot requested before them is not `fresh` (O1).
    private func reevaluate(host: UUID, fresh: Bool) {
        guard let snapshot = hosts[host]?.snapshot else { return }
        let effects = notifications.update(host: host, snapshot: snapshot, visible: visibleRuns(host: host),
                                           settings: settingsStore.settings(for: host), now: Date(),
                                           fresh: fresh, visibleTerminals: visibleTerminals(host: host),
                                           notifiedStore: notifiedStore)
        apply(effects, host: host)
        if snapshot.isComplete {
            Notifier.reconcileDeliveredWaiting(hostID: host, activeQuestions: snapshot.waiting)
        }
        scheduleTick(host: host)
    }

    private func scheduleTick(host: UUID) {
        tickTasks[host]?.cancel(); tickTasks[host] = nil
        guard let deadline = notifications.nextDeadline(host: host) else { return }
        let delay = max(0, deadline.timeIntervalSinceNow)
        tickTasks[host] = Task { [weak self] in
            try? await Task.sleep(nanoseconds: UInt64(delay * 1_000_000_000))
            guard !Task.isCancelled, let self else { return }
            self.tickTasks[host] = nil
            self.apply(self.notifications.tick(host: host, now: Date()), host: host)
            self.scheduleTick(host: host)
        }
    }

    private func apply(_ effects: [AgentNotificationEffect], host: UUID) {
        for effect in effects {
            switch effect {
            case .post(let notice):
                guard let name = hosts[host]?.name ?? HostStore.shared.host(host)?.displayName else { continue }
                Notifier.post(notice, hostName: name, settings: settingsStore.settings(for: host))
            case .withdraw(let identifiers):
                Notifier.withdraw(identifiers)
            }
        }
    }

    /// A host was deleted: withdraw everything it delivered and release its
    /// state and settings (N-4).
    func removeHost(_ host: UUID) {
        // R2-9: stop the monitor and forget its state before any window closes,
        // so closing cannot post a last suppression release.
        hosts.removeValue(forKey: host)?.stop()
        tickTasks.removeValue(forKey: host)?.cancel()
        apply(notifications.remove(host: host), host: host)
        settingsStore.remove(host: host)
        notifiedStore.remove(host: host)
        Notifier.forgetHost(host)
        visibleByWindow.removeValue(forKey: host)
        visibleTerminalsByWindow.removeValue(forKey: host)
        update()
    }

    func disconnect(_ host: UUID) {
        // The window owns the connection status and its visibility set; this
        // stream only stops and must not turn a live tunnel into "not
        // running" in the status menu. The notification state survives: the
        // next connect() reuses it (N-1, N-8).
        hosts.removeValue(forKey: host)?.stop()
        update()
    }

    func link(_ host: UUID, live: Bool) {
        hosts[host]?.link(live)
    }

    func update() {
        rebuildDerived()
        if popover?.isShown == true { objectWillChange.send() }
        Overview.shared.batch(notify: false) {
            for host in orderedHosts where host.supported {
                // Questions, turns ending with one and unseen unexpected ends
                // (FT79-01, FT74-01); errors on their own.
                let waiting = host.snapshot?.needsYouRuns(asking: settingsStore.settings(for: host.id).asking) ?? 0
                Overview.shared.update(host.id, waiting: waiting, error: host.snapshot?.errors ?? 0)
            }
        }
        Overview.shared.refreshDock()
        let queue = self.queue
        if let answered = back.handled(queue, live: Set(orderedHosts.filter(\.online).map(\.id))) { onHandled?(answered, queue.count, back.app?.name ?? "") }
        // FT23-01's explicit away hold still follows only local work on AC.
        let local = LocalHostIdentity.local(in: HostStore.shared.hosts).flatMap { hosts[$0.id] }
        KeepAwakeCenter.shared.agentsChanged(working: LocalAwake.working(local?.snapshot, online: local?.online == true))
        onChange?()
    }

    func closePanel() { popover?.close() }

    /// Notification failures and the global shortcut use the shared anchor,
    /// including when a status menu is currently tracking.
    func showPanel() { onShowPanel?() }

    private func ensurePopover() -> NSPopover {
        if let popover {
            if popover.contentViewController == nil {
                popover.contentViewController = NSHostingController(rootView: AttentionPanel(center: self))
            }
            return popover
        }
        let popover = NSPopover()
        popover.behavior = .transient
        popover.animates = false
        popover.delegate = self
        popover.contentViewController = NSHostingController(rootView: AttentionPanel(center: self))
        self.popover = popover
        return popover
    }

    func showPanel(relativeTo button: NSStatusBarButton) {
        guard started else { return }
        rebuildDerived()
        let popover = ensurePopover()
        NSApp.activate(ignoringOtherApps: true)
        if !popover.isShown { popover.show(relativeTo: button.bounds, of: button, preferredEdge: .minY) }
        popover.contentViewController?.view.window?.makeKey()
    }

    func popoverDidClose(_ notification: Notification) {
        // Release the hosted SwiftUI view tree while closed so TimelineView timers
        // and ObservableObject observation do not run in the background.
        popover?.contentViewController = nil
    }

    /// `current` is the target id of the Agent the asking page shows; `from`
    /// that page's host. ⌃⌥Space and the panel pass neither and activate.
    func focusNext(current: String? = nil, from host: UUID? = nil, activate: Bool = true) {
        let queue = computeQueue(now: Date())
        cachedQueue = queue
        navigationError = nil
        popover?.close()
        // FT62-04: all handled after a walk that started in another App:
        // ⌃⌥Space goes back there.
        if activate, let app = back.takeApp(queue),
           let running = NSRunningApplication.runningApplications(withBundleIdentifier: app.bundleID).first {
            running.activate()
            return
        }
        let next = cursor.next(queue, current: current)
        if let next { back.jumped(to: next, waiting: isWaiting(next), from: activate ? frontApp() : nil) }
        onJump?(next, host, activate)
    }

    private func isWaiting(_ target: AttentionTarget) -> Bool {
        if let a = cachedAgentsByHost[target.host]?[target.run] { return a.state == "waiting" }
        return hosts[target.host]?.snapshot?.agents?.first { $0.run == target.run }?.state == "waiting"
    }

    /// The App in front before Argo is brought forward; nil when it is Argo.
    private func frontApp() -> AttentionReturn.App? {
        guard let app = NSWorkspace.shared.frontmostApplication, let id = app.bundleIdentifier,
              id != Bundle.main.bundleIdentifier else { return nil }
        return AttentionReturn.App(bundleID: id, name: app.localizedName ?? id)
    }

    /// The page found the user moved on: no 「已处理」, no way back.
    func handledDeclined() { back.declined() }

    func focus(_ target: AttentionTarget) {
        back.jumped(to: target, waiting: isWaiting(target), from: frontApp())
        cursor.selected(target)
        navigationError = nil
        popover?.close()
        onFocus?(target)
    }

    func focusFailed(_ message: String) {
        navigationError = message
        update()
        showPanel()
    }

    /// FT125-03: the panel's Agents, one line each, for Shortcuts/Spotlight.
    func shortcutLines() -> [AttentionShortcuts.Line] { AttentionShortcuts.lines(entries, tags: nameTag) }

    /// FT125-03: a shortcut or a link that arrives while Argo is still
    /// connecting waits for the first live snapshot, like a notification
    /// reply does. false: no host came online in time.
    func waitForSnapshot(timeout: TimeInterval = 20) async -> Bool {
        let deadline = Date().addingTimeInterval(timeout)
        while !orderedHosts.contains(where: { $0.online && $0.snapshot != nil }) {
            guard Date() < deadline else { return false }
            try? await Task.sleep(nanoseconds: 100_000_000)
        }
        return true
    }

    /// argo://attention links (AttentionShortcuts.link). None of them sends:
    /// a reply link only fills the panel's reply box.
    func handle(_ link: AttentionShortcuts.Link) {
        switch link {
        case .panel: showPanel()
        case .next: focusNext()
        case .open(let run, let host), .reply(let run, let host, _):
            Task { @MainActor in
                guard await waitForSnapshot(),
                      let entry = AttentionShortcuts.entry(run: run, host: host, in: entries) else {
                    focusFailed("链接里的 Agent 现在不在等你回复")
                    return
                }
                if case .reply(_, _, let text) = link {
                    // BG237-01: read the draft now, after the wait; the user
                    // may have typed in the panel meanwhile.
                    let fill = AttentionShortcuts.fill(draft: drafts[entry.id], linkText: text)
                    if let draft = fill.draft { drafts[entry.id] = draft; draftRevision &+= 1 }
                    if let note = fill.note { notes[entry.id] = note }
                    navigationError = nil
                    update()
                    showPanel()
                } else {
                    focus(entry.target)
                }
            }
        }
    }

    func discard(_ id: String) { failures.removeValue(forKey: id); notes.removeValue(forKey: id); drafts.removeValue(forKey: id); draftRevision &+= 1; update() }

    /// Text is preserved on failure. Notification replies may launch the app
    /// before the host is ready; allow its normal connection to finish first.
    @discardableResult func reply(_ entry: AttentionEntry, text: String) async -> Bool {
        guard !sending.contains(entry.id), !text.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty else { return false }
        sending.insert(entry.id); notes[entry.id] = "正在发送…"; update()
        defer { sending.remove(entry.id); update() }
        do {
            if hosts[entry.host]?.online != true {
                onFocus?(entry.target)
                let deadline = Date().addingTimeInterval(20)
                while hosts[entry.host]?.online != true && Date() < deadline {
                    try await Task.sleep(nanoseconds: 100_000_000)
                }
            }
            guard let host = hosts[entry.host], host.online else { throw LoomError.message("远程状态未知，请连接后重试；回复已保留") }
            // MAC-05: a 「继续…」 reply from a completion notice. loomd's queue
            // decides paste-now or wait; there is no question to match.
            if entry.question.kind == AgentContinueNotice.kind {
                let receipt = try await host.client.continueRun(entry.question.run, text: text)
                notes[entry.id] = receipt.delivered ? "已发送" : "已排队，Agent 忙完后发送"
                failures.removeValue(forKey: entry.id)
                return true
            }
            // The server rechecks against fresh native state under its hook
            // lock. This local check gives an immediate error for old notices.
            guard let id = entry.question.questionID, !id.isEmpty,
                  host.snapshot?.waiting.contains(where: { $0.questionID == id && $0.run == entry.question.run && $0.agent == entry.question.agent && $0.terminal == entry.question.terminal }) == true else {
                throw LoomError.message("这个问题已不在等你回答（可能已在终端回答），回复已保留")
            }
            let receipt = try await host.client.send(entry.question, text: text)
            guard receipt.status == "sent" else { throw LoomError.message("远程返回了未知回复状态，回复已保留") }
            notes[entry.id] = "已发送"
            failures.removeValue(forKey: entry.id)
            return true
        } catch {
            notes[entry.id] = error.localizedDescription
            failures[entry.id] = AttentionFailedReply(entry: entry, text: text, error: error.localizedDescription)
            return false
        }
    }
}
