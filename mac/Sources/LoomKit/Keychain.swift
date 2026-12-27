import Foundation

/// The gateway device tokens, one `0600` file per saved host in the local
/// credential store (`~/Library/Application Support/Loom/.loom-credentials`).
/// Tokens previously stored in the legacy login keychain (`dev.loom.Loom.gateway`)
/// are migrated lazily on first read, after which reads never touch Keychain.
public enum DeviceTokenStore {
    public static let service = "dev.loom.Loom.gateway"

    /// Stores (or replaces) the token for a host in local `0600` storage and
    /// best-effort removes any legacy Keychain entry non-interactively.
    public static func save(_ token: String, for id: UUID) throws {
        try save(token, for: id, store: .shared)
    }

    static func save(_ token: String, for id: UUID, store: LocalCredentialStore) throws {
        guard GatewayCredential.validToken(token) else {
            throw LoomError.message("内部错误：设备凭据格式不对")
        }
        do {
            try store.save(token, for: id, kind: .gateway)
        } catch {
            throw LoomError.message("无法把设备凭据存进本地凭据存储：\(error.localizedDescription)")
        }
    }

    /// The token, nil when there is none; local store safety errors or legacy
    /// keychain failures throw.
    public static func read(_ id: UUID) throws -> String? {
        try read(id, store: .shared)
    }

    static func read(_ id: UUID, store: LocalCredentialStore) throws -> String? {
        do {
            return try store.read(id, kind: .gateway, validate: GatewayCredential.validToken)
        } catch {
            throw LoomError.message("无法从凭据存储读取设备凭据：\(error.localizedDescription)")
        }
    }

    /// Reads the token without showing any UI, returning both its launch access
    /// state and the validated token when available.
    public static func readNonInteractive(_ id: UUID) -> (access: TokenAccess, token: String?) {
        readNonInteractive(id, store: .shared)
    }

    static func readNonInteractive(_ id: UUID, store: LocalCredentialStore) -> (access: TokenAccess, token: String?) {
        store.readNonInteractive(id, kind: .gateway, validate: GatewayCredential.validToken)
    }

    /// Whether the token is readable right now without any UI. A locked legacy
    /// keychain or an authorization prompt comes back as `unavailable` instead
    /// of showing a dialog, so launch can read every host quietly.
    public static func access(_ id: UUID) -> TokenAccess {
        readNonInteractive(id).access
    }

    public static func delete(_ id: UUID) {
        delete(id, store: .shared)
    }

    static func delete(_ id: UUID, store: LocalCredentialStore) {
        store.delete(id, kind: .gateway)
    }
}
