import Foundation
#if canImport(FoundationNetworking)
import FoundationNetworking
#endif

/// The Mac half of 「导出配置…」 (FT28-01, cap `config.transfer`): the saved
/// host list without credentials, and the configuration export of every
/// other connected host, handed to the page that asked as one `configExport`
/// event. Importing the host list (FT28-02) is not done here: HostStore is
/// left unchanged.
public enum ConfigTransfer {
    /// The fields of a saved host another Mac can reuse. The device id is
    /// issued per Mac at pairing and the device token lives in the keychain;
    /// neither is here. The fingerprint is kept so a later pairing can check
    /// the certificate.
    public struct PortableHost: Encodable, Equatable, Sendable {
        public var name: String
        public var address: String
        public var gatewayPort: Int
        public var localPort: Int
        public var socksPort: Int
        public var browserViaDevMachine: Bool
        public var autoInstall: Bool
        public var target: String
        public var fingerprint: String
        public var transport: GatewayTransport
    }

    /// Remote hosts in the user's saved order; the app-owned local runtime
    /// exists on every Mac by itself.
    public static func portableHosts(_ hosts: [LoomHost]) -> [PortableHost] {
        hosts.filter { !$0.isLocal }.map {
            PortableHost(name: $0.name, address: $0.address, gatewayPort: $0.gatewayPort, localPort: $0.localPort,
                         socksPort: $0.socksPort, browserViaDevMachine: $0.browserViaDevMachine,
                         autoInstall: $0.autoInstall, target: $0.target, fingerprint: $0.fingerprint,
                         transport: $0.transport)
        }
    }

    /// One other host's export: the loomd JSON object, or why it is missing.
    public struct Machine: Sendable {
        public var name: String
        public var config: Data?
        public var error: String?

        public init(name: String, config: Data?, error: String?) {
            self.name = name
            self.config = config
            self.error = error
        }
    }

    /// Reads `/api/config/export` through the host's tunnel. Only a 200 JSON
    /// object counts; an older loomd answers 404.
    public static func fetch(port: Int, token: String, timeout: TimeInterval = 10) async -> (Data?, String?) {
        guard let url = URL(string: "http://127.0.0.1:\(port)/api/config/export") else { return (nil, "地址无效") }
        var request = URLRequest(url: url, cachePolicy: .reloadIgnoringLocalCacheData, timeoutInterval: timeout)
        request.setValue("Bearer \(token)", forHTTPHeaderField: "Authorization")
        let once = Once<(Data, URLResponse)?>()
        let reply: (Data, URLResponse)? = await withCheckedContinuation { continuation in
            let task = Health.session.dataTask(with: request) { data, response, _ in
                once.resume(continuation, data.flatMap { d in response.map { (d, $0) } })
            }
            DispatchQueue.global().asyncAfter(deadline: .now() + timeout) {
                once.resume(continuation, nil)
                task.cancel()
            }
            task.resume()
        }
        return decode(reply.map { ($0.0, ($0.1 as? HTTPURLResponse)?.statusCode ?? 0) })
    }

    /// The fetch's answer as (object, nil) or (nil, reason).
    static func decode(_ reply: (Data, Int)?) -> (Data?, String?) {
        guard let (body, status) = reply else { return (nil, "连接超时") }
        if status == 404 { return (nil, "这台主机的 Argo 版本较旧，没有导出接口") }
        guard status == 200, (try? JSONSerialization.jsonObject(with: body)) is [String: Any] else {
            return (nil, "读取失败（HTTP \(status)）")
        }
        return (body, nil)
    }

    /// The `loom:native` event for request `id`. Every value goes through
    /// JSONSerialization, so the script is a valid JavaScript expression.
    public static func script(id: Int, currentName: String, hosts: [PortableHost], machines: [Machine]) -> String {
        let hostList = (try? JSONSerialization.jsonObject(with: JSONEncoder().encode(hosts))) ?? []
        let rows: [[String: Any]] = machines.map { m in
            var row: [String: Any] = ["name": m.name]
            if let data = m.config, let object = try? JSONSerialization.jsonObject(with: data) as? [String: Any] {
                row["config"] = object
            } else {
                row["config"] = NSNull()
                row["error"] = m.error ?? "读取失败"
            }
            return row
        }
        let message: [String: Any] = ["type": "configExport", "id": id, "currentName": currentName,
                                      "hosts": hostList, "machines": rows]
        let data = (try? JSONSerialization.data(withJSONObject: message)) ?? Data("{\"type\":\"configExport\",\"id\":\(id)}".utf8)
        return NativeBridge.script(String(decoding: data, as: UTF8.self))
    }
}
