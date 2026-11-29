import AppKit
import SwiftUI

/// Non-modal confirmation cards in the top-right corner. The panel is
/// non-activating: it shows above other windows without taking focus from
/// the app the user is typing in, and clicking a button does not activate Loom.
@MainActor
final class MacCapCard {
    struct Choice {
        let title: String
        let value: String
        var isDefault = false
        var isDestructive = false
    }

    private let panel: NSPanel
    private var continuation: CheckedContinuation<String?, Never>?
    private var finished = false
    private var chosen: String?
    private var timer: Timer?
    private static var open: [MacCapCard] = []

    /// Shows a card; `result` is the chosen value, or nil when it timed out
    /// or was dismissed (Mac capabilities switched off, request abandoned).
    /// `countdown` shows 「N 秒后开始」 instead; the caller decides when it ends.
    init(title: String, detail: String, choices: [Choice], timeout: TimeInterval?, countdown: TimeInterval? = nil) {
        panel = NSPanel(contentRect: NSRect(x: 0, y: 0, width: 380, height: 160),
                        styleMask: [.titled, .nonactivatingPanel, .utilityWindow, .hudWindow, .fullSizeContentView],
                        backing: .buffered, defer: false)
        panel.isFloatingPanel = true
        panel.level = .floating
        panel.becomesKeyOnlyIfNeeded = true
        panel.hidesOnDeactivate = false
        panel.isReleasedWhenClosed = false
        panel.titleVisibility = .hidden
        panel.titlebarAppearsTransparent = true
        panel.collectionBehavior = [.canJoinAllSpaces, .fullScreenAuxiliary]
        panel.title = title
        let deadline = timeout.map { Date().addingTimeInterval($0) }
        let view = MacCapCardView(title: title, detail: detail, choices: choices, deadline: deadline,
                                  start: countdown.map { Date().addingTimeInterval($0) }) { [weak self] value in
            self?.finish(value)
        }
        let hosting = NSHostingView(rootView: view)
        panel.contentView = hosting
        panel.setContentSize(hosting.fittingSize)
        place()
        panel.orderFrontRegardless()
        NSAccessibility.post(element: panel, notification: .created)
        if let timeout {
            timer = Timer.scheduledTimer(withTimeInterval: timeout, repeats: false) { [weak self] _ in
                Task { @MainActor in self?.finish(nil) }
            }
        }
        Self.open.append(self)
    }

    var result: String? {
        get async {
            if finished { return chosen }
            return await withCheckedContinuation { continuation = $0 }
        }
    }

    func dismiss() { finish(nil) }

    static func dismissAll() { open.forEach { $0.dismiss() } }

    private func finish(_ value: String?) {
        guard !finished else { return }
        finished = true
        chosen = value
        timer?.invalidate()
        panel.orderOut(nil)
        Self.open.removeAll { $0 === self }
        Self.restack()
        continuation?.resume(returning: value)
        continuation = nil
    }

    /// Cards stack downwards from the top-right corner of the main screen.
    private func place() {
        guard let screen = NSScreen.main ?? NSScreen.screens.first else { return }
        let visible = screen.visibleFrame
        let below = Self.open.reduce(CGFloat(0)) { $0 + $1.panel.frame.height + 8 }
        let size = panel.frame.size
        panel.setFrameOrigin(NSPoint(x: visible.maxX - size.width - 16, y: visible.maxY - size.height - 16 - below))
    }

    private static func restack() {
        guard let screen = NSScreen.main ?? NSScreen.screens.first else { return }
        var y = screen.visibleFrame.maxY - 16
        for card in open {
            let size = card.panel.frame.size
            y -= size.height
            card.panel.setFrameOrigin(NSPoint(x: screen.visibleFrame.maxX - size.width - 16, y: y))
            y -= 8
        }
    }
}

private struct MacCapCardView: View {
    let title: String
    let detail: String
    let choices: [MacCapCard.Choice]
    let deadline: Date?
    let start: Date?
    let choose: (String) -> Void

    var body: some View {
        VStack(alignment: .leading, spacing: 10) {
            Text(title).font(.headline)
            Text(detail).font(.callout).foregroundStyle(.secondary).fixedSize(horizontal: false, vertical: true)
            if let deadline {
                TimelineView(.periodic(from: .now, by: 1)) { context in
                    let left = max(0, Int(deadline.timeIntervalSince(context.date).rounded()))
                    Text("\(left) 秒内不处理即视为拒绝").font(.caption).foregroundStyle(.tertiary)
                }
            }
            if let start {
                TimelineView(.periodic(from: .now, by: 0.5)) { context in
                    let left = max(0, Int(start.timeIntervalSince(context.date).rounded(.up)))
                    Text("\(left) 秒后开始").font(.callout.monospacedDigit().weight(.semibold))
                }
            }
            HStack {
                Spacer()
                ForEach(choices, id: \.value) { choice in
                    if choice.isDefault {
                        Button(choice.title) { choose(choice.value) }
                            .keyboardShortcut(.defaultAction)
                            .buttonStyle(.borderedProminent)
                    } else {
                        Button(choice.title, role: choice.isDestructive ? .destructive : nil) { choose(choice.value) }
                    }
                }
            }
        }
        .padding(16)
        .frame(width: 380)
        .accessibilityElement(children: .contain)
        .accessibilityLabel(title)
    }
}
