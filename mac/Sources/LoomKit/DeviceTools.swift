import Foundation
#if canImport(FoundationNetworking)
import FoundationNetworking
#endif

public struct DeviceToolSettings: Decodable, Sendable {
    public var disabled: Bool?
    public var path: String?
    public var version: String?

    public static func read(_ id: String, paths: LocalRuntimePaths = .applicationSupport()) throws -> DeviceToolSettings? {
        let file = paths.config.appendingPathComponent("loom/config.json")
        guard FileManager.default.fileExists(atPath: file.path) else { return nil }
        struct Config: Decodable { let deviceTools: [String: DeviceToolSettings]? }
        return try JSONDecoder().decode(Config.self, from: Data(contentsOf: file)).deviceTools?[id]
    }
}

/// Fixed local-runtime operations. The page never chooses a URL, credentials
/// or a remote host for a Mac-owned device plugin.
public enum DeviceToolsRequest {
    public static func request(port: Int, token: String, op: String, config: [String: Any]? = nil) async throws -> [String: Any] {
        let route: String, method: String
        switch op {
        case "status": route = "/api/device-tools"; method = "GET"
        case "check": route = "/api/device-tools?check=1"; method = "GET"
        case "update": route = "/api/device-tools/update"; method = "POST"
        case "configure": route = "/api/device-tools/config"; method = "PUT"
        default: throw Health.Failure(reason: "不支持的设备插件操作")
        }
        var request = URLRequest(url: URL(string: "http://127.0.0.1:\(port)\(route)")!, timeoutInterval: op == "update" ? 600 : 30)
        request.httpMethod = method
        request.setValue("Bearer \(token)", forHTTPHeaderField: "Authorization")
        if op == "configure", let config {
            request.httpBody = try JSONSerialization.data(withJSONObject: config)
            request.setValue("application/json", forHTTPHeaderField: "Content-Type")
        }
        let (data, response) = try await Health.session.data(for: request)
        guard let object = try JSONSerialization.jsonObject(with: data) as? [String: Any] else { throw Health.Failure(reason: "设备插件没有返回有效结果") }
        guard (response as? HTTPURLResponse)?.statusCode == 200 else { throw Health.Failure(reason: object["error"] as? String ?? "设备插件操作失败") }
        return object
    }
}

extension NativeBridge {
    public static func localPorts(_ json: String) -> String { script(json) }
    public static func deviceTools(id: Int, result: [String: Any]? = nil, error: String? = nil) -> String {
        var fields: [String: Any] = ["type": "deviceTools", "id": id]
        if let result { fields["result"] = result }
        if let error { fields["error"] = error }
        guard let data = try? JSONSerialization.data(withJSONObject: fields, options: [.sortedKeys]) else { return "" }
        return script(String(decoding: data, as: UTF8.self))
    }
}
