import Foundation
import LoomKit

/// A per-host consumer, also active when domain extensions are off.
/// Save the local result before ACK: reconnect only resends the result, and
/// never runs a completed request again on data created after that cleanup.
@MainActor
final class DomainCleanupConsumer {
    private let hostID: UUID
    private let reply: (String) -> Void
    private var session: URLSession?
    private lazy var coordinator = DomainCleanupDrainCoordinator(
        work: { [weak self] port, token, isCurrent in
            guard let self else { return }
            try await self.consume(port: port, token: token, isCurrent: isCurrent)
        },
        onError: { [weak self] error in
            guard let self else { return }
            self.publish(["type": "domainCleanupState", "client": self.hostID.uuidString, "error": "Mac 清理待处理：\(error.localizedDescription)"])
        },
        onShutdown: { [weak self] in
            self?.session?.invalidateAndCancel()
            self?.session = nil
        }
    )

    init(hostID: UUID, reply: @escaping (String) -> Void) {
        self.hostID = hostID; self.reply = reply
    }
    func stop() { coordinator.stop() }
    func shutdown() { coordinator.shutdown() }
    func drain(port: Int, token: String) { coordinator.drain(port: port, token: token) }

    private var isClosedOrRemoved: Bool {
        coordinator.isClosed || HostStore.shared.host(hostID) == nil
    }

    private func activeSession() throws -> URLSession {
        guard !isClosedOrRemoved else { throw CancellationError() }
        if let session { return session }
        let config = URLSessionConfiguration.ephemeral
        config.connectionProxyDictionary = [:]; config.httpCookieStorage = nil; config.urlCache = nil
        let created = URLSession(configuration: config)
        session = created
        return created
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
        let (data, response) = try await activeSession().data(for: request)
        guard let response = response as? HTTPURLResponse, response.statusCode == 200 else { throw LoomError.message("无法读写清理回执") }
        return data
    }
    private func consume(port: Int, token: String, isCurrent: @MainActor () -> Bool) async throws {
        let path = "/api/cleanup/mac?client=\(hostID.uuidString)"
        let state = try JSONDecoder().decode(DomainCleanupState.self, from: await request(port: port, token: token, path: path))
        try Task.checkCancellation()
        guard isCurrent(), !isClosedOrRemoved else { throw CancellationError() }
        let journal = DomainCleanupJournal(file: DomainCleanupJournal.file(host: hostID))
        var saved = try journal.load() // corruption fails explicitly, never replay deletion
        let isClosed: @MainActor () -> Bool = { [weak self] in self?.isClosedOrRemoved ?? true }
        for scope in state.pending {
            try Task.checkCancellation()
            guard isCurrent(), !isClosed() else { throw CancellationError() }
            guard scope.isValid else { throw LoomError.message("服务端清理范围格式错误，未执行") }
            let receipt = try await journal.recordPurge(
                scopeID: scope.id,
                hostID: hostID,
                into: &saved,
                isClosed: isClosed
            ) {
                let result = await DomainPurge.perform(scope, hostID: self.hostID, isClosed: isClosed)
                // Keep UTF-8 under the daemon's 4000-byte receipt limit.
                let error = String(decoding: result.errors.joined(separator: "；").utf8.prefix(3996), as: UTF8.self)
                return DomainCleanupReceipt(id: scope.id, client: self.hostID.uuidString, records: result.records, cookies: result.cookies, tabs: result.tabs, keychain: result.keychain, error: error.isEmpty ? nil : error)
            }
            try Task.checkCancellation()
            guard isCurrent() else { throw CancellationError() }
            _ = try await request(port: port, token: token, path: "/api/cleanup/mac/ack", body: JSONEncoder().encode(receipt))
        }
        try Task.checkCancellation()
        guard isCurrent() else { return }
        let final = try await request(port: port, token: token, path: path)
        guard var detail = try JSONSerialization.jsonObject(with: final) as? [String: Any] else { throw LoomError.message("清理回执格式错误") }
        guard isCurrent() else { return }
        detail["type"] = "domainCleanupState"; detail["client"] = hostID.uuidString
        publish(detail)
    }
    private func publish(_ detail: [String: Any]) {
        guard let data = try? JSONSerialization.data(withJSONObject: detail), let json = String(data: data, encoding: .utf8) else { return }
        reply("window.dispatchEvent(new CustomEvent('loom-native', {detail: \(json)}))")
    }
}
