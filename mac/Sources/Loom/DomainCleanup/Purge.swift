import Foundation
import LoomKit
import Security
import WebKit

/// Consumes a user-confirmed domain purge for this host's native data only.
/// The server independently clears its shared Chromium profile across workspaces.
/// Upgrading or opening a viewer does not run this deletion or restore old tabs.
@MainActor
enum DomainPurge {
    struct Result {
        var records = 0
        var cookies = 0
        var tabs = 0
        var keychain = 0
        var errors: [String] = []
    }

    static func perform(_ scope: DomainCleanupRequest, hostID: UUID, isClosed: @MainActor () -> Bool = { false }) async -> Result {
        guard scope.isValid else { return Result(errors: ["清理范围不合法，未执行"]) }
        guard !isClosed() else { return Result() }
        var result = Result()
        let domains = scope.domains
        if scope.browserTabs {
            do {
                let key = LegacyBrowserTabsCleanup.defaultsKey(host: hostID)
                if let data = UserDefaults.standard.data(forKey: key) {
                    let filtered = try LegacyBrowserTabsCleanup.removingDomains(domains, from: data)
                    if filtered.removed > 0 { UserDefaults.standard.set(filtered.data, forKey: key) }
                    result.tabs = filtered.removed
                }
            } catch { result.errors.append("清理 Mac 旧标签记录失败：\(error.localizedDescription)") }
        }
        if scope.browserData {
            // The user's per-site zoom levels are Mac browser data: drop the hosts the
            // confirmed purge names, with the same match as the old tab archive (finding 10).
            let settings = BrowserZoomSettings(host: hostID)
            let filtered = settings.prefs.removing(domains: domains)
            if filtered.removed > 0 { settings.prefs = filtered.prefs }
            // The address-bar history is browser data of the same host too (D50 Q3).
            let history = BrowserHistorySettings(host: hostID)
            let visits = history.visits.removing(domains: domains)
            if visits.removed > 0 { history.visits = visits.prefs }
            else { history.invalidateCaches() }
            // Looking up a non-existent identifier would create a new store.
            // Enumerate first; no WKWebView or ordinary browser runtime is made.
            let identifiers: [UUID] = await withCheckedContinuation { continuation in
                WKWebsiteDataStore.fetchAllDataStoreIdentifiers { continuation.resume(returning: $0) }
            }
            // Host deletion or permanent shutdown while enumerating stores must
            // never instantiate `WKWebsiteDataStore(forIdentifier: hostID)`,
            // which would recreate a removed store or race `HostDataPurge`.
            guard !isClosed() else { return result }
            if identifiers.contains(hostID) {
                await purge(WKWebsiteDataStore(forIdentifier: hostID), domains, isClosed: isClosed, into: &result)
            }
            guard !isClosed() else { return result }
            await purge(WKWebsiteDataStore.default(), domains, isClosed: isClosed, into: &result)
        }
        if scope.keychain {
            guard !isClosed() else { return result }
            let (removed, keychainErrors) = await Task.detached(priority: .userInitiated) {
                purgeKeychainSync(domains)
            }.value
            result.keychain = removed
            result.errors.append(contentsOf: keychainErrors)
        }
        return result
    }

    // MARK: Matching

    nonisolated static func matches(_ host: String, _ domains: [String]) -> Bool {
        DomainCleanupRequest.matches(host, domains: domains)
    }

    /// 文本里是否出现某个内部域名（钥匙串条目的服务名、账号、标签常是 URL 或 "host:port"）。
    nonisolated static func mentions(_ text: String, _ domains: [String]) -> Bool {
        if let host = URL(string: text)?.host, matches(host, domains) { return true }
        let tokens = text.lowercased().split { !($0.isLetter || $0.isNumber || $0 == "." || $0 == "-") }
        return tokens.contains { matches(String($0), domains) }
    }

    // MARK: Existing native website data

    private static func purge(_ store: WKWebsiteDataStore, _ domains: [String], isClosed: @MainActor () -> Bool, into result: inout Result) async {
        guard !isClosed() else { return }
        let types = WKWebsiteDataStore.allWebsiteDataTypes()
        let records = await store.dataRecords(ofTypes: types)
        guard !isClosed() else { return }
        let hit = records.filter { matches($0.displayName, domains) }
        // Cookies removed as part of a website record still count as Mac
        // cookies. Capture them before removeData, not after it clears them.
        let storedCookies = await store.httpCookieStore.allCookies()
        guard !isClosed() else { return }
        let cookies = storedCookies.filter {
            matches($0.domain.hasPrefix(".") ? String($0.domain.dropFirst()) : $0.domain, domains)
        }
        if !hit.isEmpty {
            await store.removeData(ofTypes: types, for: hit)
            result.records += hit.count
            guard !isClosed() else { return }
        }
        for cookie in cookies {
            guard !isClosed() else { return }
            await store.httpCookieStore.deleteCookie(cookie)
            result.cookies += 1
        }
    }

    // MARK: Keychain

    /// 只删除 Loom 显式 internal service 命名空间中、带确认域名的条目。
    nonisolated private static func purgeKeychainSync(_ domains: [String]) -> (Int, [String]) {
        var removed = 0
        var errors: [String] = []
        for itemClass in [kSecClassGenericPassword, kSecClassInternetPassword] {
            let query: [String: Any] = [
                kSecClass as String: itemClass,
                kSecMatchLimit as String: kSecMatchLimitAll,
                kSecReturnAttributes as String: true,
                kSecReturnPersistentRef as String: true,
            ]
            var out: CFTypeRef?
            let status = SecItemCopyMatching(query as CFDictionary, &out)
            if status == errSecItemNotFound { continue }
            guard status == errSecSuccess, let items = out as? [[String: Any]] else {
                errors.append("读取钥匙串失败（\(status)）")
                continue
            }
            for item in items {
                guard let service = item[kSecAttrService as String] as? String,
                      DomainCleanupRequest.ownsCredential(service: service) else { continue }
                let text = [kSecAttrService, kSecAttrAccount, kSecAttrLabel, kSecAttrServer, kSecAttrDescription, kSecAttrComment]
                    .compactMap { item[$0 as String] as? String }
                guard text.contains(where: { mentions($0, domains) }), let ref = item[kSecValuePersistentRef as String] as? Data else { continue }
                let del = SecItemDelete([kSecClass as String: itemClass, kSecValuePersistentRef as String: ref] as CFDictionary)
                if del == errSecSuccess { removed += 1 }
                else if del != errSecItemNotFound { errors.append("删除钥匙串条目失败（\(del)）") }
            }
        }
        return (removed, errors)
    }
}
