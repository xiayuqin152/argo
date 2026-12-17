import Foundation

/// The Tailcat credentials, one `0600` file per saved host in the local
/// credential store (`~/Library/Application Support/Loom/.loom-credentials`).
/// Credentials previously stored in the legacy login keychain
/// (`dev.loom.Loom.tailcat`) are migrated lazily on first read, after which
/// reads never touch Keychain.
public enum TailcatCredentialStore {
    public static let service = "dev.loom.Loom.tailcat"

    /// Stores (or replaces) the Tailcat credential for a host in local `0600`
    /// storage and best-effort removes any legacy Keychain entry non-interactively.
    public static func save(_ token: String, for id: UUID) throws {
        try save(token, for: id, store: .shared)
    }

    static func save(_ token: String, for id: UUID, store: LocalCredentialStore) throws {
        guard TailcatCode.validAddress(token) else {
            throw LoomError.message("内部错误：Tailcat 凭据格式不对")
        }
        do {
            try store.save(token, for: id, kind: .tailcat)
        } catch {
            throw LoomError.message("无法把 Tailcat 凭据存进本地凭据存储：\(error.localizedDescription)")
        }
    }

    /// The Tailcat credential, nil when there is none; local store safety
    /// errors or legacy keychain failures throw.
    public static func read(_ id: UUID) throws -> String? {
        try read(id, store: .shared)
    }

    static func read(_ id: UUID, store: LocalCredentialStore) throws -> String? {
        do {
            return try store.read(id, kind: .tailcat, validate: TailcatCode.validAddress)
        } catch {
            throw LoomError.message("无法从凭据存储读取 Tailcat 凭据：\(error.localizedDescription)")
        }
    }

    /// Reads the Tailcat credential without showing any UI, returning both its
    /// launch access state and the validated credential when available.
    public static func readNonInteractive(_ id: UUID) -> (access: TokenAccess, token: String?) {
        readNonInteractive(id, store: .shared)
    }

    static func readNonInteractive(_ id: UUID, store: LocalCredentialStore) -> (access: TokenAccess, token: String?) {
        store.readNonInteractive(id, kind: .tailcat, validate: TailcatCode.validAddress)
    }

    /// Whether the Tailcat credential is readable right now without any UI.
    public static func access(_ id: UUID) -> TokenAccess {
        readNonInteractive(id).access
    }

    public static func delete(_ id: UUID) {
        delete(id, store: .shared)
    }

    static func delete(_ id: UUID, store: LocalCredentialStore) {
        store.delete(id, kind: .tailcat)
    }
}
