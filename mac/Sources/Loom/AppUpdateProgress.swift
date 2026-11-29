import AppKit

/// A small transient window shown only while an update runs. It is not a
/// persistent panel: it is created on demand and closed on success or failure.
/// While downloading/verifying it carries one button: 「取消」 (C1-04). Once
/// the bundle replacement starts the button disappears; cancelling could no
/// longer undo the swap.
@MainActor
final class AppUpdateProgressPanel {
    private var window: NSPanel?
    private let label = NSTextField(labelWithString: "")
    private let bar = NSProgressIndicator()
    private let cancelButton = NSButton(title: "取消", target: nil, action: nil)
    private var onCancel: (() -> Void)?

    func show(_ text: String, progress: Double?, cancellable: Bool = false,
              onCancel: (() -> Void)? = nil) {
        if window == nil { build() }
        self.onCancel = onCancel
        setCancellable(cancellable)
        update(text, progress: progress)
        window?.center()
        window?.orderFrontRegardless()
    }

    func update(_ text: String, progress: Double?) {
        label.stringValue = text
        if let progress {
            bar.isIndeterminate = false
            bar.doubleValue = min(max(progress, 0), 1) * 100
        } else {
            bar.isIndeterminate = true
            bar.startAnimation(nil)
        }
    }

    /// False from the moment the replacement begins; the button is hidden and
    /// a click that was already in flight is ignored.
    func setCancellable(_ cancellable: Bool) {
        cancelButton.isHidden = !cancellable
        cancelButton.isEnabled = cancellable
        cancelButton.title = "取消"
        if !cancellable { onCancel = nil }
    }

    func close() {
        bar.stopAnimation(nil)
        onCancel = nil
        window?.orderOut(nil)
        window?.close()
        window = nil
    }

    @objc private func cancelTapped() {
        // One click only: the task is cancelled asynchronously and the panel
        // closes when it unwinds.
        cancelButton.isEnabled = false
        cancelButton.title = "正在取消…"
        let action = onCancel
        onCancel = nil
        action?()
    }

    private func build() {
        let panel = NSPanel(contentRect: NSRect(x: 0, y: 0, width: 420, height: 96),
                            styleMask: [.titled], backing: .buffered, defer: false)
        panel.title = "Argo 更新"
        panel.isFloatingPanel = true
        panel.level = .floating
        panel.isReleasedWhenClosed = false
        panel.hidesOnDeactivate = false
        let content = NSView(frame: panel.contentView?.bounds ?? .zero)
        label.frame = NSRect(x: 20, y: 54, width: 380, height: 22)
        label.lineBreakMode = .byTruncatingTail
        bar.frame = NSRect(x: 20, y: 24, width: 290, height: 16)
        bar.style = .bar
        bar.minValue = 0
        bar.maxValue = 100
        bar.isIndeterminate = false
        cancelButton.target = self
        cancelButton.action = #selector(cancelTapped)
        cancelButton.bezelStyle = .rounded
        cancelButton.frame = NSRect(x: 320, y: 20, width: 80, height: 24)
        cancelButton.isHidden = true
        content.addSubview(label)
        content.addSubview(bar)
        content.addSubview(cancelButton)
        panel.contentView = content
        window = panel
    }
}
