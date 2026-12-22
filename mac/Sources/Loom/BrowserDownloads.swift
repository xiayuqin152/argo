import AppKit
import LoomKit
import WebKit

/// Attachments from the local browser use WebKit's download transport and the
/// user's chosen destination. No credential or Mac path enters a wire event;
/// the server only receives name/state/byte counts for progress display.
/// Agent downloads (api.md v1.42; `agent` = the granted workspace when the
/// download started in a tab the Agent controls) skip the save panel: the
/// file goes to a private temp directory, `onAgentFile` streams it to the dev
/// machine, and the directory is removed either way.
@MainActor
final class BrowserDownloads: NSObject, WKDownloadDelegate {
    private struct Entry {
        let download: WKDownload
        let id: String
        let tab: String
        let agent: String?
        /// BG75-01: the page that started it, named in the executable question.
        let origin: URL?
        let promptTag = UUID()
        var cancelled = false
        var name = ""
        var expected: Int64 = 0
        var started = false
        var lastReceived: Int64 = -1
        var lastTotal: Int64 = -1
        var dir: URL?
        /// What WebKit writes: the Agent's temp file, or the user's hidden
        /// partial file next to target (BG109-01).
        var file: URL?
        /// The user's download: where it goes once finished, and whether the
        /// save panel's 「替换」 allows overwriting it.
        var target: URL?
        var replacing = false
        /// The partial file carries com.apple.quarantine already.
        var marked = false
        /// Why this side stopped an Agent download (size, revoke).
        var failure: String?
    }

    private weak var window: NSWindow?
    private let sheetPrompts: SheetPromptQueue<NSApplication.ModalResponse>
    private let promptTag = UUID()
    private let inheritedPromptTags: Set<UUID>
    private var promptEpoch: UInt = 0
    private var active: [ObjectIdentifier: Entry] = [:]
    private var closed = false
    private var sequence = 0
    private var timer: Timer?
    private let onEvent: ((BrowserDownloadNotice) -> Void)?
    private let onAgentFile: ((BrowserDownloadNotice, URL, String) async throws -> Void)?
    /// Finished Agent downloads being streamed to the dev machine.
    private var uploads: [String: (workspace: String, dir: URL?, task: Task<Void, Never>)] = [:]
    /// Agent uploads cancelled explicitly via the user's 「取消」 action.
    private var cancelledUploads: Set<String> = []
    /// B-07: no save panel unless the user asked for one; B-08: where each
    /// finished user download is, for the row's actions.
    private let settings = BrowserDownloadSettings()
    private(set) var finished = BrowserFinishedDownloads()

    init(window: NSWindow?,
         sheetPrompts: SheetPromptQueue<NSApplication.ModalResponse>,
         promptTags: Set<UUID> = [],
         onEvent: ((BrowserDownloadNotice) -> Void)? = nil,
         onAgentFile: ((BrowserDownloadNotice, URL, String) async throws -> Void)? = nil) {
        self.window = window
        self.sheetPrompts = sheetPrompts
        self.inheritedPromptTags = promptTags
        self.onEvent = onEvent
        self.onAgentFile = onAgentFile
        super.init()
    }

    /// A download from `tab` still receiving or waiting for its save panel (FT65-02).
    func running(tab: String) -> Bool { active.values.contains { $0.tab == tab } }

    func attach(_ download: WKDownload, tab: String, agent: String? = nil, origin: URL? = nil) {
        guard !closed else { download.cancel { _ in }; return }
        sequence += 1
        active[ObjectIdentifier(download)] = Entry(download: download, id: "d\(sequence)", tab: tab, agent: agent, origin: origin)
        download.delegate = self
    }

    /// The grant moved away from these downloads' workspace (revoke, expiry,
    /// another workspace, disconnect): stop them; none reaches the dev machine.
    func cancelAgent(keeping workspace: String) {
        for (key, entry) in active where entry.agent.map({ !BrowserGrant.scope(workspace, covers: $0) }) ?? false {
            active[key]?.failure = BrowserAgentDownload.revoked
            entry.download.cancel { _ in }
        }
        for (id, upload) in uploads where !BrowserGrant.scope(workspace, covers: upload.workspace) {
            upload.task.cancel()
            uploads[id] = nil
        }
    }

    func download(_ download: WKDownload, decideDestinationUsing response: URLResponse,
                  suggestedFilename: String, completionHandler: @escaping @MainActor @Sendable (URL?) -> Void) {
        let key = ObjectIdentifier(download)
        guard !closed, var entry = active[key] else { completionHandler(nil); return }
        // BG109-01: the name it gets on disk, which the question below is about.
        entry.name = BrowserAgentDownload.fileName(suggestedFilename)
        entry.expected = max(0, response.expectedContentLength)
        active[key] = entry
        if entry.agent != nil {
            agentDestination(key, entry, completionHandler)
            return
        }
        // BG75-01: a file that runs code when opened needs the user's yes first.
        guard BrowserDownloadSafety.needsConfirmation(entry.name) else {
            userDestination(key, entry, completionHandler)
            return
        }
        // No window to ask in: not saved.
        guard let window else { completionHandler(nil); return }
        let text = BrowserDownloadSafety.confirmation(entry.name, source: entry.origin?.host.map { "网页 \($0)" } ?? "网页")
        let alert = NSAlert()
        alert.messageText = text.title
        alert.informativeText = text.detail
        alert.addButton(withTitle: "取消")
        alert.addButton(withTitle: "仍要下载")
        alert.alertStyle = .warning
        let entryTag = entry.promptTag
        let startEpoch = promptEpoch
        Task { @MainActor [weak self, weak window] in
            guard let self, let window, !self.closed,
                  self.promptEpoch == startEpoch,
                  let activeEntry = self.active[key], !activeEntry.cancelled else {
                completionHandler(nil)
                return
            }
            let response = await self.presentAlert(alert, on: window, tag: entryTag)
            guard !self.closed, self.promptEpoch == startEpoch,
                  response == .alertSecondButtonReturn,
                  let current = self.active[key], !current.cancelled else {
                completionHandler(nil)
                return
            }
            self.userDestination(key, current, completionHandler)
        }
    }

    /// The user's own download: ~/Downloads, or the save panel when asked for.
    private func userDestination(_ key: ObjectIdentifier, _ entry: Entry, _ completionHandler: @escaping @MainActor @Sendable (URL?) -> Void) {
        if !settings.askLocation, let dir = FileManager.default.urls(for: .downloadsDirectory, in: .userDomainMask).first {
            // The free name is picked when it is kept (MacFileDownload.keep),
            // so two downloads of one name, in any case, never collide.
            start(key, entry, target: dir.appendingPathComponent(entry.name), replacing: false, completionHandler)
            return
        }
        guard let window else { completionHandler(nil); return }
        let panel = NSSavePanel()
        panel.nameFieldStringValue = entry.name
        panel.canCreateDirectories = true
        let entryTag = entry.promptTag
        let startEpoch = promptEpoch
        Task { @MainActor [weak self, weak window] in
            guard let self, let window, !self.closed,
                  self.promptEpoch == startEpoch,
                  let activeEntry = self.active[key], !activeEntry.cancelled else {
                completionHandler(nil)
                return
            }
            let result = await self.presentSavePanel(panel, on: window, tag: entryTag)
            guard !self.closed, self.promptEpoch == startEpoch,
                  result == .OK, let url = panel.url,
                  let current = self.active[key], !current.cancelled else {
                completionHandler(nil)
                return
            }
            self.start(key, current, target: url, replacing: true, completionHandler)
        }
    }

    /// BG109-01: WebKit writes a hidden partial file next to target (WKDownload
    /// will not write onto an existing file, so it cannot be marked before
    /// the first bytes); poll() marks it as soon as it exists.
    private func start(_ key: ObjectIdentifier, _ entry: Entry, target: URL, replacing: Bool,
                       _ completionHandler: @escaping @MainActor @Sendable (URL?) -> Void) {
        var entry = entry
        entry.target = target
        entry.replacing = replacing
        entry.name = target.lastPathComponent
        let partial = MacFileDownload.partialFile(in: target.deletingLastPathComponent())
        entry.file = partial
        entry.started = true
        active[key] = entry
        emit(entry, state: "inProgress", received: 0, total: entry.expected)
        startTimer()
        completionHandler(partial)
    }

    /// An Agent download goes to a private temp directory, no save panel.
    private func agentDestination(_ key: ObjectIdentifier, _ entry: Entry, _ completionHandler: @escaping (URL?) -> Void) {
        var entry = entry
        if let reason = BrowserAgentDownload.overLimit(expected: entry.expected, received: 0) {
            entry.failure = reason
            active[key] = entry
            completionHandler(nil)
            return
        }
        let dir = FileManager.default.temporaryDirectory.appendingPathComponent("argo-agent-download-" + UUID().uuidString, isDirectory: true)
        do {
            try FileManager.default.createDirectory(at: dir, withIntermediateDirectories: false, attributes: [.posixPermissions: 0o700])
        } catch {
            entry.failure = "无法创建 Mac 临时目录：\(error.localizedDescription)"
            active[key] = entry
            completionHandler(nil)
            return
        }
        let file = dir.appendingPathComponent(BrowserAgentDownload.fileName(entry.name))
        entry.dir = dir
        entry.file = file
        entry.started = true
        active[key] = entry
        emit(entry, state: "inProgress", received: 0, total: entry.expected)
        startTimer()
        completionHandler(file)
    }

    func downloadDidFinish(_ download: WKDownload) {
        let key = ObjectIdentifier(download)
        guard let entry = active.removeValue(forKey: key) else { return }
        let progress = download.progress
        let received = max(0, progress.completedUnitCount), total = max(entry.expected, progress.totalUnitCount)
        stopTimerIfIdle()
        if let aborted = BrowserAgentDownload.abortedFinishDisposition(
            isAgent: entry.agent != nil,
            cancelled: entry.cancelled,
            failure: entry.failure
        ) {
            sheetPrompts.abort(tag: entry.promptTag)
            if entry.agent != nil {
                Self.removeDir(entry.dir)
            } else if let partial = entry.file {
                try? FileManager.default.removeItem(at: partial)
            }
            emit(entry, state: aborted.state, received: received, total: total, error: aborted.error)
            return
        }
        if let workspace = entry.agent, let file = entry.file {
            finishAgent(entry, workspace: workspace, file: file, received: received, total: total)
            return
        }
        var done = entry
        if let partial = entry.file, let target = entry.target {
            // BG75-01: marked as downloaded, so Gatekeeper checks it when opened.
            // An unmarked file is not left in the user's folder.
            do {
                let file = try MacFileDownload.keep(partial, as: target.lastPathComponent, in: target.deletingLastPathComponent(), replacing: entry.replacing)
                done.name = file.lastPathComponent
                finished.add(entry.id, file)
            } catch {
                emit(entry, state: "failed", received: received, total: total, error: "没能保存到「\(target.deletingLastPathComponent().lastPathComponent)」，已删除：\(error.localizedDescription)")
                return
            }
        }
        emit(done, state: "completed", received: received, total: total)
    }

    /// The row's 「取消」 for a download still running.
    func cancel(id: String) {
        for (key, var entry) in active where entry.id == id {
            entry.cancelled = true
            active[key] = entry
            sheetPrompts.abort(tag: entry.promptTag)
            entry.download.cancel { _ in }
        }
        if let upload = uploads.removeValue(forKey: id) {
            cancelledUploads.insert(id)
            upload.task.cancel()
        }
    }

    /// The row's ✕: the page forgets it; so does this list.
    func forget(id: String) { finished.remove(id) }

    /// Streams a finished Agent download to the dev machine, which records
    /// it as completed; a failure is reported here. The temp directory goes
    /// either way.
    private func finishAgent(_ entry: Entry, workspace: String, file: URL, received: Int64, total: Int64) {
        let dir = entry.dir
        let size = (try? FileManager.default.attributesOfItem(atPath: file.path)[.size] as? NSNumber)?.int64Value ?? received
        if let reason = BrowserAgentDownload.overLimit(expected: 0, received: size) {
            Self.removeDir(dir)
            emit(entry, state: "failed", received: size, total: total, error: reason)
            return
        }
        let notice = BrowserDownloadNotice(id: entry.id, tab: entry.tab, name: entry.name, state: "inProgress",
                                           received: size, total: size, agent: true)
        let task = Task { @MainActor [weak self] in
            defer { Self.removeDir(dir) }
            var failure: String?
            var cancelled = false
            do {
                try Task.checkCancellation()
                guard let upload = self?.onAgentFile else { throw LoomError.message("本地浏览器连接已结束") }
                try await upload(notice, file, workspace)
            } catch is CancellationError {
                cancelled = true
            } catch {
                if Task.isCancelled {
                    cancelled = true
                } else {
                    failure = "传到远程失败：\(error.localizedDescription)"
                }
            }
            guard let self else { return }
            self.uploads[entry.id] = nil
            let userCancelled = self.cancelledUploads.remove(entry.id) != nil
            if cancelled {
                failure = BrowserAgentDownload.uploadCancellationError(userCancelled: userCancelled)
            }
            if let failure { self.emit(entry, state: "failed", received: size, total: size, error: failure) }
        }
        uploads[entry.id] = (workspace, dir, task)
    }

    private static func removeDir(_ dir: URL?) {
        guard let dir else { return }
        do { try FileManager.default.removeItem(at: dir) } catch {
            let nsError = error as NSError
            if (nsError.domain == NSCocoaErrorDomain && nsError.code == NSFileNoSuchFileError)
                || (nsError.domain == NSPOSIXErrorDomain && nsError.code == Int(POSIXError.ENOENT.rawValue)) {
                return
            }
            NSLog("Argo: Agent 下载临时目录清理失败 %@: %@", dir.path, error.localizedDescription)
        }
    }

    func download(_ download: WKDownload, didFailWithError error: Error, resumeData: Data?) {
        let key = ObjectIdentifier(download)
        let entry = active.removeValue(forKey: key)
        if let entry { sheetPrompts.abort(tag: entry.promptTag) }
        stopTimerIfIdle()
        if let entry, entry.agent != nil {
            Self.removeDir(entry.dir)
            let cancelled = entry.cancelled || (error as NSError).code == NSURLErrorCancelled
            emit(entry, state: "failed", received: max(0, entry.download.progress.completedUnitCount),
                 total: max(entry.expected, entry.download.progress.totalUnitCount),
                 error: entry.failure ?? (cancelled ? "下载已取消" : "网页下载失败：\(error.localizedDescription)"))
            return
        }
        // The user's hidden partial file goes with the download.
        if let partial = entry?.file { try? FileManager.default.removeItem(at: partial) }
        guard !closed else { return }
        if let entry, let failure = entry.failure {
            emit(entry, state: "failed", received: max(0, entry.download.progress.completedUnitCount),
                 total: max(entry.expected, entry.download.progress.totalUnitCount), error: failure)
            return
        }
        if let entry {
            emit(entry, state: "canceled", received: max(0, entry.download.progress.completedUnitCount),
                 total: max(entry.expected, entry.download.progress.totalUnitCount))
        }
        guard entry?.cancelled != true, (error as NSError).code != NSURLErrorCancelled, let window else { return }
        let alert = NSAlert()
        alert.messageText = "网页下载失败"
        alert.informativeText = error.localizedDescription
        let startEpoch = promptEpoch
        Task { @MainActor [weak self, weak window] in
            guard let self, let window, !self.closed, self.promptEpoch == startEpoch else { return }
            _ = await self.presentAlert(alert, on: window)
        }
    }

    func cancelPrompts() {
        promptEpoch &+= 1
        sheetPrompts.abort(tag: promptTag)
    }

    func close() {
        closed = true
        timer?.invalidate(); timer = nil
        cancelPrompts()
        for entry in active.values {
            entry.download.cancel { _ in }
            Self.removeDir(entry.dir)
            if entry.agent == nil, let partial = entry.file { try? FileManager.default.removeItem(at: partial) }
        }
        active.removeAll()
        for upload in uploads.values {
            upload.task.cancel()
            Self.removeDir(upload.dir)
        }
        uploads.removeAll()
        cancelledUploads.removeAll()
    }

    private func startTimer() {
        guard timer == nil else { return }
        let pollTimer = Timer(timeInterval: 0.5, repeats: true) { [weak self] _ in
            Task { @MainActor in self?.poll() }
        }
        timer = pollTimer
        timer?.tolerance = 0.05 // MAC-12: 10 % of the interval
        RunLoop.main.add(pollTimer, forMode: .common)
    }

    private func stopTimerIfIdle() {
        guard !active.values.contains(where: \.started) else { return }
        timer?.invalidate(); timer = nil
    }

    private func poll() {
        guard !closed else { return }
        var pending = false
        for key in Array(active.keys) {
            guard var entry = active[key], entry.started else { continue }
            pending = true
            let progress = entry.download.progress
            let received = max(0, progress.completedUnitCount)
            let total = max(entry.expected, progress.totalUnitCount)
            if entry.agent != nil, entry.failure == nil, let reason = BrowserAgentDownload.overLimit(expected: 0, received: received) {
                active[key]?.failure = reason
                entry.download.cancel { _ in }
                continue
            }
            // BG109-01: the user's partial file is marked as soon as WebKit
            // creates it; one that cannot be marked stops the download.
            if entry.agent == nil, !entry.marked, entry.failure == nil, let partial = entry.file,
               FileManager.default.fileExists(atPath: partial.path) {
                do {
                    try MacQuarantine.mark(partial)
                    entry.marked = true
                    active[key] = entry
                } catch {
                    active[key]?.failure = "无法把文件标记为下载文件，已停止：\(error.localizedDescription)"
                    entry.download.cancel { _ in }
                    continue
                }
            }
            guard received != entry.lastReceived || total != entry.lastTotal else { continue }
            entry.lastReceived = received
            entry.lastTotal = total
            active[key] = entry
            emit(entry, state: "inProgress", received: received, total: total)
        }
        if !pending { stopTimerIfIdle() }
    }

    private func emit(_ entry: Entry, state: String, received: Int64, total: Int64, error: String? = nil) {
        guard !closed else { return }
        onEvent?(BrowserDownloadNotice(id: entry.id, tab: entry.tab, name: entry.name,
                                       state: state, received: received, total: total,
                                       agent: entry.agent != nil, error: error))
    }

    private func promptTags(_ extra: UUID? = nil) -> Set<UUID> {
        var tags = inheritedPromptTags
        tags.insert(promptTag)
        if let extra { tags.insert(extra) }
        return tags
    }

    private func presentAlert(_ alert: NSAlert, on window: NSWindow, tag: UUID? = nil) async -> NSApplication.ModalResponse {
        await sheetPrompts.run(
            tags: promptTags(tag),
            cancelledResponse: .abort,
            present: { [weak self, weak window] handle in
                guard let self, !self.closed, let window else {
                    handle.finish(.abort)
                    return
                }
                alert.beginSheetModal(for: window) { response in
                    MainActor.assumeIsolated { handle.finish(response) }
                }
            },
            dismiss: { [weak window, weak alert] in
                guard let sheet = alert?.window else { return }
                if let parent = sheet.sheetParent ?? window {
                    parent.endSheet(sheet, returnCode: .abort)
                }
            }
        )
    }

    private func presentSavePanel(_ panel: NSSavePanel, on window: NSWindow, tag: UUID? = nil) async -> NSApplication.ModalResponse {
        await sheetPrompts.run(
            tags: promptTags(tag),
            cancelledResponse: .abort,
            present: { [weak self, weak window] handle in
                guard let self, !self.closed, let window else {
                    handle.finish(.abort)
                    return
                }
                panel.beginSheetModal(for: window) { response in
                    MainActor.assumeIsolated { handle.finish(response) }
                }
            },
            dismiss: { [weak panel] in
                panel?.cancel(nil)
            }
        )
    }
}

/// B-12: the 「从远程选择…」 button in a page's NSOpenPanel. Clicking it
/// closes the panel and records that the user wants a dev-machine file.
@MainActor
final class BrowserRemoteChoice: NSObject {
    private(set) var chosen = false
    private var close: (() -> Void)?

    func button(close: @escaping () -> Void) -> NSView {
        self.close = close
        let b = NSButton(title: "从远程选择…", target: self, action: #selector(pick))
        b.bezelStyle = .rounded
        let box = NSView(frame: NSRect(x: 0, y: 0, width: 220, height: 40))
        b.frame = NSRect(x: 12, y: 6, width: 196, height: 28)
        box.addSubview(b)
        return box
    }

    @objc private func pick() {
        chosen = true
        close?()
    }
}
