import Foundation
import XCTest

/// The Loom (AppKit) half of the notification chain cannot run on Linux, so
/// its call sites are pinned by reading the source; the decisions themselves
/// are unit-tested in AgentNotificationsTests.
final class AgentNotificationWiringTests: XCTestCase {
    /// R4-3: page message → LoomWindow → AttentionCenter → LoomKit → Notifier.
    func testATerminalSignalGoesFromTheBridgeToTheNotifier() throws {
        let window = try LoomSource.read("LoomWindow.swift")
        let bridge = try LoomSource.slice(window, from: "case \"terminalSignal\":", to: "case \"notifySettingsQuery\":")
        XCTAssertTrue(bridge.contains("TerminalSignalMessage(body: body)"), "the shell parses the page body with the tested LoomKit entry")
        // One window shows every host (b_merge round 3): the signal belongs to the
        // host the message names, checked against the bound hosts (HostRoute).
        XCTAssertTrue(bridge.contains("guard let target, let signal = TerminalSignalMessage(body: body)"), "an unknown host is dropped")
        XCTAssertTrue(bridge.contains("AttentionCenter.shared.terminalSignal(signal, host: target)"), "the named host, never this Mac by default")

        let center = try LoomSource.read("AttentionCenter.swift")
        let signal = try LoomSource.slice(center, from: "func terminalSignal(_ message: TerminalSignalMessage", to: "/// R2-4:")
        XCTAssertTrue(signal.contains("notifications.terminalSignal(host: host, message: message,"))
        XCTAssertTrue(signal.contains("visibleTerminals: visibleTerminals(host: host)"), "the live window report decides visibility")
        XCTAssertTrue(signal.contains("apply("))
        let apply = try LoomSource.slice(center, from: "private func apply(_ effects:", to: "/// A host was deleted")
        XCTAssertTrue(apply.contains("case .post(let notice):"))
        XCTAssertTrue(apply.contains("Notifier.post(notice, hostName: name, settings: settingsStore.settings(for: host))"))
        XCTAssertTrue(apply.contains("Notifier.withdraw(identifiers)"))

        let notifier = try LoomSource.read("Notifier.swift")
        let post = try LoomSource.slice(notifier, from: "static func post(_ notice: AgentNotification", to: "private static func add(")
        for field in ["identifier: notice.identifier", "threadIdentifier: notice.threadIdentifier", "target: notice.target", "hostID: notice.host",
                      "presentation: notice.kind.presentation", "sound: choice.sound", "volume: choice.volume"] {
            XCTAssertTrue(post.contains(field), field)
        }
    }

    /// FT108-01: an Agent's own SCM build reaches the tested LoomKit rules
    /// with the build id as identity, under the host the page message names.
    func testAnAgentSCMBuildNoticeGoesFromTheBridgeToTheRules() throws {
        let window = try LoomSource.read("LoomWindow.swift")
        let bridge = try LoomSource.slice(window, from: "case \"agentNotice\":", to: "case \"terminalSignal\":")
        XCTAssertTrue(bridge.contains("if kind == AgentExternalNoticeKind.scmBuild.rawValue {"))
        XCTAssertTrue(bridge.contains("AttentionCenter.shared.scmBuildNotice(run: run, build: (body[\"at\"] as? String) ?? \"\","))
        XCTAssertTrue(bridge.contains("ok: (body[\"ok\"] as? Bool) ?? false,"))
        XCTAssertTrue(bridge.contains("guard let target, let kind"))
        XCTAssertTrue(bridge.contains("host: target)"))
        let center = try LoomSource.read("AttentionCenter.swift")
        let notice = try LoomSource.slice(center, from: "func scmBuildNotice(", to: "/// A plain terminal signal")
        XCTAssertTrue(notice.contains("notifications.scmBuild(host: host, agent: agent, build: build, ok: ok, title: title, body: body,"))
        XCTAssertTrue(notice.contains("settings: settingsStore.settings(for: host)), host: host)"))
    }

    /// FT21-02: the notice's 「换 CLI 接着做…」 is a registered action; its
    /// response keeps the action on the target, and the page gets it.
    func testSwitchCLIActionReachesThePage() throws {
        let notifier = try LoomSource.read("Notifier.swift")
        let post = try LoomSource.slice(notifier, from: "static func post(_ notice: AgentNotification", to: "private static func add(")
        XCTAssertTrue(post.contains("switchCLI: notice.offersSwitchCLI"))
        let raw = try LoomSource.slice(notifier, from: "static func post(title: String", to: "/// Removes delivered")
        XCTAssertTrue(raw.contains("if switchCLI { NotifyReply.prepareSwitchCLI(content) }"))
        let reply = try LoomSource.read("NotifyReply.swift")
        XCTAssertTrue(reply.contains("UNNotificationAction(identifier: AgentNotification.switchCLIAction"))
        let registered = try LoomSource.slice(reply, from: "static func registered()", to: "}")
        XCTAssertTrue(registered.contains("Set(categories.values).union([switchCLICategory"), "registering reply categories keeps the switch category")
        XCTAssertTrue(registered.contains("budgetCategory"), "registering reply categories keeps the budget category")
        XCTAssertTrue(registered.contains("continueCategory"), "registering reply categories keeps the continue category after relaunch")
        // Every registration (questions, MAC-05 「继续…」, the switch itself) keeps it.
        XCTAssertEqual(reply.components(separatedBy: "setNotificationCategories(").count,
                       reply.components(separatedBy: "setNotificationCategories(registered())").count)
        let delegate = try LoomSource.read("AppDelegate.swift")
        let receive = try LoomSource.slice(delegate, from: "didReceive response: UNNotificationResponse) async {", to: "let raw = info[Notifier.hostKey]")
        XCTAssertTrue(receive.contains("target.responding(to: response.actionIdentifier)"))
        let nav = try LoomSource.read("AttentionNavigation.swift")
        XCTAssertTrue(nav.contains("\"action\": target.action ?? \"\""), "the page sees the action")
    }

    /// FT47-03: a grouped error notice is silent on updates, and its view
    /// target survives the click: decoded with the LoomKit rule and handed to
    /// the page with the view.
    func testAGroupedErrorNoticeReachesThePageAsAView() throws {
        let notifier = try LoomSource.read("Notifier.swift")
        let post = try LoomSource.slice(notifier, from: "static func post(_ notice: AgentNotification", to: "private static func add(")
        XCTAssertTrue(post.contains("silent: notice.silent") && post.contains("presentation: notice.kind.presentation"))
        XCTAssertTrue(notifier.contains("let audible = !silent && sound != .none"), "silent wins over every selected sound")
        XCTAssertTrue(notifier.contains("content.sound = audible && sound == .systemDefault ? .default : nil"), "only the system default uses UNNotificationSound")
        let reply = try LoomSource.read("NotifyReply.swift")
        XCTAssertTrue(try LoomSource.slice(reply, from: "static func target(", to: "static func prepare(").contains("target.deliverable"))
        let nav = try LoomSource.read("AttentionNavigation.swift")
        let deliver = try LoomSource.slice(nav, from: "private func deliver(", to: "page.callAsyncJavaScript")
        XCTAssertTrue(deliver.contains(#"fields["view"] = view"#))
    }

    /// FT74-01/FT79-01: the Dock badge counts what the LoomKit rule counts,
    /// under the host's sub-switch, and the page's sub-switch reaches the
    /// shell both ways.
    func testTheBadgeAndTheAskingSwitchAreWired() throws {
        let center = try LoomSource.read("AttentionCenter.swift")
        let update = try LoomSource.slice(center, from: "    func update() {", to: "func closePanel()")
        XCTAssertTrue(update.contains("host.snapshot?.needsYouRuns(asking: settingsStore.settings(for: host.id).asking)"))
        XCTAssertTrue(update.contains("Overview.shared.update(host.id, waiting: waiting,"))
        let window = try LoomSource.read("LoomWindow.swift")
        let set = try LoomSource.slice(window, from: "case \"notifySettings\":", to: "case \"agentNotice\":")
        XCTAssertTrue(set.contains("settings.asking = asking"))
        let query = try LoomSource.slice(window, from: "case \"notifySettingsQuery\":", to: "case \"openExternal\":")
        XCTAssertTrue(query.contains(#"asking: (body["asking"] as? Bool) ?? true"#))
        XCTAssertTrue(query.contains(#"asking:\(settings.asking),reply:\(settings.reply)"#))
        XCTAssertTrue(set.contains("settings.reply = reply"), "FT74-02")
    }

    /// FT5-02: a silent done notice stays passive. Choosing an audible sound
    /// explicitly opts into an active notification, including system default.
    func testThePresentationReachesTheSystemNotification() throws {
        let notifier = try LoomSource.read("Notifier.swift")
        let post = try LoomSource.slice(notifier, from: "reply: AttentionQuestion? = nil, identifier: String? = nil,", to: "static func withdraw(")
        XCTAssertTrue(post.contains("presentation: NotificationPresentation? = nil"), "other callers keep the default")
        for line in ["content.sound = audible && sound == .systemDefault ? .default : nil", "if let presentation {",
                     "content.interruptionLevel = presentation.passive && !audible ? .passive : .active",
                     "content.relevanceScore = presentation.relevance"] {
            XCTAssertTrue(post.contains(line), line)
        }
    }

    /// Per-kind preferences use the same host-scoped settings as the switches.
    /// Preview only plays audio; the test button constructs a real system notice.
    func testSoundPreferencesPreviewAndTestNotificationAreWired() throws {
        let window = try LoomSource.read("LoomWindow.swift")
        let set = try LoomSource.slice(window, from: "case \"notifySettings\":", to: "case \"nextAttention\":")
        for line in ["guard let sounds = pageNotificationSounds(body)", "if sounds.present { settings.applySounds(from: sounds.settings) }",
                     "case \"notifySoundPreview\":", "Notifier.preview(sound: choice.sound, volume: choice.volume)",
                     "case \"notifyTest\":", "Notifier.test(kind: kind, settings: AttentionCenter.shared.notificationSettings(host: routed.hostID)"] {
            XCTAssertTrue(set.contains(line), line)
        }
        let query = try LoomSource.slice(window, from: "case \"notifySettingsQuery\":", to: "case \"clipboardWrite\":")
        for line in ["if sounds.present { proposed.applySounds(from: sounds.settings) }",
                     "needsYouSound:'\\(settings.needsYouSound.rawValue)'", "doneVolume:\\(settings.doneVolume)"] {
            XCTAssertTrue(query.contains(line), line)
        }

        let notifier = try LoomSource.read("Notifier.swift")
        let test = try LoomSource.slice(notifier, from: "static func test(kind: AgentNotificationKind", to: "/// Removes delivered")
        for line in ["settings.sound(for: kind)", "identifier: \"loom.test.\\(UUID().uuidString)\"",
                     "needsYou: true, presentation: kind.presentation", "sound: choice.sound", "volume: choice.volume"] {
            XCTAssertTrue(test.contains(line), line)
        }
        let add = try LoomSource.slice(notifier, from: "private static func add(", to: "\n    }\n}")
        XCTAssertTrue(add.contains("NotificationSoundPlayer.shared.play(sound, volume: volume)"))
        XCTAssertTrue(add.contains("UNUserNotificationCenter.current().add(UNNotificationRequest("))
        let player = try LoomSource.slice(notifier, from: "private final class NotificationSoundPlayer", to: "/// System notifications;")
        XCTAssertTrue(player.contains("NSSound(named: NSSound.Name(name))?.copy() as? NSSound"),
                      "copy AppKit's cached named NSSound so overlapping sounds keep independent volume and playback")
        XCTAssertTrue(notifier.contains("content.userInfo[soundKey] = sound.rawValue"), "permission-held content keeps its sound")
        XCTAssertTrue(notifier.contains("sound.volume = Float(AgentNotificationSettings.normalizedVolume(volume)) / 100"))
    }

    /// R2-5/R2-6/R4-4: a visibility or switch change never evaluates the
    /// cached snapshot; it asks for a fresh one, and only a snapshot arrival
    /// evaluates. Evaluating the cache here is what made a just-handled
    /// question or error flash.
    func testOnlyAFreshSnapshotEvaluatesNotifications() throws {
        let center = try LoomSource.read("AttentionCenter.swift")
        let triggers = [
            ("func setVisible(", "func clearVisible("),
            ("func clearVisible(", "/// The window that sent"),
            ("func setNotificationSettings(", "/// A page event delivered"),
            ("func adoptNotificationSettings(", "private func visibleRuns("),
        ]
        for (start, end) in triggers {
            let body = try LoomSource.slice(center, from: start, to: end)
            XCTAssertTrue(body.contains("refreshSnapshot()"), "\(start) asks for a fresh snapshot")
            XCTAssertFalse(body.contains("reevaluate("), "\(start) must not evaluate the cached snapshot")
            XCTAssertFalse(body.contains("notifications.update("), "\(start) must not evaluate the cached snapshot")
        }
        let calls = center.components(separatedBy: "reevaluate(host: ").count - 1
        XCTAssertEqual(calls, 2, "the definition and the onSnapshot callback only")
        XCTAssertTrue(center.contains("monitor.onSnapshot = { [weak self] _, fresh in self?.reevaluate(host: host.id, fresh: fresh) }"))
        let reevaluate = try LoomSource.slice(center, from: "private func reevaluate(host: UUID, fresh: Bool)", to: "private func scheduleTick")
        XCTAssertTrue(reevaluate.contains("fresh: fresh,"), "O1: the plan's freshness reaches the state machine")
        XCTAssertEqual(center.components(separatedBy: "notifications.update(").count - 1, 1, "reevaluate is the only evaluation")
    }

    /// O1: every reload takes a ticket before it is sent, only an accepted
    /// response is stored and evaluated, and a refresh asked for during
    /// another runs once after it.
    func testTheHostMonitorOrdersItsReloadsThroughThePlan() throws {
        let host = try LoomSource.read("AttentionHost.swift")
        let reload = try LoomSource.slice(host, from: "private func reload(_ gen: Int)", to: "private func changed()")
        let ticket = try XCTUnwrap(reload.range(of: "let ticket = plan.ticket()"))
        let send = try XCTUnwrap(reload.range(of: "client.snapshot()"))
        XCTAssertTrue(ticket.lowerBound < send.lowerBound, "the ticket is the request time")
        let accept = try XCTUnwrap(reload.range(of: "if case .apply(let fresh) = plan.accept(ticket) {"))
        for effect in ["snapshot = value", "onSnapshot?(value, fresh)"] {
            let at = try XCTUnwrap(reload.range(of: effect), effect)
            XCTAssertTrue(accept.lowerBound < at.lowerBound, "\(effect) only for an accepted response")
        }
        let refresh = try LoomSource.slice(host, from: "func refreshSnapshot()", to: "private func listen(")
        XCTAssertTrue(refresh.contains("plan.inputsChanged()"), "responses requested before this change are not fresh")
        XCTAssertTrue(refresh.contains("guard plan.requestRefresh() else { return }"))
        XCTAssertTrue(refresh.contains("if self.plan.refreshFinished() { self.startRefresh(gen) }"), "a coalesced request runs after the flight")
        XCTAssertFalse(host.contains("refreshing"), "no drop-while-in-flight flag")
        let start = try LoomSource.slice(host, from: "    func start() {", to: "    func pause() {")
        XCTAssertTrue(start.contains("plan = AttentionRefreshPlan()"), "a new stream starts a new order")
    }

    /// BH-NEXT-07 (refuted): a tunnel drop leaves the windows and pages
    /// open, and the page keeps reporting over the local bridge, so the
    /// visibility sets stay current. The page reports only changes; clearing
    /// them here would make the shell think nothing is watched after the
    /// reconnect. Windows clear their own set when they close, minimize,
    /// become fully obscured, reload or lose their renderer (BH-NEXT-08:
    /// a crashed page that is not reloaded reports nothing again).
    func testADisconnectKeepsTheWindowsVisibility() throws {
        let center = try LoomSource.read("AttentionCenter.swift")
        let disconnect = try LoomSource.slice(center, from: "func disconnect(_ host: UUID)", to: "func link(_ host: UUID")
        XCTAssertFalse(disconnect.contains("visibleByWindow"))
        XCTAssertFalse(disconnect.contains("visibleTerminalsByWindow"))
        let window = try LoomSource.read("LoomWindow.swift")
        for hook in ["func windowWillClose(", "func windowDidMiniaturize(", "func windowDidChangeOcclusionState(",
                     "func webViewWebContentProcessDidTerminate("] {
            let body = try LoomSource.slice(window, from: hook, to: "\n    }\n")
            XCTAssertTrue(body.contains("clearVisibleAgents()"), hook)
        }
        // Every bound host's set of this window goes, not only this Mac's.
        let clear = try LoomSource.slice(window, from: "private func clearVisibleAgents() {", to: "\n    }\n")
        XCTAssertTrue(clear.contains("for id in bound.keys { AttentionCenter.shared.clearVisible(host: id, window: ObjectIdentifier(self)) }"), clear)
    }

    /// BH-NEXT-13: the permission-prompt queue is the LoomKit one.
    func testTheNotifierQueuesOneRequestPerIdentifier() throws {
        let notifier = try LoomSource.read("Notifier.swift")
        XCTAssertTrue(notifier.contains("private static var pending = PendingNotifications<UNMutableNotificationContent>()"))
        XCTAssertFalse(notifier.contains("pending.append("))
        XCTAssertEqual(notifier.components(separatedBy: "pending.add(id, content)").count - 1, 2, ".hold and .ask (NotificationGate)")
        // FT16-03: the queue drains through apply(), on a grant or a denial.
        XCTAssertTrue(notifier.contains("for item in pending.drain() { add(item.content, identifier: item.identifier) }"))
    }

    /// bughunt_mac M1 (refuted): AttentionHost needs no deinit. The center
    /// is its only owner, and every path that drops or replaces one stops it
    /// first; stop() invalidates the ping timer and cancels the socket and
    /// both tasks. The timer and tasks hold the monitor weakly. While the
    /// stream runs, its task keeps the monitor alive, so a deinit could not
    /// run in the "forgot to stop" case anyway (and a @MainActor deinit
    /// cannot call the isolated stop()).
    func testEveryAttentionHostIsStoppedBeforeTheCenterDropsIt() throws {
        let sources = URL(fileURLWithPath: #filePath).deletingLastPathComponent().deletingLastPathComponent()
            .deletingLastPathComponent().appendingPathComponent("Sources/Loom")
        let files = try FileManager.default.contentsOfDirectory(atPath: sources.path).filter { $0.hasSuffix(".swift") }
        let constructions = try files.reduce(0) {
            $0 + (try LoomSource.read($1).components(separatedBy: "AttentionHost(host:").count - 1)
        }
        XCTAssertEqual(constructions, 1, "only AttentionCenter.connect creates one")

        let center = try LoomSource.read("AttentionCenter.swift")
        XCTAssertEqual(center.components(separatedBy: "hosts.removeValue(forKey: host)").count - 1,
                       center.components(separatedBy: "hosts.removeValue(forKey: host)?.stop()").count - 1,
                       "every removal stops the monitor")
        XCTAssertTrue(center.contains("hosts[host.id]?.stop()\n        let monitor = AttentionHost("), "a replaced monitor is stopped")
        XCTAssertTrue(center.contains("hosts.values.forEach { $0.stop() }\n        hosts = [:]"))
        XCTAssertEqual(center.components(separatedBy: "hosts[host.id] = ").count - 1, 1, "no other assignment")

        let host = try LoomSource.read("AttentionHost.swift")
        let pause = try LoomSource.slice(host, from: "    func pause() {", to: "    func stop()")
        for cleanup in ["stream?.cancel(); stream = nil", "refresh?.cancel(); refresh = nil",
                        "socket?.cancel(with: .goingAway, reason: nil); socket = nil", "ping?.invalidate(); ping = nil"] {
            XCTAssertTrue(pause.contains(cleanup), cleanup)
        }
        let stop = try LoomSource.slice(host, from: "    func stop() {", to: "    func refreshSnapshot()")
        for line in ["guard !stopped else { return }", "stopped = true", "linkAvailable = false",
                     "onChange = nil", "onSnapshot = nil",
                     "recovery.onExternalRestart = nil", "recovery.needsRound = { false }",
                     "pause()", "client.close()"] {
            XCTAssertTrue(stop.contains(line), line)
        }
        let detachRestart = try XCTUnwrap(stop.range(of: "recovery.onExternalRestart = nil")).lowerBound
        let detachNeeds = try XCTUnwrap(stop.range(of: "recovery.needsRound = { false }")).lowerBound
        let pauseCall = try XCTUnwrap(stop.range(of: "pause()")).lowerBound
        let closeCall = try XCTUnwrap(stop.range(of: "client.close()")).lowerBound
        XCTAssertLessThan(detachRestart, pauseCall)
        XCTAssertLessThan(detachNeeds, pauseCall)
        XCTAssertLessThan(pauseCall, closeCall)
        XCTAssertTrue(host.contains("Timer(timeInterval: 15, repeats: true) { [weak self] _ in"))
        XCTAssertTrue(host.contains("RunLoop.main.add(timer, forMode: .common)"))
        XCTAssertTrue(host.contains("stream = Task { [weak self] in await self?.listen(gen) }"))
    }

    /// bughunt_mac M5 (refuted): the tick task inherits the center's main
    /// actor, so it cannot interleave with removeHost between its cancel
    /// check and apply: its only suspension is the sleep, which a cancel ends
    /// at once, and the check follows it directly. A tick that ran before the
    /// removal is withdrawn by the removal itself (AgentNotificationsTests).
    func testATickCannotPostForARemovedHost() throws {
        let center = try LoomSource.read("AttentionCenter.swift")
        XCTAssertTrue(center.contains("@MainActor\nfinal class AttentionCenter"))
        let tick = try LoomSource.slice(center, from: "tickTasks[host] = Task { [weak self] in", to: "private func apply(")
        XCTAssertEqual(tick.components(separatedBy: "await").count - 1, 1, "one suspension point")
        XCTAssertTrue(tick.contains("try? await Task.sleep(nanoseconds: UInt64(delay * 1_000_000_000))\n            guard !Task.isCancelled, let self else { return }"))
        let remove = try LoomSource.slice(center, from: "func removeHost(_ host: UUID)", to: "func disconnect(")
        let cancel = try XCTUnwrap(remove.range(of: "tickTasks.removeValue(forKey: host)?.cancel()"))
        let forget = try XCTUnwrap(remove.range(of: "apply(notifications.remove(host: host), host: host)"))
        XCTAssertTrue(cancel.lowerBound < forget.lowerBound)
    }

    /// BG237-01: the reply link merges with the draft as it is after the
    /// snapshot wait (the user may type meanwhile), never assigns over it.
    func testAReplyLinkMergesWithTheCurrentDraft() throws {
        let center = try LoomSource.read("AttentionCenter.swift")
        let handle = try LoomSource.slice(center, from: "func handle(_ link: AttentionShortcuts.Link)", to: "func discard(")
        XCTAssertFalse(handle.contains("drafts[entry.id] = text"))
        let wait = try XCTUnwrap(handle.range(of: "await waitForSnapshot()"))
        let fill = try XCTUnwrap(handle.range(of: "AttentionShortcuts.fill(draft: drafts[entry.id], linkText: text)"))
        XCTAssertLessThan(wait.lowerBound, fill.lowerBound)
        XCTAssertTrue(handle.contains("notes[entry.id] = note"))
    }

    /// EX1-03: the menu bar and the panel show the same online-host stuck
    /// list; its rows only navigate.
    func testTheStuckGroupReachesTheMenuAndThePanel() throws {
        let center = try LoomSource.read("AttentionCenter.swift")
        XCTAssertTrue(center.contains("StuckAgents.list(orderedHosts.filter(\\.online)"))
        let menu = try LoomSource.read("MenuBarCenter.swift")
        XCTAssertTrue(menu.contains("stuck: StuckAgents.menuRows(AttentionCenter.shared.stuck, now: Date())"))
        XCTAssertTrue(menu.contains("case .stuckAgent(let target): AttentionCenter.shared.focus(target)"))
        let panel = try LoomSource.read("AttentionPanel.swift")
        XCTAssertTrue(panel.contains("let stuck = center.stuck"))
        XCTAssertTrue(panel.contains("Button(\"打开 Agent\") { center.focus(s.target) }"))
    }

    /// BG1-21: both Mac entries follow the host's terminal-only verdict; a
    /// background job (FT149-02) offers no reply in either.
    func testTerminalOnlyAndBackgroundQuestionsOfferNoReplyInNotificationOrPanel() throws {
        let notify = try LoomSource.read("NotifyReply.swift")
        let prepare = try LoomSource.slice(notify, from: "static func prepare(", to: "categories[identifier] =")
        let background = try XCTUnwrap(prepare.range(of: "if question.isBackground { return }"))
        XCTAssertTrue(background.lowerBound < (try XCTUnwrap(prepare.range(of: "notice.replyActions.map"))).lowerBound, "no actions for a background job")
        XCTAssertTrue(prepare.contains("notice.replyActions.map"), "notification actions come from the tested LoomKit list")
        XCTAssertFalse(prepare.contains("question.options.prefix"), "no second list of choices beside it")
        XCTAssertTrue(prepare.contains("if let reason = question.terminalOnly"), "the reason is in the notification body")
        XCTAssertTrue(prepare.contains("notice.optionLines"), "FT76-02: the choices' notes are in the body")
        let panel = try LoomSource.read("AttentionPanel.swift")
        let row = try LoomSource.slice(panel, from: "var body: some View {\n        let q = entry.question", to: "@ViewBuilder private func replyControls")
        XCTAssertTrue(row.contains("if let reason = q.terminalOnly {"))
        XCTAssertTrue(row.contains("if q.acceptsReply { replyControls(q, label:"), "options, text box and 发送 only for answerable questions")
        let controls = try LoomSource.slice(panel, from: "@ViewBuilder private func replyControls", to: "private func send(")
        for part in ["ForEach(Array(q.options.enumerated())", "TextEditor(", "Button(\"发送\")", "q.optionNotes"] { XCTAssertTrue(controls.contains(part), part) }
    }

    /// Budget guard: the notice registers 继续观察 / 打开会话 / 打断, and the
    /// interrupt action goes through the tested client to loomd's existing
    /// endpoint (never a second stop path in the shell).
    func testBudgetNoticeRegistersItsThreeActions() throws {
        let notifier = try LoomSource.read("Notifier.swift")
        let post = try LoomSource.slice(notifier, from: "static func post(_ notice: AgentNotification", to: "private static func add(")
        XCTAssertTrue(post.contains("budget: notice.offersBudget"))
        let raw = try LoomSource.slice(notifier, from: "static func post(title: String", to: "/// Removes delivered")
        XCTAssertTrue(raw.contains("if budget { NotifyReply.prepareBudget(content) }"))
        let reply = try LoomSource.read("NotifyReply.swift")
        let category = try LoomSource.slice(reply, from: "private static let budgetCategory", to: "static func prepareBudget")
        for part in ["title: \"继续观察\"", "title: \"打开会话\"", "title: \"打断\"",
                     "budgetWatchAction", "budgetOpenAction", "budgetInterruptAction"] {
            XCTAssertTrue(category.contains(part), part)
        }
        let handle = try LoomSource.slice(reply, from: "static func handle(_ response", to: "if let payload = response.notification.request.content.userInfo[continueKey]")
        XCTAssertTrue(handle.contains("AttentionCenter.shared.interrupt(target)"), "打断 reuses the one interrupt call")
        XCTAssertTrue(handle.contains("AttentionCenter.shared.focus(target)"), "打开会话 and a failed 打断 open the run")
        let client = try LoomSource.read("Attention.swift", target: "LoomKit")
        XCTAssertTrue(client.contains("path: \"/api/agents/\\(path)/interrupt\", method: \"POST\""))
        let center = try LoomSource.read("AttentionCenter.swift")
        XCTAssertTrue(center.contains("try await host.client.interrupt(run: target.run)"))
    }

    /// FT62-02: a permission row offers only 「去终端批准」, the existing open
    /// path; Return triggers it on the first permission row.
    func testPermissionRowIsAnApproveInTheTerminalButton() throws {
        let panel = try LoomSource.read("AttentionPanel.swift")
        XCTAssertTrue(panel.contains("approveDefault: entry.id == center.entries.first(where: { $0.question.isPermission })?.id"))
        let row = try LoomSource.slice(panel, from: "var body: some View {\n        let q = entry.question", to: "@ViewBuilder private func replyControls")
        XCTAssertTrue(row.contains("q.isPermission ? \"去终端批准\" : \"打开 Agent\""))
        XCTAssertTrue(row.contains("if approveDefault { open.keyboardShortcut(.defaultAction) } else { open }"))
        XCTAssertTrue(row.contains("{ center.focus(entry.target) }"), "the same landing as 打开 Agent")
    }

    func testAttentionOverviewMenuBarAvoidRedundantRefreshAndTCCStorms() throws {
        let host = try LoomSource.read("AttentionHost.swift")
        let reload = try LoomSource.slice(host, from: "private func reload(_ gen: Int)", to: "private func changed()")
        XCTAssertTrue(reload.contains("previousSnapshot != snapshot"), "identical reload must skip onChange")

        let overview = try LoomSource.read("Overview.swift")
        XCTAssertTrue(overview.contains("func batch(notify: Bool = true"))
        let ovUpdate = try LoomSource.slice(overview, from: "func update(_ id: UUID", to: "func refreshDock()")
        XCTAssertTrue(ovUpdate.contains("guard next != state else { return }"))

        let center = try LoomSource.read("AttentionCenter.swift")
        XCTAssertTrue(center.contains("Overview.shared.batch(notify: false)"))
        XCTAssertFalse(center.contains("@Published var drafts"), "typing drafts must not broadcast objectWillChange")
        XCTAssertTrue(center.contains("func popoverDidClose(_ notification: Notification)"))

        let menu = try LoomSource.read("MenuBarCenter.swift")
        let refresh = try LoomSource.slice(menu, from: "private func refresh() {", to: "private func loadPermissions()")
        XCTAssertFalse(refresh.contains("MacCapPermissions.accessibility"), "refresh must use cached TCC permission state")
        XCTAssertFalse(refresh.contains("MacCapPermissions.screenRecording"), "refresh must use cached TCC permission state")
        XCTAssertTrue(refresh.contains("if key != lastRenderedButton"))

        let panel = try LoomSource.read("AttentionPanel.swift")
        let row = try LoomSource.slice(panel, from: "private struct AttentionQuestionRow", to: "@ViewBuilder private func replyControls")
        XCTAssertTrue(row.contains(".onChange(of: initialText)"), "initialText changes from failed replies must prefill draftText when no explicit draft exists")
        XCTAssertTrue(row.contains("if center.drafts[entry.id] == nil, draftText != next { draftText = next }"))
    }

    func testDeliveredNotificationCleanupAndPersistedNotifiedStoreAreWired() throws {
        let notifier = try LoomSource.read("Notifier.swift")
        let setUp = try LoomSource.slice(notifier, from: "static func setUp(", to: "static func refreshPermission()")
        XCTAssertTrue(setUp.contains("reconcileDeliveredOnLaunch()"), "launch sweeps leftover MacCap ask notices")

        let launchCleanup = try LoomSource.slice(notifier, from: "static func reconcileDeliveredOnLaunch()", to: "static func reconcileDeliveredWaiting(")
        XCTAssertTrue(launchCleanup.contains("UNUserNotificationCenter.current().getDeliveredNotifications"))
        XCTAssertTrue(launchCleanup.contains("AttentionNotice.staleDeliveredMacCapAskIdentifiers(delivered: delivered)"))
        XCTAssertTrue(launchCleanup.contains("withdraw(toRemove)"))

        let waitingCleanup = try LoomSource.slice(notifier, from: "static func reconcileDeliveredWaiting(", to: "static func forgetHost(")
        XCTAssertTrue(waitingCleanup.contains("UNUserNotificationCenter.current().getDeliveredNotifications"))
        XCTAssertTrue(waitingCleanup.contains("AttentionNotice.activeWaitingIdentifiers(host: hostID, questions: activeQuestions)"))
        XCTAssertTrue(waitingCleanup.contains("AttentionNotice.staleDeliveredWaitingIdentifiers("))
        XCTAssertTrue(waitingCleanup.contains("guard reconcileGen[hostID] == gen else { return }"))
        XCTAssertTrue(waitingCleanup.contains("withdraw(stale)"))

        let center = try LoomSource.read("AttentionCenter.swift")
        XCTAssertTrue(center.contains("private let notifiedStore = NotifiedWaitingQuestionStore()"))
        let reevaluate = try LoomSource.slice(center, from: "private func reevaluate(host: UUID, fresh: Bool)", to: "private func scheduleTick")
        XCTAssertTrue(reevaluate.contains("notifiedStore: notifiedStore"))
        XCTAssertTrue(reevaluate.contains("if snapshot.isComplete {"))
        XCTAssertTrue(reevaluate.contains("Notifier.reconcileDeliveredWaiting(hostID: host, activeQuestions: snapshot.waiting)"))
        let remove = try LoomSource.slice(center, from: "func removeHost(_ host: UUID)", to: "func disconnect(")
        XCTAssertTrue(remove.contains("notifiedStore.remove(host: host)"))
        XCTAssertTrue(remove.contains("Notifier.forgetHost(host)"))
    }
}
