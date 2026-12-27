import Foundation
import XCTest

/// browser_ux call sites in the AppKit target, pinned by their source (the
/// decisions are tested in BrowserAgentUXTests).
final class BrowserAgentUXWiringTests: XCTestCase {
    /// B-01: a browser notice has no reply actions; a click opens its tab.
    func testBrowserNoticeHasNoReplyAndNavigatesToItsTab() throws {
        let reply = try LoomSource.read("NotifyReply.swift")
        let prepare = try LoomSource.slice(reply, from: "static func prepare(", to: "categories[identifier] =")
        XCTAssertTrue(prepare.contains("notice.replyActions.map"), "actions come from the LoomKit list, empty unless acceptsReply")
        let nav = try LoomSource.read("AttentionNavigation.swift")
        XCTAssertTrue(nav.contains("if let tab = target.tab { fields[\"tab\"] = tab }"))
        XCTAssertTrue(nav.contains("let args = [\"target\": fields]"))
        let panel = try LoomSource.read("AttentionPanel.swift")
        XCTAssertTrue(panel.contains("if q.acceptsReply { replyControls(q, label:"))
    }

    /// B-04: every actionable target is cued; type/scroll/screenshot too, the
    /// screenshot only after its capture.
    func testActionsAreCued() throws {
        let auto = try LoomSource.read("BrowserAutomation.swift")
        let point = try LoomSource.slice(auto, from: "private func actionPoint(", to: "/// After a script focus")
        XCTAssertTrue(point.contains("if a.ok {\n                cue(view, r.op, a)\n                return a"))
        let type = try LoomSource.slice(auto, from: "case \"type\":", to: "case \"press\":")
        XCTAssertTrue(type.contains("await cueFocused(view)"))
        let scroll = try LoomSource.slice(auto, from: "case \"scroll\":", to: "case \"wait\":")
        XCTAssertTrue(scroll.contains("await cueRef(view, f, t, ref: ref, op: r.op)"))
        XCTAssertTrue(scroll.contains("cueEdge(view, r.op)"))
        let shot = try LoomSource.slice(auto, from: "case \"screenshot\":", to: "case \"pdf\":")
        let capture = try XCTUnwrap(shot.range(of: "try await screenshot(view, r)"))
        let edge = try XCTUnwrap(shot.range(of: "cueEdge(view, r.op)"))
        XCTAssertLessThan(capture.lowerBound, edge.lowerBound, "the flash must never be in the picture")
        let cue = try LoomSource.slice(auto, from: "private func cue(", to: "/// A ref that was not made actionable")
        XCTAssertTrue(cue.contains("BrowserActionCue.outlines(op)"))
        XCTAssertTrue(cue.contains("tabs.outline(view, rect: rect)"))
        XCTAssertTrue(cue.contains("tabs.announceAction(view, op: op, target: a.name)"))
        let tabs = try LoomSource.read("BrowserTabs.swift")
        let outline = try LoomSource.slice(tabs, from: "func outline(_ view: LoomBrowserView", to: "/// B-04: tells the panes")
        XCTAssertTrue(outline.contains("if let shown = cueBoxes[tab], shown.superview === view {"), "a newer cue reuses the shown outline")
        XCTAssertTrue(outline.contains("self.cueGenerations.isCurrent(tab, generation)"), "only the latest fade removes it")
        XCTAssertTrue(outline.contains("ctx.duration = BrowserActionCue.duration"))
        let announce = try LoomSource.slice(tabs, from: "func announceAction(", to: "func commandFocus(")
        XCTAssertTrue(announce.contains("BrowserActionCue.event(ws: t.ws, tab: view.tabID, op: op, target: target)"))
    }

    /// B-06: the preference is set through the guarded switch on every tab's
    /// configuration, and 「检查网页」 prefers the in-app inspector.
    func testInspectorIsEnabledGuardedAndPreferred() throws {
        let tabs = try LoomSource.read("BrowserTabs.swift")
        let config = try LoomSource.slice(tabs, from: "private func configuration() -> WKWebViewConfiguration {", to: "return config")
        XCTAssertTrue(config.contains("inspector = BrowserInspector.enable(WebKitDeveloperExtras(preferences: config.preferences))"))
        let inspect = try LoomSource.slice(tabs, from: "case \"browserInspect\":", to: "case \"browser\":")
        XCTAssertTrue(inspect.contains("if inspector == .inApp"))
        XCTAssertTrue(inspect.contains("BrowserInspection.showInApp(view)"))
        XCTAssertTrue(inspect.contains("BrowserInspection.openSafari"), "Safari stays the fallback")
        let inspection = try LoomSource.read("BrowserInspection.swift")
        let prefs = try LoomSource.slice(inspection, from: "struct WebKitDeveloperExtras", to: "\n}\n")
        XCTAssertTrue(prefs.contains("preferences.responds(to: Self.getter) && preferences.responds(to: Self.setter)"))
        XCTAssertTrue(prefs.contains("guard isAvailable, let imp = preferences.method(for: Self.setter)"))
        XCTAssertFalse(prefs.contains("setValue("), "never KVC: a missing key raises NSUnknownKeyException")
        let show = try LoomSource.slice(inspection, from: "static func showInApp(", to: "\n    }\n")
        XCTAssertTrue(show.contains("view.responds(to: inspectorGetter)"))
        XCTAssertTrue(show.contains("inspector.responds(to: show)"))
    }
}

/// D66 修订 call sites: every host connection follows the one global switch.
final class BrowserGlobalGrantWiringTests: XCTestCase {
    func testHostReconcilesWithTheGlobalSwitch() throws {
        let host = try LoomSource.read("BrowserHost.swift")
        XCTAssertTrue(host.contains("access.listen(self) { [weak self] in self?.reconcileGrant() }"), "every host follows a change")
        XCTAssertTrue(host.contains("access.stopListening(self)"))
        XCTAssertTrue(host.contains("supportsAll = BrowserGrantPlan.supportsAll(hello: object)"))
        let hello = try LoomSource.slice(host, from: "private func handleHello(", to: "private func handleCatalog(")
        XCTAssertTrue(hello.contains("reconcileGrant()"), "a reconnect grants again without asking")
        let catalog = try LoomSource.slice(host, from: "private func handleCatalog(", to: "private func apply(")
        XCTAssertTrue(catalog.contains("reconcileGrant()"), "a ready that arrives with a later catalog grants too")
        let request = try LoomSource.slice(host, from: "case \"grantRequest\":", to: "case \"grantRequestCancel\":")
        let auto = try XCTUnwrap(request.range(of: "if access.allowed, !access.suspended"))
        let card = try XCTUnwrap(request.range(of: "tabs.showGrantRequest(object)"))
        XCTAssertLessThan(auto.lowerBound, card.lowerBound, "an allowed Mac never shows the card")
        XCTAssertTrue(host.contains("tabs.onGrantRevoke = { [weak self] _ in self?.access.setAllowed(false) }"), "停止 Agent revokes every host")
        XCTAssertTrue(host.contains("tabs.onGrantAllow = { [weak self] ws in self?.allowEverywhere(requested: ws) }"))
        let reconcile = try LoomSource.slice(host, from: "private func reconcileGrant(", to: "/// A grant for `ws`")
        XCTAssertTrue(reconcile.contains("held: pendingGrant?.workspace ?? grant?.workspace"), "a grant in flight counts as held")
        XCTAssertTrue(reconcile.contains("case .revoke: revokeGrant(reason: access.suspension ?? \"user\")"))
        let tabs = try LoomSource.read("BrowserTabs.swift")
        let lifecycle = try LoomSource.slice(tabs, from: "private func installLifecycleObservers()", to: "// MARK: Catalog")
        XCTAssertFalse(lifecycle.contains("onGrantRevoke?("), "sleep suspends through BrowserAgentAccess, it does not turn the switch off")
        XCTAssertTrue(lifecycle.contains("name == NSWorkspace.willSleepNotification || !BrowserAgentAccess.shared.allowWhenLocked"),
                      "screen sleep / lock keeps prompts alive when allowWhenLocked is enabled")
        let access = try LoomSource.read("BrowserAgentAccess.swift")
        XCTAssertTrue(access.contains("state.reason(allowWhenLocked: store.allowWhenLocked)"))
        XCTAssertTrue(access.contains("com.apple.screenIsLocked") && access.contains("com.apple.screenIsUnlocked"))
        let window = try LoomSource.read("LoomWindow.swift")
        let route = try LoomSource.slice(window, from: #"case "browserFrame", "browserOverlay""#, to: #"case "away":"#)
        XCTAssertTrue(route.contains(#""browserLockAccess""#))
        let dispatch = try LoomSource.slice(window, from: "private func routeBrowser(", to: "// MARK: WKNavigationDelegate")
        XCTAssertTrue(dispatch.contains("BrowserAgentAccessStore.requestedAllowWhenLocked(body)"))
        XCTAssertTrue(dispatch.contains("BrowserAgentAccess.shared.setAllowWhenLocked(allow)"))
        let automation = try LoomSource.read("BrowserAutomation.swift")
        let snap = try LoomSource.slice(automation, from: "private func snapshot(_ view: LoomBrowserView", to: "private func waitIdle(")
        XCTAssertTrue(snap.contains("config.afterScreenUpdates = view.window?.occlusionState.contains(.visible) == true"),
                      "occluded / screen-asleep snapshots must not wait for WindowServer presentation commits")
    }

    func testHostNotReadyGrantRejectionPreservesHandshakeAndRetriesOnlyAfterNewerReady() throws {
        let host = try LoomSource.read("BrowserHost.swift")
        XCTAssertTrue(host.contains("private var pendingGrant: (token: String, workspace: String, readyRevision: Int)?"))

        let allow = try LoomSource.slice(host, from: "private func allowGrant(", to: "private func revokeGrant(")
        XCTAssertTrue(allow.contains("pendingGrant = (token, ws, handshake.readySentRevision)"), allow)

        let grantState = try LoomSource.slice(host, from: "private func handleGrantState(", to: "private func handleHeartbeatAck(")
        XCTAssertTrue(grantState.contains("handshake.observeGrantState(active: active)"), grantState)
        XCTAssertFalse(grantState.contains("handshake.settleInitial()"),
                       "inactive grantState (including host_not_ready) must never settle initial handshake")
        let shouldRetryIdx = try XCTUnwrap(grantState.range(of: "handshake.shouldRetryPendingGrant(reason: reason, issuedAtReadyRevision: $0.readyRevision)")).lowerBound
        let clearIdx = try XCTUnwrap(grantState.range(of: "clearGrant(reason: shouldRetry ? \"\" : reason, sendToServer: false)")).lowerBound
        let retryIdx = try XCTUnwrap(grantState.range(of: "reconcileGrant(requested: supportsAll ? nil : rejectedPending.workspace)")).lowerBound
        XCTAssertLessThan(shouldRetryIdx, clearIdx)
        XCTAssertLessThan(clearIdx, retryIdx, "must clear rejected pendingGrant before re-reconciling")

        let uiResult = try LoomSource.slice(host, from: "private func handleUIResult(", to: "private func handleRollback(")
        XCTAssertTrue(uiResult.contains("handshake.observeUIResult(ok: ok, code:"), uiResult)
        XCTAssertFalse(uiResult.contains("handshake.settleInitial()"),
                       "pre-ready client_unavailable/usage uiResult must never settle initial handshake")
    }
}

/// BG5-01 call sites: what the user starts in a tab stays the user's.
final class BrowserDialogOwnerWiringTests: XCTestCase {
    func testUserInputAndAgentCommandsFeedTheRoute() throws {
        let tabs = try LoomSource.read("BrowserTabs.swift")
        let input = try LoomSource.slice(tabs, from: "private func noticeUserInput(", to: "// MARK: WKNavigationDelegate")
        let early = try XCTUnwrap(input.range(of: "case .scrollWheel, .mouseMoved, .leftMouseDragged, .magnify:"))
        let used = try XCTUnwrap(input.range(of: "actors.userUsed(id, now: DispatchTime.now().uptimeNanoseconds)"))
        XCTAssertLessThan(early.lowerBound, used.lowerBound, "pointing and scrolling do not claim what follows")
        let page = try LoomSource.slice(tabs, from: "private func pageCommand(", to: "switch op {")
        XCTAssertTrue(page.contains("[\"navigate\", \"back\", \"forward\", \"reload\", \"stop\"].contains(op) {\n            actors.userUsed(tab, now: DispatchTime.now().uptimeNanoseconds)"),
                      "the toolbar's navigation is the user's")
        let route = try LoomSource.slice(tabs, from: "private func routeToAgent(", to: "/// An Agent command starts")
        XCTAssertTrue(route.contains("actors: actors, tab: tab.id, now: now"))
        let download = try LoomSource.slice(tabs, from: "private func attachDownload(", to: "func webViewWebContentProcessDidTerminate(")
        XCTAssertTrue(download.contains("routeToAgent($0)"), "downloads follow the same owner rule")
        let auto = try LoomSource.read("BrowserAutomation.swift")
        let run = try LoomSource.slice(auto, from: "func run(_ command: BrowserCommand, gate: BrowserGate)", to: "let ticket = tabsRef?.history.ticket(tab)")
        XCTAssertTrue(run.contains("command.caller.user || tab.isEmpty ? nil : tab"))
        XCTAssertTrue(run.contains("if let agentTab { tabsRef?.agentCommandBegan(agentTab) }"))
        XCTAssertTrue(run.contains("defer { if let agentTab { tabsRef?.agentCommandEnded(agentTab) } }"))
    }
}

/// BG1-15 call sites.
final class BrowserPageFocusWiringTests: XCTestCase {
    func testReloadAndCatalogClearThePageFocus() throws {
        let tabs = try LoomSource.read("BrowserTabs.swift")
        let reset = try LoomSource.slice(tabs, from: "func pageDidReset() {", to: "// MARK: Page bridge")
        XCTAssertTrue(reset.contains("pageFocus.pageReset()"))
        let apply = try LoomSource.slice(tabs, from: "func applyCatalog(_ next: BrowserCatalog", to: "func setHostState(")
        XCTAssertTrue(apply.contains("pageFocus.keep(in: incoming)"))
        XCTAssertTrue(tabs.contains("if responder === page || responder.isDescendant(of: page) { return pageFocus.tab }"))
    }
}

/// B-11 call sites.
final class BrowserCrashWiringTests: XCTestCase {
    func testCrashReloadsVisibleNowAndHiddenWhenShown() throws {
        let tabs = try LoomSource.read("BrowserTabs.swift")
        let crash = try LoomSource.slice(tabs, from: "func webViewWebContentProcessDidTerminate(", to: "// MARK: WKUIDelegate")
        XCTAssertTrue(crash.contains("visible: !view.parked && view.window != nil"))
        XCTAssertTrue(crash.contains("case .reloadWhenShown:\n            view.crashPending = true"))
        XCTAssertTrue(crash.contains("pushEvent([\"type\": \"crashed\""))
        let layout = try LoomSource.slice(tabs, from: "    private func layout() {", to: "    private func cover(")
        let shown = try XCTUnwrap(layout.range(of: "view.parked = false"))
        let reload = try XCTUnwrap(layout.range(of: "if view.crashPending { reloadAfterCrash(view, tellAgent: false) }"))
        XCTAssertLessThan(shown.lowerBound, reload.lowerBound)
    }

    /// BG51-01: a later navigation ends the pending reload; a tab the Agent
    /// uses reloads at once; its next command first recovers the page and
    /// then says it crashed.
    func testCrashPendingEndsOnNavigationAndTheAgentIsTold() throws {
        let tabs = try LoomSource.read("BrowserTabs.swift")
        let commit = try LoomSource.slice(tabs, from: "func webView(_ webView: WKWebView, didCommit navigation: WKNavigation!) {", to: "view.commits += 1")
        XCTAssertTrue(commit.contains("view.crashPending = false"))
        let crash = try LoomSource.slice(tabs, from: "func webViewWebContentProcessDidTerminate(", to: "// MARK: WKUIDelegate")
        XCTAssertTrue(crash.contains("$0.isAgent || actors.agentRecent($0.id, now: DispatchTime.now().uptimeNanoseconds)"))
        XCTAssertTrue(crash.contains("agentUsing: agentUsing"))
        XCTAssertTrue(crash.contains("if tellAgent { crashNotes.note(view.tabID) }"))
        XCTAssertTrue(crash.contains("reloadAfterCrash(view, tellAgent: agentUsing)"), "BG73-01: only a reload under the Agent's use is told")
        XCTAssertTrue(tabs.contains("if view.crashPending { reloadAfterCrash(view, tellAgent: false) }"), "the user's own reveal is not")
        let recovering = try LoomSource.slice(tabs, from: "func recoverCrashed(_ tab: String, gate: BrowserGate) async throws {", to: "/// true once after")
        XCTAssertTrue(recovering.contains("reloadAfterCrash(view, tellAgent: true)"))
        let auto = try LoomSource.read("BrowserAutomation.swift")
        let run = try LoomSource.slice(auto, from: "func run(_ command: BrowserCommand, gate: BrowserGate)", to: "if command.op == \"type\" {")
        let recover = try XCTUnwrap(run.range(of: "if let agentTab { try await (try requireTabs()).recoverCrashed(agentTab, gate: gate) }"))
        let execute = try XCTUnwrap(run.range(of: "var value = try await execute("))
        XCTAssertLessThan(recover.lowerBound, execute.lowerBound, "the page is back before the command drives it")
        XCTAssertTrue(run.contains("tabsRef?.takeCrashNote(agentTab) == true"))
        let wait = try LoomSource.slice(tabs, from: "func recoverCrashed(_ tab: String, gate: BrowserGate) async throws {", to: "/// true once after")
        XCTAssertTrue(wait.contains("while view.commits == before || view.isLoading"), "a reload that has not started yet is waited for")
        XCTAssertTrue(run.contains("dict[\"crashed\"] = true"))
    }
}

/// B-02 call sites: the arg reaches askUser, which completes on the target.
final class BrowserUntilURLWiringTests: XCTestCase {
    func testUntilURLReachesTheAskLoop() throws {
        let auto = try LoomSource.read("BrowserAutomation.swift")
        XCTAssertTrue(auto.contains("tabs.askUser(id, message: r.string(\"message\") ?? \"\", untilURL: r.string(\"untilUrl\"), point: pointer, gate: gate)"))
        let tabs = try LoomSource.read("BrowserTabs.swift")
        let ask = try LoomSource.slice(tabs, from: "func askUser(", to: "// MARK: User demonstration")
        XCTAssertTrue(ask.contains("var until = BrowserUntilURL(prefix: untilURL, startURL:"))
        let observe = try XCTUnwrap(ask.range(of: "until?.observe(url:"))
        let answered = try XCTUnwrap(ask.range(of: "if let answer = assistance.request(tab), let completed = answer.completed"))
        XCTAssertLessThan(observe.lowerBound, answered.lowerBound, "the target page completes like 「完成」, with the same hand-back")
    }
}

/// B-07/B-08/FT42-01 call sites.
final class BrowserUserDownloadWiringTests: XCTestCase {
    func testNoPanelUnlessAskedAndRowActions() throws {
        let dl = try LoomSource.read("BrowserDownloads.swift")
        let decide = try LoomSource.slice(dl, from: "func download(_ download: WKDownload, decideDestinationUsing", to: "/// An Agent download goes to a private temp directory")
        let noPanel = try XCTUnwrap(decide.range(of: "if !settings.askLocation, let dir = FileManager.default.urls(for: .downloadsDirectory"))
        let panel = try XCTUnwrap(decide.range(of: "let panel = NSSavePanel()"))
        XCTAssertLessThan(noPanel.lowerBound, panel.lowerBound)
        XCTAssertTrue(decide.contains("self.start(key, current, target: url, replacing: true, completionHandler)"), "a panel download is remembered too, and may replace")
        let finish = try LoomSource.slice(dl, from: "func downloadDidFinish(", to: "/// The row's 「取消」")
        XCTAssertTrue(finish.contains("finished.add(entry.id, file)"))
        let tabs = try LoomSource.read("BrowserTabs.swift")
        XCTAssertTrue(tabs.contains("case \"download\":\n            downloadAction(body)"))
        // BG75-01: executables need a yes before saving (and no window means no save);
        // a finished file is quarantined, or removed if it cannot be.
        let ask = try XCTUnwrap(decide.range(of: "guard BrowserDownloadSafety.needsConfirmation(entry.name) else {"))
        let save = try XCTUnwrap(decide.range(of: "private func userDestination("))
        XCTAssertLessThan(ask.lowerBound, save.lowerBound)
        XCTAssertTrue(decide.contains("// No window to ask in: not saved.\n        guard let window else { completionHandler(nil); return }"), "no window: an executable is not saved")
        XCTAssertTrue(decide.contains("response == .alertSecondButtonReturn"))
        // BG109-01: kept through the shared MacFileDownload.keep (marks, then a
        // free name, which also keeps Report.pdf and report.pdf apart).
        XCTAssertTrue(finish.contains("let file = try MacFileDownload.keep(partial, as: target.lastPathComponent, in: target.deletingLastPathComponent(), replacing: entry.replacing)"))
        let tabsOpen = try LoomSource.slice(tabs, from: "case \"reveal\", \"open\":", to: "case \"agent\", \"path\":")
        XCTAssertTrue(tabsOpen.contains("guard BrowserDownloadSafety.needsConfirmation(file.lastPathComponent) else {"))
        XCTAssertTrue(tabsOpen.contains("guard let window = page.window else { return }"), "no window: an executable is not opened")
        XCTAssertFalse(dl.contains("activateFileViewerSelecting"), "a download never selects itself in Finder")
        let send = try LoomSource.slice(tabs, from: "private func sendDownload(", to: "private func noticeCookieDegradation(")
        XCTAssertTrue(send.contains("BrowserDownloadSend.refusal(size: size)"))
        XCTAssertTrue(send.contains("if local { path = file.path } else {"), "a local host reads the file where it is")
        XCTAssertTrue(send.contains("path = try await upload(file, file.lastPathComponent).path"))
        let host = try LoomSource.read("BrowserHost.swift")
        XCTAssertTrue(host.contains("FileTransferRelay.uploadLocal(file, name: name, to: FileTransferEndpoint(port: self.port, token: self.token))"))
    }

    // BG109-01: the question is about the name on disk; WebKit writes a
    // hidden partial file that is marked as soon as it exists, removed when
    // the download ends any other way.
    func testUserDownloadsAreMarkedFromTheFirstBytes() throws {
        let dl = try LoomSource.read("BrowserDownloads.swift")
        let decide = try LoomSource.slice(dl, from: "func download(_ download: WKDownload, decideDestinationUsing", to: "/// An Agent download goes to a private temp directory")
        let named = try XCTUnwrap(decide.range(of: "entry.name = BrowserAgentDownload.fileName(suggestedFilename)"))
        let ask = try XCTUnwrap(decide.range(of: "guard BrowserDownloadSafety.needsConfirmation(entry.name) else {"))
        XCTAssertLessThan(named.lowerBound, ask.lowerBound)
        let start = try LoomSource.slice(dl, from: "private func start(", to: "/// An Agent download goes to a private temp directory")
        XCTAssertTrue(start.contains("let partial = MacFileDownload.partialFile(in: target.deletingLastPathComponent())"))
        XCTAssertTrue(start.contains("completionHandler(partial)"), "WebKit never writes the visible name")
        let poll = try LoomSource.slice(dl, from: "private func poll() {", to: "private func emit(")
        XCTAssertTrue(poll.contains("FileManager.default.fileExists(atPath: partial.path) {\n                do {\n                    try MacQuarantine.mark(partial)\n                    entry.marked = true"))
        XCTAssertTrue(poll.contains("entry.download.cancel { _ in }\n                    continue"), "an unmarkable partial file stops the download")
        let fail = try LoomSource.slice(dl, from: "didFailWithError error: Error", to: "func cancelPrompts()")
        XCTAssertTrue(fail.contains("if let partial = entry?.file { try? FileManager.default.removeItem(at: partial) }"))
        XCTAssertTrue(fail.contains("if let entry, let failure = entry.failure {"), "the mark failure is what the row says")
        XCTAssertTrue(try LoomSource.slice(dl, from: "func close() {", to: "private func startTimer()").contains("if entry.agent == nil, let partial = entry.file { try? FileManager.default.removeItem(at: partial) }"))
    }

    func testAgentUploadTempDirCleanedOnDeallocAndClose() throws {
        let dl = try LoomSource.read("BrowserDownloads.swift")
        XCTAssertTrue(dl.contains("private var uploads: [String: (workspace: String, dir: URL?, task: Task<Void, Never>)] = [:]"))
        let finishAgent = try LoomSource.slice(dl, from: "private func finishAgent(", to: "private static func removeDir(")
        let deferCleanup = try XCTUnwrap(finishAgent.range(of: "defer { Self.removeDir(dir) }"))
        let guardSelf = try XCTUnwrap(finishAgent.range(of: "guard let self else { return }"))
        XCTAssertLessThan(deferCleanup.lowerBound, guardSelf.lowerBound,
                          "finishAgent must register defer { Self.removeDir(dir) } before guard let self else { return }")
        XCTAssertFalse(finishAgent.contains("self.removeDir("), "temp dir cleanup must not depend on self staying alive")
        XCTAssertTrue(finishAgent.contains("uploads[entry.id] = (workspace, dir, task)"))

        let removeDir = try LoomSource.slice(dl, from: "private static func removeDir(", to: "func download(_ download: WKDownload, didFailWithError")
        XCTAssertTrue(removeDir.contains("NSCocoaErrorDomain") && removeDir.contains("NSFileNoSuchFileError"))
        XCTAssertTrue(removeDir.contains("NSPOSIXErrorDomain") && removeDir.contains("POSIXError.ENOENT.rawValue"))

        let close = try LoomSource.slice(dl, from: "func close() {", to: "private func startTimer()")
        let cancelUpload = try XCTUnwrap(close.range(of: "upload.task.cancel()"))
        let removeUploadDir = try XCTUnwrap(close.range(of: "Self.removeDir(upload.dir)"))
        XCTAssertLessThan(cancelUpload.lowerBound, removeUploadDir.lowerBound,
                          "close() must remove in-flight upload temp directories after cancelling their tasks")
    }

    func testCancelStopsInFlightUploadsAndFinishGuardsCancelledOrFailedState() throws {
        let dl = try LoomSource.read("BrowserDownloads.swift")
        XCTAssertTrue(dl.contains("private var cancelledUploads: Set<String> = []"))

        let finish = try LoomSource.slice(dl, from: "func downloadDidFinish(", to: "/// The row's 「取消」")
        let guardAborted = try XCTUnwrap(finish.range(of: "BrowserAgentDownload.abortedFinishDisposition("))
        let finishAgentCall = try XCTUnwrap(finish.range(of: "finishAgent(entry,"))
        let keepCall = try XCTUnwrap(finish.range(of: "MacFileDownload.keep("))
        XCTAssertLessThan(guardAborted.lowerBound, finishAgentCall.lowerBound,
                          "downloadDidFinish must reject cancelled/failed entries before starting finishAgent upload")
        XCTAssertLessThan(guardAborted.lowerBound, keepCall.lowerBound,
                          "downloadDidFinish must reject cancelled/failed entries before keeping/overwriting user files")
        XCTAssertTrue(finish.contains("Self.removeDir(entry.dir)"), finish)
        XCTAssertTrue(finish.contains("FileManager.default.removeItem(at: partial)"), finish)
        XCTAssertTrue(finish.contains("emit(entry, state: aborted.state, received: received, total: total, error: aborted.error)"), finish)

        let cancel = try LoomSource.slice(dl, from: "func cancel(id: String)", to: "func forget(id: String)")
        let removeUpload = try XCTUnwrap(cancel.range(of: "if let upload = uploads.removeValue(forKey: id)"))
        let markCancelled = try XCTUnwrap(cancel.range(of: "cancelledUploads.insert(id)"))
        let cancelTask = try XCTUnwrap(cancel.range(of: "upload.task.cancel()"))
        XCTAssertLessThan(removeUpload.lowerBound, markCancelled.lowerBound)
        XCTAssertLessThan(markCancelled.lowerBound, cancelTask.lowerBound,
                          "cancel(id:) must mark the upload as user-cancelled before cancelling its task")

        let finishAgent = try LoomSource.slice(dl, from: "private func finishAgent(", to: "private static func removeDir(")
        XCTAssertTrue(finishAgent.contains("try Task.checkCancellation()"), finishAgent)
        XCTAssertTrue(finishAgent.contains("let userCancelled = self.cancelledUploads.remove(entry.id) != nil"), finishAgent)
        XCTAssertTrue(finishAgent.contains("BrowserAgentDownload.uploadCancellationError(userCancelled: userCancelled)"), finishAgent)

        let close = try LoomSource.slice(dl, from: "func close() {", to: "private func startTimer()")
        XCTAssertTrue(close.contains("cancelledUploads.removeAll()"), close)
    }
}

/// FT46-02 call sites: only the user's own close is recorded, after the server committed it.
final class BrowserClosedTabsWiringTests: XCTestCase {
    func testOnlyCommittedUserClosesAreRecordedAndReopen() throws {
        let tabs = try LoomSource.read("BrowserTabs.swift")
        let close = try LoomSource.slice(tabs, from: "private func userClose(", to: "/// Server ack for a user/web close.")
        XCTAssertTrue(close.contains("reason == \"user_close\")"), "window.close() and Agent tabs are not the user's")
        let ack = try LoomSource.slice(tabs, from: "func closedAck(tab: String, ok: Bool", to: "} else {")
        XCTAssertTrue(ack.contains("if ok, let info, info.user {\n            closedTabs.add("))
        let reopen = try LoomSource.slice(tabs, from: "case \"reopenClosed\":", to: "case \"closedTabs\":")
        XCTAssertTrue(reopen.contains("closedTabs.take(ws: ws, key: body[\"key\"] as? String)"))
        XCTAssertTrue(reopen.contains("openProvisional(url: url, opener: nil, ws: ws, user: true)"))
    }
}

/// B-12 call sites: the accessory button, the page round trip and the staging.
final class BrowserRemoteChooserWiringTests: XCTestCase {
    func testDevMachinePickGoesThroughThePageAndStaging() throws {
        let tabs = try LoomSource.read("BrowserTabs.swift")
        let panel = try LoomSource.slice(tabs, from: "runOpenPanelWith parameters:", to: "/// B-12: ask the page to pick dev-machine files")
        XCTAssertTrue(panel.contains("if !parameters.allowsDirectories, onTransferEndpoint?() != nil"), "only for files, only with a host link")
        XCTAssertTrue(panel.contains("guard remote.chosen else { return nil }"), "a plain cancel stays a cancel")
        let ask = try LoomSource.slice(tabs, from: "private func remoteChooser(", to: "private func finishRemoteChooser(")
        XCTAssertTrue(ask.contains("trackPrompt { [weak self] in self?.finishRemoteChooser(id, nil) }"), "teardown resumes the chooser")
        let answer = try LoomSource.slice(tabs, from: "private func remoteChooserAnswer(", to: "final class LoomBrowserView")
        XCTAssertTrue(answer.contains("BrowserRemotePick.files(body[\"files\"])"))
        XCTAssertTrue(answer.contains("self.stageUpload(tab: waiting.tab, files: files, ws: waiting.ws, endpoint: endpoint)"))
        let reset = try LoomSource.slice(tabs, from: "func pageDidReset() {", to: "// MARK: Page bridge")
        XCTAssertTrue(reset.contains("for id in Array(remoteChoosers.keys) { finishRemoteChooser(id, nil) }"), "a page reload cancels the waiting chooser")
        // BG62-01: a timeout and the tab's own navigation end the wait too.
        XCTAssertTrue(ask.contains("Task.sleep(nanoseconds: UInt64(Self.remoteChooserTimeout * 1_000_000_000))"))
        XCTAssertTrue(ask.contains("if !Task.isCancelled { self?.finishRemoteChooser(id, nil) }"))
        XCTAssertTrue(ask.contains("defer { timeout.cancel() }"))
        let commit = try LoomSource.slice(tabs, from: "func webView(_ webView: WKWebView, didCommit navigation: WKNavigation!) {", to: "view.commits += 1")
        XCTAssertTrue(commit.contains("for (id, waiting) in remoteChoosers where waiting.tab == view.tabID { finishRemoteChooser(id, nil) }"))
    }
}

/// FT119-01 call sites: the user's 「记录报错」 records one tab until it closes,
/// a new document restarts the count, and the page hears about changes.
final class BrowserProblemsWiringTests: XCTestCase {
    func testUserRecordingCountsAndList() throws {
        let tabs = try LoomSource.read("BrowserTabs.swift")
        let sync = try LoomSource.slice(tabs, from: "private func syncObservation(", to: "private func setObserving(")
        XCTAssertTrue(sync.contains("setObserving(view, !closed && (granted || userObserved.contains(view.tabID)))"), "a grant ending keeps the user's own recording")
        let action = try LoomSource.slice(tabs, from: "private func problemsAction(", to: "func observeBuffer(_ tab: String)")
        XCTAssertTrue(action.contains("userObserved.insert(tab)\n            if let view = views[tab] { syncObservation(view) }"))
        XCTAssertTrue(action.contains("BrowserProblems.list(tab: tab, ws: t.ws"))
        XCTAssertTrue(tabs.contains("case \"problems\":\n            problemsAction(body, tab: tab)"))
        let drop = try LoomSource.slice(tabs, from: "private func drop(_ view: LoomBrowserView) {", to: "view.observers = []")
        XCTAssertTrue(drop.contains("userObserved.remove(view.tabID)"), "closing the tab stops it")
        let commit = try LoomSource.slice(tabs, from: "func webView(_ webView: WKWebView, didCommit navigation: WKNavigation!) {", to: "func webView(_ webView: WKWebView, didFinish")
        XCTAssertTrue(commit.contains("observeBuffers[view.tabID]?.pageStarted()\n        pushProblems(view.tabID)"))
        let observed = try LoomSource.slice(tabs, from: "func observed(_ message: WKScriptMessage) {", to: "private func pushProblems(")
        XCTAssertTrue(observed.contains("observeBuffers[view.tabID]?.ingest(message.body, source: source, bodies: observeBodies)\n        scheduleProblems(view.tabID)"))
    }
}

/// FT127-01 call sites: every place that stores a demo step tells the page.
final class BrowserDemoProgressWiringTests: XCTestCase {
    func testEveryStoredStepReachesThePage() throws {
        let tabs = try LoomSource.read("BrowserTabs.swift")
        for site in ["try demo.append(step, token: token)\n            pushDemoProgress(demo)",
                     "try demo.navigation(state.url); pushDemoProgress(demo)",
                     "try demo.navigation(url.absoluteString, observe: false, force: true); pushDemoProgress(demo)",
                     "token: \"native\"); pushDemoProgress(demo)"] {
            XCTAssertTrue(tabs.contains(site), site)
        }
        XCTAssertEqual(tabs.components(separatedBy: "demo.append(").count - 1, 2, "a new append site must push too")
        XCTAssertEqual(tabs.components(separatedBy: "demo.navigation(").count - 1, 2)
        XCTAssertTrue(tabs.contains("pushEvent(demo.progress)"))
    }
}

/// FT119-02 call sites: the rule follows the connected host and every batch uses it.
final class BrowserObserveBodyWiringTests: XCTestCase {
    func testTheHostDecidesWhoseBodiesStay() throws {
        let session = try LoomSource.read("HostSession.swift")
        XCTAssertEqual(session.components(separatedBy: "observeBodies = BrowserObserveBodyRule(projectHosts: [host.address])").count - 1, 2, "on attach and on host update")
        let tabs = try LoomSource.read("BrowserTabs.swift")
        XCTAssertTrue(tabs.contains("observeBuffers[view.tabID]?.ingest(message.body, source: source, bodies: observeBodies)"))
    }
}

/// Session browser tabs: a page opened inside a top-level tab (group) travels
/// with that group in the adopt request, so the server files it there.
final class BrowserAdoptGroupWiringTests: XCTestCase {
    func testOpenInsideATopLevelTabAdoptsIntoThatGroup() throws {
        let tabs = try LoomSource.read("BrowserTabs.swift")
        let request = try LoomSource.slice(tabs, from: "struct BrowserAdoptRequest {", to: "struct BrowserUIRequest {")
        XCTAssertTrue(request.contains("var group: String?"), "the group is a request field, not a dictionary key")
        let open = try LoomSource.slice(tabs, from: "case \"open\":", to: "case \"close\":")
        XCTAssertTrue(open.contains("if let group = body[\"group\"] as? String, !group.isEmpty { request.group = group }"))
        let host = try LoomSource.read("BrowserHost.swift")
        let send = try LoomSource.slice(host, from: "private func sendAdopt(", to: "private func sendUI(")
        XCTAssertTrue(send.contains("if let group = request.group { message[\"group\"] = group }"),
                      "the group must reach the server's adopt frame")
    }
}

/// Regression wiring tests for dialog-blocked historyStep, close load avoidance,
/// 600s wait ceiling, and askUser requestId-correlated takeover handback.
final class BrowserDialogAndHandbackWiringTests: XCTestCase {
    func testPendingDialogGuardsHistoryStepAndCloseAvoidsLoading() throws {
        let auto = try LoomSource.read("BrowserAutomation.swift")
        let run = try LoomSource.slice(auto, from: "func run(_ command: BrowserCommand, gate: BrowserGate)", to: "private func focusedTarget(")
        XCTAssertTrue(run.contains("tabs.webView(for: $0, load: command.op != \"close\" && command.op != \"goto\")"), "close and goto must not wake/load an old sleeping/evicted URL")
        XCTAssertTrue(run.contains("if tracked, try Self.scriptlessHistoryOps.contains(command.op) || requireTabs().pendingDialog(tab)?.blocksScript != true"),
                      "blocking JS dialog must skip script-evaluating pre-action historyStep")
        let afterType = try LoomSource.slice(run, from: "if command.op == \"type\" {", to: "failure = nil")
        XCTAssertTrue(afterType.contains("if tabsRef?.pendingDialog(tab)?.blocksScript != true"),
                      "post-type historyStep must not deadlock when typing opened a blocking JS dialog")

        let step = try LoomSource.slice(auto, from: "private func historyStep(", to: "private func execute(")
        XCTAssertTrue(step.contains("\"stop\", \"close\""), "close must early-return without evaluating page JS")
        XCTAssertTrue(step.contains("guard tabs.pendingDialog(tab)?.blocksScript != true else"),
                      "historyStep itself refuses to evaluate JS under a blocking dialog")
    }

    func testWaitLimitMatchesServerSixHundredSecondCeiling() throws {
        let auto = try LoomSource.read("BrowserAutomation.swift")
        let wait = try LoomSource.slice(auto, from: "private func wait(_ r: BrowserRequest", to: "// MARK: Screenshot / PDF")
        XCTAssertTrue(wait.contains("min(600, max(0.1,"))
        XCTAssertTrue(wait.contains("ms <= 600_000"))
        XCTAssertTrue(wait.contains("0 到 600000 之间"))
        XCTAssertFalse(wait.contains("120_000"))
    }

    func testAskUserCorrelatesReleaseByRequestIDAndClearsAssistanceBeforeWaiting() throws {
        let tabs = try LoomSource.read("BrowserTabs.swift")
        let ask = try LoomSource.slice(tabs, from: "func askUser(", to: "/// Reads the control's box every")
        let answered = try LoomSource.slice(ask, from: "if let answer = assistance.request(tab), let completed = answer.completed {", to: "private func failPendingTrackedUI(")
        let removeRange = try XCTUnwrap(answered.range(of: "assistance.remove(tab, id: request.id)"))
        let releaseRange = try XCTUnwrap(answered.range(of: "try await releaseTakeoverAndWait(tab, gate: gate)"))
        XCTAssertLessThan(removeRange.lowerBound, releaseRange.lowerBound,
                          "assistance prompt is removed before waiting on release so manual 交还 is never locked out")
        XCTAssertFalse(ask.contains("while catalog.tab(tab)?.takeover == true"),
                       "askUser must correlate release by requestId instead of spinning on catalog takeover flag")

        let release = try LoomSource.slice(tabs, from: "private func releaseTakeoverAndWait(", to: "/// Reads the control's box every")
        XCTAssertTrue(release.contains("sendUI(action: \"takeover\", ws: current.ws, tab: tab, active: false,"))
        XCTAssertTrue(release.contains("track: true"))
        XCTAssertTrue(release.contains("if case .resolved(let ok, let error) = trackedUIOutcomes[requestId]"))
        XCTAssertTrue(release.contains("guard !closed, catalog.tab(tab) != nil else"))

        let uiResult = try LoomSource.slice(tabs, from: "func uiResult(requestId:", to: "// MARK: Provisional / adoption")
        let resolvedRange = try XCTUnwrap(uiResult.range(of: "if tracked { trackedUIOutcomes[requestId] = .resolved(ok: true, error: nil) }"))
        let retakeRange = try XCTUnwrap(uiResult.range(of: "if retakeAfter { setTakeover(tab, true, notify: true) }"))
        XCTAssertLessThan(resolvedRange.lowerBound, retakeRange.lowerBound,
                          "tracked askUser release resolves before any retake or subsequent user input is re-evaluated")
        XCTAssertTrue(uiResult.contains("if !takeoverReleases.pending(tab)"))
    }

    func testDialogAndRemoteChooserCleanupAndDuplicateStagingGuard() throws {
        let tabs = try LoomSource.read("BrowserTabs.swift")

        let commit = try LoomSource.slice(tabs, from: "func webView(_ webView: WKWebView, didCommit navigation: WKNavigation!) {", to: "view.commits += 1")
        XCTAssertTrue(commit.contains("if let d = dialogs.take(view.tabID) { resume(d, .answered(.dismiss)) }"))
        XCTAssertTrue(commit.contains("for (id, waiting) in remoteChoosers where waiting.tab == view.tabID { finishRemoteChooser(id, nil) }"))

        let crash = try LoomSource.slice(tabs, from: "func webViewWebContentProcessDidTerminate(", to: "// MARK: WKUIDelegate")
        XCTAssertTrue(crash.contains("if let d = dialogs.take(view.tabID) { resume(d, .answered(.dismiss)) }"))
        XCTAssertTrue(crash.contains("for (id, waiting) in remoteChoosers where waiting.tab == view.tabID { finishRemoteChooser(id, nil) }"))

        let drop = try LoomSource.slice(tabs, from: "private func drop(_ view: LoomBrowserView) {", to: "private func release(")
        XCTAssertTrue(drop.contains("if let d = dialogs.take(view.tabID) { resume(d, .answered(.dismiss)) }"))
        XCTAssertTrue(drop.contains("for (id, waiting) in remoteChoosers where waiting.tab == view.tabID { finishRemoteChooser(id, nil) }"))

        let stage = try LoomSource.slice(tabs, from: "func stageUpload(", to: "func armUpload(")
        let preGuard = try XCTUnwrap(stage.range(of: "guard !closed, views[tab] != nil else"))
        let mkDir = try XCTUnwrap(stage.range(of: "FileManager.default.createDirectory(at: dir"))
        XCTAssertLessThan(preGuard.lowerBound, mkDir.lowerBound, "stageUpload must check tab existence before creating staging dir")
        let postGuard = try XCTUnwrap(stage.range(of: "guard !closed, views[tab] != nil, uploadDirs[tab]?.contains(dir) == true else"))
        let postSlice = String(stage[postGuard.lowerBound...])
        XCTAssertTrue(postSlice.contains("removeStaging(dir)"), "stageUpload must clean up dir if tab closed during download")

        let answer = try LoomSource.slice(tabs, from: "private func remoteChooserAnswer(", to: "final class LoomBrowserView")
        let stagingGuard = try XCTUnwrap(answer.range(of: "let waiting = remoteChoosers[id], !waiting.staging"))
        let stagingFlag = try XCTUnwrap(answer.range(of: "remoteChoosers[id]?.staging = true"))
        let taskStart = try XCTUnwrap(answer.range(of: "Task { @MainActor"))
        XCTAssertLessThan(stagingGuard.lowerBound, stagingFlag.lowerBound)
        XCTAssertLessThan(stagingFlag.lowerBound, taskStart.lowerBound, "staging flag must be set synchronously before launching Task")
        XCTAssertTrue(answer.contains("if !self.finishRemoteChooser(id, urls)"))
        XCTAssertTrue(answer.contains("if self.finishRemoteChooser(id, nil)"))
    }

    func testAdoptInsertsCatalogBeforeSyncObservationAndSetObservingRemovesSelectively() throws {
        let tabs = try LoomSource.read("BrowserTabs.swift")
        let adopt = try LoomSource.slice(tabs, from: "func adopt(provisional pid: String", to: "func rejectProvisional(")
        let appendIdx = try XCTUnwrap(adopt.range(of: "catalog.tabs.append(tab)")).lowerBound
        let syncIdx = try XCTUnwrap(adopt.range(of: "syncObservation(view)")).lowerBound
        let loadIdx = try XCTUnwrap(adopt.range(of: "loadInitial(view, tab: tab)")).lowerBound
        XCTAssertLessThan(appendIdx, syncIdx, "adopt must insert tab into catalog before syncObservation reads its workspace")
        XCTAssertLessThan(syncIdx, loadIdx)

        XCTAssertTrue(tabs.contains("private static let observeScriptMarker = \"// loom-observe-active\\n\""))
        let setObs = try LoomSource.slice(tabs, from: "private func setObserving(", to: "/// Live subframe documents")
        XCTAssertTrue(setObs.contains("Self.observeScriptMarker + source"))
        XCTAssertTrue(setObs.contains("content.userScripts.filter { !$0.source.hasPrefix(Self.observeScriptMarker) }"))
        XCTAssertFalse(setObs.contains("Self.installBaseScripts(content)"), "must not wipe all user scripts and clobber demo/dark-mode scripts")
    }

    func testAdoptAndPrepareAgentOpenDropPreExistingViewAndRefreshGuardsOwnership() throws {
        let tabs = try LoomSource.read("BrowserTabs.swift")
        let adopt = try LoomSource.slice(tabs, from: "func adopt(provisional pid: String", to: "func rejectProvisional(")
        let dropIdx = try XCTUnwrap(adopt.range(of: "if let existing = views.removeValue(forKey: tab.id), existing !== view")).lowerBound
        let assignIdx = try XCTUnwrap(adopt.range(of: "views[tab.id] = view")).lowerBound
        XCTAssertLessThan(dropIdx, assignIdx, "adopt must drop any pre-created view before assigning views[tab.id]")
        XCTAssertTrue(adopt.contains("drop(existing)"))
        XCTAssertTrue(adopt.contains("lastState[tab.id] = nil"))
        let loadIdx = try XCTUnwrap(adopt.range(of: "loadInitial(view, tab: tab)")).lowerBound
        let refreshIdx = try XCTUnwrap(adopt.range(of: "refresh(view, trigger: .resync)")).lowerBound
        let pushIdx = try XCTUnwrap(adopt.range(of: "pushTabs()")).lowerBound
        XCTAssertLessThan(loadIdx, refreshIdx, "adopt must unconditionally resync provisional view state after loadInitial")
        XCTAssertLessThan(refreshIdx, pushIdx)
        XCTAssertFalse(adopt.contains("if replacedExisting"),
                       "newly adopted provisional and popup tabs must not skip refresh(view, trigger: .resync)")

        let prepare = try LoomSource.slice(tabs, from: "func prepareAgentOpen(", to: "func closeAgentTab(")
        let prepDropIdx = try XCTUnwrap(prepare.range(of: "if let existing = views.removeValue(forKey: meta.id), existing !== view")).lowerBound
        let prepAssignIdx = try XCTUnwrap(prepare.range(of: "views[meta.id] = view")).lowerBound
        XCTAssertLessThan(prepDropIdx, prepAssignIdx, "prepareAgentOpen must drop any pre-existing view before overwriting")
        XCTAssertTrue(prepare.contains("drop(existing)"))

        let refresh = try LoomSource.slice(tabs, from: "private func refresh(", to: "func recordRejectedHistory(")
        XCTAssertTrue(refresh.contains("guard !closed, views[id] === view else { return }"),
                      "orphaned or non-canonical views must never mutate lastState or emit state")
    }

    func testRunOpenPanelAndRemoteChooserCheckClosedAndOwnership() throws {
        let tabs = try LoomSource.read("BrowserTabs.swift")
        let panel = try LoomSource.slice(tabs, from: "runOpenPanelWith parameters:", to: "/// B-12: ask the page to pick dev-machine files")
        let closedGuard = try XCTUnwrap(panel.range(of: "guard !closed, let window = page.window else { return nil }")).lowerBound
        let panelAlloc = try XCTUnwrap(panel.range(of: "let panel = NSOpenPanel()")).lowerBound
        XCTAssertLessThan(closedGuard, panelAlloc, "!closed must short-circuit before dereferencing page and allocating NSOpenPanel")
        XCTAssertTrue(panel.contains("views[view.tabID] !== view, provisional[view.tabID] !== view"),
                      "detached view must not open an NSOpenPanel after agentDialog resumes")
        let remoteCall = try XCTUnwrap(panel.range(of: "return await remoteChooser(")).lowerBound
        let recheck = try XCTUnwrap(panel.range(of: "guard !closed, views[view.tabID] === view, onTransferEndpoint?() != nil else { return nil }")).lowerBound
        XCTAssertLessThan(recheck, remoteCall, "must re-check controller/tab/endpoint liveness before entering remoteChooser")

        let ask = try LoomSource.slice(tabs, from: "private func remoteChooser(", to: "private func finishRemoteChooser(")
        let askGuard = try XCTUnwrap(ask.range(of: "guard !closed, views[tab] != nil else { return nil }")).lowerBound
        let askSeq = try XCTUnwrap(ask.range(of: "remoteChooserSeq += 1")).lowerBound
        XCTAssertLessThan(askGuard, askSeq, "remoteChooser must bail out before arming timeout/continuation when closed")
    }

    func testDemoCleanupHandlesSharedContentControllerDialogsTimeoutAndStartRace() throws {
        let tabs = try LoomSource.read("BrowserTabs.swift")

        // 1) Shared WKUserContentController script cleanup when closing a tab (views already removed before drop).
        XCTAssertTrue(tabs.contains("private weak var demoContentController: WKUserContentController?"))
        XCTAssertTrue(tabs.contains("private static let demoScriptMarker = \"// loom-demo-active\\n\""))

        let drop = try LoomSource.slice(tabs, from: "private func drop(_ view: LoomBrowserView) {", to: "private func release(")
        XCTAssertTrue(drop.contains("if demoStartingTab == view.tabID { cancelPendingDemoStart() }"),
                      "dropping a tab cancels any pending demo start for it")
        XCTAssertTrue(drop.contains("if demo?.tab == view.tabID { stopDemo(closingView: view) }"),
                      "dropping the recording tab passes closingView so stopDemo strips the shared WKUserContentController")

        let stop = try LoomSource.slice(tabs, from: "private func stopDemo(", to: "// MARK: Quote to an Agent")
        let cancelIdx = try XCTUnwrap(stop.range(of: "cancelPendingDemoStart()")).lowerBound
        let sessionGuardIdx = try XCTUnwrap(stop.range(of: "guard let session = demo else { return }")).lowerBound
        XCTAssertLessThan(cancelIdx, sessionGuardIdx, "stopDemo must cancel a pending demo start before checking demo != nil")
        XCTAssertTrue(stop.contains("closingView?.configuration.userContentController"))
        XCTAssertTrue(stop.contains("?? demoContentController"))
        XCTAssertTrue(stop.contains("stripDemoUserScript(from: content)"))
        XCTAssertTrue(stop.contains("if demoStopping {\n            if closingView != nil || closed {\n                finishDemoStop(session: session, error: error ?? demoStopError)\n            }\n            return\n        }"),
                      "closing a tab or shutting down while stopDemo is already in flight must finalize immediately instead of wedging")
        XCTAssertTrue(stop.contains("let view = closingView == nil ? views[session.tab] : nil"),
                      "closing a tab must skip page JS teardown on the dying view")

        // 2) Dialog-blocked and timeout-bounded stopDemo finalization.
        XCTAssertTrue(stop.contains("pendingDialog(session.tab)?.blocksScript != true"),
                      "stopDemo must not await callAsyncJavaScript while a blocking JS dialog is open")
        XCTAssertTrue(stop.contains("view.modals == 0"),
                      "stopDemo must not await callAsyncJavaScript while a native modal dialog is open")
        XCTAssertTrue(stop.contains("demoStopTimeout = Task { @MainActor [weak self] in"),
                      "stopDemo must race JS teardown against an unstructured timeout task")
        XCTAssertTrue(stop.contains("Task.sleep(for: .seconds(Self.demoStopTimeoutDuration))"))
        XCTAssertFalse(stop.contains("withTaskGroup") || stop.contains("withThrowingTaskGroup"),
                       "stopDemo must not use a task group because WKWebView callAsyncJavaScript ignores Task cancellation")

        let finish = try LoomSource.slice(tabs, from: "private func finishDemoStop(", to: "private func stopDemo(")
        XCTAssertTrue(finish.contains("guard demo === session else { return }"), "finalizer must be idempotent per session")
        XCTAssertTrue(finish.contains("demoStopTimeout?.cancel()"))
        XCTAssertTrue(finish.contains("demo = nil"))
        XCTAssertTrue(finish.contains("demoStopping = false"))

        // 3) demoStarting generation token, cancellation hooks, and post-await mutual-exclusion re-checks.
        XCTAssertTrue(tabs.contains("private var demoStartingTab: String?"))
        XCTAssertTrue(tabs.contains("private var demoStartGen: UInt64 = 0"))
        XCTAssertTrue(tabs.contains("private var demoStarting: Bool { demoStartingTab != nil }"))

        let start = try LoomSource.slice(tabs, from: "private func startDemo(", to: "private func armDemo(")
        let awaitAgent = try XCTUnwrap(start.range(of: "let source = await BrowserResources.agent()")).lowerBound
        let postAwait = String(start[awaitAgent...])
        XCTAssertTrue(postAwait.contains("guard self.demoStartGen == gen, !self.closed else { return }"),
                      "cancelled or closed startDemo must bail out silently after awaiting BrowserResources.agent()")
        for check in ["self.demo == nil", "!self.demoStopping", "self.pick == nil", "self.assistance.request(tab) == nil",
                      "self.views[tab] === view", "!view.parked", "view.window != nil",
                      "self.catalog.tab(tab)?.ws == self.visibleWorkspace"] {
            XCTAssertTrue(postAwait.contains(check), "startDemo must re-check \(check) after await")
        }
        XCTAssertTrue(start.contains("if self.demoStartGen == gen {\n                    self.demoStartingTab = nil\n                }"),
                      "defer must not clear demoStartingTab for a newer generation")
        XCTAssertTrue(start.contains("self.demoContentController = content"))

        let pick = try LoomSource.slice(tabs, from: "private func startPick(", to: "private func stopPick(")
        XCTAssertTrue(pick.contains("cancelPendingDemoStart()"), "startPick must cancel any in-flight demo start")

        let activate = try LoomSource.slice(tabs, from: "case \"activate\":", to: "case \"reorder\":")
        XCTAssertTrue(activate.contains("demo?.tab ?? demoStartingTab"),
                      "activating another tab must also cancel an in-flight demo start")

        let sleep = try LoomSource.slice(tabs, from: "private func sleepFacts(", to: "private func sleepCheck(")
        XCTAssertTrue(sleep.contains("demoStartingTab == id"),
                      "sleepFacts must keep a tab awake while demo recording is starting")
    }

    func testFailedUploadDiscardsOnlyItsStagingDirAndPreservesWebKitAcceptedUploads() throws {
        let tabs = try LoomSource.read("BrowserTabs.swift")
        let stage = try LoomSource.slice(tabs, from: "func stageUpload(", to: "func armUpload(")
        XCTAssertTrue(stage.contains("async throws -> (dir: URL, urls: [URL])"), stage)
        XCTAssertTrue(stage.contains("return (dir, urls)"), stage)

        let discard = try LoomSource.slice(tabs, from: "func discardStagedUpload(", to: "private func removeStaging(")
        XCTAssertTrue(discard.contains("uploadDirs[tab]?.removeAll { $0 == dir }"), discard)
        XCTAssertTrue(discard.contains("if uploadDirs[tab]?.isEmpty == true { uploadDirs[tab] = nil }"), discard)
        XCTAssertTrue(discard.contains("removeStaging(dir)"), discard)
        XCTAssertFalse(discard.contains("removeUploadDirs("), "must remove only the failed staging dir, not earlier uploads")

        let answer = try LoomSource.slice(tabs, from: "private func remoteChooserAnswer(", to: "final class LoomBrowserView")
        XCTAssertTrue(answer.contains("let (dir, urls) = try await self.stageUpload(tab: waiting.tab, files: files, ws: waiting.ws, endpoint: endpoint)"), answer)
        XCTAssertTrue(answer.contains("self.discardStagedUpload(tab: waiting.tab, dir: dir)"), answer)

        let auto = try LoomSource.read("BrowserAutomation.swift")
        let upload = try LoomSource.slice(auto, from: "private func upload(", to: "// MARK: Drag")
        let stageIdx = try XCTUnwrap(upload.range(of: "let (dir, urls) = try await tabs.stageUpload(")).lowerBound
        let deferSlice = try LoomSource.slice(upload, from: "defer {", to: "try check(view)")
        let disarmIdx = try XCTUnwrap(deferSlice.range(of: "if let armed { tabs.disarmUpload(tab: id, armed) }")).lowerBound
        let guardIdx = try XCTUnwrap(deferSlice.range(of: "if !handedToWebKit && armed?.outcome != \"\"")).lowerBound
        let discardIdx = try XCTUnwrap(deferSlice.range(of: "tabs.discardStagedUpload(tab: id, dir: dir)")).lowerBound
        XCTAssertLessThan(disarmIdx, guardIdx, "must disarm before checking outcome so runOpenPanelWith cannot accept later")
        XCTAssertLessThan(guardIdx, discardIdx, "must preserve staging dir once WebKit accepted URLs")
        XCTAssertFalse(upload.contains("removeUploadDirs("), "failed upload must never wipe earlier uploads on the same tab")

        let fulfillCall = try XCTUnwrap(upload.range(of: "try tabs.fulfillChooser(tab: id, urls: urls)")).lowerBound
        let chooserHanded = try XCTUnwrap(upload[fulfillCall...].range(of: "handedToWebKit = true")).lowerBound
        XCTAssertLessThan(stageIdx, fulfillCall)
        XCTAssertLessThan(fulfillCall, chooserHanded, "chooser path marks handedToWebKit only after fulfillChooser succeeds")

        let armCall = try XCTUnwrap(upload.range(of: "let upload = try tabs.armUpload(tab: id, urls: urls)")).lowerBound
        let assignArmed = try XCTUnwrap(upload[armCall...].range(of: "armed = upload")).lowerBound
        let outcomeCheck = try XCTUnwrap(upload[assignArmed...].range(of: "guard outcome.isEmpty else")).lowerBound
        let armedHanded = try XCTUnwrap(upload[outcomeCheck...].range(of: "handedToWebKit = true")).lowerBound
        XCTAssertLessThan(armCall, assignArmed)
        XCTAssertLessThan(outcomeCheck, armedHanded)
    }

    func testConcurrentSameTabUploadIsRejectedBeforeStagingAndAtArmUpload() throws {
        let tabs = try LoomSource.read("BrowserTabs.swift")
        XCTAssertTrue(tabs.contains("private var uploadReservations = BrowserUploadReservations()"))

        let begin = try LoomSource.slice(tabs, from: "func beginUpload(", to: "func stageUpload(")
        XCTAssertTrue(begin.contains("guard armedUploads[tab] == nil else { throw BrowserUploadReservations.busyError }"), begin)
        XCTAssertTrue(begin.contains("return try uploadReservations.reserve(tab)"), begin)
        XCTAssertTrue(begin.contains("uploadReservations.release(tab, token: token)"), begin)

        // stageUpload itself must stay free of Agent uploadReservations so remoteChooserAnswer works normally.
        let stage = try LoomSource.slice(tabs, from: "func stageUpload(", to: "func armUpload(")
        XCTAssertFalse(stage.contains("uploadReservations"), "remoteChooserAnswer shares stageUpload without Agent upload reservation")

        let arm = try LoomSource.slice(tabs, from: "func armUpload(", to: "func discardStagedUpload(")
        XCTAssertTrue(arm.contains("func armUpload(tab: String, urls: [URL]) throws -> BrowserArmedUpload"), arm)
        XCTAssertTrue(arm.contains("guard armedUploads[tab] == nil else { throw BrowserUploadReservations.busyError }"), arm)
        XCTAssertTrue(arm.contains("if armedUploads[tab] === armed { armedUploads[tab] = nil }"), arm)

        let auto = try LoomSource.read("BrowserAutomation.swift")
        let upload = try LoomSource.slice(auto, from: "private func upload(", to: "// MARK: Drag")
        let beginIdx = try XCTUnwrap(upload.range(of: "let reservation = try tabs.beginUpload(tab: id)")).lowerBound
        let stageIdx = try XCTUnwrap(upload.range(of: "let (dir, urls) = try await tabs.stageUpload(")).lowerBound
        XCTAssertLessThan(beginIdx, stageIdx, "per-tab upload reservation must be acquired before stageUpload downloads files")

        let deferSlice = try LoomSource.slice(upload, from: "defer {", to: "try check(view)")
        let disarmIdx = try XCTUnwrap(deferSlice.range(of: "if let armed { tabs.disarmUpload(tab: id, armed) }")).lowerBound
        let endIdx = try XCTUnwrap(deferSlice.range(of: "tabs.endUpload(tab: id, token: reservation)")).lowerBound
        XCTAssertLessThan(disarmIdx, endIdx, "defer must disarm armedUploads before releasing the per-tab reservation")
    }

    func testClosedTabAgentDownloadUploadsWithCapturedWorkspaceAndForwardsTerminalErrors() throws {
        let dl = try LoomSource.read("BrowserDownloads.swift")
        XCTAssertTrue(dl.contains("private let onAgentFile: ((BrowserDownloadNotice, URL, String) async throws -> Void)?"))
        XCTAssertTrue(dl.contains("onAgentFile: ((BrowserDownloadNotice, URL, String) async throws -> Void)? = nil)"))
        let finishAgent = try LoomSource.slice(dl, from: "private func finishAgent(", to: "private static func removeDir(")
        XCTAssertTrue(finishAgent.contains("try await upload(notice, file, workspace)"), finishAgent)

        let tabs = try LoomSource.read("BrowserTabs.swift")
        let attach = try LoomSource.slice(tabs, from: "func attach(container: NSView) {", to: "private func syncSleepTimer()")
        XCTAssertTrue(attach.contains("BrowserAgentDownload.shouldForwardEvent(agent: notice.agent, state: notice.state, tabExists: self.catalog.tab(notice.tab) != nil)"), attach)
        XCTAssertTrue(attach.contains("onAgentFile: { [weak self] notice, file, workspace in"), attach)
        XCTAssertTrue(attach.contains("let ws = BrowserAgentDownload.uploadWorkspace(tabWorkspace: self.catalog.tab(notice.tab)?.ws, capturedWorkspace: workspace)"), attach)
        XCTAssertTrue(attach.contains("try await upload(notice, file, ws)"), attach)
    }

    func testProvisionalPopupCloseBeforeAdoptEmitsWebCloseAndBlocksPendingCloseWebViewAllocation() throws {
        let tabs = try LoomSource.read("BrowserTabs.swift")
        XCTAssertTrue(tabs.contains("private var closedProvisionals = BrowserClosedProvisionals()"))

        // webViewDidClose records pre-adopt close before dropping the provisional view.
        let didClose = try LoomSource.slice(tabs, from: "func webViewDidClose(_ webView: WKWebView) {", to: "func webView(_ webView: WKWebView, runJavaScriptAlertPanelWithMessage")
        let markIdx = try XCTUnwrap(didClose.range(of: "closedProvisionals.markClosed(view.tabID)")).lowerBound
        let dropIdx = try XCTUnwrap(didClose.range(of: "drop(pending)")).lowerBound
        XCTAssertLessThan(markIdx, dropIdx)

        // adopt validates !closed && epoch == self.epoch before consuming closedProvisionals,
        // drops any pre-existing view from an early catalog race, ensures catalog membership,
        // and submits userClose(..., reason: "web_close") without allocating a WKWebView.
        let adopt = try LoomSource.slice(tabs, from: "func adopt(provisional pid: String", to: "func rejectProvisional(")
        let epochGuardIdx = try XCTUnwrap(adopt.range(of: "guard !closed, epoch == self.epoch else")).lowerBound
        let consumeIdx = try XCTUnwrap(adopt.range(of: "closedProvisionals.consumeForAdopt(pid, closed: closed, epochMatches: epoch == self.epoch)")).lowerBound
        let closeIdx = try XCTUnwrap(adopt.range(of: "userClose(tab.id, reason: \"web_close\")")).lowerBound
        let pushIdx = try XCTUnwrap(adopt.range(of: "pushTabs()")).lowerBound
        XCTAssertLessThan(epochGuardIdx, consumeIdx)
        XCTAssertLessThan(consumeIdx, closeIdx)
        XCTAssertLessThan(closeIdx, pushIdx)
        let closedBranch = String(adopt[consumeIdx..<closeIdx])
        XCTAssertTrue(closedBranch.contains("if let existing = views.removeValue(forKey: tab.id)"), closedBranch)
        XCTAssertTrue(closedBranch.contains("drop(existing)"), closedBranch)
        XCTAssertFalse(closedBranch.contains("pushTabs()"), "early-return closed-provisional branch must not call pushTabs()")

        // rejectProvisional clears closedProvisionals BEFORE checking provisional[pid] so adoptError
        // for an already-closed popup never leaks or displays a spurious alert.
        let reject = try LoomSource.slice(tabs, from: "func rejectProvisional(", to: "func prepareAgentOpen(")
        let clearIdx = try XCTUnwrap(reject.range(of: "closedProvisionals.clear(pid)")).lowerBound
        let removeIdx = try XCTUnwrap(reject.range(of: "guard let view = provisional.removeValue(forKey: pid) else { return }")).lowerBound
        XCTAssertLessThan(clearIdx, removeIdx)

        // webView(for:) refuses tabs in pendingClose so in-flight catalog/browserFrame/Agent calls
        // during closed -> closedAck cannot allocate a fresh WKWebView and reload the URL a second time.
        let webViewFor = try LoomSource.slice(tabs, from: "func webView(for id: String, load: Bool = true)", to: "private func loadInitial(")
        XCTAssertTrue(webViewFor.contains("!groupClosures.contains(id)"), webViewFor)
        XCTAssertTrue(webViewFor.contains("!pendingClose.contains(id)"), webViewFor)

        // Lifecycle cleanup clears closedProvisionals on shutdown, hostStopped, and epochChanged.
        let shutdown = try LoomSource.slice(tabs, from: "func shutdown() {", to: "// No `closed` frame here")
        XCTAssertTrue(shutdown.contains("closedProvisionals.clearAll()"), shutdown)
        let stopped = try LoomSource.slice(tabs, from: "func hostStopped(reason: String) {", to: "abandonUncommitted()")
        XCTAssertTrue(stopped.contains("closedProvisionals.clearAll()"), stopped)
        let apply = try LoomSource.slice(tabs, from: "func applyCatalog(_ next: BrowserCatalog", to: "for source in next.tabs where oldWSByID[source.id]")
        XCTAssertTrue(apply.contains("if epochChanged { idleReported.removeAll() }"), apply)
        XCTAssertTrue(apply.contains("if epochChanged { closedProvisionals.clearAll() }"), apply)
    }

    func testHelloAndCatalogSendReadyBeforeCatalogAppliedAndStateResync() throws {
        let host = try LoomSource.read("BrowserHost.swift")

        let hello = try LoomSource.slice(host, from: "private func handleHello(", to: "private func handleCatalog(")
        let helloApplyIdx = try XCTUnwrap(hello.range(of: "let applied = apply(catalog) {")).lowerBound
        let helloStartIdx = try XCTUnwrap(hello.range(of: "let readyRevision = handshake.start(revision: catalog.revision)")).lowerBound
        let helloReadyIdx = try XCTUnwrap(hello.range(of: "send([\"type\": \"ready\"")).lowerBound
        let helloGuardIdx = try XCTUnwrap(hello.range(of: "guard applied else { return }")).lowerBound
        let helloReconcileIdx = try XCTUnwrap(hello.range(of: "reconcileGrant()")).lowerBound
        XCTAssertLessThan(helloApplyIdx, helloStartIdx, "handleHello must not mark handshake ready before apply(catalog)")
        XCTAssertLessThan(helloStartIdx, helloReadyIdx)
        XCTAssertLessThan(helloReadyIdx, helloGuardIdx)
        XCTAssertLessThan(helloGuardIdx, helloReconcileIdx)

        let catalog = try LoomSource.slice(host, from: "private func handleCatalog(", to: "private func apply(")
        let catApplyIdx = try XCTUnwrap(catalog.range(of: "let applied = apply(catalog) {")).lowerBound
        let catHandshakeIdx = try XCTUnwrap(catalog.range(of: "if let readyRevision = handshake.catalog(revision: catalog.revision)")).lowerBound
        let catReadyIdx = try XCTUnwrap(catalog.range(of: "send([\"type\": \"ready\"")).lowerBound
        let catGuardIdx = try XCTUnwrap(catalog.range(of: "guard applied else { return }")).lowerBound
        let catResyncIdx = try XCTUnwrap(catalog.range(of: "tabs.resyncLiveTabs()")).lowerBound
        XCTAssertLessThan(catApplyIdx, catHandshakeIdx)
        XCTAssertLessThan(catHandshakeIdx, catReadyIdx)
        XCTAssertLessThan(catReadyIdx, catGuardIdx)
        XCTAssertLessThan(catGuardIdx, catResyncIdx, "stale-hello reconciliation must resync live tab state after sending ready")

        let apply = try LoomSource.slice(host, from: "private func apply(_ catalog:", to: "private func pruneOpenTabs()")
        let applyTabsIdx = try XCTUnwrap(apply.range(of: "tabs.applyCatalog(catalog, epoch: epoch)")).lowerBound
        let beforeReceiptIdx = try XCTUnwrap(apply.range(of: "beforeReceipt()")).lowerBound
        let receiptIdx = try XCTUnwrap(apply.range(of: "\"type\": \"catalogApplied\"")).lowerBound
        let pruneIdx = try XCTUnwrap(apply.range(of: "pruneOpenTabs()")).lowerBound
        let setHostIdx = try XCTUnwrap(apply.range(of: "tabs.setHostState(connected: true, ready: true")).lowerBound
        XCTAssertLessThan(applyTabsIdx, beforeReceiptIdx, "local catalog application must precede ready")
        XCTAssertLessThan(beforeReceiptIdx, receiptIdx, "ready must precede catalogApplied on the wire")
        XCTAssertLessThan(receiptIdx, pruneIdx)
        XCTAssertLessThan(pruneIdx, setHostIdx, "becameReady state resync must run after ready and catalogApplied")

        let sendState = try LoomSource.slice(host, from: "private func sendState(", to: "private func sendClosed(")
        XCTAssertTrue(sendState.contains("guard !stopped, ready, !epoch.isEmpty else { return }"),
                      "sendState must guard on ready so synchronous KVO during applyCatalog cannot emit pre-ready state frames")

        let tabs = try LoomSource.read("BrowserTabs.swift")
        let resync = try LoomSource.slice(tabs, from: "func resyncLiveTabs()", to: "private func pushTabs()")
        XCTAssertTrue(resync.contains("guard !closed, hostConnected, hostReady else { return }"), resync)
        XCTAssertTrue(resync.contains("refresh(view, trigger: .resync)"), resync)
    }

    func testClosedAckObserveReadinessAndPreReadyCloseNeverWedgesPendingClose() throws {
        let host = try LoomSource.read("BrowserHost.swift")
        let closedAck = try LoomSource.slice(host, from: "private func handleClosedAck(", to: "private func handleUIResult(")
        XCTAssertTrue(closedAck.contains("handshake.observeClosedAck(ok: ok, code:"), closedAck)
        XCTAssertFalse(closedAck.contains("handshake.settleInitial()"),
                       "pre-ready closedAck(client_unavailable) must never settle initial handshake")

        let sendClosed = try LoomSource.slice(host, from: "private func sendClosed(", to: "private func sendDialog(")
        XCTAssertTrue(sendClosed.contains("guard !stopped, ready, !epoch.isEmpty, task != nil else"), sendClosed)
        XCTAssertTrue(sendClosed.contains("tabs.closedAck(tab: tab, ok: false, error: BrowserError.hostNotReady.message)"),
                      "early-returning sendClosed must clear pendingClose via closedAck(ok: false)")

        let tabs = try LoomSource.read("BrowserTabs.swift")
        let userClose = try LoomSource.slice(tabs, from: "private func userClose(", to: "/// Server ack for a user/web close.")
        let readyGuardIdx = try XCTUnwrap(userClose.range(of: "guard hostConnected, hostReady, let onUserClose else")).lowerBound
        let insertIdx = try XCTUnwrap(userClose.range(of: "pendingClose.insert(id)")).lowerBound
        let callIdx = try XCTUnwrap(userClose.range(of: "onUserClose(id, reason)")).lowerBound
        XCTAssertLessThan(readyGuardIdx, insertIdx, "userClose must require hostConnected && hostReady && onUserClose before inserting pendingClose")
        XCTAssertLessThan(insertIdx, callIdx, "pendingClose.insert must precede onUserClose so synchronous closedAck(ok: false) cleans up cleanly")
    }
}
