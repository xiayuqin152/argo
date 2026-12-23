import AppKit
import LoomKit

/// 「在 Mac 上打开」 (docs/api.md): the AppKit side of LoomKit/OpenInApp.swift.
/// It looks up the user's installed apps, reads the user's ssh config, and
/// launches a command with an argument array. It never installs anything and
/// never composes a shell command from page input.
enum OpenInAppService {
    /// The user's custom apps, shared by every host and window on this Mac.
    static let customDefaultsKey = "loom.openInApps.custom"

    // MARK: catalog

    static func catalog() -> [OpenInApp] {
        var apps: [OpenInApp] = OpenInAppPreset.all.map { preset in
            let bundle = MacAppLocation.applicationURL(bundleIdentifiers: preset.bundleIdentifiers, names: preset.bundleNames)
            var command: String?
            if let bundle, let inside = preset.bundleCLI {
                let path = bundle.appendingPathComponent(inside).path
                if FileManager.default.isExecutableFile(atPath: path) { command = path }
            }
            if command == nil { command = MacAppLocation.commandURL(preset.cliNames)?.path }
            return OpenInApp(id: preset.id, label: preset.label, command: command,
                             installed: bundle != nil || command != nil, remote: preset.remote)
        }
        apps.append(OpenInAppFinder.entry)
        for custom in loadCustom() {
            let command = resolve(custom.command)
            apps.append(OpenInApp(id: custom.id, label: custom.label, command: command,
                                  installed: command != nil,
                                  remote: OpenInAppCustomRules.remoteStyle(command: custom.command),
                                  custom: true))
        }
        return apps
    }

    static func parseDrafts(_ drafts: [[String: Any]]) -> [OpenInAppCustomDraft] {
        drafts.prefix(OpenInAppCustomRules.maxApps + 1).map { row in
            OpenInAppCustomDraft(label: row["label"] as? String ?? "", command: row["command"] as? String ?? "")
        }
    }

    private static let defaultsLock = NSLock()

    /// Replaces the custom list with the settings page's drafts. The whole list
    /// is validated before anything is stored: a bad row never half-saves.
    static func save(drafts: [OpenInAppCustomDraft]) throws -> [OpenInApp] {
        try defaultsLock.withLock {
            let list = try OpenInAppCustomRules.normalize(drafts, keeping: loadCustomUnlocked())
            let data = try JSONEncoder().encode(list)
            UserDefaults.standard.set(data, forKey: customDefaultsKey)
        }
        return catalog()
    }

    static func save(drafts: [[String: Any]]) throws -> [OpenInApp] {
        try save(drafts: parseDrafts(drafts))
    }

    static func loadCustom() -> [OpenInAppCustom] {
        defaultsLock.withLock { loadCustomUnlocked() }
    }

    private static func loadCustomUnlocked() -> [OpenInAppCustom] {
        guard let data = UserDefaults.standard.data(forKey: customDefaultsKey),
              let stored = try? JSONDecoder().decode([OpenInAppCustom].self, from: data) else { return [] }
        let drafts = stored.prefix(OpenInAppCustomRules.maxApps).map { OpenInAppCustomDraft(label: $0.label, command: $0.command) }
        return (try? OpenInAppCustomRules.normalize(drafts, keeping: stored)) ?? []
    }

    /// A bare command is looked up in the usual install folders (GUI apps have
    /// no login shell PATH); an absolute one must be executable.
    static func resolve(_ command: String) -> String? {
        let text = (command.trimmingCharacters(in: .whitespacesAndNewlines) as NSString).expandingTildeInPath
        guard !text.isEmpty, !text.contains(where: { $0.isWhitespace }) else { return nil }
        if text.hasPrefix("/") { return FileManager.default.isExecutableFile(atPath: text) ? text : nil }
        return MacAppLocation.commandURL([text])?.path
    }

    // MARK: open

    static func open(appID: String, paths rawPaths: [String], line: Int?, hostID: UUID) async throws {
        let apps = catalog()
        guard let app = apps.first(where: { $0.id == appID }) else {
            throw OpenInAppFailure(kind: .usage, message: "未知的外部 App：\(appID)")
        }
        guard app.installed else {
            throw OpenInAppFailure(kind: .notFound, message: "本地没有找到 \(app.label)：请先安装，或在设置 › 外部 App 里换一个命令")
        }
        let host: LoomHost? = await MainActor.run { HostStore.shared.host(hostID) }
        guard let host else { throw OpenInAppFailure(kind: .notFound, message: "找不到这台主机（可能已删除）；刷新后再试") }
        // `~` is this Mac's home only for a local host; a remote path is passed
        // to the editor unchanged (the ssh host expands it, not this Mac).
        let paths = try validPaths(rawPaths, expandHome: host.isLocal)

        if app.id == OpenInAppFinder.id {
            guard host.isLocal else {
                throw OpenInAppFailure(kind: .denied, message: "Finder 只能打开本地（这台 Mac）上的路径；远程工作区请用 VS Code / Cursor 的 Remote-SSH 或 Zed 的 SSH")
            }
            try await reveal(paths)
            return
        }

        var alias: String?
        if !host.isLocal {
            guard app.remote != nil else {
                throw OpenInAppFailure(kind: .denied, message: "\(app.label) 不支持通过 SSH 打开远程路径；请用 VS Code、Cursor 或 Zed")
            }
            let entries = try await sshEntries()
            guard let destination = remoteDestination(for: host) else {
                throw OpenInAppFailure(kind: .usage, message: "主机「\(host.displayName)」没有地址，无法用 Remote-SSH 打开；重新配对后再试")
            }
            guard let found = SSHConfig.alias(for: destination.host, entries: entries) else {
                throw OpenInAppFailure(kind: .usage, message: aliasMessage(host: host, destination: destination))
            }
            alias = destination.user.map { "\($0)@\(found)" } ?? found
        }

        if let command = app.command {
            let plan = OpenInAppPlanner.launch(command: command, paths: paths, line: line, remote: app.remote, alias: alias)
            try await run(plan)
            return
        }
        // Installed as a bundle with no usable CLI (e.g. a preset whose bundle
        // layout changed): launch it with the same argument array through
        // NSWorkspace, which still hands a cold start its arguments.
        guard let bundle = bundleURL(for: app) else {
            throw OpenInAppFailure(kind: .notFound, message: "本地没有找到 \(app.label)：请先安装，或在设置 › 外部 App 里换一个命令")
        }
        let arguments = OpenInAppPlanner.arguments(paths: paths, line: line, remote: app.remote, alias: alias)
        guard !arguments.isEmpty else {
            throw OpenInAppFailure(kind: .denied, message: "\(app.label) 不支持通过 SSH 打开远程路径；请用 VS Code、Cursor 或 Zed")
        }
        try await openApplication(bundle, arguments: arguments)
    }

    static func bundleURL(for app: OpenInApp) -> URL? {
        if let preset = OpenInAppPreset.all.first(where: { $0.id == app.id }) {
            return MacAppLocation.applicationURL(bundleIdentifiers: preset.bundleIdentifiers, names: preset.bundleNames)
        }
        return nil
    }

    static func validPaths(_ raw: [String], expandHome: Bool) throws -> [String] {
        guard (1...16).contains(raw.count) else {
            throw OpenInAppFailure(kind: .usage, message: "要打开的路径个数不对")
        }
        var out: [String] = []
        for text in raw {
            let path = expandHome ? (text as NSString).expandingTildeInPath : text
            guard path.utf8.count <= 4096, !path.contains("\0"), path.hasPrefix("/") else {
                throw OpenInAppFailure(kind: .usage, message: "路径必须是绝对路径：\(text.prefix(120))")
            }
            if !out.contains(path) { out.append(path) }
        }
        guard !out.isEmpty else { throw OpenInAppFailure(kind: .usage, message: "要打开的路径是空的") }
        return out
    }

    // MARK: remote host → ssh destination

    /// The ssh destination Argo already knows for this host: a paired host's
    /// gateway address, else a pre-v1.14 host's saved target. The user never
    /// types the host again; only the alias has to exist in their config.
    static func remoteDestination(for host: LoomHost) -> (host: String, user: String?)? {
        let address = host.address.trimmingCharacters(in: .whitespacesAndNewlines)
        if !address.isEmpty { return (address, nil) }
        let first = host.target.split(whereSeparator: { $0.isWhitespace }).first.map(String.init) ?? ""
        guard !first.isEmpty, !first.hasPrefix("-"), first.utf8.count <= 300 else { return nil }
        if let at = first.lastIndex(of: "@") {
            let user = String(first[..<at])
            let hostName = String(first[first.index(after: at)...])
            guard !hostName.isEmpty else { return nil }
            // The user becomes part of `user@alias` on the ssh destination, so
            // it must be an ssh user name, not arbitrary text.
            let validUser = (1...64).contains(user.utf8.count) && user.allSatisfy { $0.isLetter || $0.isNumber || $0 == "." || $0 == "_" || $0 == "-" }
            return (hostName, validUser ? user : nil)
        }
        return (first, nil)
    }

    static func aliasMessage(host: LoomHost, destination: (host: String, user: String?)) -> String {
        let user = destination.user.map { "\n  User \($0)" } ?? ""
        return "SSH 配置里没有指向 \(destination.host) 的别名。在 ~/.ssh/config 里加上：\nHost <别名>\n  HostName \(destination.host)\(user)\n保存后再试。主机信息取自 Argo 已配对的「\(host.displayName)」，不用重填。"
    }

    static func sshEntries() async throws -> [SSHConfig.Entry] {
        try await Task.detached(priority: .userInitiated) { try SSHConfigFiles.load() }.value
    }

    // MARK: launching

    static func run(_ plan: OpenInAppLaunch) async throws {
        try Task.checkCancellation()
        guard FileManager.default.isExecutableFile(atPath: plan.executable) else {
            throw OpenInAppFailure(kind: .notFound, message: "命令不可执行：\(plan.executable)")
        }
        let process = Process()
        process.executableURL = URL(fileURLWithPath: plan.executable)
        process.arguments = plan.arguments
        var environment = ProcessInfo.processInfo.environment
        // GUI apps inherit the launchd PATH, which lacks the places users
        // install CLIs; the command itself is resolved from those places too.
        environment["PATH"] = (environment["PATH"].map { $0 + ":" } ?? "")
            + "/usr/local/bin:/opt/homebrew/bin:/usr/bin:/bin:/usr/sbin:/sbin"
        process.environment = environment
        let errorPipe = Pipe()
        process.standardError = errorPipe
        process.standardOutput = FileHandle.nullDevice
        process.standardInput = FileHandle.nullDevice
        let errors = ErrorCollector()
        var launched = false
        errorPipe.fileHandleForReading.readabilityHandler = { handle in
            let chunk = handle.availableData
            if chunk.isEmpty {
                handle.readabilityHandler = nil
                return
            }
            errors.append(chunk)
        }
        defer {
            if launched && process.isRunning {
                errorPipe.fileHandleForReading.readabilityHandler = { handle in
                    if handle.availableData.isEmpty {
                        handle.readabilityHandler = nil
                    }
                }
            } else {
                errorPipe.fileHandleForReading.readabilityHandler = nil
            }
        }
        do {
            try process.run()
            launched = true
            try? errorPipe.fileHandleForWriting.close()
        } catch {
            errorPipe.fileHandleForReading.readabilityHandler = nil
            throw OpenInAppFailure(kind: .failed, message: "无法启动 \(plan.executable)：\(error.localizedDescription)")
        }
        let deadline = Date().addingTimeInterval(8)
        while process.isRunning && Date() < deadline && !Task.isCancelled {
            do {
                try await Task.sleep(nanoseconds: 50_000_000)
            } catch {
                break
            }
        }
        try Task.checkCancellation()
        guard !process.isRunning else { return } // a long-running launcher: it started
        errorPipe.fileHandleForReading.readabilityHandler = nil
        if process.terminationStatus != 0 {
            let text = errors.text.prefix(600)
            throw OpenInAppFailure(kind: .failed, message: "打开失败（退出码 \(process.terminationStatus)）" + (text.isEmpty ? "" : "：\(text)"))
        }
    }

    static func openApplication(_ url: URL, arguments: [String]) async throws {
        let config = NSWorkspace.OpenConfiguration()
        config.activates = true
        config.addsToRecentItems = false
        config.arguments = arguments
        try await withCheckedThrowingContinuation { (continuation: CheckedContinuation<Void, Error>) in
            NSWorkspace.shared.openApplication(at: url, configuration: config) { _, error in
                if let error {
                    continuation.resume(throwing: OpenInAppFailure(kind: .failed, message: "打开失败：\(error.localizedDescription)"))
                } else {
                    continuation.resume()
                }
            }
        }
    }

    static func reveal(_ paths: [String]) async throws {
        var files: [URL] = []
        var directories: [URL] = []
        for path in paths {
            let url = URL(fileURLWithPath: path).resolvingSymlinksInPath()
            var isDirectory: ObjCBool = false
            guard FileManager.default.fileExists(atPath: url.path, isDirectory: &isDirectory) else {
                throw OpenInAppFailure(kind: .notFound, message: "不存在：\(path)")
            }
            if OpenInAppFinder.shouldReveal(path: url.path, isDirectory: isDirectory.boolValue) { files.append(url) }
            else { directories.append(url) }
        }
        await MainActor.run {
            // A folder opens in Finder; a file is revealed and selected in its
            // folder, the macOS meaning of 「在 Finder 中显示」.
            if !files.isEmpty { NSWorkspace.shared.activateFileViewerSelecting(files) }
            for directory in directories { NSWorkspace.shared.open(directory) }
        }
    }

    /// Small thread-safe buffer for a child's stderr while it runs.
    private final class ErrorCollector: @unchecked Sendable {
        private let lock = NSLock()
        private var data = Data()
        func append(_ chunk: Data) {
            guard !chunk.isEmpty else { return }
            lock.lock(); defer { lock.unlock() }
            if data.count < 8192 { data.append(chunk.prefix(8192 - data.count)) }
        }
        var text: String {
            lock.lock(); defer { lock.unlock() }
            return String(decoding: data, as: UTF8.self).trimmingCharacters(in: .whitespacesAndNewlines)
        }
    }
}
