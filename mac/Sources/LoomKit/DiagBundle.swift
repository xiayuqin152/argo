import Foundation

/// 导出诊断包 (FT27-01), the parts that need no AppKit, OSLog or network: the
/// time ranges, reading one host's `GET /api/diag/bundle` response, and
/// saving every host's part plus the shell's own logs as one zip in 「下载」.
/// Nothing is uploaded.
public enum DiagBundle {
    public static let ranges: [(label: String, seconds: TimeInterval)] = [
        ("最近 15 分钟", 15 * 60), ("最近 30 分钟", 30 * 60), ("最近 1 小时", 3600), ("最近 3 小时", 3 * 3600), ("最近 24 小时", 24 * 3600),
    ]
    public static let defaultRange: TimeInterval = 30 * 60
    /// A host's zip; loomd caps each log at 8 MiB, so this only stops a runaway.
    public static let maxHostBytes = 64 << 20
    /// The whole HTTP response, headers included.
    public static let maxResponseBytes = maxHostBytes + (64 << 10)

    /// The request path for one window. Every host gets the same instant, so
    /// their windows line up even when the user picked 「30 分钟」 a while ago.
    public static func path(since: Date) -> String {
        let f = ISO8601DateFormatter()
        f.formatOptions = [.withInternetDateTime]
        let value = f.string(from: since).addingPercentEncoding(withAllowedCharacters: .alphanumerics.union(CharacterSet(charactersIn: "-:."))) ?? ""
        return "/api/diag/bundle?since=" + value
    }

    /// The zip body of a raw HTTP/1.1 response from the gateway's `http`
    /// stream (Content-Length framing, like the doctor's).
    public static func decode(_ data: Data) throws -> Data {
        guard data.count <= maxResponseBytes,
              let split = data.range(of: Data("\r\n\r\n".utf8)),
              let head = String(data: data[..<split.lowerBound], encoding: .utf8) else {
            throw LoomError.message("诊断包 HTTP 响应格式不对或超过 \(maxHostBytes >> 20) MiB")
        }
        let lines = head.components(separatedBy: "\r\n")
        let status = lines[0].split(separator: " ")
        guard status.count >= 2, ["HTTP/1.1", "HTTP/1.0"].contains(String(status[0])), let code = Int(status[1]) else {
            throw LoomError.message("诊断包 HTTP 状态行不合法")
        }
        let body = Data(data[split.upperBound...])
        guard code == 200 else { throw failure(code: code, body: body) }
        let lengths = lines.dropFirst().compactMap { line -> String? in
            guard let colon = line.firstIndex(of: ":"), line[..<colon].lowercased() == "content-length" else { return nil }
            return line[line.index(after: colon)...].trimmingCharacters(in: .whitespaces)
        }
        guard lengths.count == 1, let length = Int(lengths[0]), length == body.count else {
            throw LoomError.message("诊断包 HTTP 响应长度不一致")
        }
        guard body.starts(with: [0x50, 0x4b, 0x03, 0x04]) else { throw LoomError.message("诊断包不是 zip") }
        return body
    }

    /// The user-facing reason for a non-200 answer.
    public static func failure(code: Int, body: Data) -> Error {
        if code == 404 { return LoomError.message("这台远程的 Argo 还没有诊断包接口，升级 Argo 后重试") }
        if let json = try? JSONSerialization.jsonObject(with: body) as? [String: Any], let error = json["error"] as? String {
            return LoomError.message("诊断包接口返回 HTTP \(code)：\(error)")
        }
        return LoomError.message("诊断包接口返回 HTTP \(code)")
    }

    /// A host's folder name: no separators or wildcards, unique in the bundle.
    public static func folderName(_ name: String, taken: Set<String>) -> String {
        let allowed = CharacterSet.alphanumerics.union(CharacterSet(charactersIn: "-_. "))
        var safe = String(String.UnicodeScalarView(name.unicodeScalars.map { allowed.contains($0) ? $0 : "_" }))
            .trimmingCharacters(in: CharacterSet(charactersIn: " ."))
        if safe.isEmpty { safe = "host" }
        var candidate = safe
        var i = 2
        while taken.contains(candidate) {
            candidate = "\(safe)-\(i)"
            i += 1
        }
        return candidate
    }

    public static func fileName(now: Date, timeZone: TimeZone = .current) -> String {
        let f = DateFormatter()
        var cal = Calendar(identifier: .gregorian)
        cal.timeZone = timeZone
        f.calendar = cal
        f.locale = Locale(identifier: "en_US_POSIX")
        f.timeZone = timeZone
        f.dateFormat = "yyyyMMdd-HHmmss"
        return "argo-diag-\(f.string(from: now)).zip"
    }
}

/// One host's part: its zip, or why there is none.
public struct DiagHostPart: Sendable {
    public var name: String
    public var result: Result<Data, any Error>

    public init(name: String, result: Result<Data, any Error>) {
        self.name = name
        self.result = result
    }
}

/// One line of the shell's unified log (OSLogStore, current process).
public struct DiagShellLogLine: Sendable {
    public var date: Date
    public var category: String
    public var message: String

    public init(date: Date, category: String, message: String) {
        self.date = date
        self.category = category
        self.message = message
    }
}

/// Builds the bundle and saves it into 「下载」. Every part is masked; each
/// host's zip is merged under `hosts/<name>/` as loomd packed it.
public struct DiagBundleWriter {
    public typealias Write = (_ data: Data, _ to: URL) throws -> Void

    public var masker: DiagMasker
    /// Writes the finished zip; injected so tests can fail it half-way.
    public var write: Write

    public init(masker: DiagMasker, write: @escaping Write = { try $0.write(to: $1) }) {
        self.masker = masker
        self.write = write
    }

    /// Writes `<downloads>/argo-diag-<time>.zip` and returns it. A failure
    /// leaves nothing behind: the zip is written under a hidden name next to
    /// its final one and renamed only when complete.
    public func save(hosts: [DiagHostPart], shellLog: [DiagShellLogLine], files: [(name: String, url: URL)],
                     shell: String, since: Date, now: Date, downloads: URL) throws -> URL {
        var zip = DiagZip(now: now, calendar: Calendar(identifier: .gregorian))
        var notes: [String] = []
        var taken = Set<String>()
        for host in hosts {
            let folder = DiagBundle.folderName(host.name, taken: taken)
            taken.insert(folder)
            switch host.result {
            case .success(let data):
                do {
                    try zip.merge(data, prefix: "hosts/\(folder)/")
                    notes.append("  hosts/\(folder)/   \(host.name) 的 Argo 诊断包（内有它自己的 README.txt）")
                } catch {
                    notes.append("  （\(host.name)：诊断包无法读取，\(masker.text(error.localizedDescription))）")
                }
            case .failure(let error):
                notes.append("  （\(host.name)：未导出，\(masker.text(error.localizedDescription))）")
            }
        }
        let iso = ISO8601DateFormatter()
        let log = shellLog.filter { $0.date >= since }.map { "\(iso.string(from: $0.date)) [\($0.category)] \(masker.text($0.message))\n" }
        zip.add("mac/shell.log", Data(log.joined().utf8))
        notes.append("  mac/shell.log            Argo 壳本进程在时间范围内的系统日志 \(log.count) 行（隧道、唤醒恢复、页面卡死等）")
        for file in files {
            guard let data = try? Data(contentsOf: file.url) else { continue }
            zip.add("mac/" + file.name, Data(masker.text(String(decoding: data, as: UTF8.self)).utf8))
            notes.append("  mac/\(file.name)")
        }
        let readme = """
        Argo 诊断包 · \(shell)
        时间范围：\(iso.string(from: since)) 至 \(iso.string(from: now))

        内容：
          README.txt               本说明
        \(notes.joined(separator: "\n"))

        已脱敏：token、cookie、Authorization / Bearer、飞书 secret 与机器人 webhook、
        URL 里的密码（user:***@）、curl -u、mysql / sshpass -p、
        密码 / API key / 私钥等凭据值替换为 ***；home 目录（含软链接目标）替换为 ~。
        各远程部分由它自己的 Argo 按同一规则脱敏。
        未包含：终端输出、Agent 会话正文、凭据文件本身。
        这个文件只保存在这台 Mac 上，Argo 不会自动上传。

        """
        zip.add("README.txt", Data(masker.text(readme).utf8))
        try FileManager.default.createDirectory(at: downloads, withIntermediateDirectories: true)
        let partial = downloads.appendingPathComponent(".argo-diag-\(UUID().uuidString).partial")
        defer { try? FileManager.default.removeItem(at: partial) }
        try write(zip.finish(), partial)
        let name = DiagBundle.fileName(now: now)
        var target = downloads.appendingPathComponent(name)
        var i = 2
        while FileManager.default.fileExists(atPath: target.path) {
            target = downloads.appendingPathComponent(name.replacingOccurrences(of: ".zip", with: "-\(i).zip"))
            i += 1
        }
        try FileManager.default.moveItem(at: partial, to: target)
        return target
    }
}
