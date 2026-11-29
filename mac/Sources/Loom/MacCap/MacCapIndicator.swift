import AppKit

/// Click-through highlight over the window an agent acts on. The real
/// cursor never moves for it. MenuBarCenter owns the sole status item.
@MainActor
final class MacCapIndicator {
    private var overlay: HighlightWindow?
    private var hideWork: DispatchWorkItem?

    func stop() {
        hideWork?.cancel()
        hideWork = nil
        overlay?.orderOut(nil)
        overlay = nil
    }

    /// Outlines `frame` (global top-left coordinates, as AX and CGWindow use)
    /// and marks `point` inside it, for about a second.
    func highlight(frame: CGRect, point: CGPoint? = nil) {
        guard let primary = NSScreen.screens.first else { return }
        // Cocoa's origin is the bottom-left of the primary screen.
        let flip = { (r: CGRect) in NSRect(x: r.minX, y: primary.frame.maxY - r.maxY, width: r.width, height: r.height) }
        let window = overlay ?? HighlightWindow()
        overlay = window
        let rect = flip(frame.insetBy(dx: -3, dy: -3))
        window.setFrame(rect, display: false)
        if let point {
            window.highlight.mark = CGPoint(x: point.x - rect.minX, y: primary.frame.maxY - point.y - rect.minY)
        } else {
            window.highlight.mark = nil
        }
        window.highlight.needsDisplay = true
        window.alphaValue = 1
        window.orderFrontRegardless()
        hideWork?.cancel()
        let work = DispatchWorkItem { [weak window] in
            NSAnimationContext.runAnimationGroup({ $0.duration = 0.3; window?.animator().alphaValue = 0 },
                                                 completionHandler: { window?.orderOut(nil) })
        }
        hideWork = work
        DispatchQueue.main.asyncAfter(deadline: .now() + 1.2, execute: work)
    }
}

private final class HighlightWindow: NSPanel {
    let highlight = HighlightView()

    init() {
        super.init(contentRect: .zero, styleMask: [.borderless, .nonactivatingPanel], backing: .buffered, defer: false)
        isOpaque = false
        backgroundColor = .clear
        hasShadow = false
        ignoresMouseEvents = true
        level = .statusBar
        isReleasedWhenClosed = false
        collectionBehavior = [.canJoinAllSpaces, .transient, .ignoresCycle, .fullScreenAuxiliary]
        contentView = highlight
        setAccessibilityElement(false)
    }

    override var canBecomeKey: Bool { false }
    override var canBecomeMain: Bool { false }
}

private final class HighlightView: NSView {
    var mark: CGPoint?

    override func draw(_ dirtyRect: NSRect) {
        let accent = NSColor.controlAccentColor
        let border = NSBezierPath(roundedRect: bounds.insetBy(dx: 1.5, dy: 1.5), xRadius: 8, yRadius: 8)
        border.lineWidth = 3
        accent.withAlphaComponent(0.9).setStroke()
        border.stroke()
        guard let mark else { return }
        let dot = NSBezierPath(ovalIn: NSRect(x: mark.x - 10, y: mark.y - 10, width: 20, height: 20))
        accent.withAlphaComponent(0.35).setFill()
        dot.fill()
        accent.setStroke()
        dot.lineWidth = 2
        dot.stroke()
    }
}
