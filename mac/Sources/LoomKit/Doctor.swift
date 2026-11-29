import Foundation

public enum DoctorStatus: String, Codable, Sendable {
    case ok, warn, error, unknown

    public var label: String {
        switch self {
        case .ok: return "正常"
        case .warn: return "需留意"
        case .error: return "错误"
        case .unknown: return "未检测"
        }
    }
}

public struct DoctorCheck: Codable, Identifiable, Sendable {
    public let id: String
    public let label: String
    public let status: DoctorStatus
    public let detail: String
    public let remedy: String?
    /// Longer text the row folds away under 「最近几条」 with its own 「复制」 (loomd sends it for
    /// 「最近 7 天界面卡顿」, FT155-02).
    public let more: String?

    public init(id: String, label: String, status: DoctorStatus, detail: String, remedy: String? = nil, more: String? = nil) {
        self.id = id
        self.label = label
        self.status = status
        self.detail = detail
        self.remedy = remedy
        self.more = more
    }

    public var text: String {
        var result = "[\(status.rawValue)] \(label)：\(detail)"
        if let remedy, !remedy.isEmpty { result += "\n  建议：\(remedy)" }
        if let more, !more.isEmpty { result += "\n" + more.split(separator: "\n", omittingEmptySubsequences: false).map { "  " + $0 }.joined(separator: "\n") }
        return result
    }
}

/// The daemon's GET /api/doctor report. Credentials are never part of it.
public struct DoctorReport: Decodable, Sendable {
    public let schema: Int
    public let version: String
    public let commit: String
    public let host: String
    public let platform: String
    public let generatedAt: String
    public let checks: [DoctorCheck]

    public var text: String {
        "Argo 体检 · \(host) · \(generatedAt)\nArgo \(version) (\(commit)) · \(platform)\n"
            + checks.map(\.text).joined(separator: "\n")
    }
}

/// The doctor endpoint writes Content-Length, so a bounded HTTP response on
/// one gateway `http` stream needs no local listener or control connection.
enum DoctorHTTP {
    static let maxBytes = 1 << 20

    static func decode(_ data: Data) throws -> DoctorReport {
        guard data.count <= maxBytes,
              let split = data.range(of: Data("\r\n\r\n".utf8)),
              let head = String(data: data[..<split.lowerBound], encoding: .utf8) else {
            throw LoomError.message("体检 HTTP 响应格式不对或超过 1 MiB")
        }
        let lines = head.components(separatedBy: "\r\n")
        let status = lines[0].split(separator: " ")
        guard status.count >= 2, ["HTTP/1.1", "HTTP/1.0"].contains(String(status[0])), let code = Int(status[1]) else {
            throw LoomError.message("体检 HTTP 状态行不合法")
        }
        guard code == 200 else {
            throw LoomError.message(code == 404 ? "远程 Argo 尚未提供体检接口，请升级后重试" : "体检接口返回 HTTP \(code)")
        }
        let lengths = lines.dropFirst().compactMap { line -> String? in
            guard let colon = line.firstIndex(of: ":"), line[..<colon].lowercased() == "content-length" else { return nil }
            return line[line.index(after: colon)...].trimmingCharacters(in: .whitespaces)
        }
        let body = data[split.upperBound...]
        guard lengths.count == 1, let length = Int(lengths[0]), length == body.count,
              !lines.contains(where: { $0.lowercased().hasPrefix("transfer-encoding:") }) else {
            throw LoomError.message("体检 HTTP 响应长度不一致")
        }
        return try JSONDecoder().decode(DoctorReport.self, from: body)
    }
}
