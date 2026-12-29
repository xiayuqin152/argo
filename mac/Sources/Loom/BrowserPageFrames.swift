import AppKit
import LoomKit
import WebKit

/// Wraps non-Sendable Objective-C / JSON values produced and consumed strictly
/// on `@MainActor` across `TaskGroup` boundaries.
private struct MainActorBox<Value>: @unchecked Sendable {
    let value: Value
}

/// Calls into the agent instances of a tab's frame documents (api.md v1.42).
/// Every frame document that ran loom-frame.js has its own instance in the
/// loom-agent content world, reached with callAsyncJavaScript(in: frameInfo);
/// the main frame is `in: nil`. Each call first checks the document's token,
/// so a frame that now shows another document fails instead of acting on it.
/// Composition (snapshot, coordinates, find over all frames) follows
/// LoomKit's BrowserFrameMap; web/dev/browser-frames.mjs is the same
/// orchestration over CDP for the Chromium tests.
@MainActor
struct BrowserPageFrames: Sendable {
    let view: LoomBrowserView
    /// Runs before and after each page call (the command's permission gate).
    var check: @MainActor () throws -> Void = {}
    /// Monotonic timeout in seconds for each individual WKWebView IPC call.
    var timeout: @MainActor () -> TimeInterval = { 15 }

    var map: BrowserFrameMap { view.frames }

    /// Actions whose point must reach the element through every parent frame.
    static let hitActions: Set<String> = ["click", "hover", "upload", "drag"]

    // MARK: Calls

    /// `body` with `args` in a document's instance (loaded on first use).
    /// Page errors come back as BrowserError; a document that is gone as
    /// BrowserFrameStale.
    func agent(_ t: BrowserFrameTarget, _ body: String, _ args: [String: Any] = [:]) async throws -> Any? {
        try await call(t, body, args, agent: true)
    }

    func call(_ t: BrowserFrameTarget, _ body: String, _ args: [String: Any], agent: Bool) async throws -> Any? {
        try check()
        var frame: WKFrameInfo?
        if let token = t.token {
            guard let info = view.frameInfos[token] else { throw BrowserFrameStale.removed }
            frame = info
        }
        let gate = agent ? "if (!globalThis.__loomAgent) return {ok: false, missing: true};" : ""
        let wrapped = """
        const __f = globalThis.__loomFrame;
        if (__loomCheck !== null && (!__f || __f.token !== __loomCheck)) return {ok: false, stale: true};
        \(gate)
        try { return {ok: true, value: await (async () => { \(body) })()}; }
        catch (e) { return {ok: false, code: (e && e.loomCode) || 'js_error', message: String((e && e.message) || e)}; }
        """
        var all = args
        all["__loomCheck"] = t.check ?? NSNull()
        var reply = try await run(wrapped, all, frame)
        if (reply?["missing"] as? Bool) == true {
            guard let source = await BrowserResources.agent() else {
                throw BrowserError("missing_resource", "Argo.app 缺少 browser/ 脚本，请重新安装")
            }
            // Loading is an await: the grant may have changed before this page effect.
            try check()
            do {
                _ = try await view.evaluateJavaScript(source, in: frame, contentWorld: BrowserTabsController.agentWorld, timeout: timeout())
            } catch let error as BrowserError {
                throw error
            } catch is CancellationError {
                throw BrowserError.cancelled
            } catch let e as NSError where Self.invalidFrame(e) {
                throw BrowserFrameStale.removed
            } catch {
                throw BrowserError("js_error", "页面里加载自动化脚本失败：\(error.localizedDescription)")
            }
            reply = try await run(wrapped, all, frame)
        }
        try check()
        guard let reply else { throw BrowserError("js_error", "页面没有返回结果") }
        if (reply["stale"] as? Bool) == true { throw BrowserFrameStale.reloaded }
        if (reply["ok"] as? Bool) == true { return reply["value"] is NSNull ? nil : reply["value"] }
        throw BrowserError((reply["code"] as? String) ?? "js_error", (reply["message"] as? String) ?? "页面脚本出错")
    }

    private func run(_ body: String, _ args: [String: Any], _ frame: WKFrameInfo?) async throws -> [String: Any]? {
        try check()
        do {
            let value = try await view.callAsyncJavaScript(body, arguments: args, in: frame, contentWorld: BrowserTabsController.agentWorld, timeout: timeout()) as? [String: Any]
            try check()
            return value
        } catch let error as BrowserError {
            throw error
        } catch is CancellationError {
            throw BrowserError.cancelled
        } catch let e as NSError where Self.invalidFrame(e) {
            throw BrowserFrameStale.removed
        } catch {
            throw BrowserError("js_error", "页面脚本出错：\(Self.jsMessage(error))")
        }
    }

    /// The frame of a stored WKFrameInfo no longer exists.
    static func invalidFrame(_ e: NSError) -> Bool {
        e.domain == WKError.errorDomain && e.code == WKError.Code.javaScriptInvalidFrameTarget.rawValue
    }

    static func jsMessage(_ error: Error) -> String {
        let ns = error as NSError
        return (ns.userInfo["WKJavaScriptExceptionMessage"] as? String) ?? ns.localizedDescription
    }

    /// A call for one ref: a gone document becomes the per-ref message.
    func refCall(_ t: BrowserFrameTarget, ref: String, _ body: String, _ args: [String: Any] = [:]) async throws -> Any? {
        do { return try await agent(t, body, args) } catch let stale as BrowserFrameStale {
            throw BrowserFrameMap.staleError(ref: ref, stale, main: t.token == nil)
        }
    }

    func route(_ raw: String) throws -> (target: BrowserFrameTarget, ref: String) {
        try map.route(raw)
    }

    // MARK: Frames

    /// The main viewport in CSS pixels.
    var viewport: CGRect {
        let zoom = max(0.01, view.pageZoom * view.magnification)
        return CGRect(x: 0, y: 0, width: view.bounds.width / zoom, height: view.bounds.height / zoom)
    }

    private enum RefreshOutcome: Sendable {
        case updated(token: String, url: String, path: [Int]?, width: Double, height: Double)
        case stale(token: String)
        case unchanged
    }

    private func fetchFrameInfo(_ doc: BrowserFrameDoc, target: BrowserFrameTarget) async throws -> RefreshOutcome {
        do {
            let info = try await call(target, "return globalThis.__loomFrame ? globalThis.__loomFrame.info() : null",
                                      [:], agent: false) as? [String: Any]
            guard let info else { return .unchanged }
            return .updated(
                token: doc.token,
                url: info["url"] as? String ?? doc.url,
                path: (info["path"] as? [NSNumber])?.map(\.intValue),
                width: (info["width"] as? NSNumber)?.doubleValue ?? 0,
                height: (info["height"] as? NSNumber)?.doubleValue ?? 0
            )
        } catch is BrowserFrameStale {
            return .stale(token: doc.token)
        }
    }

    private func applyRefresh(_ outcome: RefreshOutcome) {
        switch outcome {
        case .updated(let token, let url, let path, let width, let height):
            map.update(token: token, url: url, path: path, width: width, height: height)
        case .stale(let token):
            map.markDead(token: token)
        case .unchanged:
            break
        }
    }

    /// Current path and viewport of every live frame document (indexes
    /// shift when a page inserts iframes).
    func refresh() async throws {
        let live: [(doc: BrowserFrameDoc, target: BrowserFrameTarget)] = map.docs.values.compactMap { d in
            d.alive ? (d, map.target(d)) : nil
        }
        if live.count <= 1 {
            if let item = live.first {
                applyRefresh(try await fetchFrameInfo(item.doc, target: item.target))
            }
            return
        }
        try await withThrowingTaskGroup(of: RefreshOutcome.self) { group in
            for item in live {
                group.addTask { @MainActor in
                    try await self.fetchFrameInfo(item.doc, target: item.target)
                }
            }
            for try await outcome in group {
                applyRefresh(outcome)
            }
        }
    }

    struct Mapped {
        /// document viewport → main viewport
        let affine: BrowserFrameAffine
        /// The part of the document's viewport the parent frames show (its pixels).
        let clip: CGRect
        let levels: [(level: BrowserFrameLevel, affine: BrowserFrameAffine)]
    }

    func mapped(_ d: BrowserFrameDoc) async throws -> Mapped {
        guard let levels = map.levels(to: d) else { throw BrowserFrameStale.reloaded }
        var m = BrowserFrameAffine.identity
        var clip = viewport
        var out: [(level: BrowserFrameLevel, affine: BrowserFrameAffine)] = []
        for L in levels {
            let box = try await agent(L.owner, "return __loomAgent.frameBox(rel, slot)", ["rel": L.rel, "slot": L.slot]) as? [String: Any]
            guard let content = Self.rect(box?["content"]), let c = Self.rect(box?["clip"]) else {
                throw BrowserError("js_error", "读不到 iframe 的位置")
            }
            let a = BrowserFrameAffine(content: content, childWidth: L.child.width, childHeight: L.child.height)
            let visible = clip.intersection(m.apply(c))
            clip = visible.isNull ? .zero : visible
            m = m.then(a)
            out.append((L, a))
        }
        return Mapped(affine: m, clip: m.invert(clip), levels: out)
    }

    struct Attempt {
        var ok = false
        var reason = ""
        var detail: String?
        /// main viewport CSS pixels
        var point = CGPoint.zero
        var rect: CGRect?
        /// the element's own document → main viewport, and its box there
        var affine = BrowserFrameAffine.identity
        var localRect: CGRect?
        var revealed = false
        var relocated: [String: Any]?
        var history: [String: Any]?
        /// The element's accessible name, for the pane's top bar (B-04).
        var name = ""
        /// Hover only: the target document reports visibilityState "hidden".
        var hidden = false
    }

    /// One actionability attempt for a ref in any frame. A remote document
    /// gets the visible part of its viewport, its point is mapped up and
    /// hit-checked at every parent; `outside_viewport` scrolls the parents.
    func attempt(_ t: BrowserFrameTarget, ref: String, action: String, allowRelocate: Bool = false,
                 historyArgs: [String: Any] = [:]) async throws -> Attempt {
        guard t.token != nil else {
            let a = try await refCall(t, ref: ref, "return __loomAgent.actionable(ref, action, null, allowRelocate, historyArgs)", ["ref": ref, "action": action, "allowRelocate": allowRelocate, "historyArgs": historyArgs]) as? [String: Any] ?? [:]
            return Self.parse(a, affine: .identity)
        }
        guard let doc = map.doc(of: t) else { throw BrowserFrameMap.staleError(ref: ref, .removed, main: false) }
        // A document that went away: removed or replaced (token check only).
        if !doc.alive { _ = try await refCallRaw(t, ref: ref) }
        try await refresh()
        var m: Mapped
        do { m = try await mapped(map.doc(of: t) ?? doc) } catch let stale as BrowserFrameStale {
            throw BrowserFrameMap.staleError(ref: ref, stale, main: false)
        } catch let e as BrowserError where e.code == "frame_reloaded" {
            throw BrowserFrameMap.staleError(ref: ref, .reloaded, main: false)
        }
        let raw = try await refCall(t, ref: ref, "return __loomAgent.actionable(ref, action, clip, allowRelocate, historyArgs)",
                                    ["ref": ref, "action": action, "clip": Self.json(m.clip), "allowRelocate": allowRelocate, "historyArgs": historyArgs]) as? [String: Any] ?? [:]
        var a = Self.parse(raw, affine: m.affine)
        guard a.ok else {
            if a.reason == "outside_viewport", let r = a.localRect {
                var p = CGPoint(x: r.midX, y: r.midY)
                for (L, aff) in m.levels.reversed() {
                    let q = aff.apply(p)
                    let moved = try await agent(L.owner, "return __loomAgent.frameReveal(rel, slot, point)",
                                                ["rel": L.rel, "slot": L.slot, "point": ["x": q.x, "y": q.y]]) as? [String: Any]
                    p = CGPoint(x: (moved?["x"] as? NSNumber)?.doubleValue ?? q.x, y: (moved?["y"] as? NSNumber)?.doubleValue ?? q.y)
                }
                a.revealed = true
            }
            return a
        }
        // `actionable` may have scrolled the element into view inside its
        // frame, which can also scroll parent documents. Re-map after the
        // action so parent `frameHit` probes use the current iframe offsets
        // instead of the pre-scroll ones.
        do {
            m = try await mapped(map.doc(of: t) ?? doc)
        } catch let stale as BrowserFrameStale {
            throw BrowserFrameMap.staleError(ref: ref, stale, main: false)
        } catch let e as BrowserError where e.code == "frame_reloaded" {
            throw BrowserFrameMap.staleError(ref: ref, .reloaded, main: false)
        }
        a.affine = m.affine
        var p = a.point
        for (L, aff) in m.levels.reversed() {
            p = aff.apply(p)
            guard Self.hitActions.contains(action) else { continue }
            if let covered = try await agent(L.owner, "return __loomAgent.frameHit(rel, slot, x, y)",
                                             ["rel": L.rel, "slot": L.slot, "x": p.x, "y": p.y]) as? String {
                a.ok = false; a.reason = "covered"; a.detail = covered
                return a
            }
        }
        a.point = p
        a.rect = a.localRect.map { m.affine.apply($0) }
        return a
    }

    private func refCallRaw(_ t: BrowserFrameTarget, ref: String) async throws -> Any? {
        do { return try await call(t, "return true", [:], agent: false) } catch let stale as BrowserFrameStale {
            throw BrowserFrameMap.staleError(ref: ref, stale, main: t.token == nil)
        }
    }

    static func parse(_ a: [String: Any], affine: BrowserFrameAffine) -> Attempt {
        var out = Attempt()
        out.ok = (a["ok"] as? Bool) == true
        out.reason = a["reason"] as? String ?? ""
        out.detail = a["detail"] as? String
        out.relocated = a["relocated"] as? [String: Any]
        out.history = a["history"] as? [String: Any]
        out.affine = affine
        out.localRect = rect(a["rect"])
        out.name = a["name"] as? String ?? ""
        out.hidden = a["hidden"] as? Bool ?? false
        if let x = (a["x"] as? NSNumber)?.doubleValue, let y = (a["y"] as? NSNumber)?.doubleValue {
            out.point = CGPoint(x: x, y: y)
        }
        out.rect = out.localRect
        return out
    }

    static func rect(_ raw: Any?) -> CGRect? {
        guard let o = raw as? [String: Any], let x = (o["x"] as? NSNumber)?.doubleValue, let y = (o["y"] as? NSNumber)?.doubleValue,
              let w = (o["width"] as? NSNumber)?.doubleValue, let h = (o["height"] as? NSNumber)?.doubleValue,
              [x, y, w, h].allSatisfy(\.isFinite) else { return nil }
        return CGRect(x: x, y: y, width: w, height: h)
    }

    static func json(_ r: CGRect) -> [String: Double] {
        ["x": r.minX, "y": r.minY, "width": r.width, "height": r.height]
    }

    // MARK: Whole page

    /// Local iframe keys of one target, or nil when the target document went away.
    private func localFrameKeys(_ t: BrowserFrameTarget, remote: [String]) async throws -> [String]? {
        do {
            let frames = try await agent(t, "return __loomAgent.localFrames(ctx)", ["ctx": ["key": t.key, "remote": remote]]) as? [[String: Any]] ?? []
            return frames.compactMap { $0["key"] as? String }
        } catch is BrowserFrameStale {
            return nil
        }
    }

    /// A target and its local frames.
    func expand(_ t: BrowserFrameTarget, remote: [String]) async throws -> [BrowserFrameTarget] {
        var out = [t]
        let frames = try await agent(t, "return __loomAgent.localFrames(ctx)", ["ctx": ["key": t.key, "remote": remote]]) as? [[String: Any]] ?? []
        for f in frames {
            if let key = f["key"] as? String { out.append(map.local(of: t, key: key)) }
        }
        return out
    }

    /// Every document: the main one, then frames by name, each followed by
    /// its local frames. A frame that went away is skipped.
    func allTargets() async throws -> [BrowserFrameTarget] {
        let remote = map.remotePaths()
        let roots = [BrowserFrameTarget.main] + map.liveFrames.map(map.target)
        if roots.count <= 1 {
            guard let root = roots.first else { return [] }
            guard let keys = try await localFrameKeys(root, remote: remote) else { return [] }
            var out = [root]
            for key in keys { out.append(map.local(of: root, key: key)) }
            return out
        }
        var keysByIndex = Array<[String]?>(repeating: nil, count: roots.count)
        try await withThrowingTaskGroup(of: (Int, [String]?).self) { group in
            for (index, root) in roots.enumerated() {
                group.addTask { @MainActor in
                    let keys = try await self.localFrameKeys(root, remote: remote)
                    return (index, keys)
                }
            }
            for try await (index, keys) in group {
                keysByIndex[index] = keys
            }
        }
        // Assign local fN IDs sequentially on @MainActor in deterministic root order.
        var out: [BrowserFrameTarget] = []
        for index in 0..<roots.count {
            guard let keys = keysByIndex[index] else { continue }
            let root = roots[index]
            out.append(root)
            for key in keys { out.append(map.local(of: root, key: key)) }
        }
        return out
    }

    /// snapshot: every reachable frame indented below its iframe line, then
    /// --diff/--viewport/-i/--max on the whole (baseline in the main frame).
    func snapshot(_ options: [String: Any]) async throws -> [String: Any] {
        try await refresh()
        let remote = map.remotePaths()
        let root = (options["root"] as? String).map(BrowserFrameMap.clean)
        let start = try root.map { try route($0).target } ?? .main
        let viewport = (options["viewport"] as? Bool) == true
        let composed: (lines: [String], near: [String])
        do {
            composed = try await BrowserFrameCompose.snapshot(map: map, start: start, root: root, viewport: viewport) { t, rootRef in
                let raw = try await agent(t, "return __loomAgent.frameLines(ctx, opts)",
                                          ["ctx": ["key": t.key, "prefix": t.prefix, "remote": remote],
                                           "opts": ["root": rootRef ?? NSNull(), "viewport": viewport]])
                guard let lines = BrowserFrameLines.parse(raw) else { throw BrowserError("js_error", "页面返回的快照格式不对") }
                return lines
            }
        } catch let stale as BrowserFrameStale {
            throw BrowserFrameMap.staleError(ref: root ?? "", stale, main: start.token == nil)
        }
        var finish = options
        finish.removeValue(forKey: "root")
        return try await agent(.main, "return __loomAgent.snapshotFinish(full, near, opts, rootKey)",
                               ["full": composed.lines, "near": composed.near, "opts": finish, "rootKey": root ?? ""]) as? [String: Any] ?? [:]
    }

    /// find: every document by default, one frame with `frame`, the root's
    /// document with `root`. A frame that fails to read is listed in
    /// frameErrors, not dropped silently.
    func find(_ query: [String: Any]) async throws -> [String: Any] {
        try await refresh()
        let remote = map.remotePaths()
        var q = query
        let frame = q.removeValue(forKey: "frame") as? String
        let limit = max(1, min(200, Int((q["limit"] as? NSNumber)?.doubleValue ?? 20)))
        let targets: [BrowserFrameTarget]
        if let root = q["root"] as? String {
            targets = [try route(root).target]
        } else if let frame {
            targets = [try map.frame(named: frame)]
        } else {
            targets = try await allTargets()
        }
        var matches: [[String: Any]] = []
        var total = 0
        var selector: Any = NSNull()
        var errors: [[String: Any]] = []
        let scroll = q["scroll"] as? Bool == true
        let budget = max(1, min(200, (q["scrollSteps"] as? NSNumber)?.intValue ?? 80))
        var steps = 0, limited = false
        var containers: [[String: Any]] = []
        for t in targets {
            q["limit"] = max(1, limit - matches.count)
            var r: [String: Any]
            do {
                let ctx: [String: Any] = ["key": t.key, "prefix": t.prefix, "remote": remote]
                func lookup() async throws -> [String: Any] {
                    try await agent(t, "return __loomAgent.find(q, ctx)", ["q": q, "ctx": ctx]) as? [String: Any] ?? [:]
                }
                r = try await lookup()
                if scroll && (r["total"] as? NSNumber)?.intValue == 0 {
                    let scrollers = try await agent(t, "return __loomAgent.findScrollers(q, ctx)", ["q": q, "ctx": ctx]) as? [String: Any] ?? [:]
                    limited = limited || scrollers["truncated"] as? Bool == true
                    for c in scrollers["containers"] as? [[String: Any]] ?? [] {
                        if steps >= budget { limited = true; break }
                        guard let ref = c["ref"] as? String else { continue }
                        var range: [String: Any] = ["ref": ref, "frame": t.prefix, "label": c["label"] ?? "", "from": 0, "to": 0]
                        var reset = (c["y"] as? NSNumber)?.doubleValue ?? 0 > 0
                        while steps < budget {
                            let at = try await agent(t, "return __loomAgent.findScrollStep(ref, reset)", ["ref": ref, "reset": reset]) as? [String: Any] ?? [:]
                            reset = false; steps += 1
                            range["to"] = at["y"] ?? 0; range["end"] = at["end"] ?? 0
                            r = try await lookup()
                            if (r["total"] as? NSNumber)?.intValue ?? 0 > 0 || at["moved"] as? Bool != true
                                || (at["y"] as? NSNumber)?.doubleValue ?? 0 >= (at["end"] as? NSNumber)?.doubleValue ?? 0 { break }
                        }
                        containers.append(range)
                        if (r["total"] as? NSNumber)?.intValue ?? 0 > 0 { break }
                        if steps >= budget { limited = true; break }
                    }
                }
            } catch let e as BrowserError where e.code == "usage" {
                throw e
            } catch {
                // Revocation/takeover/cancellation during a scroll must not
                // turn into a successful partial find with frameErrors.
                try check()
                if frame != nil || q["root"] != nil {
                    if let stale = error as? BrowserFrameStale { throw BrowserFrameMap.staleError(ref: t.prefix, stale, main: t.token == nil) }
                    throw error
                }
                errors.append(["frame": t.prefix, "error": (error as? BrowserError)?.message ?? "frame 已变化"])
                continue
            }
            total += (r["total"] as? NSNumber)?.intValue ?? 0
            selector = r["selector"] ?? selector
            for m in r["matches"] as? [[String: Any]] ?? [] where matches.count < limit { matches.append(m) }
        }
        var out: [String: Any] = ["matches": matches, "total": total, "selector": selector]
        if scroll { out["search"] = ["steps": steps, "limited": limited, "containers": containers] }
        if !errors.isEmpty { out["frameErrors"] = errors }
        return out
    }

    struct FeedbackMark: Sendable {
        let target: BrowserFrameTarget
        let token: String
    }

    private enum FeedbackStartOutcome: Sendable {
        case mark(Int, FeedbackMark)
        case skipped
        case failed(Error)
    }

    func feedbackStart() async throws -> [FeedbackMark] {
        try await refresh()
        let targets = try await allTargets()
        if targets.count <= 1 {
            guard let t = targets.first else { return [] }
            do {
                if let token = try await agent(t, "return __loomAgent.feedbackStart(key)", ["key": t.key]) as? String {
                    return [FeedbackMark(target: t, token: token)]
                }
                return []
            } catch is BrowserFrameStale {
                try check()
                return []
            }
        }
        var indexed: [(Int, FeedbackMark)] = []
        var firstError: Error?
        await withTaskGroup(of: FeedbackStartOutcome.self) { group in
            for (index, t) in targets.enumerated() {
                group.addTask { @MainActor in
                    do {
                        if let token = try await self.agent(t, "return __loomAgent.feedbackStart(key)", ["key": t.key]) as? String {
                            return .mark(index, FeedbackMark(target: t, token: token))
                        }
                        return .skipped
                    } catch is BrowserFrameStale {
                        do {
                            try self.check()
                            return .skipped
                        } catch {
                            return .failed(error)
                        }
                    } catch {
                        return .failed(error)
                    }
                }
            }
            for await outcome in group {
                switch outcome {
                case .mark(let index, let mark):
                    indexed.append((index, mark))
                case .skipped:
                    break
                case .failed(let error):
                    if firstError == nil { firstError = error }
                }
            }
        }
        let marks = indexed.sorted { $0.0 < $1.0 }.map(\.1)
        if let firstError {
            await feedbackCancel(marks)
            throw firstError
        }
        return marks
    }

    /// What the action changed in each frame, compared with feedbackStart (the
    /// page script's `effectsFinish`); call before feedbackFinish, which drops
    /// the baseline.
    /// `skipRef`: the control a `fill` wrote to (its own reply states the value).
    func effectsFinish(_ marks: [FeedbackMark], skipRef: String = "") async throws -> [String: Any] {
        if marks.count <= 1 {
            var parts: [[String: Any]] = []
            if let mark = marks.first {
                do {
                    if let part = try await agent(mark.target, "return __loomAgent.effectsFinish(token, prefix, skipRef)",
                                                  ["token": mark.token, "prefix": mark.target.prefix, "skipRef": skipRef]) as? [String: Any] {
                        parts.append(part)
                    }
                } catch is BrowserFrameStale { try check() }
            }
            return BrowserFeedback.effect(parts, redact: BrowserRedact.text)
        }
        var byIndex = Array<[String: Any]?>(repeating: nil, count: marks.count)
        try await withThrowingTaskGroup(of: (Int, MainActorBox<[String: Any]?>).self) { group in
            for (index, mark) in marks.enumerated() {
                group.addTask { @MainActor in
                    do {
                        let part = try await self.agent(mark.target, "return __loomAgent.effectsFinish(token, prefix, skipRef)",
                                                        ["token": mark.token, "prefix": mark.target.prefix, "skipRef": skipRef]) as? [String: Any]
                        return (index, MainActorBox(value: part))
                    } catch is BrowserFrameStale {
                        try self.check()
                        return (index, MainActorBox(value: nil))
                    }
                }
            }
            for try await (index, boxed) in group {
                byIndex[index] = boxed.value
            }
        }
        return BrowserFeedback.effect(byIndex.compactMap { $0 }, redact: BrowserRedact.text)
    }

    func feedbackFinish(_ marks: [FeedbackMark]) async throws -> [[String: Any]] {
        if marks.count <= 1 {
            var messages: [[String: Any]] = []
            if let mark = marks.first {
                do {
                    let rows = try await agent(mark.target, "return __loomAgent.feedbackFinish(token)", ["token": mark.token]) as? [[String: Any]] ?? []
                    for var row in rows where messages.count < 20 {
                        row["text"] = BrowserRedact.text(row["text"] as? String ?? "")
                        if !mark.target.prefix.isEmpty { row["frame"] = mark.target.prefix }
                        messages.append(row)
                    }
                } catch is BrowserFrameStale { try check() }
            }
            return messages
        }
        var rowsByIndex = Array<[[String: Any]]>(repeating: [], count: marks.count)
        try await withThrowingTaskGroup(of: (Int, MainActorBox<[[String: Any]]>).self) { group in
            for (index, mark) in marks.enumerated() {
                group.addTask { @MainActor in
                    do {
                        let rows = try await self.agent(mark.target, "return __loomAgent.feedbackFinish(token)", ["token": mark.token]) as? [[String: Any]] ?? []
                        return (index, MainActorBox(value: rows))
                    } catch is BrowserFrameStale {
                        try self.check()
                        return (index, MainActorBox(value: []))
                    }
                }
            }
            for try await (index, boxed) in group {
                rowsByIndex[index] = boxed.value
            }
        }
        var messages: [[String: Any]] = []
        for index in 0..<marks.count {
            let prefix = marks[index].target.prefix
            for var row in rowsByIndex[index] where messages.count < 20 {
                row["text"] = BrowserRedact.text(row["text"] as? String ?? "")
                if !prefix.isEmpty { row["frame"] = prefix }
                messages.append(row)
            }
        }
        return messages
    }

    /// Permission-independent cleanup only: disconnect our own observers and
    /// discard their memory after revoke/timeout. It cannot read page data.
    func feedbackCancel(_ marks: [FeedbackMark]) async {
        if marks.count <= 1 {
            if let mark = marks.first {
                let frame = mark.target.token.flatMap { view.frameInfos[$0] }
                if mark.target.token != nil && frame == nil { return }
                _ = try? await view.callAsyncJavaScript("globalThis.__loomAgent?.feedbackCancel(token); return null",
                                                        arguments: ["token": mark.token], in: frame,
                                                        contentWorld: BrowserTabsController.agentWorld,
                                                        timeout: 1.5)
            }
            return
        }
        await withTaskGroup(of: Void.self) { group in
            for mark in marks {
                group.addTask { @MainActor in
                    let frame = mark.target.token.flatMap { self.view.frameInfos[$0] }
                    if mark.target.token != nil && frame == nil { return }
                    _ = try? await self.view.callAsyncJavaScript("globalThis.__loomAgent?.feedbackCancel(token); return null",
                                                                 arguments: ["token": mark.token], in: frame,
                                                                 contentWorld: BrowserTabsController.agentWorld,
                                                                 timeout: 1.5)
                }
            }
        }
    }

    /// Resolve a recorded semantic target in its frame's current document.
    func locate(_ target: [String: Any]) async throws -> [String: Any] {
        try await refresh()
        let wanted = (target["framePath"] as? [Int] ?? []).map(String.init).joined(separator: ".")
        for t in try await allTargets() {
            let path = try await agent(t, "return __loomAgent.demoFramePath(key)", ["key": t.key]) as? String
            guard path == wanted else { continue }
            if let expected = target["frameURL"] as? String, !expected.isEmpty {
                let actual = try await agent(t, "return __loomAgent.demoFrameURL(key)", ["key": t.key]) as? String ?? ""
                guard BrowserRedact.url(actual) == expected else {
                    throw BrowserError("not_found", "frame 地址已变化：\(BrowserRedact.url(actual))（定位用了 framePath/URL）")
                }
            }
            return try await agent(t, "return __loomAgent.locate(target, ctx)",
                                   ["target": target, "ctx": ["key": t.key, "prefix": t.prefix]]) as? [String: Any] ?? [:]
        }
        throw BrowserError("not_found", "找不到演示的 frame 路径 \(wanted)（定位用了 framePath）")
    }

    /// text: the main document, then each frame under a "[fN]" line.
    func text() async throws -> String {
        try await refresh()
        let targets = try await allTargets()
        if targets.count <= 1 {
            guard let t = targets.first else { return "" }
            do {
                let text = try await agent(t, "return __loomAgent.text(key)", ["key": t.key]) as? String ?? ""
                return t.prefix.isEmpty ? text : "[\(t.prefix)]\n" + text
            } catch is BrowserFrameStale {
                return ""
            }
        }
        var parts = Array<String?>(repeating: nil, count: targets.count)
        try await withThrowingTaskGroup(of: (Int, String?).self) { group in
            for (index, t) in targets.enumerated() {
                group.addTask { @MainActor in
                    do {
                        let text = try await self.agent(t, "return __loomAgent.text(key)", ["key": t.key]) as? String ?? ""
                        return (index, t.prefix.isEmpty ? text : "[\(t.prefix)]\n" + text)
                    } catch is BrowserFrameStale {
                        return (index, nil)
                    }
                }
            }
            for try await (index, part) in group {
                parts[index] = part
            }
        }
        return parts.compactMap { $0 }.joined(separator: "\n\n")
    }

    func hasText(_ text: String) async throws -> Bool {
        try await refresh()
        for t in try await allTargets() {
            do {
                if try await agent(t, "return __loomAgent.hasText(text, key)", ["text": text, "key": t.key]) as? Bool == true {
                    return true
                }
            } catch is BrowserFrameStale {
                try check()
                continue
            }
        }
        return false
    }

    /// The box of a ref in page CSS pixels of the top document (screenshot
    /// --ref), scrolled into view; frames are mapped through their parents.
    func elementBox(ref raw: String) async throws -> [String: Any]? {
        let (t, ref) = try route(raw)
        if t.token == nil { return try await refCall(t, ref: ref, "return __loomAgent.elementBox(ref)", ["ref": ref]) as? [String: Any] }
        guard let doc = map.doc(of: t) else { throw BrowserFrameMap.staleError(ref: ref, .removed, main: false) }
        let local = Self.rect(try await refCall(t, ref: ref, "return __loomAgent.elementRect(ref)", ["ref": ref]))
        try await refresh()
        let m = try await mapped(map.doc(of: t) ?? doc)
        guard let local else { return nil }
        let r = m.affine.apply(local)
        let page = try await agent(.main, "return __loomAgent.pageSize()") as? [String: Any]
        let sx = (page?["scrollX"] as? NSNumber)?.doubleValue ?? 0, sy = (page?["scrollY"] as? NSNumber)?.doubleValue ?? 0
        return ["x": r.minX + sx, "y": r.minY + sy, "width": r.width, "height": r.height, "scrollX": sx, "scrollY": sy]
    }

    // MARK: Pick

    /// The element under a main-viewport point, through remote frames:
    /// pickAt (label and box) or pickInfo (the details), rect in main
    /// viewport pixels.
    func pick(_ x: Double, _ y: Double, info: Bool, historyOp: String? = nil, historyArgs: [String: Any] = [:], commitWrite: Bool = false) async throws -> [String: Any]? {
        if info { try await refresh() }
        let remote = map.remotePaths()
        var t = BrowserFrameTarget.main
        var m = BrowserFrameAffine.identity
        var p = CGPoint(x: x, y: y)
        for _ in 0..<BrowserFrameCompose.maxDepth {
            guard let r = try await agent(t, "return __loomAgent.pickAt(x, y, remote)", ["x": p.x, "y": p.y, "remote": remote]) as? [String: Any] else {
                return nil
            }
            if let frame = r["frame"] as? [String: Any], let path = frame["path"] as? String, let d = map.doc(atPath: path),
               let content = Self.rect(frame["content"]) {
                let level = BrowserFrameAffine(content: content, childWidth: d.width, childHeight: d.height)
                p = level.invert(p)
                m = m.then(level)
                t = map.target(d)
                continue
            }
            if commitWrite {
                let key = r["key"] as? String ?? ""
                let prefix = key.isEmpty ? t.prefix : map.local(of: t, key: key).prefix
                return try await agent(t, "return __loomAgent.commitWrite(args, ctx)",
                                       ["args": ["x": p.x, "y": p.y], "ctx": ["remote": remote, "key": key, "prefix": prefix]]) as? [String: Any]
            }
            if let historyOp {
                var args = historyArgs; args["x"] = p.x; args["y"] = p.y
                return try await agent(t, "return __loomAgent.historyStep(op, args)", ["op": historyOp, "args": args]) as? [String: Any]
            }
            guard info else {
                guard let rr = (r["rect"] as? [NSNumber])?.map(\.doubleValue), rr.count == 4 else { return nil }
                let b = m.apply(CGRect(x: rr[0], y: rr[1], width: rr[2], height: rr[3]))
                return ["rect": [b.minX, b.minY, b.width, b.height], "label": r["label"] ?? ""]
            }
            let key = r["key"] as? String ?? ""
            let prefix = key.isEmpty ? t.prefix : map.local(of: t, key: key).prefix
            guard var out = try await agent(t, "return __loomAgent.pickInfo(x, y, ctx)",
                                            ["x": p.x, "y": p.y, "ctx": ["remote": remote, "key": key, "prefix": prefix]]) as? [String: Any] else {
                return nil
            }
            if let local = Self.rect(out["rect"]) { out["rect"] = Self.json(m.apply(local)) }
            if t.token != nil {
                out["frameURL"] = out["frameURL"] ?? out["url"]
                out["url"] = view.url?.absoluteString ?? ""
                out["title"] = view.title ?? ""
            }
            return out
        }
        return nil
    }
}
