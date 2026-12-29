import AppKit
import LoomKit
import WebKit

/// Runs the Agent's browser commands (api.md v1.6 command set, v1.8 execution)
/// on the tabs of one host. Element lookup is Playwright's injected script in
/// Loom's content world; clicks and keys are synthesized NSEvents handed to the
/// tab's WKWebView, so the page sees trusted input.
@MainActor
final class BrowserAutomation {
    private static let loopbackProbeURL = URL(string: "http://127.0.0.1")!
    private static let scriptlessHistoryOps: Set<String> = [
        "open", "goto", "ask-user", "back", "forward", "reload", "eval", "dialog", "stop", "close",
    ]
    private static let hostMemoryReadOps: Set<String> = [
        "console", "network", "history",
    ]
    private weak var tabsRef: BrowserTabsController?
    /// The host connection's loomd endpoint, for `upload` downloads.
    private let transfer: FileTransferEndpoint?
    /// (run, tab, op) for every Agent command that touched a tab.
    var onActivity: ((String, String, String) -> Void)?
    private var eventNumber = 0
    /// One BrowserAutomation instance is created per command, so this gate has
    /// exactly one owner and can never be overwritten by an overlapping task.
    private var activeGate: BrowserGate?
    /// Request currently executing, so per-IPC timeouts can honor its explicit
    /// `timeout` budget instead of stopping at the legacy 15 s cap.
    private var activeRequest: BrowserRequest?
    private var relocatedHistory: [String: Any]?

    init(tabs: BrowserTabsController, transfer: FileTransferEndpoint?) {
        self.tabsRef = tabs
        self.transfer = transfer
    }

    private func requireTabs() throws -> BrowserTabsController {
        guard let tabs = tabsRef, !tabs.isClosed else { throw BrowserError.hostNotReady }
        return tabs
    }

    /// Per-IPC timeout. A default 15 s cap applies unless the command carries
    /// an explicit `args.timeout` (milliseconds; `ask-user` uses seconds) or
    /// the remaining command deadline is more generous, both bounded at 600 s.
    private func callTimeout(cap: TimeInterval = 15) -> TimeInterval {
        // ask-user's timeout is in seconds and waits for a person: keep the
        // ordinary short IPC cap while it is pending.
        if activeRequest?.op == "ask-user" {
            return activeGate?.remainingSeconds(cap: cap) ?? cap
        }
        let remaining = activeGate?.remainingSeconds(cap: BrowserCallBudget.maximum)
        return BrowserCallBudget.timeout(cap: cap, requestedMilliseconds: activeRequest?.number("timeout"),
                                         remainingSeconds: remaining)
    }

    /// Small bounded probe (never lifted by a long command budget).
    private func probeTimeout(_ cap: TimeInterval = 2) -> TimeInterval {
        activeGate?.remainingSeconds(cap: cap) ?? cap
    }

    func run(_ command: BrowserCommand, gate: BrowserGate) async -> Result<Any, BrowserError> {
        activeGate = gate
        defer { activeGate = nil }
        if Self.hostMemoryReadOps.contains(command.op) {
            do {
                try gate.check()
                let request = BrowserRequest(id: command.id, op: command.op, tab: command.tab,
                                             run: command.caller.run, args: command.args)
                return .success(try executeHostMemoryRead(request, workspace: command.workspace, gate: gate))
            } catch let error as BrowserError {
                return .failure(error)
            } catch is CancellationError {
                return .failure(.cancelled)
            } catch {
                return .failure(BrowserError("failed", error.localizedDescription))
            }
        }
        guard tabsRef?.isClosed == false else { return .failure(.hostNotReady) }
        let request = BrowserRequest(id: command.id, op: command.op, tab: command.tab,
                                     run: command.caller.run, args: command.args)
        activeRequest = request
        defer { activeRequest = nil }
        let controlsBrowser = !command.caller.user && command.op != "ask-user"
        if controlsBrowser { KeepAwakeCenter.shared.control(.browser, active: true, owner: self) }
        defer { if controlsBrowser { KeepAwakeCenter.shared.control(.browser, active: false, owner: self) } }
        // historyStep also evaluates page JavaScript before execute(): cover the
        // whole command, not only the later action and its snapshot.
        let renderView: LoomBrowserView? = controlsBrowser ? command.tab.flatMap({
            guard let tabs = tabsRef else { return nil }
            return tabs.webView(for: $0, load: command.op != "close" && command.op != "goto")
        }) : nil
        if let renderView { tabsRef?.holdAgentRender(renderView) }
        defer { if let renderView { tabsRef?.releaseAgentRender(renderView) } }
        let tracked = !command.caller.user && (BrowserRequest.mutating.contains(command.op) || ["ask-user", "open"].contains(command.op))
        let tab = command.tab ?? ""
        // BG5-01: only what happens while (or right after) this runs is the Agent's.
        let agentTab = command.caller.user || tab.isEmpty ? nil : tab
        if let agentTab { tabsRef?.agentCommandBegan(agentTab) }
        defer { if let agentTab { tabsRef?.agentCommandEnded(agentTab) } }
        let ticket = tabsRef?.history.ticket(tab) ?? ""
        let startURL = tabsRef?.state(for: tab)?.url ?? command.string("url") ?? "about:blank"
        var raw: [String: Any]?
        var failure: BrowserError?
        var outcome: Result<Any, BrowserError> = .failure(.cancelled)
        // The page's zoom stays where it is while the command works on it (D42): its
        // coordinates, screenshot slices and element boxes are read at one zoom.
        // Commands that read no geometry do not freeze the fit (ask-user can wait an
        // hour for a person; navigation would otherwise freeze the whole load). The
        // helper owns the release, so a forgotten end() is structurally impossible (F-M3).
        await BrowserZoomHoldPolicy.withZoomHold(op: command.op,
                                                 ref: BrowserTarget.from(command) != nil,
                                                 hold: { self.tabsRef?.holdZoom(tab) },
                                                 release: { self.tabsRef?.releaseZoom($0) }) {
            do {
                try gate.check()
                if tracked, try Self.scriptlessHistoryOps.contains(command.op) || requireTabs().pendingDialog(tab)?.blocksScript != true {
                    do { raw = try await historyStep(command) }
                    catch { raw = nil } // The action itself reports stale/blocked targets.
                }
                if let agentTab { try await (try requireTabs()).recoverCrashed(agentTab, gate: gate) }
                var value = try await execute(request, tabMeta: command.tabMeta,
                                              workspace: command.workspace, gate: gate, nested: false)
                // BG51-01: say once that the page was reloaded after a crash.
                if let agentTab, var dict = value as? [String: Any], tabsRef?.takeCrashNote(agentTab) == true {
                    dict["crashed"] = true
                    value = dict
                }
                if let relocatedHistory { raw = relocatedHistory }
                if command.op == "type" {
                    if tabsRef?.pendingDialog(tab)?.blocksScript != true {
                        do { raw = try await historyStep(command, finalValue: true) }
                        catch { raw = nil }
                    }
                }
                failure = nil
                outcome = .success(value)
            } catch let error as BrowserError {
                failure = error
                outcome = .failure(error)
            } catch is CancellationError {
                failure = .cancelled
                outcome = .failure(.cancelled)
            } catch {
                let e = BrowserError("failed", error.localizedDescription)
                failure = e
                outcome = .failure(e)
            }
        }
        if tracked { tabsRef?.recordHistory(command, raw: raw, error: failure, startURL: startURL, ticket: ticket) }
        return outcome
    }

    private func focusedTarget(_ f: BrowserPageFrames) async throws -> BrowserFrameTarget {
        var focused = BrowserFrameTarget.main
        var candidatesByPath: [String: BrowserFrameTarget]?
        for _ in 0..<BrowserFrameCompose.maxDepth {
            let info = try await f.agent(focused, "return __loomAgent.historyFocus(key)", ["key": focused.key]) as? [String: Any]
            guard let child = info?["child"] as? String, !child.isEmpty else { break }
            if candidatesByPath == nil {
                let candidates = try await f.allTargets().filter { $0 != .main }
                var paths = Array<String?>(repeating: nil, count: candidates.count)
                if candidates.count == 1 {
                    let candidate = candidates[0]
                    do {
                        paths[0] = try await f.agent(candidate, "return __loomAgent.demoFramePath(key)", ["key": candidate.key]) as? String
                    } catch is BrowserFrameStale {
                        paths[0] = nil
                    }
                } else if candidates.count > 1 {
                    try await withThrowingTaskGroup(of: (Int, String?).self) { group in
                        for (index, candidate) in candidates.enumerated() {
                            group.addTask { @MainActor in
                                do {
                                    let path = try await f.agent(candidate, "return __loomAgent.demoFramePath(key)", ["key": candidate.key]) as? String
                                    return (index, path)
                                } catch is BrowserFrameStale {
                                    return (index, nil)
                                }
                            }
                        }
                        for try await (index, path) in group {
                            paths[index] = path
                        }
                    }
                }
                var map: [String: BrowserFrameTarget] = [:]
                for (index, candidate) in candidates.enumerated() {
                    if let path = paths[index], map[path] == nil {
                        map[path] = candidate
                    }
                }
                candidatesByPath = map
            }
            guard let next = candidatesByPath?[child] else {
                throw BrowserError("not_found", "焦点所在 frame 不可用")
            }
            focused = next
        }
        return focused
    }

    /// Consume issued refs before dispatch. Partial/failed input may already
    /// have changed the page, so it never makes an old ref recoverable again.
    private func commitWrite(_ view: LoomBrowserView, _ r: BrowserRequest,
                             ref: String? = nil, from: String? = nil) async throws {
        let f = frames(view)
        if let raw = ref ?? r.string("ref") {
            let (t, clean) = try f.route(raw)
            var args: [String: Any] = ["ref": clean]
            if let from { args["from"] = from }
            _ = try await f.refCall(t, ref: clean, "return __loomAgent.commitWrite(args, ctx)",
                                  ["args": args, "ctx": ["key": t.key, "prefix": t.prefix]])
            if let to = r.string("to") {
                let (end, clean) = try f.route(to)
                _ = try await f.refCall(end, ref: clean, "return __loomAgent.commitWrite(args, ctx)",
                                      ["args": ["ref": clean], "ctx": ["key": end.key, "prefix": end.prefix]])
            }
        } else if ["type", "press"].contains(r.op) {
            let t = try await focusedTarget(f)
            _ = try await f.agent(t, "return __loomAgent.commitWrite(args, ctx)",
                                  ["args": ["focused": true], "ctx": ["key": t.key, "prefix": t.prefix]])
        } else if ["click", "hover"].contains(r.op), let x = r.number("x"), let y = r.number("y") {
            _ = try await f.pick(x, y, info: false, commitWrite: true)
        }
    }

    private func historyStep(_ command: BrowserCommand, finalValue: Bool = false) async throws -> [String: Any] {
        if ["open", "goto"].contains(command.op) { return ["action": "navigate", "url": command.string("url") ?? "about:blank"] }
        if ["ask-user", "back", "forward", "reload", "eval", "dialog", "stop", "close"].contains(command.op) {
            var args: [String: Any] = [:]
            if command.op == "ask-user" { args["message"] = command.string("message") ?? ""; args["timeout"] = command.args["timeout"] }
            if command.op == "eval" { args["script"] = "{{script}}" }
            if command.op == "dialog" { args["action"] = command.string("action"); if command.args["text"] != nil { args["text"] = "{{dialog_text}}" } }
            return ["action": "command", "op": command.op, "args": args]
        }
        let tabs = try requireTabs()
        guard let tab = command.tab else { throw BrowserError("tab_not_found", "标签已关闭") }
        guard tabs.pendingDialog(tab)?.blocksScript != true else {
            throw tabs.pendingDialog(tab)?.pendingError ?? BrowserError("dialog_pending", "页面有待处理的对话框")
        }
        guard let view = tabs.webView(for: tab) else { throw BrowserError("tab_not_found", "标签已关闭") }
        let f = frames(view)
        try await f.refresh()
        if command.string("ref") == nil, let x = command.number("x"), let y = command.number("y") {
            return try await f.pick(x, y, info: false, historyOp: command.op, historyArgs: command.args) ?? [:]
        }
        var args = command.args
        if finalValue { args["text"] = "" }
        let target: BrowserFrameTarget
        if let ref = command.string("ref") { target = try f.route(ref).target }
        else if ["type", "press"].contains(command.op) {
            target = try await focusedTarget(f)
        } else { target = .main }
        var raw = try await f.agent(target, "return __loomAgent.historyStep(op, args, key)",
                                    ["op": command.op, "args": args, "key": target.key]) as? [String: Any] ?? [:]
        if command.op == "drag", let to = command.string("to") {
            let destination = try f.route(to).target
            let end = try await f.agent(destination, "return __loomAgent.historyStep('hover', args, key)",
                                         ["args": ["ref": to], "key": destination.key]) as? [String: Any]
            raw["to"] = end?["target"]
        }
        return raw
    }

    private func execute(_ r: BrowserRequest, tabMeta: BrowserTab?, workspace: String,
                         gate: BrowserGate, nested: Bool) async throws -> Any {
        let previousRequest = activeRequest
        activeRequest = r
        defer { activeRequest = previousRequest }
        try gate.check()
        if ["dialogAccept", "dialogDismiss", "cookies", "headers", "cdp", "readFile", "clipboard"].contains(r.op) {
            throw BrowserError.unsupported
        }
        guard BrowserRequest.ops.contains(r.op) else {
            throw BrowserError("unknown_op", "不支持的浏览器命令：\(r.op)")
        }
        if r.op == "batch" {
            guard !nested else { throw BrowserError.badArgs("batch 里不能再嵌套 batch") }
            guard let commands = r.args["commands"] as? [[String: Any]], !commands.isEmpty, commands.count <= 50 else {
                throw BrowserError.badArgs("batch 需要 1 到 50 条命令（args.commands）")
            }
            var results: [[String: Any]] = []
            for (i, c) in commands.enumerated() {
                try gate.check()
                guard let op = c["op"] as? String else {
                    results.append(["error": "第 \(i + 1) 条命令缺少操作名称", "code": "usage"])
                    continue
                }
                let sub = BrowserRequest(id: i, op: op, tab: (c["tab"] as? String) ?? r.tab,
                                         run: r.run, args: c["args"] as? [String: Any] ?? [:])
                do {
                    results.append(["result": try await execute(sub, tabMeta: nil, workspace: workspace,
                                                                gate: gate, nested: true)])
                } catch let e as BrowserError {
                    results.append(["error": e.message, "code": e.code])
                }
            }
            return ["results": results]
        }
        if r.op == "tabs" || r.op == "use" {
            throw BrowserError.unsupported
        }
        if Self.hostMemoryReadOps.contains(r.op) {
            return try executeHostMemoryRead(r, workspace: workspace, gate: gate)
        }
        if r.op == "open" {
            let tabs = try requireTabs()
            guard let meta = tabMeta, meta.id == r.tab, meta.ws == workspace else {
                throw BrowserError.badArgs("open 缺少服务端 tabMeta 或工作区不匹配")
            }
            guard BrowserURL.check(meta.url) != nil else {
                throw BrowserError.badArgs("open 的 tabMeta URL 不合法")
            }
            // A dev machine's browser running with direct egress must not open
            // the dev machine's loopback on this Mac, also when an Agent/CLI
            // asks for it (R2). Say why in the Agent's own error.
            if let url = BrowserURL.check(meta.url), let refusal = tabs.loopbackRefusalMessage(for: url) {
                throw BrowserError("blocked_egress", refusal)
            }
            guard let view = tabs.prepareAgentOpen(meta) else {
                throw BrowserError("failed", "无法创建本地页面 \(meta.id)")
            }
            let commitsBefore = view.commits
            // The page may be parked and hidden (perf_audit M1); rendering it
            // while this command runs is invisible to the user.
            tabs.holdAgentRender(view)
            defer { tabsRef?.releaseAgentRender(view) }
            activity(r, meta.id)
            do {
                let loaded = try await waitLoad(view, timeout: r.navigationTimeout)
                try gate.check()
                if !loaded {
                    // A heavy SPA can keep `isLoading` true because of a
                    // long-polling subresource even after its main document
                    // committed and became interactive. Keep that usable page
                    // instead of destroying and rolling it back.
                    let committed = view.commits > commitsBefore && view.lastError == nil
                    let readyState = committed ? await documentReadyState(view) : nil
                    guard readyState == "interactive" || readyState == "complete" else {
                        throw BrowserError("timeout", "页面在 \(Int(r.navigationTimeout * 1_000)) 毫秒内没有加载完")
                    }
                    try gate.check()
                }
                guard let state = (try requireTabs()).state(for: meta.id) else {
                    throw BrowserError("failed", "无法读取新页面状态")
                }
                return ["tab": meta.json(), "tabState": state.json]
            } catch {
                tabsRef?.closeAgentTab(meta.id)
                throw error
            }
        }
        let initialTabs = try requireTabs()
        let resolvedID = try resolveTabID(r, workspace: workspace, tabs: initialTabs)
        if initialTabs.isMemoryEvicted(resolvedID) {
            if r.op == "close" || r.op == "stop" {
                activity(r, resolvedID)
                try gate.check()
                if r.mutates, (try requireTabs()).catalog.tab(resolvedID)?.takeover == true {
                    throw BrowserError.takenOver
                }
                if r.op == "close" {
                    if r.run != nil, (try requireTabs()).catalog.tab(resolvedID)?.isAgent == false {
                        throw BrowserError("forbidden", "这是用户自己的标签，Agent 不能关闭")
                    }
                    try gate.check()
                    (try requireTabs()).closeAgentTab(resolvedID)
                    return [:]
                }
                return tabResult(resolvedID)
            }
            if r.op == "goto" || r.op == "reload" {
                // Validate URL/loopback/gate/takeover before clearing the
                // eviction: a rejected navigation must not leave a blank view.
                try validateEvictedNavigation(r, id: resolvedID, tabs: initialTabs)
                initialTabs.clearMemoryEviction(for: resolvedID)
            }
        }
        let (id, view) = try target(r, workspace: workspace, load: r.op != "close" && r.op != "goto")
        // A tab nobody is looking at is hidden (perf_audit M1). The command
        // needs WebKit to render it; the view stays below Argo's page, so the
        // temporary reveal is not visible.
        initialTabs.holdAgentRender(view)
        defer { tabsRef?.releaseAgentRender(view) }
        activity(r, id)
        try gate.check()
        if r.mutates, (try requireTabs()).catalog.tab(id)?.takeover == true {
            throw BrowserError.takenOver
        }
        // alert/confirm/prompt suspend the page's script: commands that need
        // it fail fast with how to answer instead of hanging to the deadline.
        if let d = (try requireTabs()).pendingDialog(id), d.blocksScript, !["history", "ask-user", "dialog", "console", "network", "close", "snapshot"].contains(r.op) {
            throw d.pendingError
        }
        let status = r.op == "dialog" && (r.string("action") ?? "").isEmpty
        guard (BrowserFeedback.ops.contains(r.op) || r.op == "ask-user"), !status else {
            return try await act(r, id: id, view: view, workspace: workspace, gate: gate)
        }
        let before = mark(view)
        let consoleMark = tabsRef?.observeBuffer(id)?.consoleSeq
        let networkMark = tabsRef?.observeBuffer(id)?.networkSeq
        // A help request belongs to the user until they hand it back. Do not
        // install an action observer during that wait.
        let f = frames(view)
        var notices: [BrowserPageFrames.FeedbackMark] = []
        if r.op != "ask-user" && tabsRef?.pendingDialog(id)?.blocksScript != true {
            notices = try await f.feedbackStart()
        }
        var result: [String: Any]
        do {
            result = try await act(r, id: id, view: view, workspace: workspace, gate: gate) as? [String: Any] ?? [:]
            try await settle(view)
            if tabsRef?.pendingDialog(id)?.blocksScript == true {
                // The page's alert suspended JS. Cleanup runs once the Agent
                // answers it; the current command must return the dialog now.
                Task { await f.feedbackCancel(notices) }
            } else {
                let effect = try await f.effectsFinish(notices, skipRef: r.op == "fill" ? (r.string("ref") ?? "") : "")
                if !effect.isEmpty { result["effect"] = effect }
                let messages = try await f.feedbackFinish(notices)
                if !messages.isEmpty { result["notices"] = messages }
            }
        } catch {
            await f.feedbackCancel(notices)
            throw error
        }
        result["page"] = BrowserFeedback.page(before: before, after: mark(view), title: view.title ?? "",
                                              loading: view.isLoading)
        if r.op == "ask-user", var page = result["page"] as? [String: Any] {
            page["url"] = BrowserRedact.url(page["url"] as? String ?? "")
            page["title"] = BrowserRedact.text(page["title"] as? String ?? "")
            result["page"] = page
        }
        if let consoleMark, let buffer = tabsRef?.observeBuffer(id) {
            result["consoleErrors"] = buffer.errors(since: consoleMark)
            result["consoleSince"] = consoleMark
        }
        if let networkMark, let buffer = tabsRef?.observeBuffer(id) {
            let failed = buffer.failures(since: networkMark)
            if failed.count > 0 {
                result["networkFailed"] = failed.count
                result["networkSince"] = networkMark
                result["networkFailures"] = failed.newest
            }
        }
        // "dialog" in a write reply always means one still pending.
        let dialog = tabsRef?.pendingDialog(id)
        if let dialog { result["dialog"] = dialog.json }
        if let options = BrowserFeedback.snapshotOptions(r.args) {
            if let dialog, dialog.blocksScript {
                result["snapshot"] = "[对话框待处理，页面脚本暂停，未附带快照]"
            } else {
                result["snapshot"] = try await snapshotResult(view, options)["snapshot"]
            }
        }
        return result
    }

    private func executeHostMemoryRead(_ r: BrowserRequest, workspace: String, gate: BrowserGate) throws -> Any {
        let tabs = try requireTabs()
        let id = try resolveTabID(r, workspace: workspace, tabs: tabs)
        activity(r, id)
        try gate.check()
        switch r.op {
        case "history":
            return ["entries": tabs.history.list(id, limit: Int(r.number("limit") ?? 200))]
        case "console", "network":
            guard let buffer = tabs.observeBuffer(id) else {
                throw BrowserError("failed", "标签 \(id) 没有在记录控制台和网络（只在 Agent 授权期间记录）")
            }
            let since = r.number("since").map { Int($0) }
            let limit = max(1, min(500, Int(r.number("limit") ?? 50)))
            if r.op == "console" {
                return buffer.consoleResult(errorsOnly: r.bool("errors"), since: since, limit: limit)
            }
            return buffer.networkResult(failedOnly: r.bool("failed"), filter: r.string("filter"), since: since, limit: limit)
        default:
            throw BrowserError("unknown_op", "不支持的浏览器命令：\(r.op)")
        }
    }

    private func act(_ r: BrowserRequest, id: String, view: LoomBrowserView, workspace: String,
                     gate: BrowserGate) async throws -> Any {
        if BrowserRequest.mutating.contains(r.op) && !["click", "hover"].contains(r.op) {
            try await commitWrite(view, r)
        }
        let tabs = try requireTabs()
        switch r.op {
        case "history":
            return ["entries": tabs.history.list(id, limit: Int(r.number("limit") ?? 200))]
        case "ask-user":
            var pointer: (@MainActor () async -> BrowserPointSample?)?
            if let ref = r.string("point") {
                pointer = { @MainActor [weak self, weak view] in
                    guard let self, let view else { return nil }
                    return await self.pointSample(view, ref: ref)
                }
            }
            return try await tabs.askUser(id, message: r.string("message") ?? "", untilURL: r.string("untilUrl"), point: pointer, gate: gate)
        case "goto":
            try gate.check()
            let target = try checkedURL(r.string("url") ?? "")
            // Same pre-check as open: the final decidePolicyFor cancels the
            // navigation, which would otherwise look like a successful goto to
            // the Agent with the old page still open (X2).
            if let refusal = tabs.loopbackRefusalMessage(for: target) {
                throw BrowserError("blocked_egress", refusal)
            }
            view.loaded = true
            view.load(URLRequest(url: target))
            _ = try await waitLoad(view, timeout: r.navigationTimeout)
            try gate.check()
            return tabResult(id)
        case "back", "forward":
            let back = r.op == "back"
            guard back ? view.canGoBack : view.canGoForward else {
                throw BrowserError("no_history", back ? "没有可后退的页面" : "没有可前进的页面")
            }
            // N3: the history target goes through the same boundary as goto.
            if let target = (back ? view.backForwardList.backItem?.url : view.backForwardList.forwardItem?.url),
               let refusal = tabs.loopbackRefusalMessage(for: target) {
                throw BrowserError("blocked_egress", refusal)
            }
            try gate.check()
            if back { view.goBack() } else { view.goForward() }
            _ = try await waitLoad(view, timeout: r.navigationTimeout)
            try gate.check()
            return tabResult(id)
        case "reload":
            // N3: reloading a page that is already a blocked loopback must be
            // reported, not silently cancelled into the old page.
            if let current = view.url, let refusal = tabs.loopbackRefusalMessage(for: current) {
                throw BrowserError("blocked_egress", refusal)
            }
            try gate.check()
            if view.url != nil {
                if r.bool("hard") { view.reloadFromOrigin() } else { view.reload() }
            } else if !view.isLoading, let fallbackURL = tabs.catalog.tab(id).flatMap({ BrowserURL.check($0.url) }) {
                if let refusal = tabs.loopbackRefusalMessage(for: fallbackURL) {
                    throw BrowserError("blocked_egress", refusal)
                }
                view.loaded = true
                view.load(URLRequest(url: fallbackURL))
            }
            _ = try await waitLoad(view, timeout: r.navigationTimeout)
            try gate.check()
            return tabResult(id)
        case "stop":
            try gate.check()
            view.stopLoading()
            return tabResult(id)
        case "close":
            if r.run != nil, tabs.catalog.tab(id)?.isAgent == false {
                throw BrowserError("forbidden", "这是用户自己的标签，Agent 不能关闭")
            }
            try gate.check()
            tabs.closeAgentTab(id)
            return [:]
        case "snapshot":
            try gate.check()
            if let d = tabs.pendingDialog(id), d.blocksScript {
                return ["snapshot": "[页面有待处理的 \(d.kind) 对话框，页面脚本暂停；先用 argo browser dialog accept|dismiss 处理再 snapshot]",
                        "dialog": d.json, "url": view.url?.absoluteString ?? "", "title": view.title ?? ""]
            }
            var options: [String: Any] = ["interactive": r.bool("interactive") || r.bool("i")]
            for key in ["diff", "viewport"] where r.bool(key) { options[key] = true }
            if let max = r.number("max") { options["max"] = max }
            if let root = r.string("root") { options["root"] = root }
            return try await snapshotResult(view, options)
        case "find":
            try gate.check()
            var query: [String: Any] = [:]
            for key in BrowserRequest.argKeys["find"] ?? [] where key != "timeout" && r.args[key] != nil { query[key] = r.args[key] }
            return try await frames(view).find(query)
        case "locate":
            guard let target = r.args["target"] as? [String: Any] else { throw BrowserError.badArgs("locate 需要 target") }
            let hidden = r.string("state") == "hidden"
            let start = DispatchTime.now().uptimeNanoseconds
            let timeout = BrowserActionability.timeoutMs(r.number("timeout"))
            while true {
                try check(view)
                do {
                    let out = try await frames(view).locate(target)
                    if !hidden { return out }
                } catch let e as BrowserError where e.code == "not_found" {
                    if hidden { return ["via": "testid → role+名称 → CSS", "state": "hidden"] }
                    if Int((DispatchTime.now().uptimeNanoseconds - start) / 1_000_000) >= timeout { throw e }
                }
                if Int((DispatchTime.now().uptimeNanoseconds - start) / 1_000_000) >= timeout {
                    throw BrowserError("timeout", "元素仍然存在，等待 hidden 超时")
                }
                try await sleep(view, 100_000_000)
            }
        case "click", "hover":
            guard let t = BrowserTarget.from(r) else { throw BrowserError.badArgs("需要元素引用（如 @e12）或坐标 x,y") }
            try gate.check()
            let p: CGPoint
            var relocated: [String: Any]?
            var hover: (target: BrowserFrameTarget, ref: String, point: CGPoint)?
            if case .ref(let ref) = t {
                let at = try await actionPoint(view, r, ref: ref)
                p = at.point; relocated = at.relocated
                if at.relocated != nil { relocatedHistory = at.history }
                if r.op == "hover", view.parked || at.hidden {
                    let resolved = try frames(view).route((relocated?["to"] as? String) ?? ref)
                    hover = (target: resolved.target, ref: resolved.ref, point: at.affine.invert(p))
                }
            } else { p = try await point(view, t, r) }
            try gate.check()
            try await commitWrite(view, r, ref: relocated?["to"] as? String, from: relocated?["from"] as? String)
            try gate.check()
            var result: [String: Any] = ["x": p.x, "y": p.y]
            if r.op == "click" {
                let count = max(1, min(3, Int(r.number("clickCount") ?? (r.bool("double") ? 2 : 1))))
                let button = r.string("button") ?? "left"
                // N3: a click can start a navigation that decidePolicyFor then
                // refuses. Give that decision a moment (it runs on the main
                // actor right after the synthetic click) and report it instead
                // of returning success with the old page.
                let mark = tabs.loopbackRefusalMark
                try click(view, p, count: count, right: button == "right")
                if tabs.loopbackRefusalMessage(for: Self.loopbackProbeURL) != nil {
                    for _ in 0..<5 {
                        if let refusal = tabs.takeLoopbackRefusal(after: mark) {
                            throw BrowserError("blocked_egress", refusal)
                        }
                        try await sleep(view, 20_000_000)
                    }
                }
            } else if let hover {
                // WebKit can discard mouseMoved behind the workspace or in a hidden
                // document. Pick one path up front: hover itself can cause requests.
                _ = try await frames(view).refCall(hover.target, ref: hover.ref,
                                                   "return __loomAgent.syntheticHover(ref, x, y)",
                                                   ["ref": hover.ref, "x": hover.point.x, "y": hover.point.y])
                result["method"] = "dom-synthetic"
            } else {
                try mouse(view, .mouseMoved, p, count: 0)
                result["method"] = "native"
            }
            if let relocated { result["relocated"] = relocated }
            return result
        case "fill":
            guard case .ref(let raw)? = BrowserTarget.from(r) else { throw BrowserError.badArgs("fill 需要元素引用（如 @e12）") }
            let text = r.string("text") ?? r.string("value") ?? ""
            let f = frames(view)
            let (t, ref) = try f.route(raw)
            let at = try await actionPoint(view, r, ref: raw)
            // Value-typed inputs (date, color, range) are set page-side; text
            // fields and contenteditable come back focused and selected, and
            // get native text input so the page sees trusted input events.
            let prepare = { try await f.refCall(t, ref: ref, "return __loomAgent.fillPrepare(ref, text)", ["ref": ref, "text": text]) as? [String: Any] }
            var state = try await prepare()
            try gate.check()
            if (state?["mode"] as? String) == "needsinput", !(try await keyboardIn(f, t, ref: ref, focused: state?["focused"] as? Bool)) {
                // Script focus did not reach the frame: a trusted click on the field does.
                try click(view, at.point, count: 1, right: false)
                state = try await prepare()
                guard try await keyboardIn(f, t, ref: ref, focused: state?["focused"] as? Bool) else {
                    throw BrowserError("failed", "无法把键盘焦点移到 @\(ref)（所在 iframe 不接受焦点），没有输入")
                }
            }
            if (state?["mode"] as? String) == "needsinput" {
                try await withFocus(view) {
                    if text.isEmpty {
                        if (state?["empty"] as? Bool) != true, let del = KeyChord.parse("Backspace") { try self.key(view, del) }
                    } else {
                        try self.check(view)
                        view.insertText(text)
                    }
                }
            }
            try gate.check()
            let filled = try await f.refCall(t, ref: ref, "return __loomAgent.fillVerify(ref, text, before)",
                                             ["ref": ref, "text": text, "before": state?["before"] ?? ""]) as? [String: Any]
            return ["value": filled?["value"] ?? "", "method": filled?["method"] ?? "native"]
        case "select":
            guard case .ref(let raw)? = BrowserTarget.from(r) else { throw BrowserError.badArgs("select 需要元素引用（如 @e12）") }
            let values: [String] = (r.args["values"] as? [String]) ?? (r.string("value").map { [$0] } ?? [])
            guard !values.isEmpty else { throw BrowserError.badArgs("select 需要要选的值") }
            let f = frames(view)
            let (t, ref) = try f.route(raw)
            _ = try await actionPoint(view, r, ref: raw)
            return ["selected": try await f.refCall(t, ref: ref, "return __loomAgent.select(ref, values)", ["ref": ref, "values": values]) ?? []]
        case "type":
            guard let text = r.string("text"), !text.isEmpty else { throw BrowserError.badArgs("type 需要文本") }
            guard text.count <= 10_000 else { throw BrowserError.badArgs("type 一次最多 10000 个字符；长文本用 fill") }
            try gate.check()
            await cueFocused(view)
            try await withFocus(view) { try self.typeText(view, text) }
            return ["typed": text.count]
        case "press":
            guard let name = r.string("key"), let chord = KeyChord.parse(name) else {
                throw BrowserError.badArgs("不认识的按键：\(r.string("key") ?? "")（例：Enter、Tab、Control+A、Meta+Shift+K）")
            }
            try gate.check()
            if let target = BrowserTarget.from(r) {
                guard case .ref(let raw) = target else { throw BrowserError.badArgs("press 只接受元素引用（如 @e12）") }
                let f = frames(view)
                let (t, ref) = try f.route(raw)
                _ = try await actionPoint(view, r, ref: raw)
                let focused = try await f.refCall(t, ref: ref, "return __loomAgent.focus(ref)", ["ref": ref]) as? Bool
                guard try await keyboardIn(f, t, ref: ref, focused: focused) else {
                    throw BrowserError("failed", "无法把键盘焦点移到 @\(ref)（所在 iframe 不接受脚本聚焦）；先 click @\(ref) 再 press")
                }
            }
            try await withFocus(view) { try self.key(view, chord) }
            return ["pressed": name]
        case "scroll":
            let dx = r.number("dx") ?? 0, dy = r.number("dy") ?? 0
            guard dx.isFinite, dy.isFinite, abs(dx) <= 100_000, abs(dy) <= 100_000 else {
                throw BrowserError.badArgs("scroll 的 dx/dy 不合法")
            }
            try gate.check()
            if case .ref(let raw)? = BrowserTarget.from(r) {
                // The element's scroller (or its document), in whichever frame it is.
                let f = frames(view)
                let (t, ref) = try f.route(raw)
                let moved = try await f.refCall(t, ref: ref, "return __loomAgent.scrollBy(ref, dx, dy)", ["ref": ref, "dx": dx, "dy": dy]) ?? [:]
                await cueRef(view, f, t, ref: ref, op: r.op)
                return ["scroll": moved]
            }
            let pos = try await agent(view, "const s = document.scrollingElement || document.documentElement; s.scrollBy(dx, dy); return {x: scrollX, y: scrollY}", ["dx": dx, "dy": dy])
            cueEdge(view, r.op)
            return ["scroll": pos ?? [:]]
        case "wait":
            return try await wait(r, view)
        case "screenshot":
            let shot = try await screenshot(view, r)
            // After the capture, so the flash is never in the picture.
            cueEdge(view, r.op)
            return shot
        case "pdf":
            return try await pdf(view, r)
        case "eval":
            guard let js = r.string("script"), !js.isEmpty else { throw BrowserError.badArgs("eval 需要 JavaScript 代码（args.script）") }
            try gate.check()
            return ["value": try await evaluate(view, js)]
        case "dialog":
            try gate.check()
            let action = r.string("action") ?? ""
            guard !action.isEmpty else {
                let pending: Any = tabs.pendingDialog(id)?.json ?? NSNull()
                return ["dialog": pending]
            }
            let d = try tabs.answerDialog(tab: id, action: action, text: r.string("text"))
            return ["handled": action, "answered": d.json]
        case "upload":
            return try await upload(r, id: id, view: view, workspace: workspace)
        case "drag":
            return try await drag(r, view)
        case "console", "network":
            try gate.check()
            guard let buffer = tabs.observeBuffer(id) else {
                throw BrowserError("failed", "标签 \(id) 没有在记录控制台和网络（只在 Agent 授权期间记录）")
            }
            let since = r.number("since").map { Int($0) }
            let limit = max(1, min(500, Int(r.number("limit") ?? 50)))
            if r.op == "console" {
                return buffer.consoleResult(errorsOnly: r.bool("errors"), since: since, limit: limit)
            }
            return buffer.networkResult(failedOnly: r.bool("failed"), filter: r.string("filter"), since: since, limit: limit)
        case "text":
            try gate.check()
            return ["text": String(try await frames(view).text().prefix(1_000_000))]
        default:
            throw BrowserError("unknown_op", "不支持的浏览器命令：\(r.op)")
        }
    }

    // MARK: Upload

    /// `upload [@eN] <文件>…`: stage the dev-machine files on the Mac, then
    /// hand them to the page's file chooser — the one already open, or the
    /// one @eN opens (a file input is clicked from script, which WebKit
    /// treats as a user gesture; another element gets a trusted click).
    private func upload(_ r: BrowserRequest, id: String, view: LoomBrowserView, workspace: String) async throws -> Any {
        let tabs = try requireTabs()
        let files = try BrowserUploadFile.parse(r.args["files"])
        guard let transfer else { throw BrowserError("failed", "本地文件传输连接不可用") }
        let reservation = try tabs.beginUpload(tab: id)
        var stagedDir: URL?
        var handedToWebKit = false
        var armed: BrowserArmedUpload?
        defer {
            if let tabs = tabsRef {
                if let armed { tabs.disarmUpload(tab: id, armed) }
                if !handedToWebKit && armed?.outcome != "" {
                    if let dir = stagedDir { tabs.discardStagedUpload(tab: id, dir: dir) }
                }
                tabs.endUpload(tab: id, token: reservation)
            }
        }
        let chooser = tabs.pendingDialog(id).map { $0.kind == "file" } ?? false
        let target = BrowserTarget.from(r)
        guard chooser || target != nil else {
            throw BrowserError.badArgs("页面没有打开的文件选择框；upload 需要 @eN 指向文件输入框或上传按钮")
        }
        if let target, case .point = target { throw BrowserError.badArgs("upload 只接受元素引用（如 @e12）") }
        let (dir, urls) = try await tabs.stageUpload(tab: id, files: files, ws: workspace, endpoint: transfer)
        stagedDir = dir
        try check(view)
        let names = files.map(\.name)
        if chooser {
            try tabs.fulfillChooser(tab: id, urls: urls)
            handedToWebKit = true
            return ["files": names, "via": "chooser"]
        }
        guard case .ref(let raw)? = target else { throw BrowserError.badArgs("upload 需要元素引用（如 @e12）") }
        let f = frames(view)
        let (t, ref) = try f.route(raw)
        let upload = try tabs.armUpload(tab: id, urls: urls)
        armed = upload
        let how = try await f.refCall(t, ref: ref, "return __loomAgent.chooseFile(ref, count)", ["ref": ref, "count": urls.count]) as? [String: Any]
        let method = how?["method"] as? String ?? "click"
        if method != "input" {
            let p = try await actionPoint(view, r, ref: raw)
            try click(view, p.point, count: 1, right: false)
        }
        let chooserSec = max(5.0, min(BrowserCallBudget.maximum, (r.number("timeout") ?? 0) / 1_000))
        let end = DispatchTime.now().uptimeNanoseconds + UInt64(chooserSec * 1_000_000_000)
        while upload.outcome == nil, DispatchTime.now().uptimeNanoseconds < end {
            try await sleep(view, 50_000_000)
        }
        guard let outcome = upload.outcome else {
            throw BrowserError("failed", "操作 @\(ref) 后页面没有打开文件选择框（@eN 应指向 <input type=file> 或会打开它的按钮）")
        }
        guard outcome.isEmpty else { throw BrowserError.badArgs(outcome) }
        handedToWebKit = true
        return ["files": names, "via": method]
    }

    // MARK: Drag (api.md v1.42)

    /// `drag @eA @eB | --to @eB [--offset x,y] | --by dx,dy`. Pointer and
    /// mouse libraries and sliders get trusted mouse events along the line
    /// (down, a 6 px first move, 12 steps 16 ms apart, up). A source inside
    /// draggable="true" gets script HTML5 DnD events instead: WebKit's native
    /// drag session follows the real cursor and cannot be driven to a point.
    /// A page that turns draggable on at mousedown (SortableJS) is caught by
    /// the guard: its trusted dragstart is cancelled and the drag finishes
    /// with script events. Both ends pass the actionability checks.
    private func drag(_ r: BrowserRequest, _ view: LoomBrowserView) async throws -> Any {
        guard case .ref(let raw)? = BrowserTarget.from(r) else { throw BrowserError.badArgs("drag 需要起点元素引用（如 @e12）") }
        let plan = try BrowserDragPlan.parse(r.args)
        let f = frames(view)
        let (st, ref) = try f.route(raw)
        let start = try await actionPoint(view, r, ref: raw, action: "drag")
        var end: CGPoint
        var endTarget: BrowserFrameTarget?
        switch plan.end {
        case .ref(let to, let offset):
            endTarget = try f.route(to).target
            let a = try await actionPoint(view, r, ref: to, action: "drop")
            if let offset, let box = a.localRect {
                end = a.affine.apply(CGPoint(x: box.minX + offset.x, y: box.minY + offset.y))
            } else {
                end = a.point
            }
        case .by(let d):
            end = CGPoint(x: start.point.x + d.x, y: start.point.y + d.y)
        }
        guard f.viewport.contains(end) else {
            throw BrowserError("not_visible", "拖放终点 \(Int(end.x)),\(Int(end.y)) 不在页面可见区域内")
        }
        let html5 = (try await f.refCall(st, ref: ref, "return __loomAgent.dragStart(ref)", ["ref": ref]) as? [String: Any])?["html5"] as? Bool == true
        var pressed = false
        var last = start.point
        let point = { (p: CGPoint) -> [String: Double] in ["x": p.x, "y": p.y] }
        let finish = { (out: [String: Any]) -> [String: Any] in
            var out = out
            out["from"] = point(start.point)
            out["to"] = point(end)
            return out
        }
        do {
            var out: [String: Any]
            if html5 {
                out = try await scriptDrag(f, st, ref: ref, from: start, to: end, endTarget: endTarget)
            } else {
                out = ["method": "pointer"]
                try mouse(view, .mouseMoved, start.point, count: 0)
                try mouse(view, .leftMouseDown, start.point, count: 1)
                pressed = true
                for p in BrowserDragPlan.path(from: start.point, to: end) {
                    try mouse(view, .leftMouseDragged, p, count: 1)
                    last = p
                    if try await f.refCall(st, ref: ref, "return __loomAgent.dragTripped()") as? Bool == true {
                        out = try await scriptDrag(f, st, ref: ref, from: start, to: end, endTarget: endTarget)
                        out["switched"] = true
                        last = end
                        break
                    }
                    try await sleep(view, 16_000_000)
                }
                try await sleep(view, 50_000_000)
                try mouse(view, .leftMouseUp, end, count: 1)
                pressed = false
            }
            await dragCleanup(view, st)
            return finish(out)
        } catch {
            // The gesture this command started ends even after a revoke: a
            // held button would break the user's next click, a left guard
            // their own drags. Neither reads the page or starts anything.
            if pressed { releaseMouse(view, at: last) }
            await dragCleanup(view, st)
            throw error
        }
    }

    /// HTML5 DnD with script events in the source's document (both ends in
    /// the same frame document: a DataTransfer cannot cross documents).
    private func scriptDrag(_ f: BrowserPageFrames, _ st: BrowserFrameTarget, ref: String, from start: BrowserPageFrames.Attempt,
                            to end: CGPoint, endTarget: BrowserFrameTarget?) async throws -> [String: Any] {
        if let endTarget, endTarget.token != st.token || endTarget.check != st.check {
            throw BrowserError("unsupported", "HTML5 拖放的起点和终点不在同一个 frame 文档里，脚本事件无法跨 frame 传递 DataTransfer")
        }
        let a = start.affine.invert(start.point), b = start.affine.invert(end)
        return try await f.refCall(st, ref: ref, "return __loomAgent.html5Drag(ref, from, to, opts)",
                                   ["ref": ref, "from": ["x": a.x, "y": a.y], "to": ["x": b.x, "y": b.y],
                                    "opts": ["remote": f.map.remotePaths(), "steps": 10]]) as? [String: Any] ?? [:]
    }

    /// Removes the dragstart guard; no command gate (see drag).
    private func dragCleanup(_ view: LoomBrowserView, _ st: BrowserFrameTarget) async {
        _ = try? await BrowserPageFrames(view: view, timeout: { 1.5 }).call(st, "return globalThis.__loomAgent ? __loomAgent.dragStop() : null", [:], agent: false)
    }

    private func releaseMouse(_ view: LoomBrowserView, at css: CGPoint) {
        guard let window = view.window else { return }
        eventNumber += 1
        guard let event = NSEvent.mouseEvent(with: .leftMouseUp, location: view.convert(viewPoint(view, css), to: nil), modifierFlags: [],
                                             timestamp: ProcessInfo.processInfo.systemUptime, windowNumber: window.windowNumber,
                                             context: nil, eventNumber: eventNumber, clickCount: 1, pressure: 0) else { return }
        view.mouseUp(with: event)
    }

    // MARK: Helpers

    /// The snapshot with every frame's content under its iframe line
    /// (options: interactive, viewport, max, root, diff; api.md v1.42).
    private func snapshotResult(_ view: LoomBrowserView, _ options: [String: Any]) async throws -> [String: Any] {
        let s = try await frames(view).snapshot(options)
        try check(view)
        var result: [String: Any] = ["url": view.url?.absoluteString ?? "", "title": view.title ?? ""]
        for key in ["lines", "total", "diff"] where s[key] != nil { result[key] = s[key] }
        result["snapshot"] = s["text"] as? String ?? ""
        return result
    }

    private func mark(_ view: LoomBrowserView) -> BrowserPageMark {
        BrowserPageMark(url: view.url?.absoluteString ?? "", commits: view.commits, status: view.mainFrameStatus)
    }

    /// After a write: give a navigation the action started a moment to begin,
    /// then wait (at most 5 s) for it to load, so the reply describes the page
    /// the action led to.
    private func settle(_ view: LoomBrowserView) async throws {
        try await sleep(view, 150_000_000)
        let end = DispatchTime.now().uptimeNanoseconds + 5_000_000_000
        while view.isLoading, DispatchTime.now().uptimeNanoseconds < end {
            try await sleep(view, 50_000_000)
        }
    }

    private func activity(_ r: BrowserRequest, _ tab: String) {
        if let run = r.run { onActivity?(run, tab, r.op) }
    }

    private func checkedURL(_ raw: String) throws -> URL {
        guard let url = BrowserURL.check(raw) else {
            throw BrowserError("bad_url", "只能打开 http、https 或 about:blank 地址：\(raw.prefix(200))")
        }
        return url
    }

    private func resolveTabID(_ r: BrowserRequest, workspace: String, tabs: BrowserTabsController) throws -> String {
        let id = r.tab ?? tabs.catalog.currentTab(ws: workspace, run: r.run) ?? tabs.catalog.activeID(ws: workspace)
        guard let id, let tab = tabs.catalog.tab(id), tab.ws == workspace else {
            throw BrowserError("tab_not_found", "没有可用的标签，先 open 一个")
        }
        return id
    }

    /// Pre-flight checks for goto/reload on a memory-evicted tab. Clearing the
    /// eviction is what allocates a fresh view, so it must happen only after
    /// the command passed URL, loopback, gate, takeover and dialog checks.
    private func validateEvictedNavigation(_ r: BrowserRequest, id: String,
                                           tabs: BrowserTabsController) throws {
        try currentGate().check()
        if r.mutates, tabs.catalog.tab(id)?.takeover == true {
            throw BrowserError.takenOver
        }
        if let d = tabs.pendingDialog(id), d.blocksScript,
           !["history", "ask-user", "dialog", "console", "network", "close", "snapshot"].contains(r.op) {
            throw d.pendingError
        }
        if r.op == "goto" {
            let target = try checkedURL(r.string("url") ?? "")
            if let refusal = tabs.loopbackRefusalMessage(for: target) {
                throw BrowserError("blocked_egress", refusal)
            }
        } else if r.op == "reload" {
            if let raw = tabs.catalog.tab(id)?.url, let target = BrowserURL.check(raw),
               let refusal = tabs.loopbackRefusalMessage(for: target) {
                throw BrowserError("blocked_egress", refusal)
            }
        }
    }

    private func target(_ r: BrowserRequest, workspace: String, load: Bool = true) throws -> (String, LoomBrowserView) {
        let tabs = try requireTabs()
        let id = try resolveTabID(r, workspace: workspace, tabs: tabs)
        if tabs.isMemoryEvicted(id) {
            throw BrowserError("memory_evicted", BrowserMemoryWatchdog.agentEvictionLoadError)
        }
        guard let view = tabs.webView(for: id, load: load) else {
            throw BrowserError("tab_not_found", "标签 \(id) 不存在")
        }
        return (id, view)
    }

    private func tabResult(_ id: String) -> [String: Any] {
        guard let tab = tabsRef?.catalog.tab(id) else { return [:] }
        return ["tab": tab.json()]
    }

    private func currentGate() throws -> BrowserGate {
        guard let activeGate else {
            // Never run a command with no permission gate. This is an internal
            // wiring bug, not permission to proceed.
            throw BrowserError("failed", "内部错误：命令缺少权限 gate")
        }
        return activeGate
    }

    private func check(_ view: WKWebView? = nil) throws {
        try currentGate().check()
    }

    private func sleep(_ view: WKWebView, _ nanos: UInt64) async throws {
        try await currentGate().sleep(nanos)
    }

    /// `document.readyState` of the main frame, bounded by a short probe so a
    /// slow or wedged page cannot turn an open timeout into another long wait.
    private func documentReadyState(_ view: LoomBrowserView) async -> String? {
        let timeout = probeTimeout()
        guard timeout > 0 else { return nil }
        return (try? await view.callAsyncJavaScript(
            "return document.readyState",
            arguments: [:], in: nil, contentWorld: .page,
            timeout: timeout)) as? String
    }

    private func waitLoad(
        _ view: LoomBrowserView,
        timeout: TimeInterval,
        healthCheck: (@MainActor () throws -> Void)? = nil
    ) async throws -> Bool {
        let deadline = Date().addingTimeInterval(timeout)
        try await sleep(view, 100_000_000)
        try healthCheck?()
        while view.isLoading {
            if Date() > deadline { return false }
            try await sleep(view, 100_000_000)
            try healthCheck?()
        }
        // The delegate reports a failed provisional navigation around the same
        // time `isLoading` turns false; give it one tick to record the reason
        // (OR-016) so a blank page is never reported as loaded.
        try await sleep(view, 20_000_000)
        try healthCheck?()
        if let message = view.lastError { throw BrowserError("load_failed", message) }
        return true
    }

    /// The tab's frame documents, behind this command's gate.
    private func frames(_ view: LoomBrowserView) -> BrowserPageFrames {
        BrowserPageFrames(
            view: view,
            check: { [weak self, weak view] in
                guard let self else { throw BrowserError.cancelled }
                try self.check(view)
            },
            timeout: { [weak self] in
                self?.callTimeout(cap: 15) ?? 15
            }
        )
    }

    /// Calls the glue in the main frame's document (Loom's content world),
    /// loading it on first use. JS failures come back as BrowserError.
    private func agent(_ view: LoomBrowserView, _ body: String, _ args: [String: Any]) async throws -> Any? {
        do { return try await frames(view).agent(.main, body, args) } catch is BrowserFrameStale {
            throw BrowserError("js_error", "页面已变化，请重试")
        }
    }

    private static func jsMessage(_ error: Error) -> String { BrowserPageFrames.jsMessage(error) }

    /// Viewport CSS point of a target; refs must become actionable first.
    private func point(_ view: LoomBrowserView, _ t: BrowserTarget, _ r: BrowserRequest) async throws -> CGPoint {
        try check(view)
        switch t {
        case .point(let x, let y):
            return CGPoint(x: x, y: y)
        case .ref(let ref):
            return try await actionPoint(view, r, ref: ref).point
        }
    }

    /// Repeats one actionability attempt (scroll into view, visible,
    /// enabled/editable, stable over two frames, hit target — through every
    /// parent frame) with Playwright's backoff until the action timeout; the
    /// error names the last blocker. The point is in main-viewport CSS pixels.
    private func actionPoint(_ view: LoomBrowserView, _ r: BrowserRequest, ref raw: String,
                             action: String? = nil) async throws -> BrowserPageFrames.Attempt {
        let op = action ?? r.op
        let f = frames(view)
        var (t, ref) = try f.route(raw)
        let timeout = BrowserActionability.timeoutMs(r.number("timeout"))
        let start = DispatchTime.now().uptimeNanoseconds
        var attempt = 0
        var reveals = 0
        var relocated: [String: Any]?
        var history: [String: Any]?
        while true {
            var a = try await f.attempt(t, ref: ref, action: op, allowRelocate: relocated == nil && ["click", "hover"].contains(r.op), historyArgs: r.args)
            if let found = a.relocated, let to = found["to"] as? String {
                relocated = found; history = a.history; (t, ref) = try f.route(to)
            }
            a.relocated = relocated
            a.history = history
            if a.ok {
                cue(view, r.op, a)
                return a
            }
            // A parent frame scrolled to show the element: try again at once.
            if a.revealed, reveals < 3 {
                reveals += 1
                continue
            }
            let wait = BrowserActionability.wait(attempt: attempt)
            attempt += 1
            let elapsed = Int((DispatchTime.now().uptimeNanoseconds - start) / 1_000_000)
            if elapsed + wait >= timeout {
                throw BrowserActionability.failure(op: op, ref: ref, tab: view.tabID, reason: a.reason, detail: a.detail, timeoutMs: timeout)
            }
            if wait > 0 { try await sleep(view, UInt64(wait) * 1_000_000) }
        }
    }

    /// After a script focus (fill/press): the element has keyboard focus in
    /// its document, and every parent frame's focused element is the iframe
    /// on the way, so native key events reach it and nothing else.
    private func keyboardIn(_ f: BrowserPageFrames, _ t: BrowserFrameTarget, ref: String, focused: Bool?) async throws -> Bool {
        guard focused == true else { return false }
        guard let doc = f.map.doc(of: t) else { return t.token == nil }
        guard let levels = f.map.levels(to: doc) else { throw BrowserFrameMap.staleError(ref: ref, .reloaded, main: false) }
        for L in levels {
            guard (try await f.agent(L.owner, "return __loomAgent.frameFocused(rel, slot)", ["rel": L.rel, "slot": L.slot])) as? Bool == true else {
                return false
            }
        }
        return true
    }

    // MARK: Action cues (B-04)

    /// An actionable target: outline it (a click keeps its ring) and name the
    /// action in the pane's top bar.
    private func cue(_ view: LoomBrowserView, _ op: String, _ a: BrowserPageFrames.Attempt) {
        guard let tabs = tabsRef else { return }
        if BrowserActionCue.outlines(op), let css = a.rect,
           let rect = BrowserActionCue.viewRect(css, zoom: view.pageZoom * view.magnification, bounds: view.bounds, flipped: view.isFlipped) {
            tabs.outline(view, rect: rect)
        }
        tabs.announceAction(view, op: op, target: a.name)
    }

    /// A ref that was not made actionable (scroll's scroller): its box from
    /// the main document, without scrolling. A cue never fails the command.
    private func cueRef(_ view: LoomBrowserView, _ f: BrowserPageFrames, _ t: BrowserFrameTarget, ref: String, op: String) async {
        var a = BrowserPageFrames.Attempt()
        if let raw = try? await f.refCall(t, ref: ref, "return __loomAgent.cueOf(ref)", ["ref": ref]) as? [String: Any] {
            a.name = raw["name"] as? String ?? ""
            // A remote frame's box is in its own viewport; only the name is used.
            if t.token == nil { a.rect = BrowserPageFrames.rect(raw["rect"]) }
        }
        cue(view, op, a)
    }

    /// `ask-user --point`: where the control is now, for the outline that stays
    /// while the user is asked. The same box as a cue's (`cueOf`, never
    /// scrolls); a ref that cannot be boxed says why and never fails the ask.
    /// nil: the page is not on screen, so there is nothing to look at.
    private func pointSample(_ view: LoomBrowserView, ref raw: String) async -> BrowserPointSample? {
        guard !view.parked, view.window != nil else { return nil }
        let f = BrowserPageFrames(view: view, timeout: { 2.5 })
        do {
            let (t, ref) = try f.route(raw)
            // A remote frame's box is in its own viewport and cannot be placed on the pane.
            guard t.token == nil else { return .missing("控件在另一个进程的 iframe 里，只能提示位置，不能描边") }
            guard let cue = try await f.refCall(t, ref: ref, "return __loomAgent.cueOf(ref)", ["ref": ref]) as? [String: Any],
                  let css = BrowserPageFrames.rect(cue["rect"]) else {
                return .missing("控件现在没有可见的框（可能被隐藏了）")
            }
            return .box(css)
        } catch {
            return .missing((error as? BrowserError)?.message ?? error.localizedDescription)
        }
    }

    /// `type` goes to whatever has focus.
    private func cueFocused(_ view: LoomBrowserView) async {
        var a = BrowserPageFrames.Attempt()
        if let raw = try? await agent(view, "return __loomAgent.cueFocused()", [:]) as? [String: Any] {
            a.name = raw["name"] as? String ?? ""
            a.rect = BrowserPageFrames.rect(raw["rect"])
        }
        cue(view, "type", a)
    }

    /// No single element: flash the pane's edge (screenshot, page scroll).
    private func cueEdge(_ view: LoomBrowserView, _ op: String) {
        guard let tabs = tabsRef else { return }
        tabs.outline(view, rect: BrowserActionCue.edge(view.bounds))
        tabs.announceAction(view, op: op, target: "")
    }

    /// CSS pixels in the viewport → the view's coordinates (zoom, flipped).
    private func viewPoint(_ view: WKWebView, _ css: CGPoint) -> NSPoint {
        let zoom = view.pageZoom * view.magnification
        var p = NSPoint(x: css.x * zoom, y: css.y * zoom)
        if !view.isFlipped { p.y = view.bounds.height - p.y }
        return p
    }

    private func click(_ view: LoomBrowserView, _ css: CGPoint, count: Int, right: Bool) throws {
        try check(view)
        let tabs = try requireTabs()
        let local = viewPoint(view, css)
        guard view.bounds.contains(local) else { throw BrowserError("not_visible", "坐标 \(Int(css.x)),\(Int(css.y)) 不在页面可见区域内") }
        tabs.flash(view, at: local)
        try mouse(view, .mouseMoved, css, count: 0)
        for n in 1...count {
            try mouse(view, right ? .rightMouseDown : .leftMouseDown, css, count: n)
            try mouse(view, right ? .rightMouseUp : .leftMouseUp, css, count: n)
        }
    }

    private func mouse(_ view: WKWebView, _ type: NSEvent.EventType, _ css: CGPoint, count: Int) throws {
        try check(view)
        guard let window = view.window else { return }
        let location = view.convert(viewPoint(view, css), to: nil)
        eventNumber += 1
        guard let event = NSEvent.mouseEvent(with: type, location: location, modifierFlags: [], timestamp: ProcessInfo.processInfo.systemUptime,
                                             windowNumber: window.windowNumber, context: nil, eventNumber: eventNumber,
                                             clickCount: count, pressure: [.leftMouseDown, .rightMouseDown, .leftMouseDragged].contains(type) ? 1 : 0) else { return }
        switch type {
        case .leftMouseDown: view.mouseDown(with: event)
        case .leftMouseDragged: view.mouseDragged(with: event)
        case .leftMouseUp: view.mouseUp(with: event)
        case .rightMouseDown: view.rightMouseDown(with: event)
        case .rightMouseUp: view.rightMouseUp(with: event)
        default: view.mouseMoved(with: event)
        }
    }

    /// Keyboard input goes to the first responder's focused element, so the
    /// tab becomes first responder for the duration and focus goes back after.
    private func withFocus(_ view: WKWebView, _ body: () throws -> Void) async throws {
        guard let window = view.window else { throw BrowserError("not_visible", "标签不在窗口里") }
        try check(view)
        let previous = window.firstResponder
        let had = (previous as? NSView)?.isDescendant(of: view) ?? false
        if !had { window.makeFirstResponder(view) }
        defer { if !had, let previous { window.makeFirstResponder(previous) } }
        try check(view)
        try body()
        // Let WebKit's web process take the events before focus moves back.
        try await sleep(view, 50_000_000)
        try check(view)
    }

    private func key(_ view: WKWebView, _ chord: KeyChord) throws {
        try check(view)
        var flags: NSEvent.ModifierFlags = []
        if chord.modifiers.contains(.shift) { flags.insert(.shift) }
        if chord.modifiers.contains(.control) { flags.insert(.control) }
        if chord.modifiers.contains(.option) { flags.insert(.option) }
        if chord.modifiers.contains(.command) { flags.insert(.command) }
        if chord.characters.unicodeScalars.first.map({ $0.value >= 0xF700 && $0.value <= 0xF8FF }) == true { flags.insert(.function) }
        for type in [NSEvent.EventType.keyDown, .keyUp] {
            guard let event = NSEvent.keyEvent(with: type, location: .zero, modifierFlags: flags, timestamp: ProcessInfo.processInfo.systemUptime,
                                               windowNumber: view.window?.windowNumber ?? 0, context: nil, characters: chord.characters,
                                               charactersIgnoringModifiers: chord.charactersIgnoringModifiers, isARepeat: false, keyCode: chord.keyCode) else { continue }
            // Cmd shortcuts (copy, paste, select all) go through performKeyEquivalent.
            try check(view)
            if type == .keyDown, flags.contains(.command), view.performKeyEquivalent(with: event) { continue }
            if type == .keyDown { view.keyDown(with: event) } else { view.keyUp(with: event) }
        }
    }

    /// Printable ASCII key by key; everything else (中文, emoji) as insertText runs.
    private func typeText(_ view: WKWebView, _ text: String) throws {
        try check(view)
        var run = ""
        for c in text {
            if let chord = KeyChord.typeable(c) {
                if !run.isEmpty {
                    try check(view)
                    view.insertText(run)
                    run = ""
                }
                try key(view, chord)
            } else {
                run.append(c)
            }
        }
        if !run.isEmpty {
            try check(view)
            view.insertText(run)
        }
    }

    private func wait(_ r: BrowserRequest, _ view: LoomBrowserView) async throws -> Any {
        try check(view)
        let timeout = min(600, max(0.1, (r.number("timeout") ?? 30_000) / 1000))
        if let ms = r.number("ms") {
            guard ms.isFinite, ms >= 0, ms <= 600_000 else { throw BrowserError.badArgs("wait 的毫秒数要在 0 到 600000 之间") }
            try await sleep(view, UInt64(ms * 1_000_000))
            return ["waited": ms]
        }
        if let text = r.string("text"), !text.isEmpty {
            let deadline = Date().addingTimeInterval(timeout)
            while true {
                if try await frames(view).hasText(text) { return ["found": text] }
                if Date() > deadline { throw BrowserError("timeout", "\(Int(timeout)) 秒内页面上没有出现「\(text.prefix(100))」") }
                try await sleep(view, 200_000_000)
            }
        }
        if let url = r.string("url") {
            let deadline = Date().addingTimeInterval(timeout)
            while true {
                try check(view)
                if BrowserRedact.url(view.url?.absoluteString ?? "") == url, !view.isLoading { return tabResult(view.tabID) }
                if Date() > deadline { throw BrowserError("timeout", "页面未跳转到 \(url)，当前 \(BrowserRedact.url(view.url?.absoluteString ?? ""))") }
                try await sleep(view, 100_000_000)
            }
        }
        if r.bool("load") {
            guard try await waitLoad(view, timeout: timeout) else { throw BrowserError("timeout", "\(Int(timeout)) 秒内页面没有加载完") }
            return tabResult(view.tabID)
        }
        throw BrowserError.badArgs("wait 需要 ms、text 或 load")
    }

    // MARK: Screenshot / PDF (api.md v1.24)

    /// Page or inner scroll container size, viewport, scrollport clip and scroll position in CSS pixels.
    private struct PageMetrics {
        var width: CGFloat
        var height: CGFloat
        var viewportWidth: CGFloat
        var viewportHeight: CGFloat
        var scrollX: CGFloat
        var scrollY: CGFloat
        var windowScrollX: CGFloat
        var windowScrollY: CGFloat
        var scroller: String
        var originX: CGFloat
        var originY: CGFloat
        var clientWidth: CGFloat
        var clientHeight: CGFloat
        var clipX: CGFloat
        var clipY: CGFloat
        var clipWidth: CGFloat
        var clipHeight: CGFloat
    }

    private struct Paper {
        var size: CGSize
        var name: String
    }

    /// Output pixels above this are refused before allocating the bitmap
    /// (40 M pixels is a 160 MB RGBA buffer).
    private static let maxPixels = 40_000_000
    private static let maxSlices = 400

    /// Document figures. The region is the visible viewport by default, the
    /// whole page (--full), one element (--ref/--selector, plus --padding) or
    /// --clip, all in page CSS pixels. Offscreen capture runs only for explicit
    /// `width`, `height`, or `hideSelectors` requests via an ephemeral offscreen
    /// WKWebView sharing the same WKWebsiteDataStore (torn down immediately on
    /// completion or cancellation), so live SPA/POST/modal/sessionStorage state
    /// is preserved on plain captures and the user's visible split-pane tab is
    /// never resized or mutated on explicit widescreen/hide captures. The region
    /// is captured in scrollport-sized slices with WKWebView.takeSnapshot(with:)
    /// and stitched, then PNG-encoded off the main actor.
    private func screenshot(_ view: LoomBrowserView, _ r: BrowserRequest) async throws -> Any {
        try check(view)
        let copy = r.bool("copy")
        // --copy is refused up front so a refusal never costs a capture.
        if copy { try clipboardAllowed(r, bytes: nil) }
        let full = r.bool("full")
        let annotate = r.bool("annotate")
        let ref = r.string("ref")
        let selector = r.string("selector")
        let hasClip = r.args["clip"] != nil
        let padding = r.number("padding")
        let tabs = try requireTabs()
        let sourceURL = view.url ?? tabs.catalog.tab(view.tabID).flatMap { BrowserURL.check($0.url) }
        let plan = try BrowserCapturePlan.resolve(
            full: full,
            annotate: annotate,
            ref: ref,
            selector: selector,
            hasClip: hasClip,
            widthRaw: r.args["width"],
            heightRaw: r.args["height"],
            hideSelectorsRaw: r.args["hideSelectors"],
            scrollSelectorRaw: r.args["scrollSelector"],
            sourceURL: sourceURL
        )
        let mutatingCapture = BrowserCapturePolicy.mutates(
            full: full,
            ref: ref,
            selector: selector,
            hasClip: hasClip,
            width: r.number("width"),
            height: r.number("height"),
            hideSelectors: plan.hideSelectors,
            scrollSelector: plan.scrollSelector,
            padding: padding
        )
        // A taken-over tab is the user's: a viewport-only read or explicit
        // offscreen capture is still allowed, while live scroll/style mutations
        // are rechecked immediately before they run.
        if mutatingCapture { try captureMutationAllowed(view) }

        var offscreenView: LoomBrowserView?
        defer {
            if let offscreenView, let tabs = tabsRef { tabs.releaseOffscreenCaptureView(offscreenView) }
        }
        let cancelSlot = OffscreenCaptureCancellation(tabs: tabs)

        struct CapturedBitmap {
            var rep: NSBitmapImageRep
            var pixelsWide: Int
            var pixelsHigh: Int
            var region: CGRect
            var cols: Int
            var rows: Int
            var dpr: CGFloat
            var matches: Int?
            var boxes: [[String: Any]]
            var idle: [String: Any]?
        }

        let captured: CapturedBitmap = try await withTaskCancellationHandler {
            var idle: [String: Any]?
            let targetView: LoomBrowserView
            if let offscreenSize = plan.size, let sourceURL {
                let prepared = try await prepareOffscreenCapture(
                    sourceTab: view.tabID,
                    sourceURL: sourceURL,
                    size: offscreenSize,
                    plan: plan,
                    selector: selector,
                    waitIdleRequested: r.bool("waitIdle"),
                    onAllocated: {
                        offscreenView = $0
                        cancelSlot.register($0)
                    }
                )
                targetView = prepared.view
                idle = prepared.idle
            } else {
                if r.bool("waitIdle") { idle = try await waitIdle(view) }
                targetView = view
            }

            let screenScale = targetView.window?.backingScaleFactor ?? view.window?.backingScaleFactor ?? 2
            let dpr = try pixelRatio(r.number("dpr"), screenScale: screenScale)
            let zoom = targetView.pageZoom * targetView.magnification
            guard zoom > 0 else { throw BrowserError("screenshot_failed", "页面缩放无效") }

            if offscreenView == nil && (mutatingCapture || plan.scrollSelector != nil || full) {
                try captureMutationAllowed(view)
            }
            var page = try await pageMetrics(targetView, scrollSelector: plan.scrollSelector, autoScroller: full)
            let originalWindow = CGPoint(x: page.windowScrollX, y: page.windowScrollY)
            var originalScroller: CGPoint? = page.scroller == "element" ? CGPoint(x: page.scrollX, y: page.scrollY) : nil
            var mayHaveScrolledWindow = page.scroller == "element"
            var hidFixed = false
            var scrolledDuringCapture = false
            var region = CGRect.zero
            var matches: Int?
            var pixelsWide = 0
            var pixelsHigh = 0
            var cols = 0
            var rows = 0
            var rep: NSBitmapImageRep?
            var context: NSGraphicsContext?
            var boxes: [[String: Any]] = []
            var seen = Set<String>()
            var failure: Error?

            do {
                if mutatingCapture { try captureMutationAllowed(view) }
                let preCaptureScroll = originalScroller ?? originalWindow
                if (ref?.isEmpty == false) || (selector?.isEmpty == false) {
                    mayHaveScrolledWindow = true
                }
                (region, matches) = try await captureRegion(r, targetView, page: &page, scrollSelector: plan.scrollSelector)
                if page.scroller == "element" {
                    if originalScroller == nil {
                        originalScroller = CGPoint(x: page.scrollX, y: page.scrollY)
                    }
                    mayHaveScrolledWindow = true
                }
                if mutatingCapture { try captureMutationAllowed(view) }

                if let padding, padding > 0 {
                    region = region.insetBy(dx: -CGFloat(padding), dy: -CGFloat(padding))
                }
                // One slice is what the active scrollport shows inside the view, in CSS pixels.
                let clipRect = CGRect(x: page.clipX, y: page.clipY, width: page.clipWidth, height: page.clipHeight)
                    .intersection(CGRect(x: 0, y: 0, width: targetView.bounds.width / zoom, height: targetView.bounds.height / zoom))
                guard !clipRect.isNull, clipRect.width >= 1, clipRect.height >= 1 else {
                    throw BrowserError("not_visible", "截图滚动区域不在可见范围内")
                }
                let leadX = max(0, clipRect.minX - page.originX)
                let leadY = max(0, clipRect.minY - page.originY)
                // Whole CSS pixels, clamped to the reachable scrollport content bounds.
                let boundsRect: CGRect
                if page.scroller == "element" {
                    let minX = leadX.rounded(.up)
                    let minY = leadY.rounded(.up)
                    let maxX = min(page.width, max(0, page.width - page.clientWidth) + leadX + clipRect.width).rounded(.down)
                    let maxY = min(page.height, max(0, page.height - page.clientHeight) + leadY + clipRect.height).rounded(.down)
                    boundsRect = CGRect(x: minX, y: minY, width: max(0, maxX - minX), height: max(0, maxY - minY))
                } else {
                    boundsRect = CGRect(x: 0, y: 0, width: page.width.rounded(.down), height: page.height.rounded(.down))
                }
                region = region.integral.intersection(boundsRect)
                guard !region.isNull, region.width >= 1, region.height >= 1 else {
                    throw BrowserError("not_visible", "截图区域为空（元素或 clip 在页面范围外）")
                }
                if mutatingCapture, !CGRect(x: page.scrollX + leadX, y: page.scrollY + leadY, width: clipRect.width, height: clipRect.height).contains(region) {
                    try captureMutationAllowed(view)
                }
                pixelsWide = Int((region.width * dpr).rounded())
                pixelsHigh = Int((region.height * dpr).rounded())
                guard pixelsWide * pixelsHigh <= Self.maxPixels else {
                    throw BrowserError("too_large", "截图 \(pixelsWide)×\(pixelsHigh) 像素太大；用 --dpr 1，或用 --clip 分段截")
                }
                let sliceW = max(1, clipRect.width.rounded(.down))
                let sliceH = max(1, clipRect.height.rounded(.down))
                cols = Int(ceil(region.width / sliceW))
                rows = Int(ceil(region.height / sliceH))
                guard cols * rows <= Self.maxSlices else {
                    throw BrowserError("too_large", "需要分 \(cols * rows) 段拼接，页面太长；用 --clip 分段截")
                }
                guard let allocatedRep = NSBitmapImageRep(bitmapDataPlanes: nil, pixelsWide: pixelsWide, pixelsHigh: pixelsHigh, bitsPerSample: 8,
                                                          samplesPerPixel: 4, hasAlpha: true, isPlanar: false, colorSpaceName: .deviceRGB,
                                                          bytesPerRow: 0, bitsPerPixel: 0),
                      let allocatedContext = NSGraphicsContext(bitmapImageRep: allocatedRep) else {
                    throw BrowserError("screenshot_failed", "截图内存分配失败")
                }
                // One bitmap point is one output pixel.
                allocatedRep.size = NSSize(width: pixelsWide, height: pixelsHigh)
                rep = allocatedRep
                context = allocatedContext

                let clipViewRect = CGRect(x: clipRect.minX * zoom, y: clipRect.minY * zoom,
                                          width: clipRect.width * zoom, height: clipRect.height * zoom)
                    .intersection(targetView.bounds)
                let contentOrigin = CGPoint(x: page.originX, y: page.originY)
                var currentScroll = CGPoint(x: page.scrollX, y: page.scrollY)
                var pendingPaintScroll = currentScroll != preCaptureScroll
                for row in 0..<rows {
                    try check(view)
                    if targetView.offscreenTerminated {
                        throw BrowserError("load_failed", targetView.lastError ?? "离屏截图的网页渲染进程意外退出")
                    }
                    if mutatingCapture { try captureMutationAllowed(view) }
                    if row == 1 {
                        // Fixed headers and sticky bars belong in the first row only.
                        if offscreenView == nil { try captureMutationAllowed(view) }
                        hidFixed = true
                        _ = try await agent(targetView, "return __loomAgent.hideFixed()", [:])
                    }
                    for col in 0..<cols {
                        try check(view)
                        if targetView.offscreenTerminated {
                            throw BrowserError("load_failed", targetView.lastError ?? "离屏截图的网页渲染进程意外退出")
                        }
                        if mutatingCapture { try captureMutationAllowed(view) }
                        let slice = CGRect(x: region.minX + CGFloat(col) * sliceW, y: region.minY + CGFloat(row) * sliceH,
                                           width: min(sliceW, region.maxX - (region.minX + CGFloat(col) * sliceW)),
                                           height: min(sliceH, region.maxY - (region.minY + CGFloat(row) * sliceH)))
                        let targetScrollX = max(0, slice.minX - leadX)
                        let targetScrollY = max(0, slice.minY - leadY)
                        let scroll: CGPoint
                        if (mutatingCapture && offscreenView == nil) || pendingPaintScroll || targetScrollX != currentScroll.x || targetScrollY != currentScroll.y {
                            if offscreenView == nil {
                                try captureMutationAllowed(view)
                                scrolledDuringCapture = true
                            }
                            scroll = try await scrollTo(targetView, x: targetScrollX, y: targetScrollY)
                            currentScroll = scroll
                            pendingPaintScroll = false
                        } else {
                            // Viewport-only read: do not mutate scroll just to take it.
                            scroll = currentScroll
                        }
                        // Where the slice is inside the view once scrolled (clamped at the end).
                        let inView = CGRect(x: (page.originX + slice.minX - scroll.x) * zoom,
                                            y: (page.originY + slice.minY - scroll.y) * zoom,
                                            width: slice.width * zoom, height: slice.height * zoom)
                        let clipped = inView.intersection(clipViewRect)
                        guard !clipped.isNull, clipped.width >= 1, clipped.height >= 1 else {
                            throw BrowserError("not_visible", "截取区域不在页面可见范围内")
                        }
                        let image = try await snapshot(targetView, rect: clipped, pixelsWide: (clipped.width / zoom) * dpr, screenScale: screenScale)
                        let x = ((slice.minX + (clipped.minX - inView.minX) / zoom - region.minX) * dpr).rounded()
                        let y = ((slice.minY + (clipped.minY - inView.minY) / zoom - region.minY) * dpr).rounded()
                        let w = min(CGFloat(pixelsWide) - x, ((clipped.width / zoom) * dpr).rounded())
                        let h = min(CGFloat(pixelsHigh) - y, ((clipped.height / zoom) * dpr).rounded())
                        if w > 0, h > 0 {
                            NSGraphicsContext.saveGraphicsState()
                            NSGraphicsContext.current = allocatedContext
                            // Bitmap contexts are bottom-left; page rows go top-down.
                            image.draw(in: NSRect(x: x, y: CGFloat(pixelsHigh) - y - h, width: w, height: h))
                            NSGraphicsContext.restoreGraphicsState()
                        }
                        if annotate {
                            try check(view)
                            for b in try await visibleBoxes(targetView, scroll: scroll, clipRect: clipRect, origin: contentOrigin) {
                                guard let ref = b["ref"] as? String, seen.insert(ref).inserted else { continue }
                                boxes.append(b)
                            }
                        }
                    }
                }
            } catch {
                failure = error
            }
            // Cleanup is deliberately narrower than a command gate: only restore
            // styles and scroll positions this capture touched. It never enables
            // navigation/input after a revoke and must run even if the permission
            // gate is now failing.
            if offscreenView == nil {
                if hidFixed { await restoreFixed(view) }
                let canRestore = tabs.catalog.tab(view.tabID)?.takeover != true
                if canRestore, let originalScroller, scrolledDuringCapture {
                    await restoreScroll(view, to: originalScroller)
                }
                await resetCaptureScroller(view)
                if canRestore, (mayHaveScrolledWindow || (originalScroller == nil && scrolledDuringCapture)) {
                    await restoreScroll(view, to: originalWindow)
                }
            }
            if let failure { throw failure }
            try check(view)
            guard let rep, let context else {
                throw BrowserError("screenshot_failed", "截图内存分配失败")
            }
            if !boxes.isEmpty {
                NSGraphicsContext.saveGraphicsState()
                NSGraphicsContext.current = context
                drawBoxes(boxes, origin: region.origin, dpr: dpr, height: pixelsHigh)
                NSGraphicsContext.restoreGraphicsState()
            }
            context.flushGraphics()
            return CapturedBitmap(
                rep: rep,
                pixelsWide: pixelsWide,
                pixelsHigh: pixelsHigh,
                region: region,
                cols: cols,
                rows: rows,
                dpr: dpr,
                matches: matches,
                boxes: boxes,
                idle: idle
            )
        } onCancel: {
            cancelSlot.cancel()
        }

        // The bitmap is finished: PNG deflate and base64 (seconds at --full) run off the
        // main actor so the window keeps drawing and taking input. The tab may be closed,
        // taken over or the grant revoked meanwhile; the gate is checked again before
        // anything is copied or replied.
        let bitmap = UncheckedSendable(captured.rep)
        let encoded = try await Task.detached(priority: .userInitiated) {
            guard let png = bitmap.value.representation(using: .png, properties: [:]) else {
                throw BrowserError("screenshot_failed", "截图编码失败")
            }
            return try BrowserScreenshotEncoding.encode(png: png)
        }.value
        try check(view)
        var result = BrowserScreenshotEncoding.reply(
            encoded, width: captured.pixelsWide, height: captured.pixelsHigh, dpr: Double(captured.dpr),
            rect: [captured.region.minX, captured.region.minY, captured.region.width, captured.region.height].map { Double($0) },
            slices: captured.cols * captured.rows)
        if let matches = captured.matches { result["matches"] = matches }
        if annotate { result["refs"] = captured.boxes.compactMap { $0["ref"] as? String } }
        if let idle = captured.idle { result.merge(idle) { _, new in new } }
        if let offscreenSize = plan.size, offscreenView != nil {
            result["offscreen"] = true
            result["viewport"] = [Int(offscreenSize.width.rounded()), Int(offscreenSize.height.rounded())]
        }
        if copy {
            try check(view)
            // The switch may have gone off while capturing.
            try clipboardAllowed(r, bytes: encoded.png.count)
            let board = NSPasteboard.general
            board.clearContents()
            board.setData(encoded.png, forType: .png)
            result["copied"] = true
        }
        return result
    }

    /// A scroll/style mutation is allowed only while the tab is not the user's.
    /// Re-evaluated immediately before each mutation because takeover can happen
    /// while a WebKit await is in flight.
    private func captureMutationAllowed(_ view: LoomBrowserView) throws {
        let tabs = try requireTabs()
        if !BrowserCapturePolicy.allowsMutation(takeover: tabs.catalog.tab(view.tabID)?.takeover == true) {
            throw BrowserError.takenOver
        }
    }

    /// Restore the pre-capture scroll only while the user has not taken over.
    private func restoreScroll(_ view: LoomBrowserView, to point: CGPoint) async {
        guard let tabs = tabsRef, tabs.catalog.tab(view.tabID)?.takeover != true else { return }
        _ = try? await scrollTo(view, x: point.x, y: point.y, checkGate: false, timeout: 1.5)
    }

    /// Restore only styles hidden by this capture. Deliberately no command gate:
    /// this cleanup must run after a revoke/timeout, but it cannot navigate,
    /// click, type or read page data.
    private func restoreFixed(_ view: LoomBrowserView) async {
        _ = try? await view.callAsyncJavaScript(
            "if (globalThis.__loomAgent) return __loomAgent.restoreFixed(); return true",
            arguments: [:], in: nil, contentWorld: BrowserTabsController.agentWorld, timeout: 1.5)
    }

    private func resetCaptureScroller(_ view: LoomBrowserView) async {
        _ = try? await view.callAsyncJavaScript(
            "if (globalThis.__loomAgent && typeof __loomAgent.resetCaptureScroller === 'function') return __loomAgent.resetCaptureScroller(); return true",
            arguments: [:], in: nil, contentWorld: BrowserTabsController.agentWorld, timeout: 1.5)
    }

    /// Allocates and prepares an ephemeral offscreen capture view for `sourceURL`
    /// without touching the user's visible tab. Pre-checks loopback egress,
    /// loads the page, detects HTTP errors / renderer crashes / SSO login
    /// redirects, waits for SPA hydration, applies `hideSelectors`, and runs a
    /// bounded settle pass so polling dashboards settle promptly.
    private func prepareOffscreenCapture(
        sourceTab: String,
        sourceURL: URL,
        size: CGSize,
        plan: BrowserCapturePlan,
        selector: String?,
        waitIdleRequested: Bool,
        onAllocated: (LoomBrowserView) -> Void
    ) async throws -> (view: LoomBrowserView, idle: [String: Any]?) {
        try check()
        let tabs = try requireTabs()
        if let refusal = tabs.loopbackRefusalMessage(for: sourceURL) {
            throw BrowserError("blocked_egress", refusal)
        }
        let captureView = try tabs.makeOffscreenCaptureView(size: size, sourceTab: sourceTab)
        onAllocated(captureView)
        let idle = try await waitOffscreenReady(
            captureView: captureView,
            sourceURL: sourceURL,
            plan: plan,
            selector: selector,
            waitIdleRequested: waitIdleRequested
        )
        return (captureView, idle)
    }

    private func waitOffscreenReady(
        captureView: LoomBrowserView,
        sourceURL: URL,
        plan: BrowserCapturePlan,
        selector: String?,
        waitIdleRequested: Bool
    ) async throws -> [String: Any]? {
        var terminatedNow = false
        captureView.offscreenTerminated = false
        captureView.offscreenBlockedEgress = nil
        captureView.lastError = nil
        captureView.mainFrameStatus = nil
        captureView.onOffscreenTerminate = { terminatedNow = true }
        defer { captureView.onOffscreenTerminate = nil }

        func checkOffscreenHealth() throws {
            try check(captureView)
            if terminatedNow || captureView.offscreenTerminated {
                throw BrowserError("load_failed", captureView.lastError ?? "离屏截图的网页渲染进程意外退出")
            }
            if let blocked = captureView.offscreenBlockedEgress {
                throw BrowserError("blocked_egress", blocked)
            }
            if let message = captureView.lastError {
                throw BrowserError("load_failed", message)
            }
            if let status = captureView.mainFrameStatus, status >= 400 {
                throw BrowserError("load_failed", "离屏截图页面返回 HTTP \(status)")
            }
        }

        func checkLoginRedirect() throws {
            if let finalURL = captureView.url,
               BrowserCapturePlan.looksLikeLoginRedirect(source: sourceURL, final: finalURL) {
                throw BrowserError("login_redirect", "离屏截图被重定向到登录页（\(BrowserRedact.url(finalURL.absoluteString))），已保持当前可见标签不变")
            }
        }

        let commitsBefore = captureView.commits
        captureView.load(URLRequest(url: sourceURL))
        let loadSec = callTimeout(cap: 20)
        let loadDeadline = Date().addingTimeInterval(loadSec)
        try await sleep(captureView, 50_000_000)
        while Date() < loadDeadline {
            try checkOffscreenHealth()
            if !captureView.isLoading && captureView.commits > commitsBefore {
                break
            }
            try await sleep(captureView, 50_000_000)
        }
        try await sleep(captureView, 20_000_000)
        try checkOffscreenHealth()
        if captureView.commits == commitsBefore {
            if captureView.isLoading {
                throw BrowserError("timeout", "离屏截图页面在 \(Int(loadSec.rounded())) 秒内没有加载完")
            }
            throw BrowserError("load_failed", "离屏截图页面未能加载任何内容")
        }
        try checkLoginRedirect()

        // Inject hideSelectors right after initial load so CSS rules validate
        // immediately and sidebars collapse before/during SPA chart hydration.
        var earlyHiddenMatches = 0
        var commitsAtHide = captureView.commits
        if !plan.hideSelectors.isEmpty {
            try checkOffscreenHealth()
            commitsAtHide = captureView.commits
            let count = try await agent(captureView, "return __loomAgent.hideSelectors(selectors)", ["selectors": plan.hideSelectors])
            earlyHiddenMatches = (count as? NSNumber)?.intValue ?? 0
        }

        // Wait for SPA hydration of the target selector / scrollSelector (bounded 8 s).
        let hydrateSelector = (selector?.isEmpty == false ? selector : nil) ?? plan.scrollSelector
        let hydrateDeadline = Date().addingTimeInterval(hydrateSelector != nil ? 8 : 3)
        while Date() < hydrateDeadline {
            try checkOffscreenHealth()
            try checkLoginRedirect()
            let state = (try? await agent(captureView, "return __loomAgent.settleState(selector, false)",
                                          ["selector": hydrateSelector ?? NSNull()])) as? [String: Any]
            if (state?["targetReady"] as? Bool) == true {
                break
            }
            try await sleep(captureView, 100_000_000)
        }
        try checkOffscreenHealth()
        try checkLoginRedirect()

        if !plan.hideSelectors.isEmpty {
            let navigated = captureView.commits != commitsAtHide
            let targetCommits = captureView.commits
            let lateCount = try await agent(captureView, "return __loomAgent.hideSelectors(selectors)", ["selectors": plan.hideSelectors])
            commitsAtHide = targetCommits
            let lateMatches = (lateCount as? NSNumber)?.intValue ?? 0
            if navigated || lateMatches != earlyHiddenMatches {
                try await sleep(captureView, 150_000_000)
            } else if lateMatches > 0 {
                try await sleep(captureView, 100_000_000)
            }
        }

        var idle: [String: Any]?
        if waitIdleRequested {
            idle = try await waitIdle(captureView, healthCheck: {
                try checkOffscreenHealth()
                try checkLoginRedirect()
            })
        } else {
            _ = try? await captureView.callAsyncJavaScript(
                "if (document.fonts) await Promise.race([document.fonts.ready, new Promise(r => setTimeout(r, ms))]); return true",
                arguments: ["ms": 1500], in: nil, contentWorld: BrowserTabsController.agentWorld,
                timeout: min(2.5, callTimeout(cap: 15)))
        }

        // Short bounded layout & canvas stability pass (max 2.5 s) so ECharts /
        // async charts paint cleanly without hanging on 2 s metric polling.
        let settleDeadline = Date().addingTimeInterval(2.5)
        var lastSnapshot: (Int, Int, Int, Int)?
        while Date() < settleDeadline {
            try checkOffscreenHealth()
            try checkLoginRedirect()
            if !plan.hideSelectors.isEmpty && captureView.commits != commitsAtHide {
                let targetCommits = captureView.commits
                if (try? await agent(captureView, "return __loomAgent.hideSelectors(selectors)", ["selectors": plan.hideSelectors])) != nil {
                    commitsAtHide = targetCommits
                    lastSnapshot = nil
                }
            }
            let state = (try? await agent(captureView, "return __loomAgent.settleState(selector)",
                                          ["selector": hydrateSelector ?? NSNull()])) as? [String: Any]
            let targetReady = (state?["targetReady"] as? Bool) ?? (hydrateSelector == nil)
            let sw = (state?["scrollWidth"] as? NSNumber)?.intValue ?? 0
            let sh = (state?["scrollHeight"] as? NSNumber)?.intValue ?? 0
            let canvasCount = (state?["canvasCount"] as? NSNumber)?.intValue ?? 0
            let nonEmptyCanvas = (state?["nonEmptyCanvasCount"] as? NSNumber)?.intValue ?? 0
            let current = (sw, sh, canvasCount, nonEmptyCanvas)
            let canvasesReady = canvasCount == 0 || nonEmptyCanvas >= canvasCount
            if targetReady && canvasesReady, let prev = lastSnapshot, prev == current {
                break
            }
            lastSnapshot = current
            try await sleep(captureView, 150_000_000)
        }
        try checkOffscreenHealth()
        try checkLoginRedirect()
        if !plan.hideSelectors.isEmpty && captureView.commits != commitsAtHide {
            _ = try await agent(captureView, "return __loomAgent.hideSelectors(selectors)", ["selectors": plan.hideSelectors])
            try await sleep(captureView, 150_000_000)
        }
        return idle
    }

    /// The region in page or inner-scroll-container CSS pixels, and how many elements a selector matched.
    private func captureRegion(_ r: BrowserRequest, _ view: LoomBrowserView, page: inout PageMetrics,
                               scrollSelector: String?) async throws -> (CGRect, Int?) {
        try check(view)
        if r.bool("full") {
            return (CGRect(x: 0, y: 0, width: page.width, height: page.height), nil)
        }
        if let ref = r.string("ref"), !ref.isEmpty {
            let b = try await frames(view).elementBox(ref: ref)
            if let sx = (b?["scrollX"] as? NSNumber)?.doubleValue, sx.isFinite, sx >= 0 { page.scrollX = CGFloat(sx) }
            if let sy = (b?["scrollY"] as? NSNumber)?.doubleValue, sy.isFinite, sy >= 0 { page.scrollY = CGFloat(sy) }
            return (try boxRect(b, what: ref), nil)
        }
        if let selector = r.string("selector"), !selector.isEmpty {
            let b = try await agent(view, "return __loomAgent.selectorBox(selector, scrollSelector)",
                                    ["selector": selector, "scrollSelector": scrollSelector ?? NSNull()]) as? [String: Any]
            if (b?["scroller"] as? String) == "element" {
                page.scroller = "element"
                if let cx = (b?["clipX"] as? NSNumber)?.doubleValue, cx.isFinite, cx >= 0 { page.clipX = CGFloat(cx) }
                if let cy = (b?["clipY"] as? NSNumber)?.doubleValue, cy.isFinite, cy >= 0 { page.clipY = CGFloat(cy) }
                if let cw = (b?["clipWidth"] as? NSNumber)?.doubleValue, cw.isFinite, cw > 0 { page.clipWidth = CGFloat(cw) }
                if let ch = (b?["clipHeight"] as? NSNumber)?.doubleValue, ch.isFinite, ch > 0 { page.clipHeight = CGFloat(ch) }
                if let ox = (b?["originX"] as? NSNumber)?.doubleValue, ox.isFinite { page.originX = CGFloat(ox) } else { page.originX = page.clipX }
                if let oy = (b?["originY"] as? NSNumber)?.doubleValue, oy.isFinite { page.originY = CGFloat(oy) } else { page.originY = page.clipY }
                if let clw = (b?["clientWidth"] as? NSNumber)?.doubleValue, clw.isFinite, clw > 0 { page.clientWidth = CGFloat(clw) } else { page.clientWidth = page.clipWidth }
                if let clh = (b?["clientHeight"] as? NSNumber)?.doubleValue, clh.isFinite, clh > 0 { page.clientHeight = CGFloat(clh) } else { page.clientHeight = page.clipHeight }
                if let w = (b?["contentWidth"] as? NSNumber)?.doubleValue, w.isFinite, w > 0 { page.width = CGFloat(w) }
                if let h = (b?["contentHeight"] as? NSNumber)?.doubleValue, h.isFinite, h > 0 { page.height = CGFloat(h) }
                if let sx = (b?["scrollX"] as? NSNumber)?.doubleValue, sx.isFinite, sx >= 0 { page.scrollX = CGFloat(sx) }
                if let sy = (b?["scrollY"] as? NSNumber)?.doubleValue, sy.isFinite, sy >= 0 { page.scrollY = CGFloat(sy) }
            } else {
                if let sx = (b?["scrollX"] as? NSNumber)?.doubleValue, sx.isFinite, sx >= 0 { page.scrollX = CGFloat(sx) }
                if let sy = (b?["scrollY"] as? NSNumber)?.doubleValue, sy.isFinite, sy >= 0 { page.scrollY = CGFloat(sy) }
            }
            return (try boxRect(b, what: selector), (b?["matches"] as? NSNumber)?.intValue)
        }
        if let raw = r.args["clip"] {
            let nums = (raw as? [Any])?.compactMap { ($0 as? NSNumber)?.doubleValue } ?? []
            guard nums.count == 4, nums.allSatisfy(\.isFinite), nums[0] >= 0, nums[1] >= 0, nums[2] > 0, nums[3] > 0 else {
                throw BrowserError.badArgs("clip 应为 x,y,w,h：x,y 不能为负，w,h 必须大于 0")
            }
            return (CGRect(x: nums[0], y: nums[1], width: nums[2], height: nums[3]), nil)
        }
        return (CGRect(x: page.scrollX + max(0, page.clipX - page.originX),
                       y: page.scrollY + max(0, page.clipY - page.originY),
                       width: page.clipWidth, height: page.clipHeight), nil)
    }

    private func boxRect(_ b: [String: Any]?, what: String) throws -> CGRect {
        guard let b, let x = (b["x"] as? NSNumber)?.doubleValue, let y = (b["y"] as? NSNumber)?.doubleValue,
              let w = (b["width"] as? NSNumber)?.doubleValue, let h = (b["height"] as? NSNumber)?.doubleValue,
              [x, y, w, h].allSatisfy(\.isFinite), w > 0, h > 0 else {
            throw BrowserError("not_found", "找不到 \(what) 的可截取区域")
        }
        return CGRect(x: x, y: y, width: w, height: h)
    }

    private func pageMetrics(_ view: LoomBrowserView, scrollSelector: String? = nil, autoScroller: Bool = false) async throws -> PageMetrics {
        try check(view)
        let s = try await agent(view, "return __loomAgent.pageSize(scrollSelector, autoScroller)",
                                ["scrollSelector": scrollSelector ?? NSNull(), "autoScroller": autoScroller]) as? [String: Any]
        func n(_ key: String) throws -> CGFloat {
            guard let v = (s?[key] as? NSNumber)?.doubleValue, v.isFinite, v >= 0 else {
                throw BrowserError("js_error", "读不到页面尺寸（\(key)）")
            }
            return CGFloat(v)
        }
        func opt(_ key: String, fallback: CGFloat) -> CGFloat {
            guard let v = (s?[key] as? NSNumber)?.doubleValue, v.isFinite, v >= 0 else { return fallback }
            return CGFloat(v)
        }
        func optSigned(_ key: String, fallback: CGFloat) -> CGFloat {
            guard let v = (s?[key] as? NSNumber)?.doubleValue, v.isFinite else { return fallback }
            return CGFloat(v)
        }
        let vw = max(1, try n("viewportWidth"))
        let vh = max(1, try n("viewportHeight"))
        let sx = try n("scrollX")
        let sy = try n("scrollY")
        let scroller = (s?["scroller"] as? String) ?? "window"
        let clipX = opt("clipX", fallback: 0)
        let clipY = opt("clipY", fallback: 0)
        let clipWidth = max(1, opt("clipWidth", fallback: vw))
        let clipHeight = max(1, opt("clipHeight", fallback: vh))
        return PageMetrics(
            width: max(1, try n("width")),
            height: max(1, try n("height")),
            viewportWidth: vw,
            viewportHeight: vh,
            scrollX: sx,
            scrollY: sy,
            windowScrollX: opt("windowScrollX", fallback: sx),
            windowScrollY: opt("windowScrollY", fallback: sy),
            scroller: scroller,
            originX: optSigned("originX", fallback: clipX),
            originY: optSigned("originY", fallback: clipY),
            clientWidth: max(1, opt("clientWidth", fallback: clipWidth)),
            clientHeight: max(1, opt("clientHeight", fallback: clipHeight)),
            clipX: clipX,
            clipY: clipY,
            clipWidth: clipWidth,
            clipHeight: clipHeight
        )
    }

    private func pixelRatio(_ value: Double?, screenScale: CGFloat) throws -> CGFloat {
        guard let value else { return screenScale > 0 ? screenScale : 2 }
        guard value == 1 || value == 2 else { throw BrowserError.badArgs("dpr 只能是 1 或 2") }
        return CGFloat(value)
    }

    /// Scrolls the active capture target (inner scroll container or window)
    /// without smooth-scroll animation, waits two frames so WebKit has painted
    /// the new position, and reports where it actually landed (clamped at end).
    private func scrollTo(_ view: LoomBrowserView, x: CGFloat, y: CGFloat, checkGate: Bool = true, timeout: TimeInterval? = nil) async throws -> CGPoint {
        if checkGate { try check(view) }
        let js = """
        if (globalThis.__loomAgent && typeof __loomAgent.scrollCaptureTarget === 'function') {
          return await __loomAgent.scrollCaptureTarget(x, y);
        }
        window.scrollTo({left: x, top: y, behavior: 'instant'});
        await new Promise(r => {
          let done = false;
          const finish = () => { if (!done) { done = true; r(); } };
          setTimeout(finish, 50);
          requestAnimationFrame(() => requestAnimationFrame(finish));
        });
        return {x: window.scrollX, y: window.scrollY};
        """
        let out: [String: Any]?
        do {
            out = try await view.callAsyncJavaScript(js, arguments: ["x": Double(x), "y": Double(y)], in: nil,
                                                     contentWorld: BrowserTabsController.agentWorld,
                                                     timeout: timeout ?? callTimeout(cap: 15)) as? [String: Any]
        } catch let error as BrowserError {
            throw error
        } catch is CancellationError {
            throw BrowserError.cancelled
        } catch {
            throw BrowserError("js_error", "滚动页面失败：\(Self.jsMessage(error))")
        }
        if checkGate { try check(view) }
        guard let sx = (out?["x"] as? NSNumber)?.doubleValue, let sy = (out?["y"] as? NSNumber)?.doubleValue else {
            throw BrowserError("js_error", "滚动后读不到页面位置")
        }
        return CGPoint(x: sx, y: sy)
    }

    /// One slice: `rect` in view points, rendered `pixelsWide` pixels wide.
    /// snapshotWidth is in points and the image is backed at the screen scale,
    /// so points = pixels / screenScale; WebKit renders at that size rather
    /// than scaling a screen bitmap.
    private func snapshot(_ view: LoomBrowserView, rect: CGRect, pixelsWide: CGFloat, screenScale: CGFloat) async throws -> NSImage {
        try check(view)
        let clipped = rect.intersection(view.bounds)
        guard !clipped.isNull, clipped.width >= 1, clipped.height >= 1 else {
            throw BrowserError("not_visible", "截取区域不在页面可见范围内")
        }
        let config = WKSnapshotConfiguration()
        config.rect = clipped
        // While occluded or with the display asleep (allowWhenLocked), WindowServer
        // emits no presentation commits; false snapshots the live WebContent buffer
        // directly instead of stalling until CaptureTimeout.
        config.afterScreenUpdates = view.window?.occlusionState.contains(.visible) == true
        config.snapshotWidth = NSNumber(value: Double(max(1, pixelsWide * clipped.width / rect.width / max(1, screenScale))))
        do { return try await view.takeSnapshot(configuration: config, timeout: callTimeout(cap: 15)) } catch let error as BrowserError {
            throw error
        } catch {
            if error is CancellationError { throw BrowserError.cancelled }
            throw BrowserError("screenshot_failed", "截图失败：\(error.localizedDescription)")
        }
    }

    /// --wait-idle: the load, `document.fonts.ready`, then the network quiet
    /// for 500 ms — no unfinished fetch/XHR (netidle.js, page world), no
    /// image still loading, no new resource timing entry. Gives up after 15 s
    /// and says what was still pending; the screenshot is taken either way.
    private func waitIdle(
        _ view: LoomBrowserView,
        healthCheck: (@MainActor () throws -> Void)? = nil
    ) async throws -> [String: Any] {
        func checkHealth() throws {
            try check(view)
            try healthCheck?()
        }
        try checkHealth()
        let idleBudget = callTimeout(cap: 15)
        let deadline = Date().addingTimeInterval(idleBudget)
        _ = try await waitLoad(view, timeout: min(idleBudget, max(10.0, idleBudget * 0.67)), healthCheck: healthCheck)
        try checkHealth()
        _ = try? await view.callAsyncJavaScript(
            "if (document.fonts) await Promise.race([document.fonts.ready, new Promise(r => setTimeout(r, ms))]); return true",
            arguments: ["ms": 5000], in: nil, contentWorld: BrowserTabsController.agentWorld,
            timeout: min(6.0, callTimeout(cap: 15)))
        try checkHealth()
        var quietSince: Date?
        var lastResources = -1
        var pending = ""
        while Date() < deadline {
            try checkHealth()
            let net = ((try? await view.callAsyncJavaScript(
                "const f = globalThis[Symbol.for('loom.netPending')]; return typeof f === 'function' ? f() : 0",
                arguments: [:], in: nil, contentWorld: .page,
                timeout: min(5.0, callTimeout(cap: 15)))) as? NSNumber)?.intValue ?? 0
            try checkHealth()
            let state: [String: Any]?
            do {
                state = try await agent(view, "return __loomAgent.idleState()", [:]) as? [String: Any]
            } catch let error as BrowserError where ["cancelled", "control_revoked", "takeover"].contains(error.code) {
                throw error
            } catch {
                try checkHealth()
                state = nil
            }
            try checkHealth()
            let ready = (state?["ready"] as? Bool) ?? false
            let fonts = (state?["fonts"] as? String) ?? "loading"
            let images = (state?["images"] as? NSNumber)?.intValue ?? 0
            let resources = (state?["resources"] as? NSNumber)?.intValue ?? 0
            var busy: [String] = []
            if view.isLoading || !ready { busy.append("页面未加载完") }
            if fonts != "loaded" { busy.append("字体加载中") }
            if net > 0 { busy.append("\(net) 个网络请求") }
            if images > 0 { busy.append("\(images) 张图片") }
            if resources != lastResources, lastResources >= 0 { busy.append("资源仍在加载") }
            lastResources = resources
            if busy.isEmpty {
                if let quietSince, Date().timeIntervalSince(quietSince) >= 0.5 { return ["idle": true] }
                if quietSince == nil { quietSince = Date() }
            } else {
                quietSince = nil
                pending = busy.joined(separator: "、")
            }
            try await sleep(view, 100_000_000)
        }
        try checkHealth()
        return ["idle": false, "pending": pending.isEmpty ? "未知" : pending]
    }

    /// --copy writes the Mac clipboard, which is the v1.13 clipboard
    /// capability: allowed only while this host's Mac-capability switch is on
    /// and the clipboard is allowed (not "每次询问"). Audited like `clip.set`.
    /// `bytes` is nil for the check before capturing, the PNG size when writing.
    private func clipboardAllowed(_ r: BrowserRequest, bytes: Int?) throws {
        let tabs = try requireTabs()
        let center = MacCapCenter.shared
        let caller = r.run.map { "agent:\($0)" } ?? "cli"
        let target = "浏览器截图 \(r.tab ?? "")" + (bytes.map { " \($0) 字节 PNG" } ?? "")
        let error: MacCapError?
        let policy = center.existingPolicy(tabs.hostID) ?? MacCapHostPolicy(enabled: false, unrestricted: false, allowAllTools: false)
        switch MacCapPolicyEngine.decide(.clipboard, policy: policy) {
        case .allow: error = nil
        case .deny(let e): error = e
        case .ask: error = MacCapError(.denied, "Mac 能力的「剪贴板」设为每次询问；--copy 只在允许时可用（在 Mac 能力设置里改为允许，或去掉 --copy）")
        }
        if let error {
            center.auditBrowserClipboard(tabs.hostID, caller: caller, target: target, error: error)
            throw BrowserError("clipboard_off", "不能放进 Mac 剪贴板：\(error.message)")
        }
        if bytes != nil { center.auditBrowserClipboard(tabs.hostID, caller: caller, target: target, error: nil) }
    }

    /// Visible ref boxes from the last snapshot inside `clipRect`, mapped into
    /// active scroller/page coordinates relative to `origin`.
    private func visibleBoxes(_ view: LoomBrowserView, scroll: CGPoint, clipRect: CGRect, origin: CGPoint) async throws -> [[String: Any]] {
        try check(view)
        guard let list = try await agent(view, "return __loomAgent.boxes(300)", [:]) as? [[String: Any]] else { return [] }
        try check(view)
        return list.compactMap { b in
            guard let vx = (b["x"] as? NSNumber)?.doubleValue,
                  let vy = (b["y"] as? NSNumber)?.doubleValue,
                  let vw = (b["width"] as? NSNumber)?.doubleValue,
                  let vh = (b["height"] as? NSNumber)?.doubleValue else { return nil }
            let clipped = CGRect(x: vx, y: vy, width: vw, height: vh).intersection(clipRect)
            guard !clipped.isNull, clipped.width >= 1, clipped.height >= 1 else { return nil }
            var out = b
            out["x"] = vx - Double(origin.x) + Double(scroll.x)
            out["y"] = vy - Double(origin.y) + Double(scroll.y)
            return out
        }
    }

    /// Ref labels for --annotate; boxes are page CSS pixels, the bitmap is
    /// bottom-left output pixels.
    private func drawBoxes(_ boxes: [[String: Any]], origin: CGPoint, dpr: CGFloat, height: Int) {
        let color = NSColor.systemRed
        let font = NSFont.boldSystemFont(ofSize: 11 * dpr)
        for b in boxes {
            guard let ref = b["ref"] as? String, let x = (b["x"] as? NSNumber)?.doubleValue, let y = (b["y"] as? NSNumber)?.doubleValue,
                  let w = (b["width"] as? NSNumber)?.doubleValue, let h = (b["height"] as? NSNumber)?.doubleValue else { continue }
            let rect = NSRect(x: (CGFloat(x) - origin.x) * dpr, y: CGFloat(height) - (CGFloat(y) - origin.y + CGFloat(h)) * dpr,
                              width: CGFloat(w) * dpr, height: CGFloat(h) * dpr)
            color.setStroke()
            let path = NSBezierPath(rect: rect)
            path.lineWidth = 1.5 * dpr
            path.stroke()
            let label = NSAttributedString(string: ref, attributes: [.font: font, .foregroundColor: NSColor.white])
            let ls = label.size()
            let tag = NSRect(x: rect.minX, y: min(CGFloat(height) - ls.height - 2 * dpr, rect.maxY), width: ls.width + 6 * dpr, height: ls.height + 2 * dpr)
            color.setFill()
            tag.fill()
            label.draw(at: NSPoint(x: tag.minX + 3 * dpr, y: tag.minY + dpr))
        }
    }

    /// Whole-page PDF with WKWebView.createPDF(configuration:) (its async
    /// form `pdf(configuration:)`): WebKit returns the page as one tall
    /// sheet, which is cut onto A4/Letter pages scaled to the paper width.
    private func pdf(_ view: LoomBrowserView, _ r: BrowserRequest) async throws -> Any {
        try check(view)
        let landscape = r.bool("landscape")
        let paper = try paperSize(r.string("paper"), landscape: landscape)
        try check(view)
        _ = try await waitLoad(view, timeout: callTimeout(cap: 15))
        let config = WKPDFConfiguration()
        // No rect: the whole page, not just the viewport.
        config.allowTransparentBackground = false
        try check(view)
        let data: Data
        do { data = try await view.pdf(configuration: config, timeout: callTimeout(cap: 15)) } catch let error as BrowserError {
            throw error
        } catch {
            if error is CancellationError { throw BrowserError.cancelled }
            throw BrowserError("pdf_failed", "生成 PDF 失败：\(error.localizedDescription)")
        }
        try check(view)
        guard data.starts(with: "%PDF-".utf8) else { throw BrowserError("pdf_failed", "WebKit 返回的不是 PDF") }
        let paperSize = paper.size
        let encoded = try await Task.detached(priority: .userInitiated) { () throws -> (base64: String, bytes: Int, pages: Int) in
            let out = try BrowserAutomation.repage(data, paper: paperSize)
            guard out.data.count <= BrowserFrames.maxScreenshot else {
                throw BrowserError("too_large", "PDF \(out.data.count / 1024 / 1024) MiB，超过 8 MiB 上限；改用 screenshot --clip 分段截图")
            }
            return (out.data.base64EncodedString(), out.data.count, out.pages)
        }.value
        try check(view)
        return ["pdf": encoded.base64, "bytes": encoded.bytes, "pages": encoded.pages, "paper": paper.name,
                "landscape": landscape]
    }

    private func paperSize(_ raw: String?, landscape: Bool) throws -> Paper {
        let name: String
        var size: CGSize
        switch (raw ?? "A4").lowercased() {
        case "a4": name = "A4"; size = CGSize(width: 595.276, height: 841.89)
        case "letter": name = "Letter"; size = CGSize(width: 612, height: 792)
        default: throw BrowserError.badArgs("paper 只能是 A4 或 Letter")
        }
        if landscape { size = CGSize(width: size.height, height: size.width) }
        return Paper(size: size, name: name)
    }

    /// Cuts createPDF's single tall page onto paper-sized pages, scaled to the
    /// paper width. A document WebKit already paginated is kept as it is.
    nonisolated private static func repage(_ data: Data, paper: CGSize) throws -> (data: Data, pages: Int) {
        guard let provider = CGDataProvider(data: data as CFData), let doc = CGPDFDocument(provider) else {
            throw BrowserError("pdf_failed", "WebKit 返回的 PDF 无法解析")
        }
        guard doc.numberOfPages == 1, let page = doc.page(at: 1) else { return (data, doc.numberOfPages) }
        let box = page.getBoxRect(.mediaBox)
        guard box.width > 0, box.height > 0 else { throw BrowserError("pdf_failed", "WebKit 返回的 PDF 页面为空") }
        let scale = paper.width / box.width
        let scaledHeight = box.height * scale
        let count = max(1, Int(ceil(scaledHeight / paper.height - 0.001)))
        let out = NSMutableData()
        var media = CGRect(origin: .zero, size: paper)
        guard let consumer = CGDataConsumer(data: out as CFMutableData),
              let context = CGContext(consumer: consumer, mediaBox: &media, nil) else {
            throw BrowserError("pdf_failed", "无法生成分页 PDF")
        }
        for i in 0..<count {
            context.beginPDFPage(nil)
            context.saveGState()
            context.clip(to: media)
            // Page i shows the band [i·H, (i+1)·H] from the top of the tall sheet.
            context.translateBy(x: 0, y: CGFloat(i + 1) * paper.height - scaledHeight)
            context.scaleBy(x: scale, y: scale)
            context.translateBy(x: -box.minX, y: -box.minY)
            context.drawPDFPage(page)
            context.restoreGState()
            context.endPDFPage()
        }
        context.closePDF()
        return (out as Data, count)
    }

    // MARK: Eval

    /// Normalizes every value returned to `callAsyncJavaScript` into a
    /// WebKit-bridge-safe JSON value. Plain JSON values keep their original
    /// value and type; `undefined`, BigInt, NaN/Infinity, Error, Date, RegExp,
    /// URL, Map, Set, DOM nodes/collections, Symbol and Function become safe
    /// representations instead of throwing
    /// `WKErrorJavaScriptResultTypeIsUnsupported`, and cycles become
    /// `"[Circular]"`.
    private static let normalizeValueJS = #"""
    const __argoNorm = (() => {
      const safeStr = (v, fallback) => {
        try { return String(v); } catch (_) { return fallback; }
      };
      const tagOf = (v) => {
        try { return Object.prototype.toString.call(v); } catch (_) { return ''; }
      };
      const isNode = (v) => {
        try {
          if (typeof Node !== 'undefined' && v instanceof Node) return true;
          return !!(v && typeof v.nodeType === 'number' && v.ownerDocument
            && typeof v.ownerDocument.nodeType === 'number'
            && typeof v.cloneNode === 'function');
        } catch (_) { return false; }
      };
      const nodeSummary = (v) => {
        let text = '';
        try { text = typeof v.textContent === 'string' ? v.textContent.trim().slice(0, 500) : ''; } catch (_) {}
        let className = '';
        try {
          className = typeof v.className === 'string'
            ? v.className
            : (typeof v.getAttribute === 'function' ? (v.getAttribute('class') || '') : '');
        } catch (_) {}
        return {
          nodeName: typeof v.nodeName === 'string' ? v.nodeName : '',
          id: typeof v.id === 'string' ? v.id : '',
          className: className,
          text: text,
        };
      };
      const walk = (v, seen) => {
        if (v === undefined || v === null) return null;
        const t = typeof v;
        if (t === 'boolean' || t === 'string') return v;
        if (t === 'number') return Number.isFinite(v) ? v : safeStr(v, 'NaN');
        if (t === 'bigint') return safeStr(v, '0');
        if (t === 'symbol') return safeStr(v, '[Symbol]');
        if (t === 'function') return safeStr(v, '[Function]');
        if (t !== 'object') return safeStr(v, '');
        if (seen.has(v)) return '[Circular]';
        try {
          if (isNode(v)) return nodeSummary(v);
          const tag = tagOf(v);
          if (tag === '[object NodeList]' || tag === '[object HTMLCollection]' || tag === '[object NamedNodeMap]') {
            seen.add(v);
            try {
              const out = [];
              for (let i = 0; i < v.length; i++) out.push(walk(v[i], seen));
              return out;
            } finally { seen.delete(v); }
          }
          if ((typeof Error !== 'undefined' && v instanceof Error)
              || tag === '[object Error]' || tag === '[object DOMException]') {
            return {
              name: safeStr(v.name === undefined || v.name === null ? '' : v.name, ''),
              message: safeStr(v.message === undefined || v.message === null ? '' : v.message, ''),
              stack: v.stack === undefined || v.stack === null ? null : safeStr(v.stack, ''),
            };
          }
          if ((typeof Date !== 'undefined' && v instanceof Date) || tag === '[object Date]') {
            try { return v.toISOString(); } catch (_) { return safeStr(v, 'Invalid Date'); }
          }
          if ((typeof RegExp !== 'undefined' && v instanceof RegExp) || tag === '[object RegExp]') return safeStr(v, '');
          if ((typeof URL !== 'undefined' && v instanceof URL) || tag === '[object URL]') return safeStr(v, '');
          if ((typeof URLSearchParams !== 'undefined' && v instanceof URLSearchParams)
              || tag === '[object URLSearchParams]') return safeStr(v, '');
          if ((typeof Map !== 'undefined' && v instanceof Map) || tag === '[object Map]') {
            seen.add(v);
            try {
              const object = {};
              let plain = true;
              for (const [key, value] of v.entries()) {
                if (typeof key !== 'string' || Object.prototype.hasOwnProperty.call(object, key)) {
                  plain = false;
                  break;
                }
                Object.defineProperty(object, key, { value: walk(value, seen), enumerable: true, configurable: true, writable: true });
              }
              if (plain) return object;
              const entries = [];
              for (const [key, value] of v.entries()) entries.push([walk(key, seen), walk(value, seen)]);
              return entries;
            } finally { seen.delete(v); }
          }
          if ((typeof Set !== 'undefined' && v instanceof Set) || tag === '[object Set]') {
            seen.add(v);
            try {
              const out = [];
              for (const item of v.values()) out.push(walk(item, seen));
              return out;
            } finally { seen.delete(v); }
          }
          if (Array.isArray(v)) {
            seen.add(v);
            try {
              const out = [];
              for (let i = 0; i < v.length; i++) out.push(walk(v[i], seen));
              return out;
            } finally { seen.delete(v); }
          }
          if (typeof ArrayBuffer !== 'undefined' && ArrayBuffer.isView && ArrayBuffer.isView(v)) {
            seen.add(v);
            try {
              const out = [];
              for (let i = 0; i < v.length; i++) out.push(walk(v[i], seen));
              return out;
            } finally { seen.delete(v); }
          }
          seen.add(v);
          try {
            const out = {};
            for (const key of Object.keys(v)) {
              let value;
              try { value = v[key]; } catch (_) { value = null; }
              Object.defineProperty(out, key, { value: walk(value, seen), enumerable: true, configurable: true, writable: true });
            }
            return out;
          } finally { seen.delete(v); }
        } catch (_) {
          return safeStr(v, null);
        }
      };
      return (v) => walk(v, new WeakSet());
    })();
    """#

    /// Runs in the page's own world so it sees the page's globals. Tries the
    /// code as an expression first, then as a function body (use `return`).
    private func evaluate(_ view: WKWebView, _ js: String) async throws -> Any {
        func run(_ body: String) async throws -> Any? {
            // Every actual page call gets the command gate before and after
            // its await; a revoked/deadlined command cannot start another
            // expression or syntax fallback.
            try check(view)
            let value = try await view.callAsyncJavaScript(body, arguments: [:], in: nil, contentWorld: .page, timeout: callTimeout(cap: 15))
            try check(view)
            return value
        }
        let branch = Self.normalizeValueJS
        do {
            return Self.jsonSafe(try await run("\(branch)\nreturn __argoNorm(await (\n\(js)\n));"))
        } catch is CancellationError {
            throw BrowserError.cancelled
        } catch let error as BrowserError {
            throw error
        } catch {
            let message = Self.jsMessage(error)
            do {
                guard try BrowserEvalRetry.allowsFallback(after: message,
                                                          check: { try self.check(view) }) else {
                    throw BrowserError("js_error", "eval 出错：\(message)")
                }
            } catch let error as BrowserError {
                throw error
            }
        }
        let statement = "\(branch)\nconst __argoResult = await (async () => {\n\(js)\n})();\nreturn __argoNorm(__argoResult);"
        do {
            return Self.jsonSafe(try await run(statement))
        } catch is CancellationError {
            throw BrowserError.cancelled
        } catch let error as BrowserError {
            throw error
        } catch {
            throw BrowserError("js_error", "eval 出错：\(Self.jsMessage(error))")
        }
    }

    private static func jsonSafe(_ value: Any?) -> Any {
        guard let value, !(value is NSNull) else { return NSNull() }
        if JSONSerialization.isValidJSONObject(["v": value]) { return value }
        return String(describing: value)
    }
}

/// A finished bitmap handed to one background task. The main actor does not
/// touch it again until the task returns.
private struct UncheckedSendable<Value>: @unchecked Sendable {
    let value: Value
    init(_ value: Value) { self.value = value }
}

/// Lock-protected cancellation slot for an ephemeral offscreen WKWebView.
/// `WKWebView.callAsyncJavaScript` and `takeSnapshot` do not observe Swift task
/// cancellation, so cancelling the command immediately dispatches teardown onto
/// `@MainActor`; `releaseOffscreenCaptureView` is idempotent so a later `defer`
/// or `hostStopped` safely no-ops.
private final class OffscreenCaptureCancellation: @unchecked Sendable {
    private let lock = NSLock()
    private weak var tabs: BrowserTabsController?
    private weak var view: LoomBrowserView?
    private var cancelled = false

    init(tabs: BrowserTabsController) {
        self.tabs = tabs
    }

    @MainActor
    func register(_ view: LoomBrowserView) {
        lock.lock()
        let alreadyCancelled = cancelled
        if !alreadyCancelled { self.view = view }
        let tabs = self.tabs
        lock.unlock()
        if alreadyCancelled {
            tabs?.releaseOffscreenCaptureView(view)
        }
    }

    func cancel() {
        lock.lock()
        cancelled = true
        let view = self.view
        let tabs = self.tabs
        self.view = nil
        lock.unlock()
        guard let view, let tabs else { return }
        Task { @MainActor in
            tabs.releaseOffscreenCaptureView(view)
        }
    }
}
