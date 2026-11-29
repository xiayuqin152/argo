#if canImport(Security)
import Foundation
import Security

/// The gateway device tokens, one generic password per saved host in the
/// login keychain (api.md v1.14: 「token 在钥匙串」). Readable after the first
/// unlock so a reconnect after wake works with the screen locked; never
/// synced to other devices.
public enum TailcatCredentialStore {
    public static let service = "dev.loom.Loom.tailcat"

    private static func query(_ id: UUID) -> [String: Any] {
        [
            kSecClass as String: kSecClassGenericPassword,
            kSecAttrService as String: service,
            kSecAttrAccount as String: id.uuidString,
        ]
    }

    /// Stores (or replaces) the token for a host.
    public static func save(_ token: String, for id: UUID) throws {
        guard TailcatCode.validAddress(token) else { throw LoomError.message("内部错误：Tailcat 凭据格式不对") }
        let data = Data(token.utf8)
        let update: [String: Any] = [
            kSecValueData as String: data,
            kSecAttrAccessible as String: kSecAttrAccessibleAfterFirstUnlockThisDeviceOnly,
        ]
        var status = SecItemUpdate(query(id) as CFDictionary, update as CFDictionary)
        if status == errSecItemNotFound {
            var add = query(id)
            add[kSecValueData as String] = data
            add[kSecAttrAccessible as String] = kSecAttrAccessibleAfterFirstUnlockThisDeviceOnly
            add[kSecAttrLabel as String] = "Argo 远程凭据"
            add[kSecAttrDescription as String] = "Argo 网关Tailcat 凭据"
            status = SecItemAdd(add as CFDictionary, nil)
        }
        guard status == errSecSuccess else {
            throw LoomError.message("无法把Tailcat 凭据存进钥匙串：\(describe(status))")
        }
    }

    /// The token, nil when there is none; other keychain failures throw.
    public static func read(_ id: UUID) throws -> String? {
        var q = query(id)
        q[kSecReturnData as String] = true
        q[kSecMatchLimit as String] = kSecMatchLimitOne
        var item: CFTypeRef?
        let status = SecItemCopyMatching(q as CFDictionary, &item)
        if status == errSecItemNotFound { return nil }
        guard status == errSecSuccess, let data = item as? Data else {
            throw LoomError.message("无法从钥匙串读取Tailcat 凭据：\(describe(status))")
        }
        let token = String(decoding: data, as: UTF8.self)
        return TailcatCode.validAddress(token) ? token : nil
    }

    public static func delete(_ id: UUID) {
        SecItemDelete(query(id) as CFDictionary)
    }

    private static func describe(_ status: OSStatus) -> String {
        (SecCopyErrorMessageString(status, nil) as String?) ?? "OSStatus \(status)"
    }
}
#endif
