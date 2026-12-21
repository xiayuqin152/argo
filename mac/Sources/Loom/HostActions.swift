import AppKit
import LoomKit
import SwiftUI

/// What the page asks the shell to do for a host: connect it, reconnect it, pair
/// it (again), add a new one, edit or remove one. The page shows every host in
/// one window and has the buttons; only the shell has the keychain, the pairing
/// and the connections. Pairing, editing and removing open as sheets of the Argo
/// window, so nothing leaves the window the user is in.
@MainActor
final class HostActions {
    static let shared = HostActions()

    private var sheet: NSWindow?
    private weak var sheetParent: NSWindow?
    private var sheetID: UInt64 = 0
    private var sheetClosing = false
    private var sheetCloseObserver: NSObjectProtocol?
    private var afterDismiss: (() -> Void)?

    private init() {}

    /// `host` is the saved host the message named, nil for "add" (and for a host
    /// the window does not show, which no action may act on).
    func perform(_ op: String, host id: UUID?, window: NSWindow?) {
        let session = id.flatMap { HostSessionCenter.shared.existingSession($0) }
        switch op {
        case "connect":
            // A host left alone at launch because connecting would ask the user
            // (keychain): this click is the one interactive attempt.
            if let session, case .stopped = session.core.state { session.manualReconnect() }
            else { session?.startIfNeeded() }
        case "reconnect", "upgrade":
            // Older pages may still call reconnect "upgrade". Both actions
            // start a connection cycle against the service already installed.
            session?.manualReconnect()
        case "add":
            pair(existing: nil, window: window)
        case "pair":
            guard let id, let host = HostStore.shared.host(id), !host.isLocal else { return }
            pair(existing: host, window: window)
        case "edit":
            guard let id, let host = HostStore.shared.host(id), !host.isLocal else { return }
            edit(host, window: window)
        case "remove":
            guard let id, let host = HostStore.shared.host(id), !host.isLocal else { return }
            confirmRemove(host, window: window)
        default:
            break
        }
    }

    /// The page lists usable hosts. Keep the archive's unreadable entries and
    /// explicit recovery actions available from the same manage-hosts command.
    func showArchiveRecovery(window: NSWindow?) {
        let store = HostStore.shared
        guard store.isReadOnly || !store.unreadable.isEmpty || store.recoveryNotice != nil else { return }
        present(on: window) { close in HostArchiveRecoveryView(close: close) }
    }

    // MARK: Pairing

    private func pair(existing: LoomHost?, window: NSWindow?) {
        guard writable(window) else { return }
        present(on: window, host: existing?.id) { close in
            PairingSheet(existing: existing) { saved, isExisting in
                // A host that was already saved (paired again) must restart with
                // its fresh pairing credentials even if an old tunnel or connect
                // pass is still active. A new host connects as soon as its
                // session is created.
                if let session = HostSessionCenter.shared.existingSession(saved.id) {
                    if isExisting {
                        session.reconnectAfterRepair()
                    } else if !session.isConnecting, !session.isOnline {
                        session.manualReconnect()
                    }
                }
                close()
            } cancel: {
                close()
            }
        }
    }

    private func edit(_ host: LoomHost, window: NSWindow?) {
        guard writable(window) else { return }
        present(on: window, host: host.id) { close in
            HostEditor(host: host) { saved, credentialsChanged in
                if credentialsChanged {
                    HostSessionCenter.shared.existingSession(saved.id)?.reconnectForCredentialsChange()
                }
                close()
            } repair: { [weak self, weak window] in
                self?.dismissSheet { [weak self, weak window] in
                    guard let self, let window, let current = HostStore.shared.host(host.id) else { return }
                    self.pair(existing: current, window: window)
                }
            } cancel: {
                close()
            }
        }
    }

    private func presentAlert(
        _ alert: NSAlert,
        on window: NSWindow,
        host: UUID? = nil,
        onFinish: (@MainActor (NSApplication.ModalResponse) -> Void)? = nil
    ) async -> NSApplication.ModalResponse {
        if let controller = window.windowController as? LoomWindowController {
            return await controller.presentAlert(alert, host: host, onFinish: onFinish)
        }
        let response: NSApplication.ModalResponse = await withCheckedContinuation { continuation in
            alert.beginSheetModal(for: window) { response in
                MainActor.assumeIsolated { continuation.resume(returning: response) }
            }
        }
        onFinish?(response)
        return response
    }

    private func writable(_ window: NSWindow?) -> Bool {
        guard HostStore.shared.isReadOnly, let window else { return true }
        let alert = NSAlert()
        alert.alertStyle = .warning
        alert.messageText = "远程列表现在是只读的"
        alert.informativeText = HostStore.shared.storageError ?? "保存远程的文件不可写，请检查后重启 Argo。"
        alert.addButton(withTitle: "好")
        Task { @MainActor [weak self, weak window] in
            guard let self, let window else { return }
            _ = await self.presentAlert(alert, on: window)
        }
        return false
    }

    // MARK: Removing

    private func confirmRemove(_ host: LoomHost, window: NSWindow?) {
        guard let window, writable(window) else { return }
        let alert = NSAlert()
        alert.alertStyle = .warning
        alert.messageText = "删除「\(host.displayName)」？"
        alert.informativeText = "删除这台远程的连接配置、本地凭据存储里的设备凭据，以及这台 Mac 上保存的布局、浏览器 Cookie、登录态、浏览历史、网页缩放、浏览器设置、Mac 能力授权和 Mac 能力审计日志。远程上的 Argo、终端和文件不受影响。远程上可用 argo devices revoke 撤销这台 Mac。"
        alert.addButton(withTitle: "删除")
        alert.addButton(withTitle: "取消")
        alert.buttons.first?.hasDestructiveAction = true
        Task { @MainActor [weak self, weak window] in
            guard let self, let window, HostStore.shared.host(host.id) != nil else { return }
            _ = await self.presentAlert(alert, on: window, host: host.id) { [weak self, weak window] response in
                guard response == .alertFirstButtonReturn else { return }
                guard HostStore.shared.host(host.id) != nil else { return }
                AppDelegate.shared?.removeHost(host.id)
                HostStore.shared.delete(host.id) { [weak self, weak window] failures in
                    guard let self, let window, !failures.isEmpty else { return }
                    let failure = NSAlert()
                    failure.alertStyle = .warning
                    failure.messageText = "「\(host.displayName)」已删除，但本地数据没有全部清理"
                    failure.informativeText = failures.joined(separator: "\n")
                    failure.addButton(withTitle: "好")
                    Task { @MainActor [weak self, weak window] in
                        guard let self, let window else { return }
                        _ = await self.presentAlert(failure, on: window)
                    }
                }
            }
        }
    }

    // MARK: Sheets

    /// One sheet at a time; `close` ends it. `close` reads the sheet from here
    /// instead of capturing the window: capturing it would make a cycle through
    /// the hosting view. Closing the parent window or finishing `beginSheet`
    /// always clears the slot so a later sheet is never locked out.
    private func present<Content: View>(
        on window: NSWindow?,
        host: UUID? = nil,
        _ content: (@escaping () -> Void) -> Content
    ) {
        guard let window, sheet == nil else { return }
        sheetID &+= 1
        let id = sheetID
        sheetClosing = false
        afterDismiss = nil
        let close: () -> Void = { [weak self] in
            self?.dismissSheet(id: id)
        }
        let hosting = NSHostingController(rootView: content(close))
        let created = NSWindow(contentViewController: hosting)
        created.styleMask = [.titled]
        created.isReleasedWhenClosed = false
        sheet = created
        sheetParent = window
        sheetCloseObserver = NotificationCenter.default.addObserver(
            forName: NSWindow.willCloseNotification,
            object: window,
            queue: .main
        ) { [weak self] _ in
            MainActor.assumeIsolated {
                self?.handleParentWindowClose(id: id)
            }
        }
        if let controller = window.windowController as? LoomWindowController {
            Task { @MainActor [weak self, weak controller] in
                guard let self, self.sheetID == id, self.sheet === created else { return }
                guard let controller else {
                    self.finishSheet(id: id, runAfterDismiss: false)
                    return
                }
                if let host, HostStore.shared.host(host) == nil {
                    self.finishSheet(id: id, runAfterDismiss: false)
                    return
                }
                let response = await controller.presentSheet(created, host: host) { [weak self] response in
                    self?.finishSheet(id: id, runAfterDismiss: response != .abort)
                }
                self.finishSheet(id: id, runAfterDismiss: response != .abort)
            }
            return
        }
        window.beginSheet(created) { [weak self] _ in
            MainActor.assumeIsolated {
                self?.finishSheet(id: id, runAfterDismiss: true)
            }
        }
    }

    private func dismissSheet(id: UInt64? = nil, then: (() -> Void)? = nil) {
        if let id, id != sheetID { return }
        guard let panel = sheet, !sheetClosing else { return }
        sheetClosing = true
        if let then { afterDismiss = then }
        if let parent = panel.sheetParent ?? sheetParent {
            parent.endSheet(panel)
        } else {
            finishSheet(id: sheetID, runAfterDismiss: true)
        }
    }

    private func handleParentWindowClose(id: UInt64) {
        guard sheetID == id, let panel = sheet else { return }
        let parent = panel.sheetParent ?? sheetParent
        finishSheet(id: id, runAfterDismiss: false)
        if let parent {
            parent.endSheet(panel, returnCode: .abort)
        } else {
            panel.orderOut(nil)
        }
    }

    private func finishSheet(id: UInt64, runAfterDismiss: Bool) {
        guard sheetID == id, sheet != nil else { return }
        if let observer = sheetCloseObserver {
            NotificationCenter.default.removeObserver(observer)
            sheetCloseObserver = nil
        }
        let next = runAfterDismiss ? afterDismiss : nil
        afterDismiss = nil
        sheet = nil
        sheetParent = nil
        sheetClosing = false
        next?()
    }
}

/// The recovery controls from the former native connection page. The archive
/// still owns backup, read-only and data-preservation rules.
private struct HostArchiveRecoveryView: View {
    let close: () -> Void
    @ObservedObject private var store = HostStore.shared

    var body: some View {
        VStack(alignment: .leading, spacing: 16) {
            Text("远程列表").font(.title2.weight(.semibold))
            if let error = store.storageError {
                Text(error)
                    .font(.callout)
                    .foregroundStyle(.red)
                    .fixedSize(horizontal: false, vertical: true)
                if store.canResetList {
                    Button("备份并重置远程列表", role: .destructive, action: store.backupAndReset)
                }
            } else if let notice = store.recoveryNotice {
                Text(notice)
                    .font(.callout)
                    .foregroundStyle(.secondary)
                    .fixedSize(horizontal: false, vertical: true)
            }
            if !store.unreadable.isEmpty {
                ScrollView {
                    VStack(alignment: .leading, spacing: 12) {
                        ForEach(Array(store.unreadable.enumerated()), id: \.offset) { index, entry in
                            HStack(alignment: .top, spacing: 8) {
                                VStack(alignment: .leading, spacing: 2) {
                                    Text(entry.name).font(.callout.weight(.medium))
                                    Text(entry.reason).font(.caption).foregroundStyle(.secondary)
                                        .fixedSize(horizontal: false, vertical: true)
                                }
                                Spacer()
                                if !entry.newer {
                                    Button("删除这条记录", role: .destructive) { store.removeUnreadable(at: index) }
                                        .disabled(store.isReadOnly)
                                }
                            }
                            .accessibilityElement(children: .combine)
                        }
                    }
                }
                .frame(maxHeight: 300)
            }
            HStack {
                Spacer()
                Button("完成", action: close).keyboardShortcut(.cancelAction)
            }
        }
        .padding(24)
        .frame(width: 520)
    }
}
