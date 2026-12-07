import AppKit
import ApplicationServices
import LoomKit

/// `loomd mac apps|windows|tree|screenshot|click|press|setvalue|type|key`,
/// L1 AX semantics → L2 exact background delivery. No foreground takeover.
@MainActor
struct MacCapControl {
    let refs: AXRefStore
    let indicator: MacCapIndicator?

    struct Outcome {
        var result: [String: Any]
        var effect: MacCapEffect
    }

    func run(_ r: MacCapRequest) async throws -> Outcome {
        try MacCapBackgroundPolicy.authorizeRequest(r)
        switch r.op.name {
        case "apps":
            return Outcome(result: ["apps": MacCapWindows.apps()], effect: MacCapEffect(.l0, "workspace"))
        case "windows":
            var pids: Set<pid_t>?
            if let query = r.string("app"), !query.isEmpty {
                do { pids = [try MacCapWindows.resolveApp(query).processIdentifier] }
                catch let error as MacCapError where error.code == .notFound { pids = [] }
            }
            let all = r.bool("all")
            let capturedPids = pids
            let windows = await Task.detached(priority: .userInitiated) {
                MacCapWindows.list(all: all, pids: capturedPids)
            }.value
            var result: [String: Any] = ["windows": windows.map(\.json)]
            if !MacCapPermissions.screenRecording { result["note"] = "没有「屏幕录制」权限时窗口标题为空" }
            return Outcome(result: result, effect: MacCapEffect(.l0, "window_list"))
        case "tree": return try await tree(r)
        case "screenshot": return try await screenshot(r)
        case "click": return try await click(r)
        case "press": return try await press(r)
        case "setvalue": return try await setValue(r)
        case "type": return try await type(r)
        case "key": return try await key(r)
        default: throw MacCapError.usage("不支持的命令：\(r.op.name)")
        }
    }

    private func requireAX() throws {
        guard AX.trusted() else {
            throw MacCapError(.permission, "Argo 没有「辅助功能」权限：系统设置 → 隐私与安全性 → 辅助功能里勾选 Argo")
        }
    }

    // MARK: Targets

    /// The AX window for the public `target`: a numeric CG window id or an
    /// app/bundle name (its focused window). Runs blocking CGWindowList/AX IPCs
    /// off `@MainActor` while keeping `NSWorkspace` lookup on `@MainActor`.
    private func window(_ target: MacCapTarget) async throws -> (AXUIElement, pid_t, MacCapWindows.Info?) {
        switch target {
        case .window(let raw):
            let resolved: (AXRef, pid_t, MacCapWindows.Info) = try await Task.detached(priority: .userInitiated) {
                guard let info = MacCapWindows.window(CGWindowID(raw)) else {
                    throw MacCapError(.notFound, "没有这个窗口：\(raw)")
                }
                guard let ax = MacCapWindows.axWindow(for: info) else {
                    throw MacCapError(.notFound, "窗口 \(raw) 读不到辅助功能信息（可能在其他桌面空间或已最小化）")
                }
                return (AXRef(element: ax), info.pid, info)
            }.value
            return (resolved.0.element, resolved.1, resolved.2)
        case .app(let name):
            let app = try MacCapWindows.resolveApp(name)
            let pid = app.processIdentifier
            let appName = app.localizedName ?? "App"
            let resolved: (AXRef, pid_t, MacCapWindows.Info?) = try await Task.detached(priority: .userInitiated) {
                let element = AX.app(pid)
                let window: AXUIElement?
                let axWindowCount: Int?
                if let values = AX.multiple(element, [kAXFocusedWindowAttribute, kAXMainWindowAttribute, kAXWindowsAttribute]) {
                    let windows = AX.decodeElements(values[2])
                    axWindowCount = windows.count
                    window = AX.decodeElement(values[0]) ?? AX.decodeElement(values[1]) ?? windows.first
                } else {
                    axWindowCount = nil
                    window = AX.element(element, kAXFocusedWindowAttribute)
                        ?? AX.element(element, kAXMainWindowAttribute)
                        ?? AX.elements(element, kAXWindowsAttribute).first
                }
                guard let window else {
                    throw MacCapError(.notFound, "\(appName) 没有窗口")
                }
                return (AXRef(element: window), pid, MacCapWindows.cgWindow(for: window, pid: pid, knownAXWindowCount: axWindowCount))
            }.value
            return (resolved.0.element, resolved.1, resolved.2)
        }
    }

    nonisolated private static func windowOf(_ element: AXUIElement) -> AXUIElement? { AX.element(element, kAXWindowAttribute) }

    private func show(_ element: AXUIElement, point: CGPoint? = nil) async {
        guard let indicator else { return }
        let ref = AXRef(element: element)
        let frame = await Task.detached(priority: .userInitiated) {
            Self.windowOf(ref.element).flatMap(AX.frame) ?? AX.frame(ref.element)
        }.value
        if let frame { indicator.highlight(frame: frame, point: point) }
    }

    // MARK: Read

    private struct TreeOut: Sendable {
        let lines: [String]
        let count: Int
        let truncated: Bool
    }

    private func tree(_ r: MacCapRequest) async throws -> Outcome {
        try requireAX()
        let (window, pid, info) = try await window(try MacCapWire.target(r))
        let maxNodes = max(1, min(r.int("maxNodes") ?? 200, 1200))
        let maxDepth = try MacCapWire.depth(r)
        let refs = self.refs
        let root = AXRef(element: window)
        let windowID = info?.id
        // AX calls block on the target app; keep them off the main thread.
        let out = await Task.detached(priority: .userInitiated) { () -> TreeOut in
            let origin = AX.frame(root.element)?.origin ?? .zero
            let renderer = AXTreeRenderer(refs: refs, pid: pid, window: windowID, origin: origin, maxNodes: maxNodes, maxDepth: maxDepth)
            renderer.render(root.element)
            return TreeOut(lines: renderer.lines, count: renderer.count, truncated: renderer.truncated)
        }.value
        var result: [String: Any] = ["tree": out.lines.joined(separator: "\n"), "nodes": out.count, "truncated": out.truncated,
                                     "pid": Int(pid), "app": NSRunningApplication(processIdentifier: pid)?.localizedName ?? ""]
        if let info { result["window"] = info.json }
        result["note"] = "坐标为窗口内坐标（点），可用于 click --win <id> x,y"
        return Outcome(result: result, effect: MacCapEffect(.l1, "ax_tree"))
    }

    private func screenshot(_ r: MacCapRequest) async throws -> Outcome {
        let target = try MacCapWire.target(r)
        let id: CGWindowID
        switch target {
        case .window(let raw):
            id = CGWindowID(raw)
        case .app:
            try requireAX()
            let (_, _, info) = try await window(target)
            guard let info else { throw MacCapError(.notFound, "找不到这个 App 当前窗口的窗口 id") }
            id = info.id
        }
        let result = try await MacCapCapture.capture(windowID: id, maxSize: try MacCapScreenshotSize.maxSize(r))
        return Outcome(result: result, effect: MacCapEffect(.l1, "screencapturekit_window"))
    }

    // MARK: Act

    nonisolated private static let pressActions = ["AXPress", "AXConfirm", "AXPick"]

    private func action(_ result: [String: Any], level: MacCapLevel, via: String,
                        verified: Bool = false, note: String = "已投递，App 的实际效果请按需用 tree 或单窗口截图确认；不要自动重试") -> Outcome {
        let effect = MacCapEffect(level, via, note: note)
        var result = result
        result["execution"] = effect.json
        result["feedback"] = ["status": verified ? "observed" : "dispatched", "verified": verified, "retrySafe": false]
        return Outcome(result: result, effect: effect)
    }

    private func click(_ r: MacCapRequest) async throws -> Outcome {
        try requireAX()
        let button = try MacCapWire.button(r)
        let count = try MacCapWire.count(r)
        let win = try MacCapWire.win(r)
        if let ref = r.string("ref") {
            let entry = try refs.lookup(ref)
            enum RefClickTarget: Sendable {
                case axAction(String)
                case windowPoint(MacCapWindows.Info, CGPoint)
            }
            let target: RefClickTarget = try await Task.detached(priority: .userInitiated) {
                _ = try Self.refWindow(entry, win: win)
                if button == .left, count == 1,
                   let name = Self.pressActions.first(where: AX.actions(entry.element).contains) {
                    return .axAction(name)
                }
                guard let id = entry.window, let info = MacCapWindows.window(id), info.pid == entry.pid,
                      let frame = AX.frame(entry.element) else {
                    throw MacCapError(.unavailable, "这个元素没有可用的后台动作或准确窗口，请你在 Mac 上点击")
                }
                let point = CGPoint(x: frame.midX - info.bounds.minX, y: frame.midY - info.bounds.minY)
                return .windowPoint(info, point)
            }.value
            try MacCapBackgroundInput.authorize(entry.pid)
            switch target {
            case .axAction(let name):
                try await perform(entry.element, name)
                await show(entry.element)
                return action(["ref": ref, "action": name], level: .l1, via: "ax_action")
            case .windowPoint(let info, let point):
                try await MacCapBackgroundInput.click(info: info, point: point, button: button, count: count)
                return action(["ref": ref, "window": Int(info.id)], level: .l2, via: "skylight_pid_window")
            }
        }
        guard let (x, y) = try MacCapWire.coordinate(r), let win else {
            throw MacCapError.usage("后台坐标点击需要 x、y 和 --win 窗口 id（可用 windows 查看）")
        }
        guard let info = await Task.detached(priority: .userInitiated, operation: {
            MacCapWindows.window(CGWindowID(win))
        }).value else {
            throw MacCapError.usage("后台坐标点击需要 x、y 和 --win 窗口 id（可用 windows 查看）")
        }
        guard x >= 0, y >= 0, x < info.bounds.width, y < info.bounds.height else {
            throw MacCapError.usage("坐标超出窗口范围")
        }
        try MacCapBackgroundInput.authorize(info.pid)
        let point = CGPoint(x: info.bounds.minX + x, y: info.bounds.minY + y)
        // 只有最上层命中的准确窗口才可用 AXPress；被遮挡时直接用按窗口投递。
        if button == .left, count == 1 {
            let hitAction: (AXRef, String)? = await Task.detached(priority: .userInitiated) {
                guard let target = MacCapWindows.axWindow(for: info) else { return nil }
                var hit: AXUIElement?
                let status = AXUIElementCopyElementAtPosition(AX.systemWide(), Float(point.x), Float(point.y), &hit)
                guard status == .success, let hit, AX.pid(hit) == info.pid,
                      Self.windowOf(hit).map({ CFEqual($0, target) }) == true,
                      let name = Self.pressActions.first(where: AX.actions(hit).contains) else { return nil }
                return (AXRef(element: hit), name)
            }.value
            if let (hit, name) = hitAction {
                try await perform(hit.element, name)
                await show(hit.element, point: point)
                return action(["x": x, "y": y, "window": win, "action": name], level: .l1, via: "ax_hit_action")
            }
        }
        try await MacCapBackgroundInput.click(info: info, point: CGPoint(x: x, y: y), button: button, count: count)
        return action(["x": x, "y": y, "window": win, "button": button.rawValue, "count": count], level: .l2, via: "skylight_pid_window")
    }

    private func press(_ r: MacCapRequest) async throws -> Outcome {
        try requireAX()
        let ref = try r.requiredString("ref")
        let entry = try refs.lookup(ref)
        let win = try MacCapWire.win(r)
        let name = r.string("action") ?? "AXPress"
        try await Task.detached(priority: .userInitiated) {
            _ = try Self.refWindow(entry, win: win)
            try MacCapBackgroundPolicy.authorizeAction(name)
            guard AX.actions(entry.element).contains(name) else {
                throw MacCapError.usage("这个元素不支持 \(name)")
            }
        }.value
        try await perform(entry.element, name)
        await show(entry.element)
        return action(["ref": ref, "action": name], level: .l1, via: "ax_action")
    }

    private func setValue(_ r: MacCapRequest) async throws -> Outcome {
        try requireAX()
        let ref = try r.requiredString("ref")
        guard let value = r.string("value") else { throw MacCapError.usage("缺少参数 value") }
        guard value.count <= MacCapLimits.maxText else { throw MacCapError(.tooLarge, "value 超过 \(MacCapLimits.maxText) 字符") }
        let entry = try refs.lookup(ref)
        let win = try MacCapWire.win(r)
        try await Task.detached(priority: .userInitiated) {
            _ = try Self.refWindow(entry, win: win)
            try MacCapInput.checkNotSecure(element: entry.element, pid: entry.pid)
            guard AX.settable(entry.element, kAXValueAttribute) else {
                throw MacCapError.usage("这个元素的值不能直接设置（试试 type）")
            }
        }.value
        try MacCapBackgroundInput.authorize(entry.pid)
        let readback: String? = try await Task.detached(priority: .userInitiated) {
            let status = AXUIElementSetAttributeValue(entry.element, kAXValueAttribute as CFString, value as CFString)
            guard status == .success else { throw MacCapError(.failed, "设置失败（AXError \(status.rawValue)）") }
            // 保留空格和空串，不能用会trim的AX.string核验文本写入。
            return AX.raw(entry.element, kAXValueAttribute) as? String
        }.value
        await show(entry.element)
        return action(["ref": ref, "value": readback ?? NSNull()], level: .l1, via: "ax_set_value", verified: readback == value,
                      note: readback == value ? "已读回目标值" : "读回值与写入不同，请观察窗口，不要自动重试")
    }

    /// Resolve an explicit type/key target: ref, coordinates, or a window.
    /// Never default to the user's frontmost app. A nil element means the
    /// target is the specified window's existing focus.
    private func inputTarget(_ r: MacCapRequest) async throws -> (pid_t, AXUIElement?, AXUIElement?, CGWindowID?) {
        let win = try MacCapWire.win(r)
        if let ref = r.string("ref") {
            let entry = try refs.lookup(ref)
            let window = try await Task.detached(priority: .userInitiated) {
                try Self.refWindow(entry, win: win).map(AXRef.init(element:))
            }.value
            return (entry.pid, entry.element, window?.element, win.map(CGWindowID.init) ?? entry.window)
        }
        if let (x, y) = try MacCapWire.coordinate(r) {
            let resolved: (pid_t, AXRef, AXRef?, CGWindowID?) = try await Task.detached(priority: .userInitiated) {
                var point = CGPoint(x: x, y: y)
                var expected: pid_t?
                var targetWindow: AXUIElement?
                if let win {
                    guard let info = MacCapWindows.window(CGWindowID(win)) else {
                        throw MacCapError(.notFound, "没有这个窗口：\(win)")
                    }
                    guard x >= 0, y >= 0, x <= info.bounds.width, y <= info.bounds.height else {
                        throw MacCapError.usage("坐标超出窗口范围")
                    }
                    point = CGPoint(x: info.bounds.minX + x, y: info.bounds.minY + y)
                    expected = info.pid
                    guard let exactWindow = MacCapWindows.axWindow(for: info) else {
                        throw MacCapError(.notFound, "窗口 \(win) 读不到准确的辅助功能窗口")
                    }
                    targetWindow = exactWindow
                }
                var hit: AXUIElement?
                let status = AXUIElementCopyElementAtPosition(AX.systemWide(), Float(point.x), Float(point.y), &hit)
                guard status == .success, let hit, let pid = AX.pid(hit) else {
                    throw MacCapError(.notFound, "坐标没有可输入的界面元素（可改用 ref）")
                }
                if let expected, pid != expected {
                    throw MacCapError(.notFound, "坐标命中的不是目标窗口")
                }
                if let targetWindow {
                    guard let hitWindow = Self.windowOf(hit), CFEqual(hitWindow, targetWindow) else {
                        throw MacCapError(.notFound, "坐标命中的是同一 App 的另一个窗口")
                    }
                }
                return (pid, AXRef(element: hit), (targetWindow ?? Self.windowOf(hit)).map(AXRef.init(element:)), win.map(CGWindowID.init))
            }.value
            return (resolved.0, resolved.1.element, resolved.2?.element, resolved.3)
        }
        if let win {
            let resolved: (pid_t, AXRef, CGWindowID) = try await Task.detached(priority: .userInitiated) {
                guard let info = MacCapWindows.window(CGWindowID(win)) else {
                    throw MacCapError(.notFound, "没有这个窗口：\(win)")
                }
                guard let window = MacCapWindows.axWindow(for: info) else {
                    throw MacCapError(.notFound, "窗口 \(win) 读不到准确的辅助功能窗口")
                }
                return (info.pid, AXRef(element: window), info.id)
            }.value
            return (resolved.0, nil, resolved.1.element, resolved.2)
        }
        throw MacCapError.usage("后台输入需要 ref 或 --win 窗口 id，不会使用你的当前前台焦点")
    }

    nonisolated private static func refWindow(_ entry: AXRefStore.Entry, win: Int?) throws -> AXUIElement? {
        let refWindow = windowOf(entry.element)
        guard let win else { return refWindow }
        guard let info = MacCapWindows.window(CGWindowID(win)),
              info.pid == entry.pid,
              let target = MacCapWindows.axWindow(for: info),
              let refWindow else {
            throw MacCapError.usage("win 与 ref 不属于同一窗口")
        }
        guard CFEqual(refWindow, target) else {
            throw MacCapError.usage("win 与 ref 不属于同一窗口")
        }
        return refWindow
    }

    nonisolated private static func windowMatches(_ element: AXUIElement, _ window: AXUIElement?) -> Bool {
        guard let window else { return true }
        guard let actual = windowOf(element) else { return false }
        return CFEqual(actual, window)
    }

    nonisolated private static func focusReadback(pid: pid_t, element: AXUIElement?,
                                                  window: AXUIElement?) -> MacCapFocusReadback? {
        let app = AX.app(pid)
        let focused: AXUIElement
        let focusedWindow: AXUIElement?
        if let values = AX.multiple(app, [kAXFocusedUIElementAttribute, kAXFocusedWindowAttribute]) {
            guard let f = AX.decodeElement(values[0]) else { return nil }
            focused = f
            focusedWindow = AX.decodeElement(values[1]) ?? windowOf(focused)
        } else {
            guard let f = AX.element(app, kAXFocusedUIElementAttribute) else { return nil }
            focused = f
            focusedWindow = AX.element(app, kAXFocusedWindowAttribute) ?? windowOf(focused)
        }
        return MacCapFocusReadback(
            frontmostPid: MacCapBackgroundInput.currentFrontmostPid(),
            focusedElementMatches: element.map { CFEqual(focused, $0) } ?? false,
            focusedWindowMatches: window.map { target in
                focusedWindow.map { CFEqual($0, target) } ?? false
            } ?? false)
    }

    private func verifyFocus(pid: pid_t, element: AXUIElement?, window: AXUIElement?, windowID: CGWindowID? = nil) async throws {
        MacCapBackgroundInput.refreshFrontmostPid()
        let elemRef = element.map(AXRef.init(element:))
        let winRef = window.map(AXRef.init(element:))
        try await Task.detached(priority: .userInitiated) {
            try Self.verifyFocusSync(pid: pid, element: elemRef?.element, window: winRef?.element, windowID: windowID)
        }.value
    }

    nonisolated private static func verifyFocusSync(pid: pid_t, element: AXUIElement?, window: AXUIElement?, windowID: CGWindowID? = nil) throws {
        guard let window else {
            throw MacCapError(.unavailable, "后台键盘需要当前桌面上未最小化的准确窗口，这一步请你在 Mac 上操作")
        }
        if let windowID {
            guard let direct = MacCapWindows.window(windowID),
                  direct.pid == pid,
                  direct.onScreen,
                  let meta = MacCapWindows.windowFrameAndTitle(window),
                  MacCapWindowMatch.frameMatches(meta.frame, direct.bounds),
                  direct.title == nil || direct.title == meta.title else {
                throw MacCapError(.unavailable, "后台键盘需要当前桌面上未最小化的准确窗口，这一步请你在 Mac 上操作")
            }
        } else {
            guard let info = MacCapWindows.cgWindow(for: window, pid: pid), info.onScreen else {
                throw MacCapError(.unavailable, "后台键盘需要当前桌面上未最小化的准确窗口，这一步请你在 Mac 上操作")
            }
        }
        guard let focused = focusReadback(pid: pid, element: element, window: window),
              MacCapInputGate.canPost(targetPid: pid, hasElement: element != nil,
                                      hasWindow: true, focus: focused) else {
            throw MacCapError(.unavailable, "目标元素或窗口没有已有输入焦点，请先用 setvalue，或请你在 Mac 上操作")
        }
    }

    private func type(_ r: MacCapRequest) async throws -> Outcome {
        try requireAX()
        guard let text = r.string("text"), !text.isEmpty else { throw MacCapError.usage("缺少参数 text") }
        guard text.count <= MacCapLimits.maxText else { throw MacCapError(.tooLarge, "text 超过 \(MacCapLimits.maxText) 字符") }
        let (pid, element, targetWindow, targetWindowID) = try await inputTarget(r)
        try MacCapBackgroundInput.authorize(pid)
        let elemRef = element.map(AXRef.init(element:))
        let winRef = targetWindow.map(AXRef.init(element:))
        try await Task.detached(priority: .userInitiated) {
            try MacCapInput.checkNotSecure(element: elemRef?.element, pid: pid)
        }.value
        // SelectedText只写已有光标位置，不能为这次请求改变App的输入焦点。
        try await verifyFocus(pid: pid, element: element, window: targetWindow, windowID: targetWindowID)
        if let elemRef {
            let canInsertText = await Task.detached(priority: .userInitiated) {
                Self.windowMatches(elemRef.element, winRef?.element) && AX.settable(elemRef.element, kAXSelectedTextAttribute)
            }.value
            if canInsertText {
                try MacCapBackgroundInput.authorize(pid)
                try await Task.detached(priority: .userInitiated) {
                    let status = AXUIElementSetAttributeValue(elemRef.element, kAXSelectedTextAttribute as CFString, text as CFString)
                    guard status == .success else { throw MacCapError(.failed, "后台文本插入未确认（AXError \(status.rawValue)），请先观察，不要自动重试") }
                }.value
                await show(elemRef.element)
                return action(["characters": text.count], level: .l1, via: "ax_insert_text")
            }
        }
        let events = try MacCapInput.textEvents(text)
        guard !events.isEmpty, events.count % 2 == 0 else { throw MacCapError(.failed, "输入事件没有成对生成") }
        return try await sendText(events, text: text, pid: pid, element: element, window: targetWindow, windowID: targetWindowID)
    }

    private func sendText(_ events: [CGEvent], text: String, pid: pid_t,
                          element: AXUIElement?, window: AXUIElement?, windowID: CGWindowID? = nil) async throws -> Outcome {
        let pairs = stride(from: 0, to: events.count, by: 2).map { (down: events[$0], up: events[$0 + 1]) }
        let elemRef = element.map(AXRef.init(element:))
        let winRef = window.map(AXRef.init(element:))
        try await MacCapBackgroundInput.post(pairs, pid: pid) {
            try MacCapInput.checkNotSecure(element: elemRef?.element, pid: pid)
            try Self.verifyFocusSync(pid: pid, element: elemRef?.element, window: winRef?.element, windowID: windowID)
        }
        return action(["characters": text.count], level: .l2, via: "pid_events")
    }

    private func key(_ r: MacCapRequest) async throws -> Outcome {
        try requireAX()
        let keys = try MacCapWire.keys(r)
        let combo = try MacCapKeyCombo.parse(keys)
        let (pid, element, targetWindow, targetWindowID) = try await inputTarget(r)
        let events = MacCapInput.keyEvents(combo)
        guard events.count == 2 else { throw MacCapError(.failed, "按键事件没有成对生成") }
        let elemRef = element.map(AXRef.init(element:))
        let winRef = targetWindow.map(AXRef.init(element:))
        try await MacCapBackgroundInput.post([(events[0], events[1])], pid: pid) {
            try MacCapInput.checkNotSecure(element: elemRef?.element, pid: pid)
            try Self.verifyFocusSync(pid: pid, element: elemRef?.element, window: winRef?.element, windowID: targetWindowID)
        }
        return action(["keys": keys], level: .l2, via: "pid_events")
    }

    private func perform(_ element: AXUIElement, _ action: String) async throws {
        try MacCapBackgroundPolicy.authorizeAction(action)
        let ref = AXRef(element: element)
        guard let pid = await Task.detached(priority: .userInitiated, operation: {
            AX.pid(ref.element)
        }).value else {
            throw MacCapError(.notFound, "目标元素所属 App 已退出")
        }
        try MacCapBackgroundInput.authorize(pid)
        let status = await Task.detached(priority: .userInitiated) {
            AXUIElementPerformAction(ref.element, action as CFString)
        }.value
        guard status == .success else { throw MacCapError(.failed, "\(action) 未确认（AXError \(status.rawValue)），请先观察，不要自动重试") }
    }
}
