import AppKit
import ImageIO
import LoomKit
import UniformTypeIdentifiers
import WebKit

/// The user picks an element on a tab to send to an Agent (toolbar 选取元素,
/// api.md 2026-11-02). A native overlay above the page draws the highlight
/// and takes the mouse, so the page gets no hover, click or style change;
/// the page is only read through __loomAgent.pickAt/pickInfo in the
/// loom-agent content world. Esc or the toolbar button ends it.
@MainActor
final class BrowserPickSession {
    enum Outcome {
        case picked(BrowserDesignSelection)
        case cancelled
        case failed(String)
    }

    let tab: String
    let ws: String
    private weak var view: LoomBrowserView?
    private let overlay = BrowserPickOverlay()
    private var pending: CGPoint?
    private var hovering = false
    private var finished = false
    private let done: (BrowserPickSession, Outcome) -> Void

    init(view: LoomBrowserView, ws: String, done: @escaping (BrowserPickSession, Outcome) -> Void) {
        self.view = view
        tab = view.tabID
        self.ws = ws
        self.done = done
        overlay.onHover = { [weak self] p in self?.hover(p) }
        overlay.onPick = { [weak self] p in self?.pick(p) }
        overlay.onCancel = { [weak self] in self?.finish(.cancelled) }
        overlay.onScroll = { [weak self] event in
            guard let self, let view = self.view else { return }
            view.scrollWheel(with: event)
            self.hover(self.overlay.lastPoint)
        }
    }

    func start() {
        guard let view else { return }
        overlay.frame = view.bounds
        overlay.autoresizingMask = [.width, .height]
        view.addSubview(overlay)
        view.window?.makeFirstResponder(overlay)
    }

    /// Ends without reporting (the controller already knows why).
    func stop() {
        finished = true
        overlay.removeFromSuperview()
    }

    private func finish(_ outcome: Outcome) {
        guard !finished else { return }
        stop()
        done(self, outcome)
    }

    private var zoom: CGFloat {
        guard let view else { return 1 }
        return max(0.01, view.pageZoom * view.magnification)
    }

    /// Hover points are coalesced: one page call in flight, then the latest.
    private func hover(_ point: NSPoint?) {
        guard let point, !finished else { return }
        pending = CGPoint(x: point.x / zoom, y: point.y / zoom)
        guard !hovering else { return }
        hovering = true
        Task { @MainActor in
            defer { hovering = false }
            while let p = pending, !finished {
                pending = nil
                let at = try? await call(p, info: false)
                guard !finished else { return }
                let r = (at?["rect"] as? [NSNumber])?.map { CGFloat($0.doubleValue) }
                if let r, r.count == 4 {
                    overlay.show(NSRect(x: r[0] * zoom, y: r[1] * zoom, width: r[2] * zoom, height: r[3] * zoom),
                                 label: at?["label"] as? String ?? "")
                } else {
                    overlay.show(nil, label: "")
                }
            }
        }
    }

    private func pick(_ point: NSPoint) {
        guard !finished else { return }
        let css = CGPoint(x: point.x / zoom, y: point.y / zoom)
        overlay.isEnabled = false
        Task { @MainActor in
            do {
                let raw = try await call(css, info: true)
                guard !finished else { return }
                guard let raw, let decoded = BrowserDesignPickRaw.decode(raw) else {
                    overlay.isEnabled = true
                    return // nothing under the pointer: keep picking
                }
                guard var selection = BrowserDesignSelection(raw: decoded, tab: tab) else {
                    finish(.failed("只能选取 http/https 网页里的元素"))
                    return
                }
                await screenshot(&selection)
                finish(.picked(selection))
            } catch {
                finish(.failed((error as? BrowserError)?.message ?? error.localizedDescription))
            }
        }
    }

    /// The element's visible part as a PNG; a pick without one still works.
    private func screenshot(_ selection: inout BrowserDesignSelection) async {
        guard let view, selection.rect.isUsable else {
            selection.screenshotError = "元素没有可见区域，未附带截图"
            return
        }
        let r = selection.rect
        var rect = NSRect(x: r.x * zoom, y: r.y * zoom, width: r.width * zoom, height: r.height * zoom)
        if !view.isFlipped { rect.origin.y = view.bounds.height - rect.maxY }
        rect = rect.intersection(view.bounds)
        guard !rect.isNull, rect.width >= 1, rect.height >= 1 else {
            selection.screenshotError = "元素不在可见区域，未附带截图"
            return
        }
        let config = WKSnapshotConfiguration()
        config.rect = rect
        config.afterScreenUpdates = true
        config.snapshotWidth = NSNumber(value: Double(rect.width))
        let cg: CGImage?
        do {
            let image = try? await view.takeSnapshot(configuration: config, timeout: 5.0)
            cg = image?.cgImage(forProposedRect: nil, context: nil, hints: nil)
        }
        guard let cg else {
            selection.screenshotError = "元素截图失败"
            return
        }
        guard let png = await Task.detached(priority: .userInitiated, operation: { () -> Data? in
            autoreleasepool {
                let out = NSMutableData()
                guard let dest = CGImageDestinationCreateWithData(out, UTType.png.identifier as CFString, 1, nil) else {
                    return nil
                }
                CGImageDestinationAddImage(dest, cg, nil)
                guard CGImageDestinationFinalize(dest) else { return nil }
                return out as Data
            }
        }).value else {
            selection.screenshotError = "元素截图失败"
            return
        }
        if png.count > 4 * 1024 * 1024 {
            selection.screenshotError = "元素截图超过 4 MiB，未附带"
            return
        }
        selection.screenshot = png
    }

    /// pickAt (box and label) or pickInfo (details) at a main-viewport
    /// point, through iframes of any origin (api.md v1.42).
    private func call(_ p: CGPoint, info: Bool) async throws -> [String: Any]? {
        guard let view else { throw BrowserError("not_found", "标签已关闭") }
        do {
            return try await BrowserPageFrames(view: view, timeout: { 5.0 }).pick(p.x, p.y, info: info)
        } catch is BrowserFrameStale {
            return nil // the frame under the pointer changed: the next move asks again
        }
    }
}

/// Covers the page while picking: crosshair cursor, highlight box with a
/// tag/size label, Esc to leave. Scrolling still reaches the page.
final class BrowserPickOverlay: NSView {
    var onHover: ((NSPoint) -> Void)?
    var onPick: ((NSPoint) -> Void)?
    var onCancel: (() -> Void)?
    var onScroll: ((NSEvent) -> Void)?
    var isEnabled = true
    private(set) var lastPoint: NSPoint?
    private var box: NSRect?
    private var label = ""
    private var tracking: NSTrackingArea?

    override var isFlipped: Bool { true }
    override var acceptsFirstResponder: Bool { true }
    override func acceptsFirstMouse(for event: NSEvent?) -> Bool { true }

    override func updateTrackingAreas() {
        super.updateTrackingAreas()
        if let tracking { removeTrackingArea(tracking) }
        let area = NSTrackingArea(rect: .zero, options: [.mouseMoved, .cursorUpdate, .activeAlways, .inVisibleRect], owner: self)
        addTrackingArea(area)
        tracking = area
    }

    override func cursorUpdate(with event: NSEvent) { NSCursor.crosshair.set() }

    override func mouseMoved(with event: NSEvent) {
        let p = convert(event.locationInWindow, from: nil)
        lastPoint = p
        if isEnabled { onHover?(p) }
    }

    override func mouseDown(with event: NSEvent) {
        guard isEnabled else { return }
        onPick?(convert(event.locationInWindow, from: nil))
    }

    override func rightMouseDown(with event: NSEvent) {}
    override func otherMouseDown(with event: NSEvent) {}
    override func scrollWheel(with event: NSEvent) { onScroll?(event) }

    override func keyDown(with event: NSEvent) {
        if event.keyCode == 53 { onCancel?() } // Esc
    }
    override func cancelOperation(_ sender: Any?) { onCancel?() }

    func show(_ rect: NSRect?, label: String) {
        box = rect
        self.label = label
        needsDisplay = true
    }

    override func draw(_ dirtyRect: NSRect) {
        guard let box else { return }
        NSColor.controlAccentColor.withAlphaComponent(0.18).setFill()
        box.fill()
        let border = NSBezierPath(rect: box.insetBy(dx: 0.5, dy: 0.5))
        border.lineWidth = 1
        NSColor.controlAccentColor.setStroke()
        border.stroke()
        guard !label.isEmpty else { return }
        let attrs: [NSAttributedString.Key: Any] = [
            .font: NSFont.monospacedSystemFont(ofSize: 11, weight: .medium),
            .foregroundColor: NSColor.white,
        ]
        let text = NSAttributedString(string: label, attributes: attrs)
        let size = text.size()
        var chip = NSRect(x: box.minX, y: box.minY - size.height - 6, width: size.width + 10, height: size.height + 4)
        if chip.minY < 0 { chip.origin.y = min(box.maxY + 2, bounds.height - chip.height) }
        chip.origin.x = max(0, min(chip.minX, bounds.width - chip.width))
        NSColor.controlAccentColor.setFill()
        NSBezierPath(roundedRect: chip, xRadius: 3, yRadius: 3).fill()
        text.draw(at: NSPoint(x: chip.minX + 5, y: chip.minY + 2))
    }
}
