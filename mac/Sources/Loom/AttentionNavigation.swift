import LoomKit
import WebKit

/// Holds a notification/shortcut target while a restored host page boots. The
/// page entry point awaits its own boot and switches the workspace before
/// focusing the exact terminal and opening that run's question drawer.
///
/// A page that is being replaced (reload, reconnect, renderer restart) can not
/// receive a target yet: `suspend()` parks delivery, the target waits, and the
/// new document's `ready()` replays it (C1-07).
@MainActor
final class AttentionNavigation {
    private weak var page: WKWebView?
    private var delivery = AttentionDelivery()
    /// A 「下一个等你处理的 Agent」 step waiting for the page (D81); `.some(nil)`
    /// says the queue is empty. A held notification target is more specific
    /// and replaces it.
    private var heldJump: AttentionTarget?? = nil

    func suspend() {
        delivery.suspend()
        page = nil
    }
    func ready(_ page: WKWebView) {
        self.page = page
        if let target = delivery.ready() { heldJump = nil; deliver(target) }
        else if let jump = heldJump { heldJump = nil; runJump(jump) }
    }

    func focus(_ target: AttentionTarget) {
        heldJump = nil
        if let target = delivery.deliver(target) { deliver(target) }
    }

    func jump(_ target: AttentionTarget?) {
        guard page != nil else { heldJump = .some(target); return }
        runJump(target)
    }

    /// FT62-04: tell the page the jumped-to question was answered. It says
    /// 「已处理」 only while the user is still on that terminal, else declines.
    func handled(_ target: AttentionTarget, remaining: Int, app: String) {
        guard let page else { AttentionCenter.shared.handledDeclined(); return }
        let info: [String: Any] = ["ws": target.ws, "run": target.run, "terminal": target.terminal, "remaining": remaining, "app": app]
        page.callAsyncJavaScript("return window.loom?.attentionHandled?.(info) === true;", arguments: ["info": info], in: nil, in: .page) { result in
            if case .success(let shown) = result, (shown as? Bool) == true { return }
            AttentionCenter.shared.handledDeclined()
        }
    }

    private func runJump(_ target: AttentionTarget?) {
        guard let page else { return }
        page.window?.deminiaturize(nil)
        page.window?.makeKeyAndOrderFront(nil)
        let value: Any = target.map {
            var fields: [String: Any] = ["hostID": $0.host.uuidString.lowercased(), "ws": $0.ws, "run": $0.run, "terminal": $0.terminal]
            if let tab = $0.tab { fields["tab"] = tab }
            return fields
        } ?? NSNull()
        page.callAsyncJavaScript("if (!window.loom?.jump) throw new Error('页面未提供「下一个等你处理的 Agent」，请更新 Argo'); return await window.loom.jump(target);",
                                 arguments: ["target": value], in: nil, in: .page) { result in
            if case .failure(let error) = result {
                AttentionCenter.shared.focusFailed("跳到下一个 Agent 失败：\(error.localizedDescription)")
            }
        }
    }

    private func deliver(_ target: AttentionTarget) {
        guard let page else { return }
        page.window?.deminiaturize(nil)
        page.window?.makeKeyAndOrderFront(nil)
        var fields = ["hostID": target.host.uuidString.lowercased(), "ws": target.ws, "run": target.run, "terminal": target.terminal, "action": target.action ?? ""]
        if let view = target.view { fields["view"] = view } // FT47-03: the overview's failed Agents
        if let tab = target.tab { fields["tab"] = tab } // B-01: open the tab the Agent waits in
        if let race = target.race { fields["race"] = race } // FT56-03: open that comparison
        let args = ["target": fields]
        page.callAsyncJavaScript("if (!window.loom?.attention) throw new Error('页面未提供 Agent 定位入口，请更新 Argo'); return await window.loom.attention(target);",
                                 arguments: args, in: nil, in: .page) { result in
            if case .failure(let error) = result {
                AttentionCenter.shared.focusFailed("打开 Agent 失败：\(error.localizedDescription)")
            }
        }
    }
}
