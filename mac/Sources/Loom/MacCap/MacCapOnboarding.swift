import AppKit
import ApplicationServices
import CoreGraphics
import SwiftUI

/// The one-time guide shown the first time Mac capabilities are switched
/// on: macOS only lets the user grant Accessibility and Screen Recording in
/// System Settings, so Loom opens the right page and watches for the grant.
/// Input Monitoring is never requested.
@MainActor
enum MacCapOnboarding {
    private static let doneKey = "loom.maccap.onboarded"
    private static var window: NSWindow?
    private static var closeObserver: NSObjectProtocol?
    private static var activeObserver: NSObjectProtocol?
    private static var model: OnboardingModel?

    static var done: Bool { UserDefaults.standard.bool(forKey: doneKey) }

    static func showIfNeeded() {
        if !done || !MacCapPermissions.accessibility || !MacCapPermissions.screenRecording { show() }
    }

    static func show() {
        if let window {
            model?.refresh()
            window.makeKeyAndOrderFront(nil)
            NSApp.activate(ignoringOtherApps: true)
            return
        }
        let state = OnboardingModel()
        let view = OnboardingView(model: state) { close() }
        let window = NSWindow(contentViewController: NSHostingController(rootView: view))
        window.title = "开启 Mac 能力需要的系统权限"
        window.styleMask = [.titled, .closable]
        window.isReleasedWhenClosed = false
        window.center()
        self.window = window
        self.model = state
        state.startPollingIfNeeded()
        closeObserver = NotificationCenter.default.addObserver(forName: NSWindow.willCloseNotification, object: window, queue: .main) { [weak window] _ in
            MainActor.assumeIsolated {
                guard let window else { return }
                teardown(closing: window)
            }
        }
        activeObserver = NotificationCenter.default.addObserver(forName: NSApplication.didBecomeActiveNotification, object: nil, queue: .main) { _ in
            MainActor.assumeIsolated {
                model?.refresh()
            }
        }
        window.makeKeyAndOrderFront(nil)
        NSApp.activate(ignoringOtherApps: true)
    }

    private static func close() {
        UserDefaults.standard.set(true, forKey: doneKey)
        if let current = window {
            current.close()
            teardown(closing: current)
        }
    }

    private static func teardown(closing: NSWindow) {
        guard closing === window else { return }
        UserDefaults.standard.set(true, forKey: doneKey)
        model?.stop()
        model = nil
        if let closeObserver { NotificationCenter.default.removeObserver(closeObserver) }
        closeObserver = nil
        if let activeObserver { NotificationCenter.default.removeObserver(activeObserver) }
        activeObserver = nil
        closing.contentViewController = nil
        window = nil
    }
}

@MainActor
private final class OnboardingModel: ObservableObject {
    @Published var accessibility = MacCapPermissions.accessibility
    @Published var screen = MacCapPermissions.screenRecording
    private var timer: Timer?

    func startPollingIfNeeded() {
        guard !accessibility || !screen else {
            stop()
            return
        }
        guard timer == nil else { return }
        let t = Timer(timeInterval: 1.0, repeats: true) { [weak self] _ in
            MainActor.assumeIsolated { self?.refresh() }
        }
        t.tolerance = 0.25
        RunLoop.main.add(t, forMode: .common)
        timer = t
    }

    func refresh() {
        let nextAX = MacCapPermissions.accessibility
        let nextSR = MacCapPermissions.screenRecording
        if nextAX != accessibility || nextSR != screen {
            accessibility = nextAX
            screen = nextSR
            NotificationCenter.default.post(name: MacCapPermissions.didChangeNotification, object: nil)
        }
        if nextAX && nextSR {
            stop()
        } else if timer == nil {
            startPollingIfNeeded()
        }
    }

    func stop() {
        timer?.invalidate()
        timer = nil
    }
}

enum MacCapPermissions {
    static let didChangeNotification = Notification.Name("Argo.MacCapPermissions.didChange")

    static var accessibility: Bool { AXIsProcessTrusted() }
    static var screenRecording: Bool { CGPreflightScreenCaptureAccess() }

    static func openAccessibility() {
        // Adds Loom to the list (unchecked) so the user only has to tick it.
        let options = [kAXTrustedCheckOptionPrompt.takeUnretainedValue() as String: true] as CFDictionary
        _ = AXIsProcessTrustedWithOptions(options)
        open("x-apple.systempreferences:com.apple.preference.security?Privacy_Accessibility")
    }

    static func openScreenRecording() {
        _ = CGRequestScreenCaptureAccess()
        open("x-apple.systempreferences:com.apple.preference.security?Privacy_ScreenCapture")
    }

    private static func open(_ raw: String) {
        if let url = URL(string: raw) { NSWorkspace.shared.open(url) }
    }
}

private struct OnboardingView: View {
    @ObservedObject var model: OnboardingModel
    let finish: () -> Void

    var body: some View {
        let accessibility = model.accessibility
        let screen = model.screen
        VStack(alignment: .leading, spacing: 16) {
            Text("远程上的 Agent 将可以操作这台 Mac").font(.title3.weight(.semibold))
            Text("文件、剪贴板、通知和打开网址不需要额外权限。读取窗口内容、点按按钮需要「辅助功能」；截取窗口画面需要「屏幕录制」。只能由你在系统设置里勾选 Argo，勾选后这里会自动变成已授予。")
                .font(.callout).foregroundStyle(.secondary).fixedSize(horizontal: false, vertical: true)
            row("辅助功能", detail: "读取界面元素、点按按钮、填写文本框", granted: accessibility, open: MacCapPermissions.openAccessibility)
            row("屏幕录制", detail: "截取单个窗口（被遮挡也能截）", granted: screen, open: MacCapPermissions.openScreenRecording)
            Text("当前 Argo：\(Bundle.main.bundleURL.path)")
                .font(.caption).foregroundStyle(.secondary).textSelection(.enabled)
            if !accessibility || !screen {
                Text("系统设置已打开权限而这里仍未生效时，退出并重新打开这份 Argo；若列表保留了旧副本，移除旧项并添加上面的应用路径。")
                    .font(.caption).foregroundStyle(.secondary).fixedSize(horizontal: false, vertical: true)
            }
            Text("远程上同一用户的任何进程都能调用 argo mac；Agent 读网页时也可能被诱导去读文件。总开关就是这条边界，不用时随时用菜单栏或 ⌃⌥⌘⎋ 一键全关。")
                .font(.caption).foregroundStyle(.secondary).fixedSize(horizontal: false, vertical: true)
            HStack {
                Spacer()
                Button(accessibility && screen ? "完成" : "稍后再说", action: finish).keyboardShortcut(.defaultAction)
            }
        }
        .padding(20)
        .frame(width: 520)
    }

    private func row(_ title: String, detail: String, granted: Bool, open: @escaping () -> Void) -> some View {
        HStack(spacing: 12) {
            Image(systemName: granted ? "checkmark.circle.fill" : "circle")
                .foregroundStyle(granted ? Color.green : Color.secondary)
                .accessibilityHidden(true)
            VStack(alignment: .leading, spacing: 2) {
                Text(title).font(.body.weight(.medium))
                Text(detail).font(.caption).foregroundStyle(.secondary)
            }
            Spacer()
            if granted {
                Text("已授予").foregroundStyle(.green)
            } else {
                Button("打开系统设置", action: open)
            }
        }
        .accessibilityElement(children: .combine)
        .accessibilityValue(granted ? "已授予" : "未授予")
    }
}
