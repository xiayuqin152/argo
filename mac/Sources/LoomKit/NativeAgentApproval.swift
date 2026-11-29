import Foundation
#if canImport(FoundationNetworking)
import FoundationNetworking
#endif

/// Only a validated workspace WK message supplies these fields. No URL,
/// credential or operation body is accepted from the page.
public struct NativeAgentApprovalRequest: Equatable, Sendable {
    public let hostID: UUID
    public let approvalID: String
    public let action: String

    public init?(body: [String: Any]) {
        guard let host = body["hostID"] as? String, let hostID = UUID(uuidString: host),
              let id = body["approvalID"] as? String, !id.isEmpty, id.utf8.count <= 128,
              id.utf8.allSatisfy({ (48...57).contains($0) || (65...90).contains($0) || (97...122).contains($0) || $0 == 45 || $0 == 95 }),
              let action = body["action"] as? String, action == "approve" || action == "reject" else { return nil }
        self.hostID = hostID
        self.approvalID = id
        self.action = action
    }

    public var path: String { "/api/agent-approvals/\(approvalID)/\(action)" }
}

public struct NativeAgentApprovalReply: Sendable {
    public let status: Int
    public let text: String
    public var message: [String: Any] { ["status": status, "text": text] }

    public static func error(_ status: Int, _ text: String) -> Self {
        let data = try! JSONSerialization.data(withJSONObject: ["error": text])
        return Self(status: status, text: String(decoding: data, as: UTF8.self))
    }
}

/// One immutable native host connection. The target token came from the
/// app-owned HostSession, never from the HTTP router or a script message.
/// Target cookies/page keys remain native and are used only for decisions.
@MainActor
public final class NativeAgentApprovalClient {
    private let hostID: UUID
    private let port: Int
    private let token: String
    private let session: URLSession
    private var cookie = ""

    public convenience init(hostID: UUID, port: Int, token: String) {
        self.init(hostID: hostID, port: port, token: token, configuration: .ephemeral)
    }

    init(hostID: UUID, port: Int, token: String, configuration: URLSessionConfiguration) {
        self.hostID = hostID
        self.port = port
        self.token = token
        configuration.connectionProxyDictionary = [:]
        configuration.httpCookieStorage = nil
        configuration.httpShouldSetCookies = false
        configuration.urlCache = nil
        session = URLSession(configuration: configuration, delegate: ApprovalRedirectRefusal(), delegateQueue: nil)
    }

    public func matches(port: Int, token: String) -> Bool { self.port == port && self.token == token }

    public func close() {
        cookie = ""
        session.invalidateAndCancel()
    }

    public func decide(_ approval: NativeAgentApprovalRequest, isCurrent: () -> Bool) async -> NativeAgentApprovalReply {
        guard approval.hostID == hostID else { return .error(403, "审批宿主不匹配") }
        guard !Task.isCancelled, isCurrent(), (1...65535).contains(port) else {
            return .error(409, "宿主连接已变化，请重新查看该审批")
        }
        let origin = "http://127.0.0.1:\(port)"
        var link = URLComponents(string: origin)!
        link.path = "/"
        link.queryItems = [URLQueryItem(name: "t", value: token)]
        var handshake = URLRequest(url: link.url!, cachePolicy: .reloadIgnoringLocalCacheData, timeoutInterval: 10)
        handshake.setValue(origin, forHTTPHeaderField: "Origin")
        handshake.setValue("same-origin", forHTTPHeaderField: "Sec-Fetch-Site")
        let name = "loom_\(port)"
        // MainActor can run another handshake while this one awaits. Pair a
        // response's page key with the cookie sent on this request only.
        let requestCookie = cookie
        if !requestCookie.isEmpty { handshake.setValue("\(name)=\(requestCookie)", forHTTPHeaderField: "Cookie") }
        do {
            let (_, raw) = try await session.data(for: handshake)
            guard let response = raw as? HTTPURLResponse else { return .error(502, "目标宿主认证响应无效") }
            if response.statusCode == 401 { return .error(401, "目标宿主拒绝了连接凭据，请重新配对") }
            guard response.statusCode == 303,
                  let location = response.value(forHTTPHeaderField: "Location"),
                  let redirect = URLComponents(string: location), redirect.scheme == nil, redirect.host == nil,
                  redirect.path == "/", redirect.query == nil, let fragment = redirect.fragment,
                  let fields = URLComponents(string: "?" + fragment)?.queryItems,
                  fields.filter({ $0.name == "loom-key" }).count == 1,
                  let key = fields.first(where: { $0.name == "loom-key" })?.value, Self.validKey(key) else {
                return .error(502, "无法验证目标宿主的用户会话")
            }
            var nextCookie = requestCookie
            if let setCookie = response.value(forHTTPHeaderField: "Set-Cookie") {
                guard let issued = HTTPCookie.cookies(withResponseHeaderFields: ["Set-Cookie": setCookie], for: handshake.url!).first(where: { $0.name == name }),
                      issued.isHTTPOnly, issued.path == "/", issued.domain == "127.0.0.1", Self.validKey(issued.value) else {
                    return .error(502, "目标宿主用户会话无效")
                }
                nextCookie = issued.value
            }
            guard Self.validKey(nextCookie), !Task.isCancelled, isCurrent() else {
                return .error(409, "宿主连接已变化，请重新查看该审批")
            }
            cookie = nextCookie
            var decision = URLRequest(url: URL(string: origin + approval.path)!, cachePolicy: .reloadIgnoringLocalCacheData, timeoutInterval: 120)
            decision.httpMethod = "POST"
            decision.httpBody = Data("{}".utf8)
            decision.setValue("application/json", forHTTPHeaderField: "Content-Type")
            decision.setValue("\(name)=\(nextCookie)", forHTTPHeaderField: "Cookie")
            decision.setValue(key, forHTTPHeaderField: "X-Loom-Session")
            decision.setValue(origin, forHTTPHeaderField: "Origin")
            decision.setValue("same-origin", forHTTPHeaderField: "Sec-Fetch-Site")
            // No Bearer, caller body, redirect, or retry of a decision. The
            // server retains BrowserSession and its pending-state mutex.
            let (data, result) = try await session.data(for: decision)
            guard !Task.isCancelled, isCurrent() else { return .error(409, "宿主连接已变化，请回读原审批状态") }
            guard let response = result as? HTTPURLResponse else { return .error(502, "审批结果未知，请回读该审批状态") }
            return NativeAgentApprovalReply(status: response.statusCode, text: String(decoding: data, as: UTF8.self))
        } catch {
            // Foundation errors can include the handshake URL and token.
            return .error(502, "审批连接中断，请回读该审批状态后再操作")
        }
    }

    private static func validKey(_ value: String) -> Bool {
        value.utf8.count == 64 && value.utf8.allSatisfy { (48...57).contains($0) || (65...70).contains($0) || (97...102).contains($0) }
    }
}

private final class ApprovalRedirectRefusal: NSObject, URLSessionTaskDelegate, @unchecked Sendable {
    func urlSession(_ session: URLSession, task: URLSessionTask, willPerformHTTPRedirection response: HTTPURLResponse,
                    newRequest request: URLRequest, completionHandler: @escaping (URLRequest?) -> Void) {
        completionHandler(nil)
    }
}
