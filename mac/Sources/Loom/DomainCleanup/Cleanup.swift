import Foundation
import LoomKit

/// A per-host consumer, also active when domain extensions are off.
/// Save the local result before ACK: reconnect only resends the result, and
/// never runs a completed request again on data created after that cleanup.
@MainActor
final class DomainCleanupConsumer {
    private let hostID: UUID
    private let reply: (String) -> Void
    private var task: Task<Void, Never>?
    private var requested = false
    private var connection: (port: Int, token: String)?
    private let session: URLSession = {
        let config = URLSessionConfiguration.ephemeral
        config.connectionProxyDictionary = [:]; config.httpCookieStorage = nil; config.urlCache = nil
        return URLSession(configuration: config)
    }()

    init(hostID: UUID, reply: @escaping (String) -> Void) {
        self.hostID = hostID; self.reply = reply
    }
    func stop() { task?.cancel(); requested = false; connection = nil }
    func drain(port: Int, token: String) {
        connection = (port, token)
        requested = true
        guard task == nil else { return }
        task = Task { @MainActor in
            defer { task = nil }
            while requested && !Task.isCancelled {
                requested = false
                guard let current = connection else { return }
                do { try await consume(port: current.port, token: current.token) }
                catch {
                    publish(["type": "domainCleanupState", "client": hostID.uuidString, "error": "Mac 清理待处理：\(error.localizedDescription)"])
                }
            }
        }
    }
    private func request(port: Int, token: String, path: String, body: Data? = nil) async throws -> Data {
        guard let url = URL(string: "http://127.0.0.1:\(port)\(path)") else { throw LoomError.message("清理请求地址错误") }
        var request = URLRequest(url: url, timeoutInterval: 15)
        request.setValue("Bearer \(token)", forHTTPHeaderField: "Authorization")
        if let body {
            request.httpMethod = "POST"; request.httpBody = body
            request.setValue("http://127.0.0.1:\(port)", forHTTPHeaderField: "Origin")
            request.setValue("application/json", forHTTPHeaderField: "Content-Type")
        }
        let (data, response) = try await session.data(for: request)
        guard let response = response as? HTTPURLResponse, response.statusCode == 200 else { throw LoomError.message("无法读写清理回执") }
        return data
    }
    private func consume(port: Int, token: String) async throws {
        let path = "/api/cleanup/mac?client=\(hostID.uuidString)"
        let state = try JSONDecoder().decode(DomainCleanupState.self, from: await request(port: port, token: token, path: path))
        let journal = DomainCleanupJournal(file: DomainCleanupJournal.file(host: hostID))
        var saved = try journal.load() // corruption fails explicitly, never replay deletion
        for scope in state.pending {
            try Task.checkCancellation()
            guard scope.isValid else { throw LoomError.message("服务端清理范围格式错误，未执行") }
            let receipt: DomainCleanupReceipt
            if let previous = saved[scope.id] { receipt = previous }
            else {
                saved[scope.id] = DomainCleanupReceipt(id: scope.id, client: hostID.uuidString, records: 0, cookies: 0, tabs: 0, keychain: 0, error: "Mac 清理执行中断，部分结果未知；未重复删除。需要再次清理时请重新确认。")
                try journal.save(saved) // abort before any deletion if persistence fails
                let result = await DomainPurge.perform(scope, hostID: hostID)
                // Keep UTF-8 under the daemon's 4000-byte receipt limit.
                let error = String(decoding: result.errors.joined(separator: "；").utf8.prefix(3996), as: UTF8.self)
                receipt = DomainCleanupReceipt(id: scope.id, client: hostID.uuidString, records: result.records, cookies: result.cookies, tabs: result.tabs, keychain: result.keychain, error: error.isEmpty ? nil : error)
                saved[scope.id] = receipt
                try journal.save(saved)
            }
            try Task.checkCancellation()
            _ = try await request(port: port, token: token, path: "/api/cleanup/mac/ack", body: JSONEncoder().encode(receipt))
        }
        let final = try await request(port: port, token: token, path: path)
        guard var detail = try JSONSerialization.jsonObject(with: final) as? [String: Any] else { throw LoomError.message("清理回执格式错误") }
        detail["type"] = "domainCleanupState"; detail["client"] = hostID.uuidString
        publish(detail)
    }
    private func publish(_ detail: [String: Any]) {
        guard let data = try? JSONSerialization.data(withJSONObject: detail), let json = String(data: data, encoding: .utf8) else { return }
        reply("window.dispatchEvent(new CustomEvent('loom-native', {detail: \(json)}))")
    }
}
