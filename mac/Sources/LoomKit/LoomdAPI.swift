import Foundation

/// D64: the lowest page↔loomd protocol (`internal/apiproto.Version`) this
/// Argo's page can use. Check this before giving the host a desktop route.
/// Different builds sharing this API need no deployment on connect.
public enum LoomdAPI {
    public static let minimum = 1

    /// Why this hello's loomd cannot be used, or nil when it can. A missing
    /// field is protocol 0.
    public static func refusal(hello: GatewayHello, hostName: String) -> String? {
        let api = hello.api ?? 0
        guard api < minimum else { return nil }
        return "「\(hostName)」上的 Argo 太旧（协议 \(api)，这台 Argo 至少需要 \(minimum)）。请在远程终端升级 Argo，再点「重新连接」"
    }
}
