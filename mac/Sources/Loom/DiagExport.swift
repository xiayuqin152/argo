import AppKit
import LoomKit
import OSLog

/// 导出诊断包… (FT27-01): from the 体检 window or the page's command palette
/// (bridge `diagBundle`). Every paired host's `GET /api/diag/bundle` over its
/// own gateway connection (it must work when the tunnel is what broke), the
/// local Mac runtime's through its port, this process's unified log, and the
/// page script errors; saved as one zip in 「下载」 and selected in Finder.
@MainActor
final class DiagExportCenter: ObservableObject {
    static let shared = DiagExportCenter()

    /// The range sheet in the 体检 window.
    @Published var sheet = false
    @Published private(set) var running = false
    /// The last export's result, shown under the 体检 buttons until the next.
    @Published private(set) var status = ""

    /// The palette entry: bring up 体检 with the range sheet.
    func request() {
        DoctorWindow.show()
        sheet = true
    }

    func export(range: TimeInterval) {
        guard !running else { return }
        // Read at the click, not when the sheet opened: the window ends now,
        // and a host paired or removed meanwhile is what gets exported.
        let now = Date()
        let since = now.addingTimeInterval(-range)
        let hosts = HostStore.shared.hosts.filter { $0.isPaired || $0.isLocal }
        // Only a running local session: exporting never starts one.
        let local = HostSessionCenter.shared.all.first(where: \.isLocal)
        let localAccess = local.flatMap { session in session.token.map { (port: session.localPort, token: $0) } }
        running = true
        status = "正在打包诊断包…"
        Task {
            let parts = await withTaskGroup(of: (Int, DiagHostPart).self) { group in
                for (i, host) in hosts.enumerated() {
                    group.addTask { (i, await Self.part(host, since: since, local: host.isLocal ? localAccess : nil)) }
                }
                var out: [(Int, DiagHostPart)] = []
                for await part in group { out.append(part) }
                return out.sorted { $0.0 < $1.0 }.map(\.1)
            }
            let result = await Task.detached(priority: .userInitiated) { () -> Result<URL, Error> in
                Result {
                    let downloads = try FileManager.default.url(for: .downloadsDirectory, in: .userDomainMask, appropriateFor: nil, create: true)
                    return try DiagBundleWriter(masker: DiagMasker(homes: [NSHomeDirectory()]))
                        .save(hosts: parts, shellLog: Self.shellLog(since: since), files: Self.pageErrorFiles(),
                              shell: Self.shellDescription, since: since, now: now, downloads: downloads)
                }
            }.value
            switch result {
            case .success(let url):
                status = "已保存到「下载」：\(url.lastPathComponent)"
                NSWorkspace.shared.activateFileViewerSelecting([url])
            case .failure(let error):
                status = "导出诊断包失败：\(error.localizedDescription)"
            }
            running = false
        }
    }

    nonisolated private static func part(_ host: LoomHost, since: Date, local: (port: Int, token: String)?) async -> DiagHostPart {
        let path = DiagBundle.path(since: since)
        do {
            if host.isLocal {
                guard let local else { throw LoomError.message("本地 Argo 没有在运行") }
                var request = URLRequest(url: URL(string: "http://127.0.0.1:\(local.port)\(path)")!, timeoutInterval: 90)
                request.setValue("Bearer \(local.token)", forHTTPHeaderField: "Authorization")
                let (data, response) = try await Health.session.data(for: request)
                let code = (response as? HTTPURLResponse)?.statusCode ?? 0
                guard code == 200 else { throw DiagBundle.failure(code: code, body: data) }
                return DiagHostPart(name: host.displayName, result: .success(data))
            }
            guard let token = try DeviceTokenStore.read(host.id) else {
                throw LoomError.message("本地凭据存储里没有这台远程的设备凭据，请重新配对")
            }
            let tailcatAddress: String?
            if host.transport == .tailcat {
                guard let address = try TailcatCredentialStore.read(host.id) else {
                    throw LoomError.message("本地凭据存储里没有 Tailcat 凭据，请编辑远程并粘贴 argo tailcat code 的连接码")
                }
                tailcatAddress = address
            } else {
                tailcatAddress = nil
            }
            let raw = try await DoctorGateway.fetch(host: host, token: token, path: path,
                                                    maxBytes: DiagBundle.maxResponseBytes, seconds: 90, what: "诊断包",
                                                    tailcatAddress: tailcatAddress)
            return DiagHostPart(name: host.displayName, result: .success(try DiagBundle.decode(raw)))
        } catch {
            return DiagHostPart(name: host.displayName, result: .failure(error))
        }
    }

    /// This process's own unified-log lines (the shell's NSLog: tunnel
    /// heartbeats, wake recovery, page hangs). Bounded to the newest 20 000.
    nonisolated private static func shellLog(since: Date) -> [DiagShellLogLine] {
        guard let store = try? OSLogStore(scope: .currentProcessIdentifier),
              let entries = try? store.getEntries(at: store.position(date: since)) else {
            return [DiagShellLogLine(date: Date(), category: "diag", message: "无法读取本进程的系统日志")]
        }
        var lines: [DiagShellLogLine] = []
        for case let entry as OSLogEntryLog in entries {
            lines.append(DiagShellLogLine(date: entry.date, category: entry.category.isEmpty ? entry.subsystem : entry.category,
                                          message: entry.composedMessage))
        }
        return Array(lines.suffix(20_000))
    }

    /// FT27-02's page script error log (`PageErrorLog.fileName` /
    /// `rotatedName` once that line is merged), when present.
    nonisolated private static func pageErrorFiles() -> [(name: String, url: URL)] {
        let dir = FileManager.default.homeDirectoryForCurrentUser.appendingPathComponent("Library/Logs/Argo", isDirectory: true)
        return ["page-errors.1.jsonl", "page-errors.jsonl"].map { (name: $0, url: dir.appendingPathComponent($0)) }
            .filter { FileManager.default.fileExists(atPath: $0.url.path) }
    }

    nonisolated private static var shellDescription: String {
        let info = Bundle.main.infoDictionary ?? [:]
        let version = info["CFBundleShortVersionString"] as? String ?? "?"
        let build = info["CFBundleVersion"] as? String ?? "?"
        return "Argo \(version) (\(build)) · \(ProcessInfo.processInfo.operatingSystemVersionString)"
    }
}
