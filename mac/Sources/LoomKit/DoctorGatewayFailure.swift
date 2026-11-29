import Foundation

/// The two connection checks of the Mac doctor when its first gateway stream
/// failed (DoctorGateway). Foundation-only so the decision is tested on Linux.
public enum DoctorGatewayFailure {
    public static func checks(gatewayLabel: String, fingerprint: String, error: Error) -> [DoctorCheck] {
        let pinned = "已匹配配对时的 SHA-256 (base64url) \(fingerprint)"
        switch error as? GatewayError {
        case .handshakeClosed?:
            // TCP reached the gateway and it hung up before TLS finished: a
            // ban on this address looks exactly like this from the Mac.
            return [
                DoctorCheck(id: "mac.gateway", label: "Mac → 网关", status: .warn,
                            detail: "\(gatewayLabel) 在 TLS 握手时关闭了连接，这台 Mac 的地址可能被网关暂时封禁。\(error.localizedDescription)",
                            remedy: "等 10 分钟自动解除，或在远程上打开 Argo「设置 › 网络 › 网关」解除这个地址的封禁"),
                DoctorCheck(id: "mac.fingerprint", label: "证书指纹校验", status: .unknown,
                            detail: "握手没有完成，没能校验；配对指纹 \(fingerprint)"),
            ]
        case .fingerprintChanged?:
            return [
                DoctorCheck(id: "mac.gateway", label: "Mac → 网关", status: .ok, detail: "\(gatewayLabel) 已响应"),
                DoctorCheck(id: "mac.fingerprint", label: "证书指纹校验", status: .error,
                            detail: "配对指纹 \(fingerprint)；\(error.localizedDescription)"),
            ]
        case .unauthorized?, .banned?, .rejected?:
            return [
                DoctorCheck(id: "mac.gateway", label: "Mac → 网关", status: .ok, detail: "\(gatewayLabel) 已响应"),
                DoctorCheck(id: "mac.fingerprint", label: "证书指纹校验", status: .ok, detail: pinned),
            ]
        default:
            return [
                DoctorCheck(id: "mac.gateway", label: "Mac → 网关", status: .error,
                            detail: "\(gatewayLabel)：\(error.localizedDescription)"),
                DoctorCheck(id: "mac.fingerprint", label: "证书指纹校验", status: .unknown,
                            detail: "配对指纹 \(fingerprint)；\(error.localizedDescription)"),
            ]
        }
    }
}
