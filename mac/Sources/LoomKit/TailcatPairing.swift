#if canImport(Network)
import Foundation

extension GatewayPairing {
    /// Both direct and Tailcat codes use the same pin and pair protocol.
    public static func pair(text: String, name: String) async throws -> (PairingCode, GatewayCredential, String?) {
        if !text.contains(TailcatCode.prefix) {
            let code = try PairingCode(parsing: text)
            return (code, try await pair(code, name: name), nil)
        }
        let transport = try TailcatCode(parsing: text)
        guard let raw = transport.pair else {
            throw LoomError.message("这是已有远程的连接码，请在「编辑 → 连接方式」使用；添加远程请执行 \(RemoteHint.command("pair --transport tailcat"))。")
        }
        let code = try PairingCode(parsing: raw)
        let queue = DispatchQueue(label: "argo.tailcat.pair")
        let forward = TailcatForward(queue: queue)
        let cancelled = Flag()
        defer { queue.async { forward.stop() } }
        return try await withTaskCancellationHandler {
            let ready: TailcatForward.Ready = try await withCheckedThrowingContinuation { c in
                queue.async {
                    if cancelled.value { c.resume(throwing: CancellationError()); return }
                    forward.start(address: transport.address, port: code.port, completion: { c.resume(with: $0.mapError { $0 as Error }) }, exited: {})
                }
            }
            let credential = try await pair(code, name: name, forwardedPort: ready.port)
            try Task.checkCancellation()
            return (code, credential, transport.address)
        } onCancel: {
            cancelled.raise()
            queue.async { forward.stop() }
        }
    }
}
#endif
