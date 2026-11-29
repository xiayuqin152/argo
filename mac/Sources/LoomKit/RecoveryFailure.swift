import Foundation

/// Which connection failures a wake or network recovery may retry on its own.
///
/// The external event gives the transport one new round. That is only useful
/// for failures a working network can fix: a timeout, an unreachable host or a
/// dropped connection. Pairing, credentials, a local port, a bad manifest and
/// a local runtime problem need the user and must not auto-retry.
public enum RecoveryFailure {
    public static func isRetryable(_ error: Error) -> Bool {
        guard let gateway = error as? GatewayError else { return false }
        switch gateway {
        case .network, .handshakeClosed, .timeout, .unreachable: return true
        default: return false
        }
    }
}
