import AppKit
import Foundation
import LoomKit

/// In-process handoff between the two host windows. Only a live source
/// window can issue an offer; an invented pasteboard host/path grants nothing.
@MainActor
final class FileTransferCenter {
    static let shared = FileTransferCenter()

    typealias AlertPresenter = @MainActor (NSAlert, UUID) async -> NSApplication.ModalResponse

    private struct Connection {
        var endpoint: FileTransferEndpoint
        var supported: Bool
        var generation: UInt64
    }
    private struct Active {
        var source: UUID
        var target: UUID
        var task: Task<Void, Never>
    }
    private var connections: [UUID: Connection] = [:]
    private var nextGeneration: UInt64 = 0
    private var offers: [UUID: FileDragOffer] = [:]
    private var active: [UUID: Active] = [:]

    func connect(_ host: UUID, port: Int, token: String, supported: Bool) {
        disconnect(host)
        guard let endpoint = try? FileTransferEndpoint(port: port, token: token) else { return }
        nextGeneration &+= 1
        connections[host] = Connection(endpoint: endpoint, supported: supported, generation: nextGeneration)
    }

    func disconnect(_ host: UUID) {
        connections.removeValue(forKey: host)
        confirming.removeValue(forKey: host)
        offers = offers.filter { $0.value.host != host && $0.value.valid() }
        for item in active.values where item.source == host || item.target == host { item.task.cancel() }
    }

    func handle(_ type: String, body: [String: Any], host: UUID?, reply: @escaping ([String: Any]) -> Void) {
        switch type {
        case "fileDrag":
            offers = offers.filter { $0.value.valid() }
            guard let host, connections[host] != nil, let id = (body["drag"] as? String).flatMap(UUID.init(uuidString:)),
                  let objects = body["files"] as? [[String: Any]],
                  let data = try? JSONSerialization.data(withJSONObject: objects),
                  let files = try? JSONDecoder().decode([RemoteTransferFile].self, from: data),
                  let offer = try? FileDragOffer(id: id, host: host, files: files) else { return }
            // A single source drag is enough; retaining old offers is unnecessary.
            offers = offers.filter { $0.value.host != host }
            offers[id] = offer
        case "fileTransfer":
            guard let id = (body["id"] as? String).flatMap(UUID.init(uuidString:)), active[id] == nil else { return }
            let send: ([String: Any]) -> Void = { message in
                var message = message
                message["id"] = id.uuidString.lowercased()
                reply(message)
            }
            guard let host else {
                send(["phase": "error", "error": "目标主机不可用或已移除，请重新拖拽"])
                return
            }
            guard let sourceID = (body["source"] as? String).flatMap(UUID.init(uuidString:)),
                  let drag = (body["drag"] as? String).flatMap(UUID.init(uuidString:)),
                  let offer = offers[drag], offer.host == sourceID, offer.valid(),
                  let source = connections[sourceID], let target = connections[host] else {
                send(["phase": "error", "error": "主机未连接或拖拽已过期，请重新拖拽"])
                return
            }
            offers.removeValue(forKey: drag)
            if sourceID == host {
                send(["phase": "done", "uploaded": false, "files": offer.files.map { ["path": $0.path, "name": URL(fileURLWithPath: $0.path).lastPathComponent, "size": 0] }])
                return
            }
            guard source.supported, target.supported else {
                send(["phase": "error", "error": "两台远程都需要支持文件传输，请升级 Argo"])
                return
            }
            let task = Task {
                do {
                    let throttle = ProgressThrottle()
                    let files = try await FileTransferRelay.transfer(offer.files, from: source.endpoint, to: target.endpoint) { progress in
                        guard throttle.due() else { return }
                        Task { @MainActor in
                            guard self.active[id] != nil else { return }
                            send(["phase": progress.phase, "file": progress.file, "count": progress.count, "bytes": progress.bytes, "total": progress.total])
                        }
                    }
                    try Task.checkCancellation()
                    send(["phase": "done", "uploaded": true, "files": files.map { ["path": $0.path, "name": $0.name, "size": $0.size] }])
                } catch {
                    send(["phase": "error", "error": Task.isCancelled ? "已取消文件传输" : error.localizedDescription])
                }
                self.active.removeValue(forKey: id)
            }
            active[id] = Active(source: sourceID, target: host, task: task)
        case "fileTransferCancel":
            if let host, let id = (body["id"] as? String).flatMap(UUID.init(uuidString:)), let job = active[id], job.target == host {
                job.task.cancel()
            }
        default: break
        }
    }

    /// Hosts with a 「下载到 Mac」 or 「上传到远程」 confirmation on screen: a page
    /// cannot stack up dialogs by posting again (BG75-01).
    private var confirming: [UUID: UUID] = [:]

    /// FT3-02 「下载到 Mac」：下载消息中 host 指定的文件。Nothing is
    /// written until the user confirms on the Mac (the page alone cannot
    /// trigger a write, BG75-01); the file is quarantined by MacFileDownload;
    /// an executable one is not selected in Finder. With `dir` (FT131-03) the
    /// path is a directory saved as one zip; the sheet shows the confirmed
    /// numbers and the reply says how many entries loomd skipped.
    func download(_ body: [String: Any], host: UUID?, hostName: String,
                  presentAlert: AlertPresenter?,
                  reply: @escaping ([String: Any]) -> Void) {
        guard let id = (body["id"] as? String).flatMap(UUID.init(uuidString:)), active[id] == nil else { return }
        let send: ([String: Any]) -> Void = { message in
            var message = message
            message["id"] = id.uuidString.lowercased()
            reply(message)
        }
        guard let host, let connection = connections[host], connection.supported else {
            send(["phase": "error", "error": host == nil ? "下载缺少有效的来源主机" : "这台远程的 Argo 不支持文件下载，请升级 Argo"])
            return
        }
        guard let object = body["file"] as? [String: Any],
              let data = try? JSONSerialization.data(withJSONObject: object),
              let file = try? JSONDecoder().decode(RemoteTransferFile.self, from: data), file.valid,
              let name = MacFileDownload.fileName(file.path) else {
            send(["phase": "error", "error": "文件参数无效"])
            return
        }
        var limits: RemoteDirectoryLimits?
        if let object = body["dir"] {
            guard let data = try? JSONSerialization.data(withJSONObject: object),
                  let parsed = try? JSONDecoder().decode(RemoteDirectoryLimits.self, from: data), parsed.valid else {
                send(["phase": "error", "error": "文件夹参数无效"])
                return
            }
            limits = parsed
        }
        guard let downloads = FileManager.default.urls(for: .downloadsDirectory, in: .userDomainMask).first else {
            send(["phase": "error", "error": "找不到 Mac 的「下载」文件夹"])
            return
        }
        guard let presentAlert, confirming[host] == nil else {
            send(["phase": "error", "error": presentAlert == nil ? "Argo 窗口不可用，无法确认下载" : "上一个下载还在等你在 Mac 上确认"])
            return
        }
        let prompt = limits.map { MacFileDownload.directoryPrompt(for: name, host: hostName, limits: $0) } ?? MacFileDownload.prompt(for: name, host: hostName)
        let alert = NSAlert()
        alert.alertStyle = prompt.reveal ? .informational : .warning
        alert.messageText = prompt.title
        alert.informativeText = prompt.message
        alert.addButton(withTitle: prompt.confirm)
        alert.addButton(withTitle: "取消")
        let generation = connection.generation
        confirming[host] = id
        let task = Task { @MainActor [weak self] in
            defer { self?.active.removeValue(forKey: id) }
            let answer: NSApplication.ModalResponse
            do {
                defer {
                    if self?.confirming[host] == id {
                        self?.confirming.removeValue(forKey: host)
                    }
                }
                answer = await presentAlert(alert, host)
            }
            guard let self else { return }
            guard !Task.isCancelled, answer == .alertFirstButtonReturn else {
                send(["phase": "cancelled"])
                return
            }
            guard let current = self.connections[host], current.generation == generation, current.supported else {
                send(["phase": "error", "error": "主机已断开或重新连接，请重新下载"])
                return
            }
            do {
                var skipped = 0
                let saved: URL
                if let limits {
                    (saved, skipped) = try await MacFileDownload.saveDirectory(file, limits: limits, from: current.endpoint, into: downloads)
                } else {
                    saved = try await MacFileDownload.save(file, from: current.endpoint, into: downloads)
                }
                try Task.checkCancellation()
                if prompt.reveal { NSWorkspace.shared.activateFileViewerSelecting([saved]) }
                send(["phase": "done", "name": saved.lastPathComponent, "revealed": prompt.reveal, "skipped": skipped])
            } catch {
                send(["phase": "error", "error": Task.isCancelled ? "已取消下载" : error.localizedDescription])
            }
        }
        active[id] = Active(source: host, target: host, task: task)
    }

    /// FT59-07: a Mac path pasted as text into a remote host's terminal. The
    /// stat answers only for the exact path on this Mac's clipboard (a page
    /// cannot probe other paths) and only on a remote host's page; the local
    /// host can read the path itself.
    func pastedPath(_ body: [String: Any], host: UUID?, isLocal: Bool, reply: @escaping ([String: Any]) -> Void) {
        guard let id = (body["id"] as? String).flatMap(UUID.init(uuidString:)), let asked = body["path"] as? String else { return }
        var answer: [String: Any] = ["id": id.uuidString.lowercased(), "phase": "stat", "found": false]
        if let host, !isLocal, connections[host] != nil,
           let file = MacPastedPath.resolve(asked, clipboard: NSPasteboard.general.string(forType: .string), home: FileManager.default.homeDirectoryForCurrentUser),
           let stat = MacPastedPath.stat(file) {
            answer["found"] = true
            answer["name"] = stat.name
            answer["size"] = stat.size
            answer["max"] = MacPastedPath.maxFileBytes
        }
        reply(answer)
    }

    /// The upload the page's 「上传到远程并插入路径」 asks for. The clipboard is
    /// checked again (it may have changed since the paste) and nothing leaves
    /// the Mac until the user confirms on the Mac: the page alone cannot send
    /// a Mac file (as BG75-01 for downloads).
    func uploadPastedPath(_ body: [String: Any], host: UUID?, isLocal: Bool, hostName: String,
                          presentAlert: AlertPresenter?,
                          reply: @escaping ([String: Any]) -> Void) {
        guard let id = (body["id"] as? String).flatMap(UUID.init(uuidString:)), active[id] == nil,
              let asked = body["path"] as? String else { return }
        let send: ([String: Any]) -> Void = { message in
            var message = message
            message["id"] = id.uuidString.lowercased()
            reply(message)
        }
        guard let host else {
            send(["phase": "error", "error": "上传缺少有效的目标主机"])
            return
        }
        guard !isLocal, let connection = connections[host] else {
            send(["phase": "error", "error": isLocal ? "这台主机不需要上传 Mac 文件" : "远程未连接，无法上传 Mac 文件"])
            return
        }
        guard let file = MacPastedPath.resolve(asked, clipboard: NSPasteboard.general.string(forType: .string), home: FileManager.default.homeDirectoryForCurrentUser),
              let stat = MacPastedPath.stat(file) else {
            send(["phase": "error", "error": "剪贴板里已经不是这个文件的路径，或 Mac 上没有这个文件；没有上传"])
            return
        }
        guard stat.size <= MacPastedPath.maxFileBytes else {
            send(["phase": "error", "error": "「\(stat.name)」超过 50 MiB，没有上传"])
            return
        }
        guard let presentAlert, confirming[host] == nil else {
            send(["phase": "error", "error": presentAlert == nil ? "Argo 窗口不可用，无法确认上传" : "上一个确认还在等你在 Mac 上处理"])
            return
        }
        let alert = NSAlert()
        alert.alertStyle = .informational
        alert.messageText = "把「\(stat.name)」上传到 \(hostName)？"
        alert.informativeText = "\(file.path)（\(ByteCountFormatter.string(fromByteCount: stat.size, countStyle: .file))）\n上传后这台远程上的终端和 Agent 都能读到它。"
        alert.addButton(withTitle: "上传")
        alert.addButton(withTitle: "取消")
        let generation = connection.generation
        confirming[host] = id
        let task = Task { @MainActor [weak self] in
            defer { self?.active.removeValue(forKey: id) }
            let answer: NSApplication.ModalResponse
            do {
                defer {
                    if self?.confirming[host] == id {
                        self?.confirming.removeValue(forKey: host)
                    }
                }
                answer = await presentAlert(alert, host)
            }
            guard let self else { return }
            guard !Task.isCancelled, answer == .alertFirstButtonReturn else {
                send(["phase": "cancelled"])
                return
            }
            guard let current = self.connections[host], current.generation == generation else {
                send(["phase": "error", "error": "主机已断开或重新连接，请重新上传"])
                return
            }
            do {
                let up = try await MacPastedPath.upload(file, to: current.endpoint)
                try Task.checkCancellation()
                send(["phase": "done", "file": ["path": up.path, "name": up.name, "size": up.size]])
            } catch {
                send(["phase": "error", "error": Task.isCancelled ? "已取消上传" : error.localizedDescription])
            }
        }
        active[id] = Active(source: host, target: host, task: task)
    }

    static func script(_ message: [String: Any]) -> String {
        guard let json = BrowserFrames.encode(message) else { return "" }
        return "window.loomFileTransfer?.receive(\(json));"
    }
}
